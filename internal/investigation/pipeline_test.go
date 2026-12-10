package investigation

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/julienschmidt/httprouter"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"watchdog.onebusaway.org/internal/metrics"
)

// counterValue reads one counter series through the client model.
func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	return m.GetCounter().GetValue()
}

// histogramCount reads how many observations one histogram series has.
func histogramCount(t *testing.T, o prometheus.Observer) uint64 {
	t.Helper()
	var m dto.Metric
	if err := o.(prometheus.Metric).Write(&m); err != nil {
		t.Fatalf("read histogram: %v", err)
	}
	return m.GetHistogram().GetSampleCount()
}

// serve runs h for a GET of path with the given headers and returns the
// recorded response.
func serve(t *testing.T, h httprouter.Handle, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	router := httprouter.New()
	router.Handle(http.MethodGet, "/v1/test", h)
	return doGet(t, router, "/v1/test", headers)
}

// invokeAndRecover calls h directly and returns any panic value. Calling the
// middleware directly lets the test verify that it records metrics while
// preserving the panic for the outer HTTP middleware/server to handle.
func invokeAndRecover(h httprouter.Handle) (recovered any, rec *httptest.ResponseRecorder) {
	rec = httptest.NewRecorder()
	defer func() {
		recovered = recover()
	}()
	h(rec, httptest.NewRequest(http.MethodGet, "/v1/test", nil), nil)
	return nil, rec
}

// decodeProblem decodes a problem+json body and checks its content type.
func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) problem {
	t.Helper()
	if got := rec.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Errorf("Content-Type = %q, want application/problem+json", got)
	}
	var body problem
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	return body
}

func TestRoute_DatabaseDisabled(t *testing.T) {
	s, _ := newTestService(t) // no pool
	called := false

	rec := serve(t, s.requireDatabase(okHandler(&called)), nil)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if body := decodeProblem(t, rec); body.Title != "Investigation storage disabled" {
		t.Errorf("title = %q, want %q", body.Title, "Investigation storage disabled")
	}
	if called {
		t.Error("handler ran without a database")
	}
}

func TestRoute_NotAcceptable(t *testing.T) {
	cases := []struct {
		name   string
		accept string // "" means no Accept header
		want   int
	}{
		{name: "no header", accept: "", want: http.StatusOK},
		{name: "any media type", accept: "*/*", want: http.StatusOK},
		{name: "exact JSON", accept: "application/json", want: http.StatusOK},
		{name: "application wildcard", accept: "application/*", want: http.StatusOK},
		{
			name:   "JSON alongside HTML",
			accept: "text/html, application/json;q=0.5",
			want:   http.StatusOK,
		},
		{name: "only HTML", accept: "text/html", want: http.StatusNotAcceptable},
		{name: "JSON explicitly refused", accept: "application/json;q=0", want: http.StatusNotAcceptable},
		{
			name:   "JSON refused and HTML accepted",
			accept: "application/json;q=0, text/html",
			want:   http.StatusNotAcceptable,
		},
		{name: "malformed media type", accept: "not a media type", want: http.StatusNotAcceptable},
		{
			name:   "exact JSON refusal overrides wildcard first",
			accept: "*/*;q=1, application/json;q=0",
			want:   http.StatusNotAcceptable,
		},
		{
			name:   "exact JSON refusal overrides wildcard last",
			accept: "application/json;q=0, */*;q=1",
			want:   http.StatusNotAcceptable,
		},
		{
			name:   "exact JSON refusal overrides application wildcard",
			accept: "application/*;q=1, application/json;q=0",
			want:   http.StatusNotAcceptable,
		},
		{
			name:   "application wildcard refusal overrides global wildcard",
			accept: "application/*;q=0, */*;q=1",
			want:   http.StatusNotAcceptable,
		},
		{
			name:   "exact JSON acceptance overrides wildcard refusal",
			accept: "application/json;q=0.5, */*;q=0",
			want:   http.StatusOK,
		},
		{name: "q value above one is invalid", accept: "application/json;q=1.1", want: http.StatusNotAcceptable},
		{
			name:   "q value with excess precision is invalid",
			accept: "application/json;q=0.0001",
			want:   http.StatusNotAcceptable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			var headers map[string]string
			if tc.accept != "" {
				headers = map[string]string{"Accept": tc.accept}
			}

			rec := serve(t, negotiate(okHandler(&called)), headers)

			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if tc.want == http.StatusNotAcceptable {
				decodeProblem(t, rec)
				if called {
					t.Error("handler ran for an unacceptable request")
				}
			}
		})
	}
}

func TestRoute_Metrics(t *testing.T) {
	const route = "/v1/metrics-test/:id"
	s, router := newTestService(t)
	called := false
	s.get(router, route, okHandler(&called))

	requests := metrics.InvestigationAPIRequests.WithLabelValues(route, "401")
	before := counterValue(t, requests)
	durations := metrics.InvestigationAPIRequestDuration.WithLabelValues(route)
	durationsBefore := histogramCount(t, durations)

	doGet(t, router, "/v1/metrics-test/42", nil)

	if got := counterValue(t, requests) - before; got != 1 {
		t.Errorf("requests counted under %s = %v, want 1", route, got)
	}
	concrete := metrics.InvestigationAPIRequests.WithLabelValues("/v1/metrics-test/42", "401")
	if got := counterValue(t, concrete); got != 0 {
		t.Errorf("requests counted under the concrete path = %v, want 0", got)
	}
	if got := histogramCount(t, durations) - durationsBefore; got != 1 {
		t.Errorf("durations observed under %s = %d, want 1", route, got)
	}
}

func TestWithMetrics_DefaultsToOK(t *testing.T) {
	const route = "/v1/metrics-default-test"
	silent := func(http.ResponseWriter, *http.Request, httprouter.Params) {}
	requests := metrics.InvestigationAPIRequests.WithLabelValues(route, "200")
	before := counterValue(t, requests)

	serve(t, withMetrics(route, silent), nil)

	if got := counterValue(t, requests) - before; got != 1 {
		t.Errorf("requests counted with status 200 = %v, want 1", got)
	}
}

func TestWithMetrics_RecordsMetricsOnPanic(t *testing.T) {
	const route = "/v1/metrics-panic-test/:case"
	cases := []struct {
		name        string
		writeStatus int
		wantStatus  string
	}{
		{
			name:       "before response status",
			wantStatus: "500",
		},
		{
			name:        "after response status",
			writeStatus: http.StatusAccepted,
			wantStatus:  "202",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requests := metrics.InvestigationAPIRequests.WithLabelValues(route, tc.wantStatus)
			requestsBefore := counterValue(t, requests)
			durations := metrics.InvestigationAPIRequestDuration.WithLabelValues(route)
			durationsBefore := histogramCount(t, durations)

			var unexpectedOK prometheus.Counter
			if tc.writeStatus == 0 {
				unexpectedOK = metrics.InvestigationAPIRequests.WithLabelValues(route, "200")
			}
			unexpectedOKBefore := 0.0
			if unexpectedOK != nil {
				unexpectedOKBefore = counterValue(t, unexpectedOK)
			}

			const panicValue = "handler panic"
			handler := func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
				if tc.writeStatus != 0 {
					w.WriteHeader(tc.writeStatus)
				}
				panic(panicValue)
			}

			recovered, response := invokeAndRecover(withMetrics(route, handler))
			if recovered != panicValue {
				t.Fatalf("recovered panic = %v, want %q", recovered, panicValue)
			}
			if tc.writeStatus != 0 && response.Code != tc.writeStatus {
				t.Errorf("response status = %d, want %d", response.Code, tc.writeStatus)
			}

			if got := counterValue(t, requests) - requestsBefore; got != 1 {
				t.Errorf("request counter increment = %v, want 1", got)
			}
			if got := histogramCount(t, durations) - durationsBefore; got != 1 {
				t.Errorf("duration observations = %d, want 1", got)
			}
			if unexpectedOK != nil {
				if got := counterValue(t, unexpectedOK) - unexpectedOKBefore; got != 0 {
					t.Errorf("panic before writing a status was counted as HTTP 200: increment = %v", got)
				}
			}
		})
	}
}

func TestRoute_TokenCheckedBeforeDatabase(t *testing.T) {
	s, router := newTestService(t) // no pool
	called := false
	s.get(router, "/v1/test", okHandler(&called))

	rec := doGet(t, router, "/v1/test", map[string]string{"Accept": "text/html"})
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("without a token: status = %d, want %d: the token check must run before the database and Accept checks", rec.Code, http.StatusUnauthorized)
	}

	// With a valid token the request gets past authenticate and stops at the
	// database check, which proves the token check accepted it.
	rec = doGet(t, router, "/v1/test", map[string]string{
		"Accept":        "text/html",
		"Authorization": "Bearer " + testToken,
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("with a valid token: status = %d, want %d: the database check must run after the token check", rec.Code, http.StatusServiceUnavailable)
	}
	if called {
		t.Error("handler ran with no database")
	}
}
