package main

import (
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Why a status endpoint, and why it can wait
//
// feedsim records what each activation has served (see tracking.go), but a
// test can only use that if it can read it. GET
// /_sim/scenarios/{name}/requests reports the current activation: each
// resource's state, and whether every resource the phase requires has been
// served.
//
// A test waits on this after every phase switch. Asking every second would
// download the same answer again and again and add up to a second to every
// step, so the endpoint supports long polling: a request that passes the
// last version it saw, and how long it is willing to wait, is held until the
// tracking changes or the wait runs out, and then answered with the current
// status. The test learns about a change as soon as it happens, with one
// request per change.

// maxWait caps how long a status request can be held, so a client that went
// away without closing its connection doesn't hold it forever, and a test
// always hears back often enough to notice a stuck consumer.
const maxWait = 30 * time.Second

// requestStatus is the tracking of a scenario's current activation.
type requestStatus struct {
	Scenario     string `json:"scenario"`
	ActivationID string `json:"activation_id"`
	Phase        string `json:"phase"`
	// Version moves on with every recorded request and every new activation.
	// A client passes it back to wait for the next change.
	Version  int      `json:"version"`
	Requires []string `json:"requires"`
	// Complete is true once every required resource is served, which is
	// what a test waits for before checking the phase.
	Complete bool `json:"complete"`
	// Resources has every resource, pending ones included, so a test that
	// is still waiting can say which ones the consumer hasn't fetched.
	Resources map[string]resourceOutcome `json:"resources"`
}

// requestStatus returns the scenario's current status and the channel that
// is closed on its next change. Reading both under one lock means a change
// can't slip in between: either it's in the status, or it closes the channel.
func (sim *Simulator) requestStatus(s *Scenario) (requestStatus, <-chan struct{}) {
	sim.current(s, "") // apply any hold that has run out
	sim.mu.Lock()
	defer sim.mu.Unlock()
	st := sim.state[s.Name]
	phase := &s.Phases[st.act.phase]
	out := requestStatus{
		Scenario:     s.Name,
		ActivationID: st.act.id,
		Phase:        phase.Name,
		Version:      st.version,
		Requires:     phase.Requires,
		Complete:     true,
		Resources:    make(map[string]resourceOutcome, len(knownResources)),
	}
	for name := range knownResources {
		o := resourceOutcome{State: statePending}
		if r := st.act.resources[name]; r != nil {
			o = *r
		}
		out.Resources[name] = o
	}
	for _, name := range phase.Requires {
		if out.Resources[name].State != stateServed {
			out.Complete = false
		}
	}
	return out, st.changed
}

// serveRequests answers GET /_sim/scenarios/{name}/requests.
//
// With activation_id, it answers 409 with the current ID when that isn't the
// current activation. A test asks about the activation it started, and this
// keeps it from mistaking another activation's records, from an earlier visit
// to the phase or a switch it didn't make, for its own.
//
// With version and wait, it holds the request while the status is still at
// that version, until it changes or wait runs out. A new activation counts as
// a change, so a held request also returns, with a 409, when someone else
// switches the phase. Without them, it answers at once.
//
// A hold that runs out while a request is held is only noticed at the next
// change or when the wait ends, since nothing ticks in between. No current
// scenario uses hold.
func (sim *Simulator) serveRequests(w http.ResponseWriter, r *http.Request, s *Scenario) {
	q := r.URL.Query()
	want := q.Get("activation_id")
	since, hasVersion := 0, q.Get("version") != ""
	if hasVersion {
		n, err := strconv.Atoi(q.Get("version"))
		if err != nil || n < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "version must be a non-negative integer"})
			return
		}
		since = n
	}
	var wait time.Duration
	if v := q.Get("wait"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "wait must be a duration such as 10s"})
			return
		}
		wait = min(d, maxWait)
	}

	var deadline <-chan time.Time
	if hasVersion && wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		deadline = t.C
	}
	expired := false
	for {
		st, changed := sim.requestStatus(s)
		if want != "" && st.ActivationID != want {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error":         fmt.Sprintf("activation %q is not current", want),
				"activation_id": st.ActivationID,
			})
			return
		}
		if deadline == nil || expired || st.Version != since {
			writeJSON(w, http.StatusOK, st)
			return
		}
		select {
		case <-changed:
		case <-deadline:
			expired = true
		case <-r.Context().Done():
			return
		}
	}
}
