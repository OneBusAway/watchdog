package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

//go:embed ui.html
var uiPage []byte

type phaseInfo struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	HoldSeconds int      `json:"hold_seconds,omitempty"`
	Requires    []string `json:"requires"`
}

type scenarioInfo struct {
	Name         string         `json:"name"`
	Description  string         `json:"description,omitempty"`
	AgencyID     string         `json:"agency_id"`
	Phase        string         `json:"phase"`
	ActivationID string         `json:"activation_id"`
	PhaseSince   time.Time      `json:"phase_since"`
	Phases       []phaseInfo    `json:"phases"`
	Requests     map[string]int `json:"requests"`
	FeedPathRoot string         `json:"feed_path_root"`
}

// serveControl answers the control API under /_sim and the UI at /.
//
//	GET  /_sim/scenarios                 every scenario and its phase
//	GET  /_sim/scenarios/{name}          one scenario
//	POST /_sim/scenarios/{name}/phase    {"phase": "faulty"} switches phase
//	POST /_sim/scenarios/{name}/reset    back to the first phase, counters cleared
//	GET  /_sim/scenarios/{name}/requests what the current activation has served
//	GET  /_sim/consumer-config.json      the consumer configuration; see consumerConfig
//
// Both POSTs take their fields in a JSON body, in the query string, or both,
// with the query string winning for a field set in both places. The optional
// "activation_id" names the activation they start. Without one, feedsim
// generates it.
func (sim *Simulator) serveControl(w http.ResponseWriter, r *http.Request, p string) {
	if p == "" || p == "/" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(uiPage)
		return
	}
	if p == "/healthz" {
		w.Write([]byte("ok\n"))
		return
	}
	if p == "/consumer-config.json" && r.Method == http.MethodGet {
		sim.serveConsumerConfig(w, r)
		return
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if parts[0] != "scenarios" {
		http.NotFound(w, r)
		return
	}
	if len(parts) == 1 {
		out := []scenarioInfo{}
		for _, name := range sortedNames(sim.scenarios) {
			out = append(out, sim.info(sim.scenarios[name]))
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	s, ok := sim.scenarios[parts[1]]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown scenario " + parts[1]})
		return
	}
	switch {
	case len(parts) == 2 && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, sim.info(s))
	case len(parts) == 3 && parts[2] == "phase" && r.Method == http.MethodPost:
		req, err := readControlRequest(r)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if req.Phase == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "phase is required, in the body as {\"phase\": \"name\"} or in the query string"})
			return
		}
		i := s.phaseIndex(req.Phase)
		if i < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown phase " + req.Phase})
			return
		}
		id := sim.setPhase(s, i, false, req.ActivationID)
		sim.logger.Info("phase changed", "scenario", s.Name, "phase", req.Phase, "activation_id", id)
		writeJSON(w, http.StatusOK, sim.info(s))
	case len(parts) == 3 && parts[2] == "requests" && r.Method == http.MethodGet:
		sim.serveRequests(w, r, s)
	case len(parts) == 3 && parts[2] == "reset" && r.Method == http.MethodPost:
		req, err := readControlRequest(r)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		id := sim.setPhase(s, 0, true, req.ActivationID)
		sim.logger.Info("scenario reset", "scenario", s.Name, "activation_id", id)
		writeJSON(w, http.StatusOK, sim.info(s))
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "unsupported request"})
	}
}

// controlRequest is the body of a phase or reset request. ActivationID lets a
// test name the activation it starts, so it can later ask about that exact
// activation and ignore records from any other.
type controlRequest struct {
	Phase        string `json:"phase"`
	ActivationID string `json:"activation_id"`
}

// readControlRequest reads a phase or reset request from its JSON body, which
// may be empty, and its query string. A field in the query string overrides
// the same field in the body, so a body activation_id is kept when only the
// phase is in the query string.
func readControlRequest(r *http.Request) (controlRequest, error) {
	var req controlRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		return req, fmt.Errorf("body must be empty or JSON like {\"phase\": \"name\", \"activation_id\": \"id\"}: %v", err)
	}
	q := r.URL.Query()
	if v := q.Get("phase"); v != "" {
		req.Phase = v
	}
	if v := q.Get("activation_id"); v != "" {
		req.ActivationID = v
	}
	if strings.HasPrefix(req.ActivationID, generatedIDPrefix) {
		return req, fmt.Errorf("activation_id %q starts with %q, which feedsim keeps for the IDs it generates", req.ActivationID, generatedIDPrefix)
	}
	return req, nil
}

// setPhase activates phase i and starts a new activation with the given ID,
// or a generated one when id is empty. It returns the activation's ID.
// Activating the phase that is already active starts a new activation too:
// the test asked for a fresh start, and requests served before it must not
// count as the consumer fetching the phase again.
func (sim *Simulator) setPhase(s *Scenario, i int, clearCounts bool, id string) string {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	st := sim.state[s.Name]
	st.phase = i
	st.since = sim.now()
	st.act = sim.newActivation(i, id, st.since)
	sim.noteStatic(s, st)
	st.bump()
	if clearCounts {
		st.requests = map[string]int{}
	}
	return st.act.id
}

// info describes the scenario. The phase, its activation and the time it
// started come from one begin snapshot, so a switch landing while info runs
// can't pair one phase's name with another activation's ID.
func (sim *Simulator) info(s *Scenario) scenarioInfo {
	phase, act := sim.begin(s, "")
	sim.mu.Lock()
	defer sim.mu.Unlock()
	st := sim.state[s.Name]
	reqs := make(map[string]int, len(st.requests))
	for k, v := range st.requests {
		reqs[k] = v
	}
	info := scenarioInfo{
		Name: s.Name, Description: s.Description, AgencyID: s.Agency.ID,
		Phase: phase.Name, ActivationID: act.id, PhaseSince: act.since.UTC(), Requests: reqs,
		FeedPathRoot: "/s/" + s.Name,
	}
	for _, p := range s.Phases {
		info.Phases = append(info.Phases, phaseInfo{Name: p.Name, Description: p.Description, HoldSeconds: int(p.Hold.D().Seconds()), Requires: p.Requires})
	}
	return info
}
