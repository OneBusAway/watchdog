package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
)

// runState is where a scenario is on its timeline.
type runState struct {
	phase    int
	since    time.Time
	requests map[string]int // per endpoint, for the control API
	act      *activation    // the current activation of phase; see activation

	// staticKey and staticGen identify the static bundle the scenario serves:
	// what the current phase adds to it, and a number that moves on whenever
	// that changes; see noteStatic.
	staticKey string
	staticGen int

	// version and changed let a status request wait for the tracking to
	// change instead of asking again and again; see serveRequests.
	version int
	changed chan struct{}
}

// bump marks the scenario's tracking as changed: it moves the version on and
// wakes every status request waiting for a change, by closing the channel
// they wait on and making a new one for the next change. The caller holds
// sim.mu.
func (st *runState) bump() {
	st.version++
	close(st.changed)
	st.changed = make(chan struct{})
}

// Simulator serves every loaded scenario. A request picks its scenario by the
// first label of the Host header (invalid-coordinate.sim:8080) or by a
// /s/{scenario}/ path prefix, so consumers that cannot use custom hostnames
// still work.
type Simulator struct {
	scenarios map[string]*Scenario
	now       func() time.Time
	logger    *slog.Logger
	// consumer is the consumer configuration served at
	// /_sim/consumer-config.json, or nil when feedsim serves none.
	consumer *consumerConfig

	mu     sync.Mutex
	seq    int // numbers activations, for generated IDs
	state  map[string]*runState
	static map[string][]byte // zip per scenario and bundle generation, rebuilt when the day changes
	day    string
}

func NewSimulator(scenarios map[string]*Scenario, logger *slog.Logger) *Simulator {
	sim := &Simulator{
		scenarios: scenarios,
		now:       time.Now,
		logger:    logger,
		state:     make(map[string]*runState),
	}
	for _, name := range sortedNames(scenarios) {
		now := sim.now()
		s := scenarios[name]
		sim.state[name] = &runState{since: now, requests: map[string]int{}, act: sim.newActivation(0, "", now), changed: make(chan struct{}), staticKey: s.Phases[0].staticKey()}
	}
	return sim
}

func (sim *Simulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := path.Clean("/" + r.URL.Path)
	if p == "/" || p == "/_sim" || strings.HasPrefix(p, "/_sim/") {
		sim.serveControl(w, r, strings.TrimPrefix(p, "/_sim"))
		return
	}
	name, rest := sim.route(r.Host, p)
	s, ok := sim.scenarios[name]
	if !ok {
		http.Error(w, fmt.Sprintf("unknown scenario %q; known: %s", name, strings.Join(sortedNames(sim.scenarios), ", ")), http.StatusNotFound)
		return
	}
	sim.serveFeed(w, r, s, rest)
}

func (sim *Simulator) route(host, p string) (scenario, rest string) {
	if strings.HasPrefix(p, "/s/") {
		parts := strings.SplitN(strings.TrimPrefix(p, "/s/"), "/", 2)
		rest = "/"
		if len(parts) == 2 {
			rest += parts[1]
		}
		return parts[0], rest
	}
	h := host
	if i := strings.IndexByte(h, ':'); i >= 0 {
		h = h[:i]
	}
	if i := strings.IndexByte(h, '.'); i >= 0 {
		h = h[:i]
	}
	return h, p
}

// current returns the scenario's active phase, advancing any phases whose
// hold has run out.
func (sim *Simulator) current(s *Scenario, endpoint string) *Phase {
	p, _ := sim.begin(s, endpoint)
	return p
}

// begin takes the snapshot a request is served from: the active phase and
// its activation, read together under one lock. If they were read separately,
// a phase switch could land between the two reads, and a response built from
// the old phase would be recorded for the new activation, telling a test the
// consumer fetched data it never received.
//
// It also advances any phases whose hold has run out. Each of those starts a
// new activation, since the data changes just as it does on a manual switch.
// The request is counted under endpoint for the control API.
func (sim *Simulator) begin(s *Scenario, endpoint string) (*Phase, *activation) {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	st := sim.state[s.Name]
	now := sim.now()
	for {
		hold := s.Phases[st.phase].Hold.D()
		if hold <= 0 || st.phase == len(s.Phases)-1 || now.Sub(st.since) < hold {
			break
		}
		st.since = st.since.Add(hold)
		st.phase++
		st.act = sim.newActivation(st.phase, "", st.since)
		sim.noteStatic(s, st)
		st.bump()
	}
	if endpoint != "" {
		st.requests[endpoint]++
	}
	return &s.Phases[st.phase], st.act
}

// noteStatic moves the scenario's bundle generation on when the phase that
// just became current serves a different bundle from the one before, and
// stamps the new activation with it. The caller holds sim.mu.
//
// A bundle that changes back has to look new too. A consumer such as
// Watchdog treats a backend that goes back to a hash it has replaced as
// behind, not as changed, and keeps its newer bundle. So the generation is
// written into the bundle, and every change, in either direction, gives a
// hash the consumer hasn't seen.
func (sim *Simulator) noteStatic(s *Scenario, st *runState) {
	if key := s.Phases[st.phase].staticKey(); key != st.staticKey {
		st.staticKey = key
		st.staticGen++
	}
	st.act.staticGen = st.staticGen
}

// staticZip returns the static GTFS zip the scenario serves in phase, at
// bundle generation gen, which the caller took from the request's activation.
// The same scenario, phase, generation and day always give the same bytes, so
// the hash in metadata.json matches the zip a consumer downloads.
func (sim *Simulator) staticZip(s *Scenario, phase *Phase, gen int) ([]byte, error) {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	now := sim.now().UTC()
	day := now.Format("20060102")
	if day != sim.day {
		sim.static = make(map[string][]byte)
		sim.day = day
	}
	key := fmt.Sprintf("%s/%d", s.Name, gen)
	if b, ok := sim.static[key]; ok {
		return b, nil
	}
	b, err := buildStaticGTFS(s, now, phase.StaticStops, gen)
	if err != nil {
		return nil, err
	}
	sim.static[key] = b
	return b, nil
}

// feedResource maps a feed path to the resource it's tracked under and the
// endpoint it's counted under for the control API. The two differ because the
// older endpoint counts lump every OBA call together, and they're kept as they
// were for the feedsim page. Unknown /api/ paths have no resource, since no
// phase serves data on them, but they're still counted and still get the OBA
// fault, the way a failing OBA server would answer them.
func feedResource(p string) (resource, endpoint string) {
	switch {
	case p == "/gtfs.zip":
		return resStatic, "static"
	case p == "/vehicle-positions.pb":
		return resVehiclePositions, "vehicle_positions"
	case p == "/trip-updates.pb":
		return resTripUpdates, "trip_updates"
	case p == "/api/where/current-time.json":
		return resOBACurrentTime, "oba"
	case p == "/api/where/metrics.json":
		return resOBAMetrics, "oba"
	case strings.HasPrefix(p, "/api/where/vehicles-for-agency/"):
		return resOBAVehicles, "oba"
	case p == "/api/v2/metadata.json":
		return resOBAMetadata, "oba"
	case strings.HasPrefix(p, "/api/"):
		return "", "oba"
	}
	return "", ""
}

// serveFeed serves one data request and records its outcome against the
// activation it was built from. A slow request can still be running when a
// test switches phase, and it carries the old phase's data, so it must count
// for the old activation, not the one that's current when it finishes.
func (sim *Simulator) serveFeed(w http.ResponseWriter, r *http.Request, s *Scenario, p string) {
	resource, endpoint := feedResource(p)
	if endpoint == "" {
		http.NotFound(w, r)
		return
	}
	phase, act := sim.begin(s, endpoint)
	tw := &trackingWriter{ResponseWriter: w}
	err := sim.serveResource(tw, r, s, phase, act.staticGen, p)
	sim.record(s, act, resource, tw.outcome(err))
}

// serveResource writes the response for p from phase. It returns errGaveUp
// when the client left during an injected delay, and feedsim's own error
// after answering 500 with it.
func (sim *Simulator) serveResource(w http.ResponseWriter, r *http.Request, s *Scenario, phase *Phase, gen int, p string) error {
	now := sim.now()
	var (
		fault       Fault
		contentType string
		build       func() ([]byte, error)
	)
	switch p {
	case "/gtfs.zip":
		fault, contentType = phase.Faults.Static, "application/zip"
		build = func() ([]byte, error) { return sim.staticZip(s, phase, gen) }
	case "/vehicle-positions.pb":
		fault, contentType = phase.Faults.VehiclePositions, "application/x-protobuf"
		build = func() ([]byte, error) { return buildVehiclePositions(s, phase, now) }
	case "/trip-updates.pb":
		fault, contentType = phase.Faults.TripUpdates, "application/x-protobuf"
		build = func() ([]byte, error) { return buildTripUpdates(s, phase, now) }
	default:
		return sim.serveOBA(w, r, s, phase, gen, p, now)
	}
	if written, err := applyFault(r.Context(), w, fault); written {
		return err
	}
	b, err := build()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return err
	}
	writeBody(w, fault, contentType, b)
	return nil
}

// applyFault waits for the fault's delay and, when the fault sets a status,
// answers with it. It reports whether the request is finished: because the
// status was written, or because the client gave up during the delay, which
// returns errGaveUp. The delay stops when the client leaves so that the
// outcome is recorded when it happens; otherwise a test would only learn that
// the consumer timed out once the whole delay had run.
func applyFault(ctx context.Context, w http.ResponseWriter, f Fault) (bool, error) {
	if f.Delay > 0 {
		t := time.NewTimer(f.Delay.D())
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return true, errGaveUp
		}
	}
	if f.Status != 0 && f.Status != http.StatusOK {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(f.Status)
		fmt.Fprintf(w, "feedsim: injected status %d\n", f.Status)
		return true, nil
	}
	return false, nil
}

// writeBody sends body, or the broken body the fault asks for.
func writeBody(w http.ResponseWriter, f Fault, contentType string, body []byte) {
	switch f.Body {
	case "empty":
		body = nil
	case "truncated":
		body = body[:len(body)/2]
	case "garbage":
		body = []byte("feedsim garbage body \x00\x01\x02 not a valid payload")
	}
	w.Header().Set("Content-Type", contentType)
	w.Write(body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}
