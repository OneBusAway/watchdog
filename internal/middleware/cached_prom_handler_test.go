package middleware

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/prometheus/client_golang/prometheus"
)

func nopLogger() *slog.Logger { return slog.New(slog.NewTextHandler(bytes.NewBuffer(nil), nil)) }

func TestResponseRecorder_TracksStatusCode(t *testing.T) {
	rr := &responseRecorder{buf: new(bytes.Buffer)}
	rr.WriteHeader(http.StatusInternalServerError)
	if rr.status != http.StatusInternalServerError {
		t.Fatalf("got status %d, want %d", rr.status, http.StatusInternalServerError)
	}
}

func TestResponseRecorder_ImpliesOKOnWrite(t *testing.T) {
	rr := &responseRecorder{buf: new(bytes.Buffer)}
	rr.Write([]byte("hello"))
	if rr.status != http.StatusOK {
		t.Fatalf("got status %d, want %d", rr.status, http.StatusOK)
	}
}

// toggleGatherer returns a valid metric while ok is true, and returns an
// error with no families once ok is set to false.
type toggleGatherer struct {
	ok    atomic.Bool
	gauge prometheus.Gauge
}

func newToggleGatherer() *toggleGatherer {
	g := &toggleGatherer{}
	g.ok.Store(true)
	g.gauge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "good_metric", Help: "test"})
	g.gauge.Set(1)
	return g
}

func (g *toggleGatherer) Gather() ([]*dto.MetricFamily, error) {
	if !g.ok.Load() {
		return nil, fmt.Errorf("forced gather failure")
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(g.gauge)
	return reg.Gather()
}

// TestCachedPromHandler_ClearsOnGatherFailure verifies that:
//   - After a successful refresh the internal cache contains the metric.
//   - After the gatherer fails the cache is set to nil, so ServeHTTP falls
//     through to the live handler and returns a non-200 status.
//
// The test reads h.cache directly under h.mu so it exercises the cache logic
// rather than relying on responses that could come from the live handler before
// any refresh tick has run.
func TestCachedPromHandler_ClearsOnGatherFailure(t *testing.T) {
	tg := newToggleGatherer()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const ttl = 20 * time.Millisecond
	h := NewCachedPromHandler(ctx, tg, ttl, nopLogger())

	// Wait until the refresh loop has stored the metric in the cache.
	deadline := time.Now().Add(2 * time.Second)
	cacheWarm := false
	for time.Now().Before(deadline) {
		h.mu.RLock()
		cacheWarm = strings.Contains(string(h.cache), "good_metric")
		h.mu.RUnlock()
		if cacheWarm {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !cacheWarm {
		t.Fatal("cache not populated after 2s")
	}
	warm := httptest.NewRecorder()
	h.ServeHTTP(warm, httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", nil))
	if warm.Code != http.StatusOK || !strings.Contains(warm.Body.String(), "good_metric") {
		t.Fatalf("warm cache: status=%d body=%s", warm.Code, warm.Body)
	}

	// Flip the gatherer to fail, then wait until the cache is cleared.
	tg.ok.Store(false)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.RLock()
		cleared := len(h.cache) == 0
		h.mu.RUnlock()
		if cleared {
			// Cache was cleared; the live handler must not return 200.
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", nil))
			if rec.Code == http.StatusOK {
				t.Fatalf("live handler returned 200 after gather failure: body=%s", rec.Body)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("cache was not cleared after gather failure within 2s")
}

type countingGatherer struct {
	inner prometheus.Gatherer
	calls atomic.Int64
}

func (g *countingGatherer) Gather() ([]*dto.MetricFamily, error) {
	g.calls.Add(1)
	return g.inner.Gather()
}

func TestResponseRecorder_CapturesHeaders(t *testing.T) {
	rr := &responseRecorder{buf: new(bytes.Buffer)}
	rr.Header().Set("Content-Type", "text/plain; version=0.0.4")
	rr.Header().Add("Vary", "Accept")
	if got := rr.Header().Get("Content-Type"); got != "text/plain; version=0.0.4" {
		t.Fatalf("Content-Type = %q, want text/plain; version=0.0.4", got)
	}
	if !slices.Equal(rr.Header().Values("Vary"), []string{"Accept"}) {
		t.Fatalf("Vary = %v, want [Accept]", rr.Header().Values("Vary"))
	}
}

func TestPrefersGzip(t *testing.T) {
	tests := []struct {
		name   string
		values []string
		want   bool
	}{
		{name: "empty header", want: false},
		{name: "gzip only", values: []string{"gzip"}, want: true},
		{name: "gzip in list", values: []string{"deflate, gzip, br"}, want: true},
		{name: "gzip with positive q", values: []string{"deflate, gzip;q=0.8"}, want: true},
		{name: "gzip preferred over identity", values: []string{"identity;q=0.5, gzip;q=0.8"}, want: true},
		{name: "gzip preferred over lower wildcard", values: []string{"gzip, *;q=0.5"}, want: true},
		{name: "identity only", values: []string{"identity"}, want: false},
		{name: "wildcard ties identity", values: []string{"*"}, want: false},
		{name: "gzip disabled", values: []string{"gzip;q=0"}, want: false},
		{name: "wildcard enabled but gzip disabled", values: []string{"*, gzip;q=0"}, want: false},
		{name: "wildcard disabled", values: []string{"*;q=0"}, want: false},
		{name: "identity preferred over gzip", values: []string{"identity;q=1, gzip;q=0.5"}, want: false},
		{name: "malformed q ignored", values: []string{"gzip;q=abc"}, want: false},
		{name: "multiple header lines", values: []string{"deflate", "gzip;q=0.7"}, want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := make(http.Header)
			for _, v := range tc.values {
				h.Add("Accept-Encoding", v)
			}
			if got := prefersGzip(h); got != tc.want {
				t.Fatalf("prefersGzip(%v) = %v, want %v", tc.values, got, tc.want)
			}
		})
	}
}

func TestCachedPromHandler_WarmCacheHTTPNegotiationAndCompression(t *testing.T) {
	tg := newToggleGatherer()
	cg := &countingGatherer{inner: tg}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := NewCachedPromHandler(ctx, cg, time.Hour, nopLogger())
	h.refresh()

	if got := cg.calls.Load(); got != 1 {
		t.Fatalf("initial refresh Gather calls = %d, want 1", got)
	}

	t.Run("plain GET serves cached text without re-gathering", func(t *testing.T) {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
			t.Fatalf("Content-Type = %q, want text/plain", ct)
		}
		if ce := rec.Header().Get("Content-Encoding"); ce != "" {
			t.Fatalf("Content-Encoding = %q, want empty", ce)
		}
		vary := rec.Header().Values("Vary")
		if !slices.Contains(vary, "Accept") || !slices.Contains(vary, "Accept-Encoding") {
			t.Fatalf("Vary = %v, want Accept and Accept-Encoding", vary)
		}
		if !strings.Contains(rec.Body.String(), "good_metric") {
			t.Fatalf("body missing metric: %s", rec.Body.String())
		}
		if got := cg.calls.Load(); got != 1 {
			t.Fatalf("Gather calls = %d, want 1 (served from cache)", got)
		}
	})

	t.Run("default Prometheus Accept with gzip hits compressed cache", func(t *testing.T) {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", nil)
		req.Header.Set("Accept", "application/openmetrics-text;version=1.0.0;escaping=allow-utf-8;q=0.6,text/plain;version=0.0.4;q=0.4,*/*;q=0.2")
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if ce := rec.Header().Get("Content-Encoding"); ce != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", ce)
		}
		zr, err := gzip.NewReader(rec.Body)
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		defer zr.Close()
		plain, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("read gunzipped body: %v", err)
		}
		if !strings.Contains(string(plain), "good_metric") {
			t.Fatalf("gunzipped body missing metric: %s", string(plain))
		}
		if got := cg.calls.Load(); got != 1 {
			t.Fatalf("Gather calls = %d, want 1 (served from cache)", got)
		}
	})

	t.Run("gzip;q=0 serves uncompressed cached response", func(t *testing.T) {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", nil)
		req.Header.Set("Accept-Encoding", "gzip;q=0")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if ce := rec.Header().Get("Content-Encoding"); ce != "" {
			t.Fatalf("Content-Encoding = %q, want empty", ce)
		}
		if !strings.Contains(rec.Body.String(), "good_metric") {
			t.Fatalf("body missing metric: %s", rec.Body.String())
		}
		if got := cg.calls.Load(); got != 1 {
			t.Fatalf("Gather calls = %d, want 1 (served from cache)", got)
		}
	})

	t.Run("HEAD writes headers without body", func(t *testing.T) {
		req := httptest.NewRequestWithContext(ctx, http.MethodHead, "/metrics", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
			t.Fatalf("Content-Type = %q, want text/plain", ct)
		}
		if ce := rec.Header().Get("Content-Encoding"); ce != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", ce)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("HEAD response body len = %d, want 0", rec.Body.Len())
		}
		if got := cg.calls.Load(); got != 1 {
			t.Fatalf("Gather calls = %d, want 1 (served from cache)", got)
		}
	})

	t.Run("protobuf Accept falls back to live negotiated exposition", func(t *testing.T) {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", nil)
		req.Header.Set("Accept", "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/vnd.google.protobuf") {
			t.Fatalf("Content-Type = %q, want application/vnd.google.protobuf", ct)
		}
		if !strings.Contains(rec.Body.String(), "good_metric") {
			t.Fatalf("protobuf payload missing metric name")
		}
	})

	t.Run("name[] query filter falls back to live handler", func(t *testing.T) {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics?name[]=unrelated_metric", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "good_metric") {
			t.Fatalf("expected name[] filter to exclude good_metric, got: %s", rec.Body.String())
		}
	})
}

func TestParseEncodingQ_RejectsNaN(t *testing.T) {
	for _, params := range []string{"q=NaN", "q=nan", "q=-NaN", "q=+Inf", "q=-Inf"} {
		q, ok := parseEncodingQ(params)
		if ok {
			t.Errorf("parseEncodingQ(%q) = (%v, true), want ok=false", params, q)
		}
	}
}

func TestPrefersGzip_IgnoresNaN(t *testing.T) {
	tests := []struct {
		name   string
		header string
		want   bool
	}{
		{"gzip NaN only", "gzip;q=NaN", false},
		{"gzip NaN with valid gzip", "gzip;q=NaN, gzip;q=0.8", true},
		{"identity NaN with valid gzip", "identity;q=NaN, gzip;q=0.5", true},
		{"wildcard NaN only", "*;q=NaN", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			h.Set("Accept-Encoding", tc.header)
			if got := prefersGzip(h); got != tc.want {
				t.Errorf("prefersGzip(%q) = %v, want %v", tc.header, got, tc.want)
			}
		})
	}
}

func TestNewCachedPromHandler_NilLoggerDefaults(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := NewCachedPromHandler(ctx, newToggleGatherer(), time.Hour, nil)
	if h.log == nil {
		t.Fatal("expected NewCachedPromHandler to default nil logger")
	}
}
