package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// status fetches the requests status and decodes a 200 answer.
func status(t *testing.T, srv *httptest.Server, scenario, query string) (int, requestStatus) {
	t.Helper()
	code, body := get(t, srv.URL+"/_sim/scenarios/"+scenario+"/requests"+query)
	var st requestStatus
	if code == http.StatusOK {
		if err := json.Unmarshal(body, &st); err != nil {
			t.Fatalf("decoding %s: %v", body, err)
		}
	}
	return code, st
}

// heldStatus starts a status request in the background and returns a channel
// that delivers its answer.
func heldStatus(srv *httptest.Server, scenario, query string) <-chan requestStatus {
	out := make(chan requestStatus, 1)
	go func() {
		res, err := http.Get(srv.URL + "/_sim/scenarios/" + scenario + "/requests" + query)
		if err != nil {
			close(out)
			return
		}
		defer res.Body.Close()
		var st requestStatus
		json.NewDecoder(res.Body).Decode(&st)
		out <- st
	}()
	return out
}

func TestRequestsStatus(t *testing.T) {
	_, srv := newTestSim(t)
	control(t, srv, "baseline/reset", `{"activation_id":"b1"}`)

	_, st := status(t, srv, "baseline", "")
	if st.ActivationID != "b1" || st.Phase != "healthy" || st.Complete {
		t.Fatalf("fresh activation: %+v", st)
	}
	if len(st.Resources) != len(knownResources) || st.Resources[resVehiclePositions].State != statePending {
		t.Errorf("every resource should be listed, pending: %+v", st.Resources)
	}

	get(t, srv.URL+"/s/baseline/vehicle-positions.pb")
	if _, st = status(t, srv, "baseline", ""); st.Complete {
		t.Error("complete with oba_metrics still pending")
	}
	get(t, srv.URL+"/s/baseline/api/where/metrics.json")
	_, st = status(t, srv, "baseline", "?activation_id=b1")
	if !st.Complete || st.Resources[resOBAMetrics].State != stateServed {
		t.Errorf("both required resources served: %+v", st)
	}
}

func TestRequestsStatusRejectsOtherActivation(t *testing.T) {
	_, srv := newTestSim(t)
	control(t, srv, "baseline/reset", `{"activation_id":"old"}`)
	control(t, srv, "baseline/reset", `{"activation_id":"new"}`)

	code, body := get(t, srv.URL+"/_sim/scenarios/baseline/requests?activation_id=old")
	var resp map[string]string
	json.Unmarshal(body, &resp)
	if code != http.StatusConflict || resp["activation_id"] != "new" {
		t.Errorf("got %d %s, want 409 naming the current activation", code, body)
	}
}

func TestRequestsStatusBadQuery(t *testing.T) {
	_, srv := newTestSim(t)
	for _, q := range []string{"?version=x", "?version=-1", "?version=0&wait=soon", "?version=0&wait=-1s"} {
		if code, _ := status(t, srv, "baseline", q); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", q, code)
		}
	}
}

func TestLongPollReturnsOnRequest(t *testing.T) {
	_, srv := newTestSim(t)
	control(t, srv, "baseline/reset", `{"activation_id":"lp"}`)
	_, before := status(t, srv, "baseline", "")

	held := heldStatus(srv, "baseline", fmt.Sprintf("?activation_id=lp&version=%d&wait=10s", before.Version))
	select {
	case st := <-held:
		t.Fatalf("returned before anything changed: %+v", st)
	case <-time.After(100 * time.Millisecond):
	}

	get(t, srv.URL+"/s/baseline/vehicle-positions.pb")
	select {
	case st := <-held:
		if st.Version <= before.Version || st.Resources[resVehiclePositions].State != stateServed {
			t.Errorf("after a request: %+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("still held after a request was served")
	}
}

func TestLongPollReturnsOnNewActivation(t *testing.T) {
	_, srv := newTestSim(t)
	control(t, srv, "baseline/reset", `{"activation_id":"first"}`)
	_, before := status(t, srv, "baseline", "")

	held := heldStatus(srv, "baseline", fmt.Sprintf("?version=%d&wait=10s", before.Version))
	control(t, srv, "baseline/reset", `{"activation_id":"second"}`)
	select {
	case st := <-held:
		if st.ActivationID != "second" {
			t.Errorf("got %+v, want the new activation", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("still held after a new activation")
	}
}

func TestLongPollWaitRunsOut(t *testing.T) {
	_, srv := newTestSim(t)
	_, before := status(t, srv, "baseline", "")

	start := time.Now()
	code, st := status(t, srv, "baseline", fmt.Sprintf("?version=%d&wait=150ms", before.Version))
	if code != http.StatusOK || st.Version != before.Version {
		t.Errorf("got %d %+v, want the unchanged status", code, st)
	}
	if d := time.Since(start); d < 150*time.Millisecond || d > 2*time.Second {
		t.Errorf("answered after %s, want about 150ms", d)
	}
}

func TestLongPollAnswersAtOnceWhenAlreadyChanged(t *testing.T) {
	_, srv := newTestSim(t)
	_, before := status(t, srv, "baseline", "")
	get(t, srv.URL+"/s/baseline/vehicle-positions.pb")

	start := time.Now()
	_, st := status(t, srv, "baseline", fmt.Sprintf("?version=%d&wait=10s", before.Version))
	if st.Version <= before.Version || time.Since(start) > time.Second {
		t.Errorf("got %+v after %s, want the newer status at once", st, time.Since(start))
	}
}

func TestOldActivationRequestDoesNotWakeWaiters(t *testing.T) {
	sim, srv := newTestSim(t)
	s := slowPhases(sim, 200*time.Millisecond)

	done := make(chan struct{})
	go func() {
		get(t, srv.URL+"/s/baseline/vehicle-positions.pb")
		close(done)
	}()
	waitFor(t, "the request to arrive", func() bool {
		sim.mu.Lock()
		defer sim.mu.Unlock()
		return sim.state["baseline"].requests["vehicle_positions"] == 1
	})
	sim.setPhase(s, 1, false, "fast-1")
	_, before := status(t, srv, "baseline", "")
	<-done

	_, after := status(t, srv, "baseline", "")
	if after.Version != before.Version || after.Resources[resVehiclePositions].State != statePending {
		t.Errorf("a response for the old activation changed the current status: before %+v, after %+v", before, after)
	}
}
