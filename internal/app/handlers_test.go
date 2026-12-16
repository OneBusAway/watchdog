package app

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"watchdog.onebusaway.org/internal/config"
	"watchdog.onebusaway.org/internal/models"
)

func TestHealthcheckHandler(t *testing.T) {
	t.Run("returns 200 OK when servers are configured", func(t *testing.T) {
		app := newTestApplication(t)

		rr := httptest.NewRecorder()
		request, err := http.NewRequest(http.MethodGet, "/v1/healthcheck", nil)
		if err != nil {
			t.Fatal(err)
		}

		app.healthcheckHandler(rr, request)

		if status := rr.Code; status != http.StatusOK {
			t.Errorf("handler returned wrong status code: got %v want %v",
				status, http.StatusOK)
		}

		var resp struct {
			Status      string `json:"status"`
			Environment string `json:"environment"`
			Version     string `json:"version"`
			Servers     int    `json:"servers"`
			Ready       bool   `json:"ready"`
		}

		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}

		if resp.Status != "available" {
			t.Errorf("expected status 'available', got %q", resp.Status)
		}
		if resp.Environment != "testing" {
			t.Errorf("expected environment 'testing', got %q", resp.Environment)
		}
		if resp.Version != "1.0.0" {
			t.Errorf("expected version 'test-version', got %q", resp.Version)
		}
		if resp.Servers != 1 {
			t.Errorf("expected servers 1, got %d", resp.Servers)
		}
		if !resp.Ready {
			t.Errorf("expected ready true, got false")
		}
	})

	t.Run("returns 500 when no servers configured", func(t *testing.T) {
		cfg := config.NewConfig(
			4000,
			"testing",
			[]models.ObaServer{},
		)
		logger := slog.Default()
		client := http.Client{}
		backoffStore := config.NewBackoffStore()
		app := &Application{
			ConfigService: config.NewConfigService(logger, &client, cfg, backoffStore, config.NewDroppedServersStore()),
			Version:       "test-version",
		}

		rr := httptest.NewRecorder()
		request, err := http.NewRequest(http.MethodGet, "/v1/healthcheck", nil)
		if err != nil {
			t.Fatal(err)
		}

		app.healthcheckHandler(rr, request)

		if status := rr.Code; status != http.StatusInternalServerError {
			t.Errorf("handler returned wrong status code: got %v want %v",
				status, http.StatusInternalServerError)
		}

		var resp struct {
			Status      string `json:"status"`
			Environment string `json:"environment"`
			Version     string `json:"version"`
			Servers     int    `json:"servers"`
			Ready       bool   `json:"ready"`
		}

		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}

		if resp.Ready {
			t.Errorf("expected ready false, got true")
		}
		if resp.Servers != 0 {
			t.Errorf("expected servers 0, got %d", resp.Servers)
		}
		if resp.Status != "unavailable" {
			t.Errorf("expected status 'unavailable', got %q", resp.Status)
		}
		if resp.Environment != "testing" {
			t.Errorf("expected environment 'testing', got %q", resp.Environment)
		}
		if resp.Version != "test-version" {
			t.Errorf("expected version 'test-version', got %q", resp.Version)
		}
	})

	t.Run("updates status across empty to ready config reloads", func(t *testing.T) {
		app := newEmptyApplication(t)
		assertHealth := func(wantCode int, wantReady bool, wantServers int, wantStatus string) {
			t.Helper()
			rr := httptest.NewRecorder()
			req, err := http.NewRequest(http.MethodGet, "/v1/healthcheck", nil)
			if err != nil {
				t.Fatal(err)
			}
			app.healthcheckHandler(rr, req)
			if rr.Code != wantCode {
				t.Fatalf("status code = %d, want %d", rr.Code, wantCode)
			}
			var resp HealthStatus
			if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if resp.Ready != wantReady || resp.Servers != wantServers || resp.Status != wantStatus {
				t.Fatalf("got {ready:%t servers:%d status:%q}, want {ready:%t servers:%d status:%q}",
					resp.Ready, resp.Servers, resp.Status, wantReady, wantServers, wantStatus)
			}
		}

		assertHealth(http.StatusInternalServerError, false, 0, "unavailable")

		app.ConfigService.Config.UpdateConfig([]models.ObaServer{{
			ServerName: "test",
			AgencyID:   "1",
			ObaBaseURL: "https://oba.example",
		}})
		assertHealth(http.StatusOK, true, 1, "available")

		app.ConfigService.Config.UpdateConfig(nil)
		assertHealth(http.StatusInternalServerError, false, 0, "unavailable")
	})
}
