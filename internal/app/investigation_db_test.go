package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"watchdog.onebusaway.org/internal/config"
	"watchdog.onebusaway.org/internal/db"
	"watchdog.onebusaway.org/internal/db/dbtest"
	"watchdog.onebusaway.org/internal/models"
)

func newAwaitingApplication(t *testing.T) *Application {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	servers := []models.ObaServer{{ServerName: "s", ObaBaseURL: "https://example.org", AgencyID: "1"}}
	cfg := config.NewConfig(4000, "testing", servers)
	cfg.FetchInterval = 30
	app := New(context.Background(), cfg, logger, http.DefaultClient, "test",
		config.NewDroppedServersStore(), &db.PoolRef{}, []string{"token"}, nil)
	return app
}

func TestAwaitedInvestigationDB_KeepsTripIndexUntilAbandoned(t *testing.T) {
	app := newAwaitingApplication(t)
	if !app.GtfsService.StaticStore.TripIndexEnabled() {
		t.Fatal("trip index disabled while awaiting the database")
	}
	app.AbandonInvestigationDB()
	if app.GtfsService.StaticStore.TripIndexEnabled() {
		t.Fatal("trip index still enabled after giving up")
	}
}

func TestConnectInvestigationDB_TurnsStorageOn(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	app := newAwaitingApplication(t)
	// The routes are built once, before the database connects, as in main.
	handler := app.Routes(t.Context())
	status := func() int {
		request := httptest.NewRequest(http.MethodGet, "/v1/servers", nil)
		request.Header.Set("Authorization", "Bearer token")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code
	}
	if got := status(); got != http.StatusServiceUnavailable {
		t.Fatalf("status before connecting = %d, want 503", got)
	}

	app.ConnectInvestigationDB(t.Context(), pool)

	if got := status(); got != http.StatusOK {
		t.Fatalf("status after connecting = %d, want 200", got)
	}
	var schemes int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM cluster_scheme").Scan(&schemes); err != nil {
		t.Fatal(err)
	}
	if schemes != 1 {
		t.Fatalf("cluster schemes = %d, want 1", schemes)
	}
}
