package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRoutes_Metrics(t *testing.T) {
	app := newEmptyApplication(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // Stop the cached metrics handler's background refresh loop.
	// Exercise HTTP HEAD body handling even before the first cache refresh.
	server := httptest.NewServer(app.Routes(ctx))
	t.Cleanup(server.Close)

	for _, method := range []string{http.MethodHead, http.MethodGet} {
		t.Run(method, func(t *testing.T) {
			req, err := http.NewRequestWithContext(ctx, method, server.URL+"/metrics", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s /metrics status = %d, want %d", method, resp.StatusCode, http.StatusOK)
			}
			if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/plain") {
				t.Errorf("Content-Type = %q, want text/plain", ct)
			}
			if method == http.MethodHead {
				if len(body) != 0 {
					t.Errorf("HEAD /metrics body length = %d, want 0", len(body))
				}
			} else if !strings.Contains(string(body), "watchdog_configured_servers") {
				t.Error("GET /metrics body missing watchdog_configured_servers metric")
			}
		})
	}
}

// TestRoutes_Healthcheck checks that HEAD /v1/healthcheck answers with the
// same status and content type as GET, and no body. The Dockerfile's
// HEALTHCHECK probes with wget --spider, which sends HEAD.
func TestRoutes_Healthcheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		app  func(*testing.T) *Application
		want int
	}{
		{"servers configured", func(t *testing.T) *Application { return newTestApplication(t) }, http.StatusOK},
		{"no servers configured", newEmptyApplication, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel) // Stop the cached metrics handler's background refresh loop.
			server := httptest.NewServer(tc.app(t).Routes(ctx))
			t.Cleanup(server.Close)

			for _, method := range []string{http.MethodGet, http.MethodHead} {
				req, err := http.NewRequestWithContext(ctx, method, server.URL+"/v1/healthcheck", nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}

				if resp.StatusCode != tc.want {
					t.Errorf("%s /v1/healthcheck status = %d, want %d", method, resp.StatusCode, tc.want)
				}
				if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
					t.Errorf("%s /v1/healthcheck Content-Type = %q, want application/json", method, ct)
				}
				if method == http.MethodHead && len(body) != 0 {
					t.Errorf("HEAD /v1/healthcheck body length = %d, want 0", len(body))
				}
				if method == http.MethodGet && !strings.Contains(string(body), `"ready"`) {
					t.Errorf("GET /v1/healthcheck body = %q, want the health status", body)
				}
			}
		})
	}
}
