package metrics

import (
	"testing"
	"time"

	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
)

func TestStaticFeedHealthPreservesSuccessAndRetiresChangedLabels(t *testing.T) {
	server := models.ObaServer{ServerName: "feed-health", ObaBaseURL: "https://feed-health.example", AgencyID: "a", GtfsStaticFeeds: []string{"https://feeds.example/static.zip"}}
	feedURL := server.GtfsStaticFeeds[0]
	store := NewStaticFeedHealthStore()
	successAt := time.Unix(1000, 0).UTC()
	store.Observe(server, feedURL, gtfs.StaticFeedRefreshObservation{AttemptedAt: successAt, Success: true})

	failureAt := successAt.Add(time.Hour)
	store.Observe(server, feedURL, gtfs.StaticFeedRefreshObservation{
		AttemptedAt: failureAt, FailureSince: failureAt,
		Stage: gtfs.StaticFailureHTTP, Reason: gtfs.StaticReasonServerError,
	})
	labels := map[string]string{"feed_url": feedURL, "server_name": server.ServerName, "server_url": server.ObaBaseURL}
	if got, _ := getMetricValue(GtfsStaticFeedFetchSuccess, labels); got != 0 {
		t.Fatalf("fetch success = %v", got)
	}
	if got, _ := getMetricValue(GtfsStaticFeedLastSuccessfulFetch, labels); got != float64(successAt.Unix()) {
		t.Fatalf("last successful fetch = %v", got)
	}
	if got := seriesMatching(GtfsStaticFeedFailureInfo, map[string]string{"server_url": server.ObaBaseURL, "reason": string(gtfs.StaticReasonServerError)}); len(got) != 1 {
		t.Fatalf("server-error info series = %d", len(got))
	}

	store.Observe(server, feedURL, gtfs.StaticFeedRefreshObservation{
		AttemptedAt: failureAt.Add(time.Minute), FailureSince: failureAt,
		Stage: gtfs.StaticFailureHTTP, Reason: gtfs.StaticReasonNotFound, Conservative: true,
	})
	if got := seriesMatching(GtfsStaticFeedFailureInfo, map[string]string{"server_url": server.ObaBaseURL, "reason": string(gtfs.StaticReasonServerError)}); len(got) != 0 {
		t.Fatalf("old failure classification remained: %d", len(got))
	}
	if got, _ := getMetricValue(GtfsStaticFeedConservativeMode, labels); got != 1 {
		t.Fatalf("conservative mode = %v", got)
	}

	store.Reconcile(nil)
	if got := seriesMatching(GtfsStaticFeedFetchSuccess, map[string]string{"server_url": server.ObaBaseURL}); len(got) != 0 {
		t.Fatalf("removed feed retained %d health series", len(got))
	}
	if got := seriesMatching(GtfsStaticFeedFailureInfo, map[string]string{"server_url": server.ObaBaseURL}); len(got) != 0 {
		t.Fatalf("removed feed retained %d failure series", len(got))
	}
}

func TestStaticFeedHealthReconcilePreservesSiblingSharingLabels(t *testing.T) {
	const baseURL = "https://shared-feed-health.example"
	const feedURL = "https://feeds.example/shared-static.zip"
	t.Cleanup(func() {
		deleteStaticFeedMetricsByKey(staticFeedLabelKey{feedURL: feedURL, serverName: "Shared Feed", serverURL: baseURL})
	})

	agencyA := models.ObaServer{ServerName: "Shared Feed", ObaBaseURL: baseURL, AgencyID: "agency-a", GtfsStaticFeeds: []string{feedURL}}
	agencyB := models.ObaServer{ServerName: "Shared Feed", ObaBaseURL: baseURL, AgencyID: "agency-b", GtfsStaticFeeds: []string{feedURL}}

	store := NewStaticFeedHealthStore()
	atB := time.Unix(2000, 0).UTC()
	atA := time.Unix(2060, 0).UTC()
	store.Observe(agencyB, feedURL, gtfs.StaticFeedRefreshObservation{AttemptedAt: atB, Success: true})
	store.Observe(agencyA, feedURL, gtfs.StaticFeedRefreshObservation{
		AttemptedAt:  atA,
		FailureSince: atA,
		Stage:        gtfs.StaticFailureHTTP,
		Reason:       gtfs.StaticReasonServerError,
	})

	// Removing agencyA must not drop the shared feed health series still backed by agencyB.
	store.Reconcile([]models.ObaServer{agencyB})

	labels := map[string]string{"feed_url": feedURL, "server_name": "Shared Feed", "server_url": baseURL}
	if got, err := getMetricValue(GtfsStaticFeedFetchSuccess, labels); err != nil || got != 1 {
		t.Fatalf("surviving sibling fetch success = %v (err=%v), want 1", got, err)
	}
	if got, err := getMetricValue(GtfsStaticFeedLastAttempt, labels); err != nil || got != float64(atB.Unix()) {
		t.Fatalf("surviving sibling last attempt = %v (err=%v), want %d", got, err, atB.Unix())
	}
	if got, err := getMetricValue(GtfsStaticFeedLastSuccessfulFetch, labels); err != nil || got != float64(atB.Unix()) {
		t.Fatalf("surviving sibling last successful fetch = %v (err=%v), want %d", got, err, atB.Unix())
	}
	if got := seriesMatching(GtfsStaticFeedFailureInfo, map[string]string{"server_url": baseURL}); len(got) != 0 {
		t.Fatalf("removed sibling failure info series lingered: %d", len(got))
	}

	// Removing the last backing entry retires all shared series.
	store.Reconcile(nil)
	if got := seriesMatching(GtfsStaticFeedFetchSuccess, map[string]string{"server_url": baseURL}); len(got) != 0 {
		t.Fatalf("retired feed kept %d health series, want 0", len(got))
	}
}

func TestStaticFeedHealthReconcileRenameIntoVacatedLabelsIsDeterministic(t *testing.T) {
	const baseURL = "https://rename-feed-health.example"
	const feedURL = "https://feeds.example/rename-static.zip"
	t.Cleanup(func() {
		deleteStaticFeedMetricsByKey(staticFeedLabelKey{feedURL: feedURL, serverName: "Old Name", serverURL: baseURL})
		deleteStaticFeedMetricsByKey(staticFeedLabelKey{feedURL: feedURL, serverName: "Target Name", serverURL: baseURL})
	})

	for i := 0; i < 20; i++ {
		leaving := models.ObaServer{ServerName: "Target Name", ObaBaseURL: baseURL, AgencyID: "leaving", GtfsStaticFeeds: []string{feedURL}}
		stayingOld := models.ObaServer{ServerName: "Old Name", ObaBaseURL: baseURL, AgencyID: "staying", GtfsStaticFeeds: []string{feedURL}}
		stayingRenamed := models.ObaServer{ServerName: "Target Name", ObaBaseURL: baseURL, AgencyID: "staying", GtfsStaticFeeds: []string{feedURL}}

		store := NewStaticFeedHealthStore()
		at := time.Unix(3000, 0).UTC()
		store.Observe(leaving, feedURL, gtfs.StaticFeedRefreshObservation{AttemptedAt: at, Success: false, FailureSince: at, Stage: gtfs.StaticFailureHTTP, Reason: gtfs.StaticReasonNotFound})
		store.Observe(stayingOld, feedURL, gtfs.StaticFeedRefreshObservation{AttemptedAt: at, Success: true})

		store.Reconcile([]models.ObaServer{stayingRenamed})

		if got := seriesMatching(GtfsStaticFeedFetchSuccess, map[string]string{"server_url": baseURL, "server_name": "Old Name"}); len(got) != 0 {
			t.Fatalf("iteration %d: old server_name series lingered: %d", i, len(got))
		}
		labels := map[string]string{"feed_url": feedURL, "server_name": "Target Name", "server_url": baseURL}
		if got, err := getMetricValue(GtfsStaticFeedFetchSuccess, labels); err != nil || got != 1 {
			t.Fatalf("iteration %d: renamed surviving series lost or wrong value: %v (err=%v)", i, got, err)
		}
		if got := seriesMatching(GtfsStaticFeedFailureInfo, map[string]string{"server_url": baseURL}); len(got) != 0 {
			t.Fatalf("iteration %d: vacated failure info series lingered: %d", i, len(got))
		}
	}
}

func TestStaticFeedHealthObserveClearsSiblingFailureInfo(t *testing.T) {
	const baseURL = "https://observe-sibling-health.example"
	const feedURL = "https://feeds.example/observe-static.zip"
	t.Cleanup(func() {
		deleteStaticFeedMetricsByKey(staticFeedLabelKey{feedURL: feedURL, serverName: "Shared Feed", serverURL: baseURL})
	})

	agencyA := models.ObaServer{ServerName: "Shared Feed", ObaBaseURL: baseURL, AgencyID: "agency-a", GtfsStaticFeeds: []string{feedURL}}
	agencyB := models.ObaServer{ServerName: "Shared Feed", ObaBaseURL: baseURL, AgencyID: "agency-b", GtfsStaticFeeds: []string{feedURL}}

	store := NewStaticFeedHealthStore()
	at := time.Unix(4000, 0).UTC()
	store.Observe(agencyA, feedURL, gtfs.StaticFeedRefreshObservation{
		AttemptedAt:  at,
		FailureSince: at,
		Stage:        gtfs.StaticFailureHTTP,
		Reason:       gtfs.StaticReasonServerError,
	})
	store.Observe(agencyB, feedURL, gtfs.StaticFeedRefreshObservation{
		AttemptedAt: at.Add(time.Minute),
		Success:     true,
	})

	labels := map[string]string{"feed_url": feedURL, "server_name": "Shared Feed", "server_url": baseURL}
	if got, err := getMetricValue(GtfsStaticFeedFetchSuccess, labels); err != nil || got != 1 {
		t.Fatalf("fetch success = %v (err=%v), want 1", got, err)
	}
	if got := seriesMatching(GtfsStaticFeedFailureInfo, map[string]string{"server_url": baseURL}); len(got) != 0 {
		t.Fatalf("sibling failure info series lingered after success: %d", len(got))
	}
}
