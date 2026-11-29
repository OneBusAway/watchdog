package main

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

//go:embed ui.html
var uiPage []byte

type phaseInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	HoldSeconds int    `json:"hold_seconds,omitempty"`
}

type scenarioInfo struct {
	Name         string         `json:"name"`
	Description  string         `json:"description,omitempty"`
	AgencyID     string         `json:"agency_id"`
	Phase        string         `json:"phase"`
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
		var req struct {
			Phase string `json:"phase"`
		}
		if q := r.URL.Query().Get("phase"); q != "" {
			req.Phase = q
		} else if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must be {\"phase\": \"name\"}"})
			return
		}
		i := s.phaseIndex(req.Phase)
		if i < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown phase " + req.Phase})
			return
		}
		sim.setPhase(s, i, false)
		sim.logger.Info("phase changed", "scenario", s.Name, "phase", req.Phase)
		writeJSON(w, http.StatusOK, sim.info(s))
	case len(parts) == 3 && parts[2] == "reset" && r.Method == http.MethodPost:
		sim.setPhase(s, 0, true)
		sim.logger.Info("scenario reset", "scenario", s.Name)
		writeJSON(w, http.StatusOK, sim.info(s))
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "unsupported request"})
	}
}

func (sim *Simulator) setPhase(s *Scenario, i int, clearCounts bool) {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	st := sim.state[s.Name]
	st.phase = i
	st.since = sim.now()
	if clearCounts {
		st.requests = map[string]int{}
	}
}

func (sim *Simulator) info(s *Scenario) scenarioInfo {
	phase := sim.current(s, "")
	sim.mu.Lock()
	defer sim.mu.Unlock()
	st := sim.state[s.Name]
	reqs := make(map[string]int, len(st.requests))
	for k, v := range st.requests {
		reqs[k] = v
	}
	info := scenarioInfo{
		Name: s.Name, Description: s.Description, AgencyID: s.Agency.ID,
		Phase: phase.Name, PhaseSince: st.since.UTC(), Requests: reqs,
		FeedPathRoot: "/s/" + s.Name,
	}
	for _, p := range s.Phases {
		info.Phases = append(info.Phases, phaseInfo{Name: p.Name, Description: p.Description, HoldSeconds: int(p.Hold.D().Seconds())})
	}
	return info
}
