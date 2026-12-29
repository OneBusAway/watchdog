package history

import (
	"context"
	"testing"
	"time"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	"github.com/jackc/pgx/v5/pgxpool"

	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
)

const saveVehicleLastReportedSQL = "SaveVehicleAnomalyLastReported"

// differentialSnapshot is a snapshot whose missing vehicles say nothing.
func differentialSnapshot(at time.Time, vehicles ...remoteGtfs.Vehicle) *models.RealtimeData {
	snapshot := vehicleSnapshot(at, vehicles...)
	snapshot.Feeds[0].FullDataset = false
	return snapshot
}

// zeroBus is bus-1 with zero coordinates and a fresh timestamp, on one trip.
func zeroBus(at time.Time) remoteGtfs.Vehicle {
	return zeroCoordinates(testVehicle("bus-1", at))
}

// lastReported returns when the only vehicle episode opened and was last
// reported, as stored.
func lastReported(t *testing.T, pool *pgxpool.Pool) (openedAt, lastReportedAt time.Time) {
	t.Helper()
	onlyVehicleEpisode(t, pool)
	if err := pool.QueryRow(ctx, `
		SELECT r.observed_at, e.last_reported_at FROM vehicle_anomaly_episode e
		JOIN vehicle_position_response r ON r.vehicle_position_response_id = e.opening_response_id`).Scan(&openedAt, &lastReportedAt); err != nil {
		t.Fatalf("read episode times: %v", err)
	}
	return openedAt, lastReportedAt
}

func wantLastReported(t *testing.T, pool *pgxpool.Pool, want time.Time) {
	t.Helper()
	if _, got := lastReported(t, pool); !got.Equal(want) {
		t.Fatalf("last_reported_at = %v, want %v", got, want)
	}
}

// Evidence is saved only when the trip changes, so a vehicle that reports the
// same problem on one trip has only its opening evidence. Retention must still
// keep its episode (#714).
func TestRetention_KeepsVehicleEpisodeStillReported(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	h.SetRetentionPeriod(7 * 24 * time.Hour)
	now := time.Now().UTC().Truncate(time.Second)
	start := now.Add(-8 * 24 * time.Hour)
	for at := start; !at.After(now); at = at.Add(6 * time.Hour) {
		recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(at, zeroBus(at)))
	}
	original := onlyVehicleEpisode(t, pool)

	h.retain(ctx, []models.ObaServer{vehicleServer})
	next := now.Add(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(next, zeroBus(next)))

	if episode := onlyVehicleEpisode(t, pool); episode.id != original.id || episode.links[evidenceOpening] != 1 {
		t.Errorf("episode after retention = %+v, want the original %+v", episode, original)
	}
	if openedAt, _ := lastReported(t, pool); !openedAt.Equal(start) {
		t.Errorf("episode opened at %v, want its original start %v", openedAt, start)
	}
	if n := count(t, pool, "vehicle_position_evidence"); n != 1 {
		t.Errorf("got %d evidence rows, want only the opening one", n)
	}
}

// A vehicle that stopped being reported is still deleted, although the feed
// itself keeps being polled, and opens a new episode if it comes back.
func TestRetention_DeletesVehicleEpisodeNotReported(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	h.SetRetentionPeriod(7 * 24 * time.Hour)
	now := time.Now().UTC().Truncate(time.Second)
	start := now.Add(-8 * 24 * time.Hour)
	recordVehicles(h, ctx, vehicleServer, differentialSnapshot(start, zeroBus(start)))
	for at := start.Add(6 * time.Hour); !at.After(now); at = at.Add(6 * time.Hour) {
		recordVehicles(h, ctx, vehicleServer, differentialSnapshot(at, testVehicle("bus-2", at)))
	}

	h.retain(ctx, []models.ObaServer{vehicleServer})
	if n := count(t, pool, "vehicle_anomaly_episode"); n != 0 {
		t.Fatalf("got %d episodes after retention, want 0", n)
	}
	next := now.Add(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, differentialSnapshot(next, zeroBus(next)))
	if openedAt, _ := lastReported(t, pool); !openedAt.Equal(next) {
		t.Errorf("new episode opened at %v, want %v", openedAt, next)
	}
}

func TestVehicleLastReported_SavedAtMostEveryInterval(t *testing.T) {
	h, pool, counter := newCountedHistory(t)
	record := func(at time.Time) {
		bus2 := zeroCoordinates(testVehicle("bus-2", at))
		recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(at, zeroBus(at), bus2))
	}
	record(vehicleT0)
	counter.reset()

	for at := vehicleT0.Add(30 * time.Second); at.Before(vehicleT0.Add(lastReportedSaveInterval)); at = at.Add(30 * time.Second) {
		record(at)
	}
	if n := counter.count(""); n != 0 {
		t.Fatalf("polls before the save was due ran %d statements, want 0", n)
	}

	for at := vehicleT0.Add(lastReportedSaveInterval); !at.After(vehicleT0.Add(25 * time.Minute)); at = at.Add(30 * time.Second) {
		record(at)
	}
	if n := counter.count(saveVehicleLastReportedSQL); n != 2 {
		t.Errorf("saved %d times in 25 minutes, want 2", n)
	}
	if n := counter.count("INSERT"); n != 0 {
		t.Errorf("quiet polls ran %d inserts, want 0", n)
	}
	var saved int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM vehicle_anomaly_episode WHERE last_reported_at = $1`,
		vehicleT0.Add(2*lastReportedSaveInterval)).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if saved != 2 {
		t.Errorf("%d episodes hold the last save's time, want both", saved)
	}
}

// Only a poll that still shows the problem moves the time.
func TestVehicleLastReported_MovesOnlyWhenStillShown(t *testing.T) {
	later := vehicleT0.Add(time.Minute)
	noTimestamp := func(v remoteGtfs.Vehicle) remoteGtfs.Vehicle {
		v.Timestamp = nil
		return v
	}
	stale := testVehicle("bus-1", vehicleT0.Add(-time.Hour))
	for _, tc := range []struct {
		name     string
		open     remoteGtfs.Vehicle
		snapshot *models.RealtimeData
		want     time.Time
	}{
		{"still shown", zeroBus(vehicleT0), vehicleSnapshot(later, zeroBus(later)), later},
		{"same feed content again", stale, vehicleSnapshot(later, stale), later},
		{"still shown on another trip", zeroBus(vehicleT0), vehicleSnapshot(later, onTrip(zeroBus(later), "trip-2")), later},
		{"missing from a differential feed", zeroBus(vehicleT0), differentialSnapshot(later), vehicleT0},
		{"filtered out for this entry", zeroBus(vehicleT0), filteredSnapshot(later, []string{"bus-1"}), vehicleT0},
		{"older response", zeroBus(vehicleT0), vehicleSnapshot(vehicleT0.Add(-time.Minute), zeroBus(vehicleT0)), vehicleT0},
		{"cannot be judged", stale, vehicleSnapshot(later, noTimestamp(stale)), vehicleT0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, pool, _ := newCountedHistory(t)
			recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, tc.open))
			recordVehicles(h, ctx, vehicleServer, tc.snapshot)
			h.Flush(ctx)
			wantLastReported(t, pool, tc.want)
		})
	}
}

// The server-scoped entry only closes the episodes of an agency with its own
// entry, but it may be the only one reading this source, so what it sees
// counts.
func TestVehicleLastReported_MovesForSeparatelyConfiguredAgency(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	serverScoped := vehicleServer
	serverScoped.AgencyID, serverScoped.AgencyName = "", ""
	attributor := metrics.NewVehicleAttributor(serverScoped, []models.ObaServer{vehicleServer}, separateTripResolver{})
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroBus(vehicleT0)))

	later := vehicleT0.Add(time.Minute)
	h.RecordVehiclePositions(ctx, serverScoped, vehicleSnapshot(later, onTrip(zeroBus(later), "trip-solo")), attributor, testBoxes(serverScoped), nil)
	h.Flush(ctx)
	wantLastReported(t, pool, later)
}

func TestVehicleLastReported_ExactOnClose(t *testing.T) {
	quiet := vehicleT0.Add(time.Minute)
	closing := vehicleT0.Add(2 * time.Minute)
	noFeeds := vehicleServer
	noFeeds.GtfsRTFeeds = nil
	for name, closeEpisode := range map[string]func(h *HistoryService){
		"recovered": func(h *HistoryService) {
			recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(closing, testVehicle("bus-1", closing)))
		},
		"absent": func(h *HistoryService) {
			recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(closing))
		},
		"feed removed": func(h *HistoryService) {
			h.CloseOpenVehicleEpisodes(ctx, []models.ObaServer{noFeeds})
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, pool, _ := newCountedHistory(t)
			recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroBus(vehicleT0)))
			recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(quiet, zeroBus(quiet)))
			closeEpisode(h)
			if onlyVehicleEpisode(t, pool).closeReason == nil {
				t.Fatal("the episode is still open")
			}
			wantLastReported(t, pool, quiet)
		})
	}
}

// Flush saves the time on shutdown, and the next process continues from it.
func TestVehicleLastReported_SurvivesRestart(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroBus(vehicleT0)))
	t1 := vehicleT0.Add(time.Minute)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(t1, zeroBus(t1)))
	wantLastReported(t, pool, vehicleT0)
	h.Flush(ctx)
	wantLastReported(t, pool, t1)

	restarted := NewHistoryService(pool, discardLogger(), "test-build", nil)
	t2 := vehicleT0.Add(2 * time.Minute)
	recordVehicles(restarted, ctx, vehicleServer, differentialSnapshot(t2))
	restarted.Flush(ctx)
	wantLastReported(t, pool, t1)

	t3 := t2.Add(lastReportedSaveInterval)
	recordVehicles(restarted, ctx, vehicleServer, vehicleSnapshot(t3, zeroBus(t3)))
	wantLastReported(t, pool, t3)
}

// A failed save is retried by the next poll instead of the next interval.
func TestVehicleLastReported_FailedSaveRetried(t *testing.T) {
	h, pool, counter := newCountedHistory(t)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroBus(vehicleT0)))

	due := vehicleT0.Add(lastReportedSaveInterval)
	recordVehicles(h, canceled, vehicleServer, vehicleSnapshot(due, zeroBus(due)))
	wantLastReported(t, pool, vehicleT0)

	next := due.Add(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(next, zeroBus(next)))
	wantLastReported(t, pool, next)

	counter.reset()
	quiet := next.Add(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(quiet, zeroBus(quiet)))
	if n := counter.count(""); n != 0 {
		t.Errorf("the poll after the retry ran %d statements, want 0", n)
	}
}

// A failed write reloads the open episodes. The reload must not lose a time
// that was still only in memory.
func TestVehicleLastReported_ReloadKeepsLaterTime(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroBus(vehicleT0)))
	t1 := vehicleT0.Add(time.Minute)
	recordVehicles(h, canceled, vehicleServer, vehicleSnapshot(t1, onTrip(zeroBus(t1), "trip-2")))

	recordVehicles(h, ctx, vehicleServer, differentialSnapshot(t1.Add(time.Minute)))
	h.Flush(ctx)
	wantLastReported(t, pool, t1)
}

// When the database no longer has an episode memory holds, the save notices
// and the next poll opens a new one.
func TestVehicleLastReported_SaveFindsDeletedEpisode(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroBus(vehicleT0)))
	if _, err := pool.Exec(ctx, `TRUNCATE vehicle_anomaly_episode CASCADE`); err != nil {
		t.Fatal(err)
	}

	due := vehicleT0.Add(lastReportedSaveInterval)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(due, zeroBus(due)))
	next := due.Add(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(next, zeroBus(next)))
	if openedAt, _ := lastReported(t, pool); !openedAt.Equal(next) {
		t.Errorf("new episode opened at %v, want %v", openedAt, next)
	}
}
