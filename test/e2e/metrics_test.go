//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// completedGauge is when Watchdog last completed a collection cycle: every
// configured server fetched, processed and written to the database before the
// cycle's deadline. A cycle cut short by its deadline doesn't move it.
const completedGauge = "watchdog_collection_last_completed_timestamp_seconds"

// readMetric returns the families Watchdog's /metrics reports under name.
//
// It asks for the name with name[]. Besides keeping the response small, that
// makes Watchdog gather the metrics for this request instead of serving the
// copy it caches for 10 seconds (middleware.CachedPromHandler), so the value
// is current.
func readMetric(name string) (*dto.MetricFamily, error) {
	u := *watchdogURL + "/metrics?" + url.Values{"name[]": {name}}.Encode()
	res, err := httpClient.Get(u)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", name, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("reading %s: Watchdog answered %d", name, res.StatusCode)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(res.Body)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", name, err)
	}
	family, ok := families[name]
	if !ok || len(family.GetMetric()) == 0 {
		return nil, fmt.Errorf("Watchdog doesn't report %s", name)
	}
	return family, nil
}

// lastCompleted returns when Watchdog last completed a collection cycle. The
// gauge has one-second resolution.
func lastCompleted() (time.Time, error) {
	family, err := readMetric(completedGauge)
	if err != nil {
		return time.Time{}, err
	}
	if n := len(family.GetMetric()); n != 1 {
		return time.Time{}, fmt.Errorf("Watchdog reports %d series of %s, expected one", n, completedGauge)
	}
	return time.Unix(int64(family.GetMetric()[0].GetGauge().GetValue()), 0).UTC(), nil
}

// waitCompleted waits until Watchdog reports a collection cycle that completed
// after servedAt, the time feedsim served the last resource the step's phase
// requires. Such a cycle started after Watchdog received the phase's data, so
// once it has completed, Watchdog has processed that data and written the
// result to the database.
//
// The gauge counts whole seconds, so a cycle that completed in the same second
// as servedAt may have completed before it. Only a later second counts.
//
// feedsim and Watchdog run on the same machine, so their clocks agree.
//
// The gauge covers every server, so the wait ends only once the cycle has
// collected every scenario's server, not just this case's (#588).
func (r *runner) waitCompleted(step string, servedAt time.Time, timeout time.Duration) bool {
	label := step + " / completed collection"
	start := time.Now()
	deadline := start.Add(timeout)
	for {
		last, err := lastCompleted()
		if err == nil && last.Unix() > servedAt.Unix() {
			took := time.Since(start).Round(100 * time.Millisecond)
			r.collection += fmt.Sprintf(", and Watchdog completed a collection %s later", took)
			r.t.Logf("ok   %s  completed at %s, after the phase was served at %s", label, last.Format(time.TimeOnly), servedAt.Format("15:04:05.000"))
			return true
		}
		if time.Now().After(deadline) {
			r.fail = append(r.fail, completedFailure(label, servedAt, timeout, last, err))
			return false
		}
		time.Sleep(time.Second)
	}
}

// completedFailure explains a completed-collection timeout with the last value
// the runner read, or why it couldn't read one.
func completedFailure(label string, servedAt time.Time, timeout time.Duration, last time.Time, err error) string {
	got := "last completed collection: " + last.Format(time.RFC3339)
	if err != nil {
		got = "the last read failed: " + err.Error()
	}
	return fmt.Sprintf("%s: completed-collection timeout\n  Watchdog was served the phase at %s, but reported no collection completed after it within %s\n  %s\n  A cycle cut short by its deadline doesn't count. A phase that makes every cycle run into the deadline needs skip_completed_collection on its step.",
		label, servedAt.Format("15:04:05.000"), timeout, got)
}

// metricsServer serves the completed-collection gauge with the value value
// returns, and fails the test on a request that doesn't ask for it by name.
func metricsServer(t *testing.T, value func() int64) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/metrics" || req.URL.Query().Get("name[]") != completedGauge {
			t.Errorf("unexpected request %s", req.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, "# TYPE %s gauge\n%s %d\n", completedGauge, completedGauge, value())
	}))
	t.Cleanup(srv.Close)
	orig := *watchdogURL
	*watchdogURL = srv.URL
	t.Cleanup(func() { *watchdogURL = orig })
}

func TestWaitCompleted_PassesOnALaterSecond(t *testing.T) {
	served := time.Unix(1_000_000, 900_000_000)
	reads := 0
	metricsServer(t, func() int64 {
		reads++
		if reads < 2 {
			return served.Unix() - 3
		}
		return served.Unix() + 1
	})
	r := &runner{t: t}
	if !r.waitCompleted("step", served, 5*time.Second) {
		t.Fatalf("waitCompleted failed: %v", r.fail)
	}
	if reads != 2 {
		t.Fatalf("read the gauge %d times, want 2", reads)
	}
}

func TestWaitCompleted_SameSecondDoesNotCount(t *testing.T) {
	served := time.Unix(1_000_000, 100_000_000)
	metricsServer(t, func() int64 { return served.Unix() })
	r := &runner{t: t}
	if r.waitCompleted("step", served, 1500*time.Millisecond) {
		t.Fatal("waitCompleted passed on a cycle that completed in the same second as the serve")
	}
	if len(r.fail) != 1 || !strings.Contains(r.fail[0], "completed-collection timeout") {
		t.Fatalf("unexpected failures: %v", r.fail)
	}
}

func TestServedAt_LatestRequiredResource(t *testing.T) {
	var st collectionStatus
	if err := json.Unmarshal([]byte(`{
		"requires": ["vehicle_positions", "oba_metrics"],
		"resources": {
			"vehicle_positions": {"state": "served", "last_at": "2026-12-09T10:00:02Z"},
			"oba_metrics": {"state": "served", "last_at": "2026-12-09T10:00:05Z"},
			"static": {"state": "served", "last_at": "2026-12-09T10:00:09Z"}
		}
	}`), &st); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 9, 10, 0, 5, 0, time.UTC)
	if got := servedAt(st); !got.Equal(want) {
		t.Fatalf("servedAt = %s, want %s: only required resources count", got, want)
	}
}

func TestParseCollectWithin_SkipCompletedCollectionNeedsPhase(t *testing.T) {
	if _, err := parseCollectWithin(Step{SkipCompletedCollection: true}); err == nil {
		t.Fatal("expected an error for skip_completed_collection on a step without phase")
	}
	if _, err := parseCollectWithin(Step{Phase: "slow", SkipCompletedCollection: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
