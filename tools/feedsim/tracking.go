package main

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

// Why feedsim tracks requests
//
// A test switches a scenario between phases, while the consumer fetches on its
// own schedule. Nothing tells the test which phase's data the consumer has
// fetched. Without that, a test can check a phase before the consumer has seen
// it, pass on the previous phase's data, or move on before the consumer ever
// fetched the phase at all, and so pass without testing anything.
//
// So feedsim, which sees every request, records what it served and to which
// activation of a phase. A test waits until the resources the phase requires
// have been served, and only then checks the consumer's output. A served
// response proves the consumer received the data, not that it processed it;
// the consumer's own API is still what proves that.

// Resources a consumer can request, tracked one by one. Each OBA call is its
// own resource because one shared count can't tell a current-time ping from a
// metrics.json request, and the two carry different data.
const (
	resVehiclePositions = "vehicle_positions"
	resTripUpdates      = "trip_updates"
	resStatic           = "static"
	resOBACurrentTime   = "oba_current_time"
	resOBAMetrics       = "oba_metrics"
	resOBAVehicles      = "oba_vehicles"
	resOBAMetadata      = "oba_metadata"
	// resConsumerConfig is the consumer configuration feedsim serves. It is
	// one file for every scenario, so a request for it counts for each
	// scenario's current activation; see serveConsumerConfig.
	resConsumerConfig = "consumer_config"
)

// knownResources lists every resource name, so a typo in requires fails at
// startup instead of making a test wait for a resource that doesn't exist.
var knownResources = map[string]bool{
	resVehiclePositions: true, resTripUpdates: true, resStatic: true,
	resOBACurrentTime: true, resOBAMetrics: true, resOBAVehicles: true, resOBAMetadata: true,
	resConsumerConfig: true,
}

// requirable are the resources a phase may list in requires: the ones a
// consumer fetches on every collection. A test waits after each phase switch
// until they're served, so they have to be fetched again after a switch. The
// static feed and the v2 metadata are fetched only at startup and on
// refreshes, and Watchdog doesn't fetch trip updates at all, so a test waiting
// for them would always time out. A consumer that reads its configuration
// from feedsim re-reads it on its own schedule, so the configuration can be
// required too.
var requirable = map[string]bool{
	resVehiclePositions: true, resOBACurrentTime: true, resOBAMetrics: true, resOBAVehicles: true,
	resConsumerConfig: true,
}

// States of a resource within one activation. A test needs more than "was it
// requested": a request feedsim failed to serve didn't give the consumer the
// phase's data, so it mustn't count, but the test still needs to know it
// happened to explain why it's waiting.
const (
	statePending = "pending" // not requested yet
	stateServed  = "served"  // served as the phase defines, injected faults included
	stateFailed  = "failed"  // feedsim couldn't serve what the phase defines
)

// activation is one activation of a phase, and the unit requests are tracked
// in. A phase name isn't enough: the same phase can be activated more than
// once in a test, for example after a reset, and a request from an earlier
// visit would look like proof that the consumer fetched the new one. So every
// phase switch, reset or hold transition starts a new activation with its own
// ID and empty tracking, even when the phase stays the same.
//
// The ID is only for correlating a test's phase switch with what feedsim
// records. It isn't a security feature.
type activation struct {
	id        string
	phase     int
	since     time.Time
	resources map[string]*resourceOutcome
	// staticGen is the scenario's bundle generation while this activation is
	// current, so a request is served the bundle of the activation it was
	// recorded for.
	staticGen int
}

// resourceOutcome is what happened to one resource's requests in an
// activation. Besides the state, it keeps enough to explain a test that is
// still waiting: whether the consumer asked at all, and if it did, what the
// last answer was.
type resourceOutcome struct {
	State      string    `json:"state"`
	Requests   int       `json:"requests"`
	LastStatus int       `json:"last_status,omitempty"`
	LastError  string    `json:"last_error,omitempty"`
	LastAt     time.Time `json:"last_at"`
}

// outcome is the result of serving one request.
type outcome struct {
	status int
	served bool
	note   string
}

// errGaveUp means the client closed the request while an injected delay was
// running. A delay fault exists to make the consumer time out, so the consumer
// giving up is the phase working as intended, and it counts as served.
var errGaveUp = errors.New("client gave up during the injected delay")

// generatedIDPrefix starts every activation ID feedsim generates. Callers
// can't use it, so a caller's ID can never equal a generated one.
const generatedIDPrefix = "feedsim-"

// newActivation starts an activation of phase i. A test passes its own id so
// it knows which activation to wait for. Activations started without one, from
// the feedsim page, a manual request or a hold, get a generated id so that
// every activation can still be told apart. The caller holds sim.mu.
func (sim *Simulator) newActivation(i int, id string, since time.Time) *activation {
	sim.seq++
	if id == "" {
		id = fmt.Sprintf("%s%d", generatedIDPrefix, sim.seq)
	}
	return &activation{id: id, phase: i, since: since, resources: map[string]*resourceOutcome{}}
}

// record stores a request's outcome against the activation it was served
// from, which the caller took at the start of the request. A resource stays
// served once any of its requests was served: the consumer did receive the
// phase's data, and a later failed request doesn't take that back.
//
// A request recorded for the current activation wakes the status requests
// waiting on the scenario. One recorded for an older activation doesn't,
// since the status only reports the current activation.
func (sim *Simulator) record(s *Scenario, act *activation, resource string, o outcome) {
	if resource == "" {
		return
	}
	sim.mu.Lock()
	defer sim.mu.Unlock()
	if st := sim.state[s.Name]; st.act == act {
		defer st.bump()
	}
	r := act.resources[resource]
	if r == nil {
		r = &resourceOutcome{State: statePending}
		act.resources[resource] = r
	}
	r.Requests++
	r.LastStatus = o.status
	r.LastError = o.note
	r.LastAt = sim.now().UTC()
	if r.State != stateServed {
		if o.served {
			r.State = stateServed
		} else {
			r.State = stateFailed
		}
	}
}

// trackingWriter remembers the status a handler sent and whether every write
// reached the connection. A handler returning doesn't mean the consumer got the
// response: if the connection broke halfway, the consumer never saw the
// phase's data, and counting it as served would let a test move on too early.
type trackingWriter struct {
	http.ResponseWriter
	status int
	err    error
}

func (w *trackingWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *trackingWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	if err != nil && w.err == nil {
		w.err = err
	}
	return n, err
}

func (w *trackingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// outcome flushes the response and classifies it. It flushes first because
// small writes sit in a buffer, and only flushing shows whether they reached
// the connection. err is what the handler returned: errGaveUp, feedsim's own
// error, or nil.
func (w *trackingWriter) outcome(err error) outcome {
	if errors.Is(err, errGaveUp) {
		return outcome{served: true, note: err.Error()}
	}
	if err != nil {
		return outcome{status: w.status, note: err.Error()}
	}
	if ferr := http.NewResponseController(w).Flush(); ferr != nil && !errors.Is(ferr, http.ErrNotSupported) && w.err == nil {
		w.err = ferr
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.err != nil {
		return outcome{status: w.status, note: "response not fully written: " + w.err.Error()}
	}
	return outcome{status: w.status, served: true}
}
