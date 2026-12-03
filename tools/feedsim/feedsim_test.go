package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"google.golang.org/protobuf/proto"
)

func newTestSim(t *testing.T) (*Simulator, *httptest.Server) {
	t.Helper()
	scenarios, err := LoadScenarios("scenarios")
	if err != nil {
		t.Fatal(err)
	}
	sim := NewSimulator(scenarios, slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(sim)
	t.Cleanup(srv.Close)
	return sim, srv
}

func get(t *testing.T, url string) (int, []byte) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b
}

func setPhase(t *testing.T, srv *httptest.Server, scenario, phase string) {
	t.Helper()
	res, err := http.Post(srv.URL+"/_sim/scenarios/"+scenario+"/phase", "application/json", strings.NewReader(`{"phase":"`+phase+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("set phase %s/%s: status %d", scenario, phase, res.StatusCode)
	}
}

func TestStaticGTFSParses(t *testing.T) {
	_, srv := newTestSim(t)
	status, body := get(t, srv.URL+"/s/baseline/gtfs.zip")
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	static, err := remoteGtfs.ParseStatic(body, remoteGtfs.ParseStaticOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(static.Stops) != 4 || len(static.Trips) != 3 || len(static.Agencies) != 1 {
		t.Fatalf("got %d stops, %d trips, %d agencies", len(static.Stops), len(static.Trips), len(static.Agencies))
	}
	_, again := get(t, srv.URL+"/s/baseline/gtfs.zip")
	if string(again) != string(body) {
		t.Fatal("static zip is not stable between requests")
	}
}

func TestVehiclePhases(t *testing.T) {
	_, srv := newTestSim(t)
	parse := func() map[string]remoteGtfs.Vehicle {
		_, body := get(t, srv.URL+"/s/vehicle-anomalies/vehicle-positions.pb")
		rt, err := remoteGtfs.ParseRealtime(body, &remoteGtfs.ParseRealtimeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]remoteGtfs.Vehicle{}
		for _, v := range rt.Vehicles {
			out[v.ID.ID] = v
		}
		return out
	}
	healthy := parse()
	if len(healthy) != 4 || *healthy["V1"].Position.Latitude == 0 {
		t.Fatalf("healthy feed: %+v", healthy)
	}
	setPhase(t, srv, "vehicle-anomalies", "faulty")
	faulty := parse()
	if *faulty["V1"].Position.Latitude != 0 || *faulty["V1"].Position.Longitude != 0 {
		t.Error("V1 should be at 0,0")
	}
	if age := time.Since(*faulty["V2"].Timestamp); age < 9*time.Minute {
		t.Errorf("V2 should be ten minutes old, is %s", age)
	}
	if *faulty["V3"].Position.Latitude != 40 {
		t.Error("V3 should be out of bounds")
	}
	if ahead := time.Until(*faulty["V4"].Timestamp); ahead < 14*time.Minute {
		t.Errorf("V4 should be fifteen minutes in the future, is %s ahead", ahead)
	}
}

func TestMetricsJSONReportsUnmatched(t *testing.T) {
	_, srv := newTestSim(t)
	setPhase(t, srv, "unmatched", "reporting")
	_, body := get(t, srv.URL+"/s/unmatched/api/where/metrics.json?key=x")
	var resp struct {
		Data struct {
			Entry struct {
				StopIDsUnmatched         map[string][]string `json:"stopIDsUnmatched"`
				RealtimeTripIDsUnmatched map[string][]string `json:"realtimeTripIDsUnmatched"`
			} `json:"entry"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(resp.Data.Entry.StopIDsUnmatched["sim"], ","); got != "S2,S3,S4,GHOST" {
		t.Errorf("unmatched stops: %s, want S2,S3,S4,GHOST", got)
	}
	if got := resp.Data.Entry.RealtimeTripIDsUnmatched["sim"]; len(got) != 1 || got[0] != "T2" {
		t.Errorf("unmatched trips: %v", got)
	}
}

func TestMetricsJSONLeavesOutAnUnlistedAgency(t *testing.T) {
	_, srv := newTestSim(t)
	setPhase(t, srv, "unmatched", "unlisted")
	_, body := get(t, srv.URL+"/s/unmatched/api/where/metrics.json?key=x")
	var resp struct {
		Data struct {
			Entry map[string]json.RawMessage `json:"entry"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if got := string(resp.Data.Entry["agencyIDs"]); got != "[]" {
		t.Errorf("agencyIDs: %s, want []", got)
	}
	for field, raw := range resp.Data.Entry {
		if strings.Contains(string(raw), `"sim"`) {
			t.Errorf("%s still mentions the agency: %s", field, raw)
		}
	}
}

func TestHostRoutingAndFaults(t *testing.T) {
	_, srv := newTestSim(t)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/where/current-time.json", nil)
	req.Host = "feed-outage.sim:8080"
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("host-routed current-time: status %d", res.StatusCode)
	}
	setPhase(t, srv, "feed-outage", "oba-down")
	if status, _ := get(t, srv.URL+"/s/feed-outage/api/where/current-time.json"); status != http.StatusServiceUnavailable {
		t.Fatalf("oba-down: status %d", status)
	}
	setPhase(t, srv, "feed-outage", "vehicle-positions-500")
	if status, _ := get(t, srv.URL+"/s/feed-outage/vehicle-positions.pb"); status != http.StatusInternalServerError {
		t.Fatalf("vehicle-positions-500: status %d", status)
	}
}

func TestHoldAdvancesPhase(t *testing.T) {
	sim, _ := newTestSim(t)
	s := sim.scenarios["baseline"]
	s.Phases = []Phase{{Name: "a", Hold: Duration(time.Minute)}, {Name: "b"}}
	clock := time.Now()
	sim.now = func() time.Time { return clock }
	sim.setPhase(s, 0, true, "")
	if p := sim.current(s, ""); p.Name != "a" {
		t.Fatalf("phase %s", p.Name)
	}
	clock = clock.Add(61 * time.Second)
	if p := sim.current(s, ""); p.Name != "b" {
		t.Fatalf("phase %s after hold", p.Name)
	}
}

// TestVehicleStopsMatchTrips checks that every vehicle in the bundled
// scenarios reports a stop its trip visits, with that stop's sequence, in
// every phase, so a scenario tests only the anomaly it injects.
func TestVehicleStopsMatchTrips(t *testing.T) {
	scenarios, err := LoadScenarios("scenarios")
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range scenarios {
		for i := range s.Phases {
			p := &s.Phases[i]
			body, err := buildVehiclePositions(s, p, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			var msg gtfsrt.FeedMessage
			if err := proto.Unmarshal(body, &msg); err != nil {
				t.Fatal(err)
			}
			for _, e := range msg.Entity {
				vp := e.GetVehicle()
				if vp.StopId == nil {
					continue
				}
				trip := s.trip(vp.GetTrip().GetTripId())
				want := trip.stopSequence(vp.GetStopId())
				if want == 0 || vp.GetCurrentStopSequence() != uint32(want) {
					t.Errorf("%s/%s: vehicle %s at stop %s with sequence %d; trip %s visits %v",
						name, p.Name, vp.GetVehicle().GetId(), vp.GetStopId(), vp.GetCurrentStopSequence(), trip.ID, trip.Stops)
				}
			}
		}
	}
}

func TestVehicleStopMustBeOnTrip(t *testing.T) {
	const base = `
agency: {id: a, name: A}
stops:
  - {id: S1, name: One, lat: 1, lon: 1}
  - {id: S2, name: Two, lat: 2, lon: 2}
  - {id: S3, name: Three, lat: 3, lon: 3}
routes:
  - {id: R1, short_name: "1", type: 3}
trips:
  - {id: T1, route: R1, stops: [S1, S2]}
requires: [vehicle_positions]
`
	cases := []struct {
		name, yaml, wantErr string
	}{
		{"baseline", "vehicles:\n  - {id: V1, trip: T1, lat: 1, lon: 1, stop: S3}\nphases:\n  - name: p\n", `phase p: vehicle V1: stop "S3" isn't on trip T1`},
		{"phase override", "vehicles:\n  - {id: V1, trip: T1, lat: 1, lon: 1, stop: S2}\nphases:\n  - name: p\n  - name: q\n    vehicles:\n      V1: {stop: S3}\n", `phase q: vehicle V1: stop "S3" isn't on trip T1`},
		{"valid", "vehicles:\n  - {id: V1, trip: T1, lat: 1, lon: 1, stop: S2}\nphases:\n  - name: p\n", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(base+c.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := LoadScenarios(dir)
			if c.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("error %v, want one containing %q", err, c.wantErr)
			}
		})
	}
}
