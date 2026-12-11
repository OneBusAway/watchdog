package metrics

import (
	"sync"
	"testing"
	"time"

	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
)

func TestFeedFreshnessStore_ObserveConcurrentWithPruneAndReconcile(t *testing.T) {
	store := NewFeedFreshnessStore()
	server := models.ObaServer{
		ServerName: "concurrent-freshness",
		AgencyID:   "a",
		AgencyName: "Agency A",
		ObaBaseURL: "https://concurrent-freshness.example.com",
		GtfsRTFeeds: []models.GtfsRTFeed{{
			VehiclePositionURL: "https://concurrent-freshness.example.com/vehicles.pb",
		}},
	}
	serverWithoutFeeds := server
	serverWithoutFeeds.GtfsRTFeeds = nil

	var wg sync.WaitGroup
	const iterations = 200

	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			store.Observe(server, gtfs.FeedObservation{
				FeedID:      "0",
				FeedURL:     "https://concurrent-freshness.example.com/vehicles.pb",
				ObservedAt:  time.Unix(int64(1000+i), 0).UTC(),
				Success:     true,
				PayloadHash: "hash",
			})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			store.Prune(func(string) bool { return false })
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			if i%2 == 0 {
				store.Reconcile(serverWithoutFeeds)
			} else {
				store.Reconcile(server)
			}
		}
	}()
	wg.Wait()

	store.mu.Lock()
	defer store.mu.Unlock()
	for serverKey, feeds := range store.state {
		for feedKey, st := range feeds {
			if len(st.labels) == 0 {
				t.Errorf("state[%q][%q] has empty labels after concurrent Observe/Prune/Reconcile", serverKey, feedKey)
			}
		}
	}
}
