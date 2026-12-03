package utils

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// embeddedHTTPURLPattern finds HTTP(S) URLs inside error strings, including the
// URL formatting used by net/http when it masks URL passwords.
var embeddedHTTPURLPattern = regexp.MustCompile(`(?i)https?://[^\s"<>]+`)

// MakeMap creates and returns a map[string]string containing a single key-value pair.
func MakeMap(key, value string) map[string]string {
	return map[string]string{key: value}
}

// SanitizeErrorURL removes a configured URL from an error message before the
// error is returned, logged, or sent to an external error reporter. The original
// error is deliberately not wrapped: its chain may contain a url.Error whose
// URL field still includes credentials.
func SanitizeErrorURL(err error, rawURL string, secrets ...string) error {
	if err == nil {
		return nil
	}
	safeURL := SanitizeServerURL(rawURL)
	message := err.Error()
	replaceConfiguredURL := func(configuredURL string) {
		if configuredURL == "" {
			return
		}

		// Match only a complete configured URL token. Consume server-appended
		// query parameters, but require a URL boundary so a longer URL sharing
		// the configured URL as a prefix is left for embedded URL sanitization.
		pattern := regexp.MustCompile(
			regexp.QuoteMeta(configuredURL) + `(?:&[^\s"<>]*)?([\s"<>]|$)`,
		)

		message = pattern.ReplaceAllStringFunc(message, func(match string) string {
			submatch := pattern.FindStringSubmatch(match)
			return safeURL + submatch[1]
		})
	}

	if rawURL != "" {
		// Replace configured URL representations before scanning other URLs.
		replaceConfiguredURL(rawURL)

		if parsed, parseErr := url.Parse(rawURL); parseErr == nil {
			replaceConfiguredURL(parsed.String())
			replaceConfiguredURL(parsed.Redacted())

			if parsed.User != nil {
				if _, hasPassword := parsed.User.Password(); hasPassword {
					masked := *parsed
					masked.User = url.UserPassword(parsed.User.Username(), "***")
					replaceConfiguredURL(masked.String())
				}
			}
		}
	}
	message = embeddedHTTPURLPattern.ReplaceAllStringFunc(message, func(candidate string) string {
		safe := SanitizeServerURL(candidate)
		if safe == "" {
			return "[REDACTED URL]"
		}
		return safe
	})
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		message = strings.ReplaceAll(message, secret, "[REDACTED]")
		message = strings.ReplaceAll(message, url.QueryEscape(secret), "[REDACTED]")
	}
	return errors.New(message)
}

// SanitizeServerURL reduces a URL to its scheme, host, and path, stripping any
// query string and userinfo. This is used for Prometheus label values so that
// credentials embedded in URLs (e.g. ?api_key=SECRET or user:pass@host) are
// never exposed through metrics, while still distinguishing different API
// endpoints by their path. The host is lowercased, because host names are
// case-insensitive and one server must not appear under two label values or
// identities; the path keeps its case, because paths are case-sensitive. It
// returns an empty string if the input cannot be parsed.
func SanitizeServerURL(rawURL string) string {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return ""
	}

	var (
		parsed *url.URL
		err    error
	)
	switch {
	case strings.Contains(raw, "://"):
		parsed, err = url.Parse(raw)
	case strings.HasPrefix(raw, "//"):
		// Protocol-relative URL, e.g. //example.com
		parsed, err = url.Parse("https:" + raw)
	default:
		// No scheme; assume HTTPS, e.g. example.com:8080/path
		parsed, err = url.Parse("https://" + raw)
	}
	if err != nil {
		return ""
	}

	if parsed.Host == "" {
		return ""
	}

	return parsed.Scheme + "://" + strings.ToLower(parsed.Host) + parsed.Path
}

// maxQueryRefererRedirects is net/http's default redirect limit. A client with
// its own CheckRedirect no longer applies that default, so
// ClientWithoutQueryReferer enforces it when the original client did not.
const maxQueryRefererRedirects = 10

// ClientWithoutQueryReferer returns a copy of client that does not forward
// the previous request's query string in Referer. OBA metrics requests put
// the API key in the query, and net/http otherwise sets Referer to the full
// previous URL on every hop, including a redirect onto another host. The
// redirect is still followed, and the key stays on the first request. Userinfo
// and the fragment are removed with the query. client itself is not modified.
// A nil client is returned unchanged.
func ClientWithoutQueryReferer(client *http.Client) *http.Client {
	if client == nil {
		return nil
	}
	copied := *client
	previous := client.CheckRedirect
	copied.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if previous != nil {
			if err := previous(req, via); err != nil {
				return err
			}
		} else if len(via) >= maxQueryRefererRedirects {
			return fmt.Errorf("stopped after %d redirects", maxQueryRefererRedirects)
		}
		redactQueryReferer(req)
		return nil
	}
	return &copied
}

// redactQueryReferer removes the query, fragment, and userinfo from the
// Referer net/http has already set from the previous request URL. An
// unparsable Referer is dropped so a credential is not forwarded just
// because it could not be parsed.
func redactQueryReferer(req *http.Request) {
	if req == nil {
		return
	}
	ref := req.Referer()
	if ref == "" {
		return
	}
	parsed, err := url.Parse(ref)
	if err != nil || parsed.Host == "" {
		req.Header.Del("Referer")
		return
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	req.Header.Set("Referer", parsed.String())
}
