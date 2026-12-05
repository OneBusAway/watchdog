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
