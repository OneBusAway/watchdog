package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// control posts to the control API and returns the scenario state it answers.
func control(t *testing.T, srv *httptest.Server, path, body string) scenarioInfo {
	t.Helper()
	res, err := http.Post(srv.URL+"/_sim/scenarios/"+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST %s: status %d", path, res.StatusCode)
	}
	var info scenarioInfo
	if err := json.NewDecoder(res.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	return info
}

// currentActivation returns the scenario's current activation.
func currentActivation(sim *Simulator, scenario string) *activation {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	return sim.state[scenario].act
}

// outcomes copies what an activation has recorded.
func outcomes(sim *Simulator, act *activation) map[string]resourceOutcome {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	out := map[string]resourceOutcome{}
	for k, v := range act.resources {
		out[k] = *v
	}
	return out
}

// waitFor polls cond until it holds or a second has passed.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestActivationIDs(t *testing.T) {
	_, srv := newTestSim(t)

	if got := control(t, srv, "vehicle-anomalies/phase", `{"phase":"faulty","activation_id":"a1"}`).ActivationID; got != "a1" {
		t.Errorf("given ID: got %q", got)
	}
	again := control(t, srv, "vehicle-anomalies/phase", `{"phase":"faulty"}`).ActivationID
	if again == "a1" || !strings.HasPrefix(again, "feedsim-") {
		t.Errorf("re-activating without an ID should generate a new one, got %q", again)
	}
	if got := control(t, srv, "vehicle-anomalies/phase?phase=faulty&activation_id=q1", "").ActivationID; got != "q1" {
		t.Errorf("ID in the query: got %q", got)
	}
	if got := control(t, srv, "vehicle-anomalies/reset", `{"activation_id":"r1"}`).ActivationID; got != "r1" {
		t.Errorf("reset with an ID: got %q", got)
	}
	if got := control(t, srv, "vehicle-anomalies/reset", "").ActivationID; got == "r1" || got == "" {
		t.Errorf("reset without an ID should generate one, got %q", got)
	}
	_, body := get(t, srv.URL+"/_sim/scenarios/vehicle-anomalies")
	var info scenarioInfo
	if err := json.Unmarshal(body, &info); err != nil || info.ActivationID == "" || info.Phases[0].Requires == nil {
		t.Errorf("scenario state should carry the activation ID and each phase's requires: %s", body)
	}
}

func TestControlRequestFields(t *testing.T) {
	_, srv := newTestSim(t)
	if got := control(t, srv, "vehicle-anomalies/phase?phase=faulty", `{"activation_id":"body-id"}`); got.ActivationID != "body-id" || got.Phase != "faulty" {
		t.Errorf("phase in the query and ID in the body: got phase %q, activation %q", got.Phase, got.ActivationID)
	}
	if got := control(t, srv, "vehicle-anomalies/phase?phase=recovered", `{"phase":"faulty","activation_id":"b2"}`); got.Phase != "recovered" || got.ActivationID != "b2" {
		t.Errorf("the query should override the body's phase: got phase %q, activation %q", got.Phase, got.ActivationID)
	}
	if got := control(t, srv, "vehicle-anomalies/reset?activation_id=q2", `{"activation_id":"b3"}`); got.ActivationID != "q2" {
		t.Errorf("the query should override the body's ID: got %q", got.ActivationID)
	}

	for _, c := range []struct{ path, body, wantErr string }{
		{"vehicle-anomalies/phase", `{"phase":"faulty","activation_id":"feedsim-3"}`, "feedsim keeps"},
		{"vehicle-anomalies/phase?phase=faulty&activation_id=feedsim-x", "", "feedsim keeps"},
		{"vehicle-anomalies/reset", `{"activation_id":"feedsim-1"}`, "feedsim keeps"},
		{"vehicle-anomalies/phase", "", "phase is required"},
		{"vehicle-anomalies/phase", "{", "body must be"},
	} {
		res, err := http.Post(srv.URL+"/_sim/scenarios/"+c.path, "application/json", strings.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), c.wantErr) {
			t.Errorf("POST %s %s: status %d %s, want 400 containing %q", c.path, c.body, res.StatusCode, b, c.wantErr)
		}
	}
}

func TestHoldStartsNewActivation(t *testing.T) {
	sim, _ := newTestSim(t)
	s := sim.scenarios["baseline"]
	s.Phases = []Phase{{Name: "a", Hold: Duration(time.Minute)}, {Name: "b"}}
	clock := time.Now()
	sim.now = func() time.Time { return clock }
	sim.setPhase(s, 0, true, "given")
	clock = clock.Add(61 * time.Second)
	if p := sim.current(s, ""); p.Name != "b" {
		t.Fatalf("phase %s after hold", p.Name)
	}
	if id := currentActivation(sim, "baseline").id; id == "given" || id == "" {
		t.Errorf("a hold transition should start a generated activation, got %q", id)
	}
}

func TestTrackingPerResource(t *testing.T) {
	sim, srv := newTestSim(t)
	control(t, srv, "unmatched/reset", `{"activation_id":"one"}`)

	for _, p := range []string{"vehicle-positions.pb", "api/where/metrics.json", "api/where/metrics.json", "api/where/current-time.json", "api/v2/metadata.json", "api/where/nothing.json"} {
		get(t, srv.URL+"/s/unmatched/"+p)
	}
	got := outcomes(sim, currentActivation(sim, "unmatched"))
	want := map[string]int{resVehiclePositions: 1, resOBAMetrics: 2, resOBACurrentTime: 1, resOBAMetadata: 1}
	if len(got) != len(want) {
		t.Fatalf("tracked %v, want only %v", got, want)
	}
	for res, n := range want {
		if got[res].State != stateServed || got[res].Requests != n {
			t.Errorf("%s: %+v, want served with %d requests", res, got[res], n)
		}
	}
	if got[resOBAMetadata].LastStatus != http.StatusNotFound {
		t.Errorf("metadata's normal 404 should be served with status 404: %+v", got[resOBAMetadata])
	}

	control(t, srv, "unmatched/phase", `{"phase":"reporting","activation_id":"two"}`)
	if got := outcomes(sim, currentActivation(sim, "unmatched")); len(got) != 0 {
		t.Errorf("a new activation should start empty, got %v", got)
	}
}

func TestInjectedFaultCountsAsServed(t *testing.T) {
	sim, srv := newTestSim(t)
	control(t, srv, "feed-outage/phase", `{"phase":"vehicle-positions-500"}`)
	get(t, srv.URL+"/s/feed-outage/vehicle-positions.pb")
	got := outcomes(sim, currentActivation(sim, "feed-outage"))[resVehiclePositions]
	if got.State != stateServed || got.LastStatus != http.StatusInternalServerError {
		t.Errorf("got %+v, want served with status 500", got)
	}
}

// slowPhases replaces baseline's phases with one whose vehicle positions wait
// for delay, and a healthy one.
func slowPhases(sim *Simulator, delay time.Duration) *Scenario {
	s := sim.scenarios["baseline"]
	slow := Phase{Name: "slow", Requires: []string{resVehiclePositions}}
	slow.Faults.VehiclePositions.Delay = Duration(delay)
	s.Phases = []Phase{slow, {Name: "fast", Requires: []string{resVehiclePositions}}}
	sim.setPhase(s, 0, true, "slow-1")
	return s
}

func TestInFlightRequestStaysWithItsActivation(t *testing.T) {
	sim, srv := newTestSim(t)
	s := slowPhases(sim, 200*time.Millisecond)
	old := currentActivation(sim, "baseline")

	done := make(chan int)
	go func() {
		res, err := http.Get(srv.URL + "/s/baseline/vehicle-positions.pb")
		if err != nil {
			done <- 0
			return
		}
		res.Body.Close()
		done <- res.StatusCode
	}()
	waitFor(t, "the request to arrive", func() bool {
		sim.mu.Lock()
		defer sim.mu.Unlock()
		return sim.state["baseline"].requests["vehicle_positions"] == 1
	})
	sim.setPhase(s, 1, false, "fast-1")
	if status := <-done; status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	// The response is flushed before its outcome is recorded, so the client
	// can have its answer while the record is still being written.
	waitFor(t, "the outcome", func() bool { return outcomes(sim, old)[resVehiclePositions].Requests == 1 })

	if got := outcomes(sim, old)[resVehiclePositions]; got.State != stateServed {
		t.Errorf("old activation: %+v, want served", got)
	}
	if got := outcomes(sim, currentActivation(sim, "baseline")); len(got) != 0 {
		t.Errorf("new activation should have nothing, got %v", got)
	}
}

func TestClientGivingUpDuringDelayCountsAsServed(t *testing.T) {
	sim, srv := newTestSim(t)
	slowPhases(sim, 5*time.Second)
	act := currentActivation(sim, "baseline")

	client := &http.Client{Timeout: 50 * time.Millisecond}
	if res, err := client.Get(srv.URL + "/s/baseline/vehicle-positions.pb"); err == nil {
		res.Body.Close()
		t.Fatal("expected the client to time out")
	}
	waitFor(t, "the outcome", func() bool { return outcomes(sim, act)[resVehiclePositions].Requests == 1 })
	got := outcomes(sim, act)[resVehiclePositions]
	if got.State != stateServed || !strings.Contains(got.LastError, "gave up") {
		t.Errorf("got %+v, want served with a note that the client gave up", got)
	}
}

// brokenWriter is a connection that drops every write.
type brokenWriter struct{ header http.Header }

func (w *brokenWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}
func (w *brokenWriter) WriteHeader(int)           {}
func (w *brokenWriter) Write([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestIncompleteWriteIsFailed(t *testing.T) {
	sim, _ := newTestSim(t)
	act := currentActivation(sim, "baseline")
	req := httptest.NewRequest(http.MethodGet, "/s/baseline/vehicle-positions.pb", nil)

	sim.ServeHTTP(&brokenWriter{}, req)
	got := outcomes(sim, act)[resVehiclePositions]
	if got.State != stateFailed || !strings.Contains(got.LastError, "not fully written") {
		t.Fatalf("got %+v, want failed because the response wasn't fully written", got)
	}

	sim.ServeHTTP(httptest.NewRecorder(), req)
	sim.ServeHTTP(&brokenWriter{}, req)
	got = outcomes(sim, act)[resVehiclePositions]
	if got.State != stateServed || got.Requests != 3 || got.LastError == "" {
		t.Errorf("got %+v, want served after one success, keeping the last error", got)
	}
}

func TestRequiresValidation(t *testing.T) {
	const base = `
agency: {id: a, name: A}
stops:
  - {id: S1, name: One, lat: 1, lon: 1}
  - {id: S2, name: Two, lat: 2, lon: 2}
routes:
  - {id: R1, short_name: "1", type: 3}
trips:
  - {id: T1, route: R1, stops: [S1, S2]}
`
	cases := []struct {
		name, yaml, wantErr string
	}{
		{"missing", "phases:\n  - name: p\n", "requires is missing"},
		{"phase clears it", "requires: [vehicle_positions]\nphases:\n  - name: p\n    requires: []\n", "requires is missing"},
		{"static", "requires: [static]\nphases:\n  - name: p\n", `"static" can't be required`},
		{"trip updates on a phase", "requires: [oba_metrics]\nphases:\n  - name: p\n    requires: [trip_updates]\n", `"trip_updates" can't be required`},
		{"unknown", "requires: [oba]\nphases:\n  - name: p\n", `unknown resource "oba"`},
		{"twice", "requires: [oba_metrics, oba_metrics]\nphases:\n  - name: p\n", "listed twice"},
		{"valid", "requires: [vehicle_positions]\nphases:\n  - name: p\n  - name: q\n    requires: [oba_current_time]\n", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(base+c.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := LoadScenarios(dir)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("error %v, want one containing %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			ph := got["s"].Phases
			if strings.Join(ph[0].Requires, ",") != resVehiclePositions || strings.Join(ph[1].Requires, ",") != resOBACurrentTime {
				t.Errorf("requires: %v and %v", ph[0].Requires, ph[1].Requires)
			}
		})
	}
}

// TestInfoPairsPhaseWithItsActivation switches phases while reading the
// scenario's info, and checks that info never reports one phase's name with
// another phase's activation ID. Each activation ID starts with its phase's
// name, so a mismatch shows.
func TestInfoPairsPhaseWithItsActivation(t *testing.T) {
	sim, _ := newTestSim(t)
	s := sim.scenarios["vehicle-anomalies"]
	stop := make(chan struct{})
	switched := make(chan struct{})
	go func() {
		defer close(switched)
		for n := 0; ; n++ {
			select {
			case <-stop:
				return
			default:
			}
			i := n % len(s.Phases)
			sim.setPhase(s, i, false, fmt.Sprintf("%s-%d", s.Phases[i].Name, n))
		}
	}()
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		info := sim.info(s)
		// The activation feedsim started with has a generated ID.
		generated := strings.HasPrefix(info.ActivationID, "feedsim-")
		if !generated && !strings.HasPrefix(info.ActivationID, info.Phase+"-") {
			close(stop)
			<-switched
			t.Fatalf("info reports phase %q with activation %q", info.Phase, info.ActivationID)
		}
	}
	close(stop)
	<-switched
}
