package investigation

import (
	"context"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/julienschmidt/httprouter"
	"watchdog.onebusaway.org/internal/metrics"
)

// statusRecorder remembers the status code a handler sends. http.ResponseWriter
// has no way to read it back, and the request metrics need it.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

// Write sends the body. A handler that writes without calling WriteHeader
// gets 200 from net/http, so that is what is recorded.
func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

type contextKey int

const routeContextKey contextKey = iota

func withRoute(ctx context.Context, route string) context.Context {
	return context.WithValue(ctx, routeContextKey, route)
}

func routeFromContext(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(routeContextKey).(string)
	return v, ok && v != ""
}

// withMetrics counts and times every request under route, the route template
// (for example /v1/servers/:server_id), never the request path, so the number
// of series stays bounded. Rejected requests and requests whose handlers panic
// are counted too. Panics are not recovered here; they continue to the outer
// HTTP middleware and server recovery path.
func withMetrics(route string, next httprouter.Handle) httprouter.Handle {
	return func(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		returned := false

		defer func() {
			status := rec.status
			if status == 0 {
				if returned {
					// The handler returned without writing; net/http sends 200.
					status = http.StatusOK
				} else {
					// Classify a panic before response headers as 500. The outer
					// HTTP server may close the connection rather than send a 500.
					status = http.StatusInternalServerError
				}
			}
			metrics.InvestigationAPIRequests.WithLabelValues(route, strconv.Itoa(status)).Inc()
			metrics.InvestigationAPIRequestDuration.WithLabelValues(route).Observe(time.Since(start).Seconds())
		}()

		r = r.WithContext(withRoute(r.Context(), route))
		next(rec, r, ps)
		returned = true
	}
}

// requireDatabase returns 503 when investigation storage is disabled or was
// unavailable at startup.
func (s *InvestigationService) requireDatabase(next httprouter.Handle) httprouter.Handle {
	return func(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
		if s.Pool == nil {
			writeProblem(w, http.StatusServiceUnavailable, "Investigation storage disabled",
				"The investigation database is disabled or was unavailable at startup.", nil)
			return
		}
		next(w, r, ps)
	}
}

// negotiate returns 406 when the Accept header allows no JSON response.
func negotiate(next httprouter.Handle) httprouter.Handle {
	return func(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
		if !acceptsJSON(r.Header.Values("Accept")) {
			writeProblem(w, http.StatusNotAcceptable, "Not acceptable",
				"This API only returns application/json.", nil)
			return
		}
		next(w, r, ps)
	}
}

// acceptsJSON reports whether the Accept header values allow
// application/json. No header, or only empty values, means anything is
// accepted. The quality value from the most specific matching media range
// takes precedence over less-specific wildcards, regardless of header order.
// Malformed entries are skipped.
func acceptsJSON(values []string) bool {
	seen := false
	bestSpecificity := -1
	bestQuality := 0.0

	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			seen = true

			mediaType, params, err := mime.ParseMediaType(part)
			if err != nil {
				continue
			}

			specificity := -1
			switch mediaType {
			case "*/*":
				specificity = 0
			case "application/*":
				specificity = 1
			case "application/json":
				specificity = 2
			default:
				continue
			}

			quality := 1.0
			if q, ok := params["q"]; ok {
				var valid bool
				quality, valid = parseQualityValue(q)
				if !valid {
					continue
				}
			}

			if specificity > bestSpecificity {
				bestSpecificity = specificity
				bestQuality = quality
				continue
			}
			// Multiple equally-specific entries for the same representation
			// are treated as alternatives: retain the highest quality value.
			if specificity == bestSpecificity && quality > bestQuality {
				bestQuality = quality
			}
		}
	}

	if !seen {
		return true
	}
	return bestSpecificity >= 0 && bestQuality > 0
}

// parseQualityValue parses the qvalue grammar from RFC 9110: a number from
// 0 through 1 with at most three fractional digits.
func parseQualityValue(value string) (float64, bool) {
	if value == "0" {
		return 0, true
	}
	if value == "1" {
		return 1, true
	}

	whole, fraction, hasFraction := strings.Cut(value, ".")
	if !hasFraction || len(fraction) > 3 {
		return 0, false
	}
	for _, digit := range fraction {
		if digit < '0' || digit > '9' {
			return 0, false
		}
	}

	switch whole {
	case "0":
	case "1":
		for _, digit := range fraction {
			if digit != '0' {
				return 0, false
			}
		}
	default:
		return 0, false
	}

	weight, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, false
	}
	return weight, true
}
