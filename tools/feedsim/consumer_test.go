package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// consumerEntries is a consumer configuration with an entry for two
// scenarios and one for a server feedsim doesn't simulate.
const consumerEntries = `[
  {"server_name": "removable", "oba_base_url": "http://config-removal.sim:8080"},
  {"server_name": "baseline", "oba_base_url": "http://baseline.sim:8080"},
  {"server_name": "elsewhere", "oba_base_url": "https://oba.example.com"}
]`

func newConsumerSim(t *testing.T) (*Simulator, *httptest.Server) {
	t.Helper()
	scenarios, err := LoadScenarios("scenarios")
	if err != nil {
		t.Fatal(err)
	}
	sim := NewSimulator(scenarios, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sim.consumer, err = parseConsumerConfig([]byte(consumerEntries), scenarios)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(sim)
	t.Cleanup(srv.Close)
	return sim, srv
}

func servedNames(t *testing.T, srv *httptest.Server) []string {
	t.Helper()
	status, body := get(t, srv.URL+"/_sim/consumer-config.json")
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	var entries []struct {
		ServerName string `json:"server_name"`
	}
	if err := json.Unmarshal(body, &entries); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.ServerName)
	}
	return names
}

func TestConsumerConfigLeavesOutUnconfiguredScenarios(t *testing.T) {
	_, srv := newConsumerSim(t)
	if got := strings.Join(servedNames(t, srv), ","); got != "removable,baseline,elsewhere" {
		t.Errorf("healthy: served %s, want every entry", got)
	}
	setPhase(t, srv, "config-removal", "removed")
	if got := strings.Join(servedNames(t, srv), ","); got != "baseline,elsewhere" {
		t.Errorf("removed: served %s, want config-removal left out", got)
	}
	setPhase(t, srv, "config-removal", "restored")
	if got := strings.Join(servedNames(t, srv), ","); got != "removable,baseline,elsewhere" {
		t.Errorf("restored: served %s, want every entry", got)
	}
}

// TestConsumerConfigIsTrackedForEveryScenario checks that one request counts
// as served for every scenario's current activation, since the file describes
// all of them.
func TestConsumerConfigIsTrackedForEveryScenario(t *testing.T) {
	sim, srv := newConsumerSim(t)
	setPhase(t, srv, "config-removal", "removed")
	removed := currentActivation(sim, "config-removal")
	baseline := currentActivation(sim, "baseline")
	if got := outcomes(sim, removed)[resConsumerConfig].State; got != "" {
		t.Fatalf("before any request: state %q, want no record", got)
	}
	servedNames(t, srv)
	for name, act := range map[string]*activation{"config-removal": removed, "baseline": baseline} {
		if got := outcomes(sim, act)[resConsumerConfig]; got.State != stateServed || got.Requests != 1 {
			t.Errorf("%s: %+v, want served once", name, got)
		}
	}
}

func TestConsumerConfigNeedsTheFlag(t *testing.T) {
	_, srv := newTestSim(t)
	if status, _ := get(t, srv.URL+"/_sim/consumer-config.json"); status != 404 {
		t.Errorf("status %d, want 404 without -consumer-config", status)
	}
	scenarios, err := LoadScenarios("scenarios")
	if err != nil {
		t.Fatal(err)
	}
	if msg := needsConsumerConfig(scenarios); !strings.Contains(msg, "config-removal") {
		t.Errorf("needsConsumerConfig = %q, want it to name config-removal", msg)
	}
	delete(scenarios, "config-removal")
	if msg := needsConsumerConfig(scenarios); msg != "" {
		t.Errorf("needsConsumerConfig = %q without config-removal, want none", msg)
	}
}

func TestConsumerConfigMustBeAnArrayOfObjects(t *testing.T) {
	for _, body := range []string{`{}`, `[1]`, `not json`} {
		if _, err := parseConsumerConfig([]byte(body), nil); err == nil {
			t.Errorf("%s: no error", body)
		}
	}
}

func TestUnconfiguredPhaseRequiresOnlyTheConsumerConfig(t *testing.T) {
	const scenario = `
agency: {id: a, name: A}
stops:
  - {id: S1, name: One, lat: 1, lon: 1}
  - {id: S2, name: Two, lat: 2, lon: 2}
routes:
  - {id: R1, short_name: "1", type: 3}
trips:
  - {id: T1, route: R1, stops: [S1, S2]}
requires: [vehicle_positions]
phases:
  - name: healthy
  - name: removed
    configured: false
`
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(scenario), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadScenarios(dir)
	if err == nil || !strings.Contains(err.Error(), `requires "vehicle_positions", but the phase sets configured: false`) {
		t.Fatalf("error %v, want the inherited vehicle_positions rejected", err)
	}
}
