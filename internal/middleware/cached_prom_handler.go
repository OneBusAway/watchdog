package middleware

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/expfmt"
	"watchdog.onebusaway.org/internal/report"
)

// CachedPromHandler wraps promhttp.HandlerFor with a caching layer.
// It precomputes the Prometheus exposition at fixed intervals and serves the
// last good result. When a gather fails the cache is cleared so the next
// scrape falls through to the live handler and Prometheus sees the real 500,
// keeping the failure visible rather than freezing all gauges at their last
// value indefinitely.
type CachedPromHandler struct {
	mu          sync.RWMutex
	cached      bool
	cache       []byte
	gzipCache   []byte
	contentType string
	failing     bool // true once the first failing refresh is seen; reset on success
	ttl         time.Duration
	h           http.Handler
	log         *slog.Logger
}

// NewCachedPromHandler starts a background refresh loop and returns a handler
// that serves the cached exposition. log is used to record gather failures.
func NewCachedPromHandler(ctx context.Context, gatherer prometheus.Gatherer, ttl time.Duration, log *slog.Logger) *CachedPromHandler {
	if log == nil {
		log = slog.Default()
	}
	c := &CachedPromHandler{
		ttl: ttl,
		h:   promhttp.HandlerFor(gatherer, promhttp.HandlerOpts{}),
		log: log,
	}
	go c.refreshLoop(ctx)
	return c
}

func (c *CachedPromHandler) refreshLoop(ctx context.Context) {
	ticker := time.NewTicker(c.ttl)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.refresh()
		}
	}
}

func (c *CachedPromHandler) refresh() {
	var buf bytes.Buffer
	rec := &responseRecorder{
		header: make(http.Header),
		buf:    &buf,
	}
	// A minimal synthetic request is required: promhttp.HandlerFor
	// dereferences Method and URL and panics on nil.
	req := &http.Request{
		Method: http.MethodGet,
		URL:    &url.URL{Path: "/metrics"},
		Header: make(http.Header),
	}
	c.h.ServeHTTP(rec, req)

	var gz []byte
	if rec.status == 0 || rec.status == http.StatusOK {
		var err error
		gz, err = gzipBytes(buf.Bytes())
		if err != nil {
			c.log.Warn("failed to gzip cached metrics; serving uncompressed", "error", err)
			gz = nil
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// status == 0 means promhttp gathered successfully but produced no
	// metric families, so it never called Write or WriteHeader.
	if rec.status == 0 || rec.status == http.StatusOK {
		c.cached = true
		c.cache = buf.Bytes()
		c.gzipCache = gz
		c.contentType = rec.header.Get("Content-Type")
		c.failing = false
		return
	}

	// Clear the cache so ServeHTTP falls back to the live handler.
	// Prometheus then sees a real 500 and up drops to 0, keeping
	// the failure visible.
	errMsg := strings.TrimSpace(buf.String())
	c.log.Error("metrics gather failed; clearing cache so scraper sees the error",
		"status", rec.status, "error", errMsg)
	// Report only on the first failing refresh to avoid flooding Sentry.
	if !c.failing {
		report.ReportErrorWithSentryOptions(
			fmt.Errorf("metrics gather failed (status %d): %s", rec.status, errMsg),
			report.SentryReportOptions{},
		)
		c.failing = true
	}
	c.cached = false
	c.cache = nil
	c.gzipCache = nil
	c.contentType = ""
}

// ServeHTTP serves the cached exposition, or falls back to the live handler
// when the cache is empty (startup or after a gather failure), when metric name
// filtering is requested, or when the client negotiates a non-text format.
func (c *CachedPromHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.RLock()
	cached := c.cached
	raw := c.cache
	gz := c.gzipCache
	contentType := c.contentType
	c.mu.RUnlock()

	if !cached ||
		(r.URL != nil && r.URL.Query().Has("name[]")) ||
		expfmt.NegotiateAccept(r.Header, expfmt.DefaultAcceptedFormats()...).FormatType() != expfmt.TypeTextPlain {
		c.h.ServeHTTP(w, r)
		return
	}

	if contentType == "" {
		contentType = string(expfmt.NewFormat(expfmt.TypeTextPlain))
	}
	w.Header().Add("Vary", "Accept")
	w.Header().Add("Vary", "Accept-Encoding")
	w.Header().Set("Content-Type", contentType)

	body := raw
	if len(gz) > 0 && prefersGzip(r.Header) {
		w.Header().Set("Content-Encoding", "gzip")
		body = gz
	}
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

func gzipBytes(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// prefersGzip matches promhttp's Accept-Encoding negotiation over ["identity", "gzip"].
func prefersGzip(h http.Header) bool {
	gzipQ := -1.0
	identityQ := -1.0
	wildcardQ := -1.0

	for _, headerVal := range h.Values("Accept-Encoding") {
		for _, item := range strings.Split(headerVal, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			encoding, params, _ := strings.Cut(item, ";")
			encoding = strings.ToLower(strings.TrimSpace(encoding))
			q := 1.0
			if params != "" {
				parsedQ, ok := parseEncodingQ(params)
				if !ok {
					continue
				}
				q = parsedQ
			}
			switch encoding {
			case "gzip":
				if q > gzipQ {
					gzipQ = q
				}
			case "identity":
				if q > identityQ {
					identityQ = q
				}
			case "*":
				if q > wildcardQ {
					wildcardQ = q
				}
			}
		}
	}

	effectiveGzip := gzipQ
	if effectiveGzip < 0 {
		effectiveGzip = wildcardQ
	}
	effectiveIdentity := identityQ
	if effectiveIdentity < 0 {
		effectiveIdentity = wildcardQ
	}
	if effectiveGzip <= 0 {
		return false
	}
	if effectiveIdentity < 0 {
		return true
	}
	return effectiveGzip > effectiveIdentity
}

func parseEncodingQ(params string) (float64, bool) {
	for _, param := range strings.Split(params, ";") {
		key, val, found := strings.Cut(param, "=")
		if !found {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(key), "q") {
			q, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
			if err != nil || !(q >= 0 && q <= 1) {
				return 0, false
			}
			return q, true
		}
	}
	return 1.0, true
}

// responseRecorder captures the status code, headers, and body that promhttp writes.
// status is 0 until the first Write or WriteHeader call.
type responseRecorder struct {
	header http.Header
	buf    *bytes.Buffer
	status int
}

func (rr *responseRecorder) Write(b []byte) (int, error) {
	if rr.status == 0 {
		rr.status = http.StatusOK
	}
	return rr.buf.Write(b)
}

func (rr *responseRecorder) Header() http.Header {
	if rr.header == nil {
		rr.header = make(http.Header)
	}
	return rr.header
}

func (rr *responseRecorder) WriteHeader(statusCode int) { rr.status = statusCode }
