package utils

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestSanitizeServerURL(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "strips query string",
			input:    "https://api.example.com/api/where/metrics.json?key=SECRET",
			expected: "https://api.example.com/api/where/metrics.json",
		},
		{
			name:     "strips userinfo",
			input:    "https://user:pass@rt.example.com/vehiclePositions.pb?token=SECRET",
			expected: "https://rt.example.com/vehiclePositions.pb",
		},
		{
			name:     "lowercases scheme and host but not path",
			input:    "HTTPS://user:pw@API.Example.COM/Where/API?key=x",
			expected: "https://api.example.com/Where/API",
		},
		{
			name:     "keeps path",
			input:    "https://rt.example.com/feed/positions.pb",
			expected: "https://rt.example.com/feed/positions.pb",
		},
		{
			name:     "preserves port",
			input:    "https://rt.example.com:8080/path?key=x",
			expected: "https://rt.example.com:8080/path",
		},
		{
			name:     "preserves http scheme",
			input:    "http://example.com/foo",
			expected: "http://example.com/foo",
		},
		{
			name:     "adds scheme when missing",
			input:    "example.com:8080/path",
			expected: "https://example.com:8080/path",
		},
		{
			name:     "protocol-relative",
			input:    "//example.com/path",
			expected: "https://example.com/path",
		},
		{
			name:     "empty input",
			input:    "",
			expected: "",
		},
		{
			name:     "whitespace input",
			input:    "   ",
			expected: "",
		},
		{
			name:     "malformed input",
			input:    "Value of VehiclePositionUrl",
			expected: "",
		},
		{
			name:     "invalid characters",
			input:    "https://example .com/feed",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SanitizeServerURL(tt.input); got != tt.expected {
				t.Fatalf("SanitizeServerURL(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestSanitizeErrorURL(t *testing.T) {
	rawURL := "https://user:password@example.com/feed?api_key=super-secret"
	err := errors.New("Get \"" + rawURL + "\": dial tcp: connection refused")
	got := SanitizeErrorURL(err, rawURL)
	if got == nil {
		t.Fatal("expected sanitized error")
	}
	if strings.Contains(got.Error(), "password") || strings.Contains(got.Error(), "super-secret") || strings.Contains(got.Error(), "user:") {
		t.Fatalf("sanitized error leaked URL credentials: %v", got)
	}
	if !strings.Contains(got.Error(), "https://example.com/feed") {
		t.Fatalf("sanitized error should retain safe endpoint: %v", got)
	}

	apiKeyError := errors.New("request failed: https://example.com/api?key=separate-api-key")
	got = SanitizeErrorURL(apiKeyError, "https://example.com", "separate-api-key")
	if strings.Contains(got.Error(), "separate-api-key") {
		t.Fatalf("sanitized error leaked separately configured API key: %v", got)
	}
}

func TestSanitizeErrorURLRedactsHTTPErrorURLAfterUserinfoMasking(t *testing.T) {
	err := errors.New(`Get "http://url-user:***@127.0.0.1:8080/config.json?api_key=query-secret": dial tcp: connection refused`)
	got := SanitizeErrorURL(err, "http://url-user:url-password@127.0.0.1:8080/config.json?api_key=query-secret")
	if got == nil {
		t.Fatal("expected sanitized error")
	}
	for _, secret := range []string{"url-user", "query-secret", "api_key="} {
		if strings.Contains(got.Error(), secret) {
			t.Errorf("sanitized error leaked %q: %v", secret, got)
		}
	}
	if !strings.Contains(got.Error(), "http://127.0.0.1:8080/config.json") {
		t.Errorf("sanitized error should retain the safe endpoint: %v", got)
	}
}

func TestSanitizeErrorURLReplacesConfiguredURLBeforeScanningEmbeddedURLs(t *testing.T) {
	const (
		username    = "apostrophe-user"
		password    = "apostrophe-password"
		querySecret = "apostrophe-query-secret"
	)

	rawURL := "https://" + username + ":" + password +
		"@feed.example.com/static.zip?label=O'Reilly&api_key=" + querySecret

	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse configured URL: %v", err)
	}

	maskedAsteriskURL := *parsed
	maskedAsteriskURL.User = url.UserPassword(username, "***")

	safeURL := "https://feed.example.com/static.zip"

	tests := []struct {
		name string
		url  string
	}{
		{name: "configured URL", url: rawURL},
		{name: "URL redacted password", url: parsed.Redacted()},
		{name: "asterisk-masked password", url: maskedAsteriskURL.String()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := errors.New(`GET "` + tt.url + `": synthetic fetch failure`)
			got := SanitizeErrorURL(err, rawURL)

			if got == nil {
				t.Fatal("expected sanitized error")
			}

			for _, secret := range []string{
				username,
				password,
				querySecret,
				"api_key=",
			} {
				if strings.Contains(got.Error(), secret) {
					t.Errorf("sanitized error leaked %q: %v", secret, got)
				}
			}

			if !strings.Contains(got.Error(), safeURL) {
				t.Errorf("safe endpoint %q missing: %v", safeURL, got)
			}
		})
	}
}

func TestSanitizeErrorURLRedactsAppendedQueryAndRedirectApostrophe(t *testing.T) {
	const (
		configuredSecret = "configured-query-secret"
		appendedSecret   = "server-appended-secret"
		redirectSecret   = "redirect-query-secret"
	)

	configuredURL := "https://configured.example/feed.zip?api_key=" + configuredSecret

	tests := []struct {
		name     string
		errorURL string
		safeURL  string
		secrets  []string
	}{
		{
			name: "server-appended query parameters",
			errorURL: configuredURL +
				"&server_key=" + appendedSecret,
			safeURL: "https://configured.example/feed.zip",
			secrets: []string{configuredSecret, appendedSecret, "server_key="},
		},
		{
			name: "redirect URL with apostrophe",
			errorURL: "https://redirect.example/feed?label=O'Reilly&api_key=" +
				redirectSecret,
			safeURL: "https://redirect.example/feed",
			secrets: []string{configuredSecret, redirectSecret, "api_key="},
		},
		{
			name: "configured URL is a prefix of a longer query value",
			errorURL: "https://configured.example/feed.zip?api_key=" +
				configuredSecret + "-v2&server_key=" + appendedSecret,
			safeURL: "https://configured.example/feed.zip",
			secrets: []string{configuredSecret, appendedSecret, "server_key="},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := errors.New(`GET "` + tt.errorURL + `": synthetic redirect failure`)
			got := SanitizeErrorURL(err, configuredURL)

			if got == nil {
				t.Fatal("expected sanitized error")
			}

			for _, secret := range tt.secrets {
				if strings.Contains(got.Error(), secret) {
					t.Errorf("sanitized error leaked %q: %v", secret, got)
				}
			}

			if !strings.Contains(got.Error(), tt.safeURL) {
				t.Errorf("safe endpoint %q missing: %v", tt.safeURL, got)
			}
		})
	}
}

func TestClientWithoutQueryReferer(t *testing.T) {
	const apiKey = "SUPERSECRETOBAKEY"

	t.Run("nil client stays nil", func(t *testing.T) {
		if ClientWithoutQueryReferer(nil) != nil {
			t.Fatal("nil client was wrapped")
		}
	})

	t.Run("does not modify the original client", func(t *testing.T) {
		original := &http.Client{}
		wrapped := ClientWithoutQueryReferer(original)
		if original.CheckRedirect != nil {
			t.Fatal("original client CheckRedirect was set")
		}
		if wrapped.CheckRedirect == nil {
			t.Fatal("wrapped client has no CheckRedirect")
		}
	})

	t.Run("cross-origin redirect drops the query", func(t *testing.T) {
		var gotReferer, gotRawQuery string
		destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotReferer = r.Referer()
			gotRawQuery = r.URL.RawQuery
			w.WriteHeader(http.StatusNoContent)
		}))
		defer destination.Close()

		var sourceSawKey bool
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sourceSawKey = r.URL.Query().Get("key") == apiKey
			http.Redirect(w, r, destination.URL+"/api/where/metrics.json", http.StatusFound)
		}))
		defer source.Close()

		client := ClientWithoutQueryReferer(&http.Client{})
		resp, err := client.Get(source.URL + "/api/where/metrics.json?key=" + url.QueryEscape(apiKey))
		if err != nil {
			t.Fatalf("redirected request: %v", err)
		}
		resp.Body.Close()
		if !sourceSawKey {
			t.Fatal("first request did not receive the API key")
		}
		if strings.Contains(gotReferer, apiKey) || strings.Contains(gotReferer, "key=") {
			t.Fatalf("cross-origin Referer %q contains the API key", gotReferer)
		}
		if strings.Contains(gotRawQuery, apiKey) || strings.Contains(gotRawQuery, "key=") {
			t.Fatalf("cross-origin URL query %q contains the API key", gotRawQuery)
		}
		if !strings.Contains(gotReferer, "/api/where/metrics.json") {
			t.Fatalf("cross-origin Referer %q lost the request path", gotReferer)
		}
	})

	t.Run("same-origin redirect keeps the key on the next URL", func(t *testing.T) {
		var gotReferer, gotKey string
		mux := http.NewServeMux()
		mux.HandleFunc("/next", func(w http.ResponseWriter, r *http.Request) {
			gotReferer = r.Referer()
			gotKey = r.URL.Query().Get("key")
			w.WriteHeader(http.StatusNoContent)
		})
		mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
			target := "/next?key=" + url.QueryEscape(apiKey)
			http.Redirect(w, r, target, http.StatusFound)
		})
		server := httptest.NewServer(mux)
		defer server.Close()

		client := ClientWithoutQueryReferer(&http.Client{})
		resp, err := client.Get(server.URL + "/start?key=" + url.QueryEscape(apiKey))
		if err != nil {
			t.Fatalf("redirected request: %v", err)
		}
		resp.Body.Close()
		if gotKey != apiKey {
			t.Fatalf("same-origin URL key = %q, want the API key kept", gotKey)
		}
		if strings.Contains(gotReferer, apiKey) || strings.Contains(gotReferer, "key=") {
			t.Fatalf("same-origin Referer %q contains the API key", gotReferer)
		}
	})

	t.Run("redirect loop is stopped", func(t *testing.T) {
		loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/loop", http.StatusFound)
		}))
		defer loop.Close()

		client := ClientWithoutQueryReferer(&http.Client{})
		_, err := client.Get(loop.URL + "/loop")
		if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
			t.Fatalf("redirect loop error = %v, want the redirect limit", err)
		}
	})
}
