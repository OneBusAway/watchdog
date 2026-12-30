package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	onebusaway "github.com/OneBusAway/go-sdk"
	"watchdog.onebusaway.org/internal/models"
)

func TestObaSDKClientCacheFor(t *testing.T) {
	cache := NewObaSDKClientCache(&http.Client{Timeout: 5 * time.Second})

	server := models.ObaServer{
		AgencyID:   "agency-a",
		ObaBaseURL: "https://api.example.com",
		ObaApiKey:  "key-a",
	}

	first := cache.For(server)
	second := cache.For(server)
	if first != second {
		t.Fatal("expected the same client to be reused for the same server")
	}
	if _, ok := interface{}(first).(*onebusaway.Client); !ok {
		t.Fatalf("expected a *onebusaway.Client, got %T", first)
	}
}

func TestObaSDKClientCacheKeying(t *testing.T) {
	cache := NewObaSDKClientCache(&http.Client{Timeout: 5 * time.Second})

	baseURL := "https://api.example.com"
	clientA := cache.For(models.ObaServer{ObaBaseURL: baseURL, ObaApiKey: "key-a"})
	clientB := cache.For(models.ObaServer{ObaBaseURL: baseURL, ObaApiKey: "key-b"})

	if clientA == clientB {
		t.Fatal("expected distinct clients for different API keys on the same base URL")
	}

	clientAAgain := cache.For(models.ObaServer{ObaBaseURL: baseURL, ObaApiKey: "key-a"})
	if clientAAgain != clientA {
		t.Fatal("expected key-a client to be reused after key-b was created")
	}
}

// TestObaSDKClientCacheDisablesRetries verifies that SDK clients built by the
// cache configure option.WithMaxRetries(0) so that a hanging step fails within
// a single request timeout rather than consuming ~3 timeouts in retries.
func TestObaSDKClientCacheDisablesRetries(t *testing.T) {
	var attempts atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		// Delay longer than the HTTP client timeout to simulate a hanging endpoint.
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	clientTimeout := 150 * time.Millisecond
	cache := NewObaSDKClientCache(&http.Client{Timeout: clientTimeout})

	server := models.ObaServer{
		AgencyID:   "agency-test",
		ObaBaseURL: ts.URL,
		ObaApiKey:  "test-key",
	}
	client := cache.For(server)

	start := time.Now()
	_, err := client.CurrentTime.Get(context.Background())
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected request timeout error, got nil")
	}

	// WithMaxRetries(0) ensures only 1 attempt is made (0 retries).
	if got := attempts.Load(); got != 1 {
		t.Fatalf("expected exactly 1 attempt (0 retries), got %d attempts", got)
	}

	// Must fail within roughly one request timeout (~150ms), well below the ~3
	// timeouts plus backoff (~2s+) that default retries (2) would take.
	if elapsed > 600*time.Millisecond {
		t.Fatalf("expected call to fail within one request timeout (~%v), took %v", clientTimeout, elapsed)
	}
}

func TestObaSDKClientCache_RedirectDoesNotForwardAPIKey(t *testing.T) {
	const apiKey = "SUPERSECRETOBAKEY"
	var gotReferer, gotRawQuery string
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReferer = r.Referer()
		gotRawQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"text":"OK","version":2,"currentTime":123,"data":{"list":[]}}`))
	}))
	defer destination.Close()

	var sourceSawKey bool
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceSawKey = r.URL.Query().Get("key") == apiKey
		http.Redirect(w, r, destination.URL+r.URL.Path, http.StatusFound)
	}))
	defer source.Close()

	pooled := &http.Client{Timeout: 5 * time.Second}
	cache := NewObaSDKClientCache(pooled)
	client := cache.For(models.ObaServer{
		AgencyID:   "42",
		ObaBaseURL: source.URL,
		ObaApiKey:  apiKey,
	})

	if pooled.CheckRedirect != nil {
		t.Fatal("expected injected pooled *http.Client not to be mutated")
	}

	_, err := client.VehiclesForAgency.List(context.Background(), "42", onebusaway.VehiclesForAgencyListParams{})
	if err != nil {
		t.Fatalf("VehiclesForAgency.List: %v", err)
	}
	if !sourceSawKey {
		t.Fatal("first request did not receive the API key")
	}
	if strings.Contains(gotReferer, apiKey) || strings.Contains(gotReferer, "key=") {
		t.Fatalf("cross-origin Referer %q contains the API key", gotReferer)
	}
	if strings.Contains(gotRawQuery, apiKey) || strings.Contains(gotRawQuery, "key=") {
		t.Fatalf("cross-origin URL query %q contains the API key", gotRawQuery)
	}
}

// TestObaSDKClientCacheKeepsBaseURLPath checks the path the OBA server receives
// for both SDK calls Watchdog makes. The SDK resolves request paths as relative
// links, so a base path without a final slash would lose its last segment.
func TestObaSDKClientCacheKeepsBaseURLPath(t *testing.T) {
	var gotPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"text":"OK","version":2,"currentTime":123,"data":{"list":[]}}`))
	}))
	defer ts.Close()

	tests := []struct {
		name       string
		baseSuffix string
		wantPrefix string
	}{
		{"no path", "", ""},
		{"no path with a slash", "/", ""},
		{"path without a slash", "/s/baseline", "/s/baseline"},
		{"path with a slash", "/s/baseline/", "/s/baseline"},
		{"path without a slash and a query", "/s/baseline?next=/a/", "/s/baseline"},
		{"escaped path without a slash", "/s/base%2Fline", "/s/base%2Fline"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache := NewObaSDKClientCache(&http.Client{Timeout: 5 * time.Second})
			client := cache.For(models.ObaServer{
				AgencyID:   "42",
				ObaBaseURL: ts.URL + tt.baseSuffix,
				ObaApiKey:  "test-key",
			})

			if _, err := client.CurrentTime.Get(context.Background()); err != nil {
				t.Fatalf("CurrentTime.Get: %v", err)
			}
			if want := tt.wantPrefix + "/api/where/current-time.json"; gotPath != want {
				t.Errorf("CurrentTime.Get path = %q, want %q", gotPath, want)
			}

			if _, err := client.VehiclesForAgency.List(context.Background(), "42", onebusaway.VehiclesForAgencyListParams{}); err != nil {
				t.Fatalf("VehiclesForAgency.List: %v", err)
			}
			if want := tt.wantPrefix + "/api/where/vehicles-for-agency/42.json"; gotPath != want {
				t.Errorf("VehiclesForAgency.List path = %q, want %q", gotPath, want)
			}
		})
	}
}
