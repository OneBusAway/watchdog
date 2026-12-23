package gtfs

import (
	"testing"

	"watchdog.onebusaway.org/internal/models"
)

// TestLastStaticFeedCheckRecordsEachAttempt checks that the outcome of the
// last feed attempt is kept, whatever started it, so an expired bundle can be
// explained from what the feed URL actually returned.
func TestLastStaticFeedCheckRecordsEachAttempt(t *testing.T) {
	h := newUnchangedFeedHarness(t)
	if _, ok := h.service.LastStaticFeedCheck(h.server); ok {
		t.Fatal("a feed check was reported before any attempt")
	}

	h.run(t, h.server, StaticRefreshStartup)
	check, ok := h.service.LastStaticFeedCheck(h.server)
	if !ok || !check.Success || check.Reason != "" {
		t.Fatalf("after a good download: check = %+v (found %v), want success", check, ok)
	}

	h.body.Store([]byte("not a zip"))
	h.run(t, h.server, StaticRefreshFallback)
	check, ok = h.service.LastStaticFeedCheck(h.server)
	if !ok || check.Success || check.Reason != StaticReasonInvalidZIP {
		t.Fatalf("after a bad download: check = %+v (found %v), want an invalid_zip failure", check, ok)
	}

	// An unchanged download is a successful check too.
	h.body.Store(smallStaticFeed(t))
	h.run(t, h.server, StaticRefreshFallback)
	if check, _ = h.service.LastStaticFeedCheck(h.server); !check.Success {
		t.Fatalf("after an unchanged download: check = %+v, want success", check)
	}
}

// TestStaticSyncLookupFallsBackToServerScope checks that an agency entry of a
// server-scoped configuration reads the state its server entry recorded.
func TestStaticSyncLookupFallsBackToServerScope(t *testing.T) {
	h := newUnchangedFeedHarness(t)
	serverScoped := h.server
	serverScoped.AgencyID, serverScoped.AgencyName = "", ""
	h.service.refreshCoordinator.recordFeedCheck(serverScoped, h.service.refreshCoordinator.now(), nil)
	h.service.refreshCoordinator.mu.Lock()
	h.service.refreshCoordinator.setRelationLocked(serverScoped.ServerKey(), staticConfigFingerprint(serverScoped), BackendBundleBehind, false)
	h.service.refreshCoordinator.mu.Unlock()

	agency := models.ObaServer{ServerName: h.server.ServerName, AgencyID: "B", ObaBaseURL: h.server.ObaBaseURL, GtfsStaticFeeds: h.server.GtfsStaticFeeds}
	if _, ok := h.service.LastStaticFeedCheck(agency); !ok {
		t.Fatal("agency entry did not see its server entry's feed check")
	}
	if got := h.service.BackendBundleRelation(agency); got != BackendBundleBehind {
		t.Fatalf("relation = %v, want behind", got)
	}
	if got := h.service.BackendBundleDebouncing(agency); got {
		t.Fatal("debouncing = true, want false")
	}

	h.service.refreshCoordinator.mu.Lock()
	h.service.refreshCoordinator.setRelationLocked(serverScoped.ServerKey(), staticConfigFingerprint(serverScoped), BackendBundleUnknown, true)
	h.service.refreshCoordinator.mu.Unlock()
	if got := h.service.BackendBundleDebouncing(agency); !got {
		t.Fatal("debouncing = false, want true")
	}
}

func TestStaticSyncLookupRejectsStaleFingerprintAfterConfigChange(t *testing.T) {
	h := newUnchangedFeedHarness(t)
	c := h.service.refreshCoordinator
	c.recordFeedCheck(h.server, c.now(), nil)
	c.mu.Lock()
	c.active[h.server.ServerKey()] = activeStaticCampaign{fingerprint: staticConfigFingerprint(h.server), cancel: func() {}}
	c.mu.Unlock()

	if check, ok := h.service.LastStaticFeedCheck(h.server); !ok || !check.Success {
		t.Fatalf("initial check = %+v (found %v), want success", check, ok)
	}
	if !h.service.StaticCampaignActive(h.server) {
		t.Fatal("expected active campaign before static feed change")
	}

	updated := h.server
	updated.GtfsStaticFeeds = []string{"https://example.com/replacement.zip"}
	if check, ok := h.service.LastStaticFeedCheck(updated); ok {
		t.Fatalf("stale feed check returned after config change: %+v", check)
	}
	if h.service.StaticCampaignActive(updated) {
		t.Fatal("stale campaign reported active after config change")
	}
}

func TestStaticSyncLookupIsolatesSeparatelyConfiguredAgencyEntry(t *testing.T) {
	h := newUnchangedFeedHarness(t)
	serverScoped := h.server
	serverScoped.AgencyID, serverScoped.AgencyName = "", ""

	separateDiffFeed := models.ObaServer{
		ServerName:      serverScoped.ServerName,
		AgencyID:        "sep-diff",
		AgencyName:      "Separate Diff",
		ObaBaseURL:      serverScoped.ObaBaseURL,
		GtfsStaticFeeds: []string{"https://example.com/separate.zip"},
	}
	separateSameFeed := models.ObaServer{
		ServerName:      serverScoped.ServerName,
		AgencyID:        "sep-same",
		AgencyName:      "Separate Same",
		ObaBaseURL:      serverScoped.ObaBaseURL,
		GtfsStaticFeeds: serverScoped.GtfsStaticFeeds,
	}
	h.store.SetConfiguredServers([]models.ObaServer{serverScoped, separateDiffFeed, separateSameFeed})

	c := h.service.refreshCoordinator
	c.recordFeedCheck(serverScoped, c.now(), nil)
	c.mu.Lock()
	c.active[serverScoped.ServerKey()] = activeStaticCampaign{fingerprint: staticConfigFingerprint(serverScoped), cancel: func() {}}
	c.setRelationLocked(serverScoped.ServerKey(), staticConfigFingerprint(serverScoped), BackendBundleUnknown, true)
	c.mu.Unlock()

	discovered := models.ObaServer{
		ServerName:      serverScoped.ServerName,
		AgencyID:        "discovered",
		AgencyName:      "Discovered",
		ObaBaseURL:      serverScoped.ObaBaseURL,
		GtfsStaticFeeds: serverScoped.GtfsStaticFeeds,
	}
	if _, ok := h.service.LastStaticFeedCheck(discovered); !ok {
		t.Fatal("discovered agency did not inherit server-scoped feed check")
	}
	if !h.service.StaticCampaignActive(discovered) {
		t.Fatal("discovered agency did not inherit server-scoped active campaign")
	}
	if !h.service.BackendBundleDebouncing(discovered) {
		t.Fatal("discovered agency did not inherit server-scoped backend debounce")
	}

	for _, separate := range []models.ObaServer{separateDiffFeed, separateSameFeed} {
		if check, ok := h.service.LastStaticFeedCheck(separate); ok {
			t.Fatalf("%s leaked server-scoped feed check: %+v", separate.AgencyID, check)
		}
		if h.service.StaticCampaignActive(separate) {
			t.Fatalf("%s leaked server-scoped active campaign", separate.AgencyID)
		}
		if got := h.service.BackendBundleRelation(separate); got != BackendBundleUnknown {
			t.Fatalf("%s relation = %v, want unknown", separate.AgencyID, got)
		}
		if _, cleared := h.service.ClearBackendDebounce(separate); cleared {
			t.Fatalf("%s cleared server-scoped backend debounce", separate.AgencyID)
		}
	}
}

func TestStaticSyncLookupInheritsParentAgencyNameAndRejectsOutdatedConfig(t *testing.T) {
	h := newUnchangedFeedHarness(t)
	parent := h.server
	parent.AgencyID = ""
	parent.AgencyName = "Regional Server Name"
	h.store.SetConfiguredServers([]models.ObaServer{parent})

	c := h.service.refreshCoordinator
	c.recordFeedCheck(parent, c.now(), nil)
	c.mu.Lock()
	c.active[parent.ServerKey()] = activeStaticCampaign{fingerprint: staticConfigFingerprint(parent), cancel: func() {}}
	c.mu.Unlock()

	discovered := models.ObaServer{
		ServerName:      parent.ServerName,
		AgencyID:        "discovered",
		AgencyName:      "Discovered Agency",
		ObaBaseURL:      parent.ObaBaseURL,
		GtfsStaticFeeds: parent.GtfsStaticFeeds,
	}
	if _, ok := h.service.LastStaticFeedCheck(discovered); !ok {
		t.Fatal("discovered agency did not inherit parent feed check with non-empty parent AgencyName")
	}
	if !h.service.StaticCampaignActive(discovered) {
		t.Fatal("discovered agency did not inherit parent active campaign with non-empty parent AgencyName")
	}

	outdated := discovered
	outdated.GtfsStaticFeeds = []string{"https://example.com/updated.zip"}
	if _, ok := h.service.LastStaticFeedCheck(outdated); ok {
		t.Fatal("outdated discovered agency matched current parent feed check")
	}
	if h.service.StaticCampaignActive(outdated) {
		t.Fatal("outdated discovered agency matched current parent active campaign")
	}
}
