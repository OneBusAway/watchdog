package main

import (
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
}

// Simulator serves every loaded scenario. A request picks its scenario by the
// first label of the Host header (invalid-coordinate.sim:8080) or by a
// /s/{scenario}/ path prefix, so consumers that cannot use custom hostnames
// still work.
type Simulator struct {
	scenarios map[string]*Scenario
	now       func() time.Time
	logger    *slog.Logger

	mu     sync.Mutex
	state  map[string]*runState
	static map[string][]byte // zip per scenario, rebuilt when the day changes
	day    string
}

func NewSimulator(scenarios map[string]*Scenario, logger *slog.Logger) *Simulator {
	sim := &Simulator{
		scenarios: scenarios,
		now:       time.Now,
		logger:    logger,
		state:     make(map[string]*runState),
	}
	for name := range scenarios {
		sim.state[name] = &runState{since: sim.now(), requests: map[string]int{}}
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
	}
	if endpoint != "" {
		st.requests[endpoint]++
	}
	return &s.Phases[st.phase]
}

func (sim *Simulator) staticZip(s *Scenario) ([]byte, error) {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	now := sim.now().UTC()
	day := now.Format("20060102")
	if day != sim.day {
		sim.static = make(map[string][]byte)
		sim.day = day
	}
	if b, ok := sim.static[s.Name]; ok {
		return b, nil
	}
	b, err := buildStaticGTFS(s, now)
	if err != nil {
		return nil, err
	}
	sim.static[s.Name] = b
	return b, nil
}

func (sim *Simulator) serveFeed(w http.ResponseWriter, r *http.Request, s *Scenario, p string) {
	now := sim.now()
	switch {
	case p == "/gtfs.zip":
		phase := sim.current(s, "static")
		if applyFault(w, phase.Faults.Static, "application/zip") {
			return
		}
		b, err := sim.staticZip(s)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeBody(w, phase.Faults.Static, "application/zip", b)
	case p == "/vehicle-positions.pb":
		phase := sim.current(s, "vehicle_positions")
		if applyFault(w, phase.Faults.VehiclePositions, "application/x-protobuf") {
			return
		}
		b, err := buildVehiclePositions(s, phase, now)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeBody(w, phase.Faults.VehiclePositions, "application/x-protobuf", b)
	case p == "/trip-updates.pb":
		phase := sim.current(s, "trip_updates")
		if applyFault(w, phase.Faults.TripUpdates, "application/x-protobuf") {
			return
		}
		b, err := buildTripUpdates(s, phase, now)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeBody(w, phase.Faults.TripUpdates, "application/x-protobuf", b)
	case strings.HasPrefix(p, "/api/"):
		sim.serveOBA(w, r, s, p, now)
	default:
		http.NotFound(w, r)
	}
}

// applyFault waits for the fault's delay and, when the fault sets a status,
// answers with it. It reports whether the response was written.
func applyFault(w http.ResponseWriter, f Fault, contentType string) bool {
	if f.Delay > 0 {
		time.Sleep(f.Delay.D())
	}
	if f.Status != 0 && f.Status != http.StatusOK {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(f.Status)
		fmt.Fprintf(w, "feedsim: injected status %d\n", f.Status)
		return true
	}
	return false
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
