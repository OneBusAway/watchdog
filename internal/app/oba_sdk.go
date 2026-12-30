package app

import (
	"net/http"
	"strings"
	"sync"

	onebusaway "github.com/OneBusAway/go-sdk"
	"github.com/OneBusAway/go-sdk/option"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// obaSDKKey uniquely identifies an OBA server by its base URL and API key.
// Two servers that share a base URL but use different keys must get separate
// clients, otherwise one server's key would be sent on the other's requests.
type obaSDKKey struct {
	baseURL string
	apiKey  string
}

// ObaSDKClientCache builds and reuses one OneBusAway SDK client per
// (base URL, API key) pair.
//
// A *onebusaway.Client allocates its own http.Transport and connection pool.
// Constructing one on every collection tick would discard pooled connections
// and force repeated TCP/TLS handshakes. Reusing a single client per server
// keeps connections warm across polls (IdleConnTimeout 90s > 30s tick).
//
// Clients are created with option.WithMaxRetries(0) so cycle-scoped requests
// do not retry on failure or timeout. The OBA SDK retries twice by default,
// which would cause a single hanging endpoint to spend roughly three request
// timeouts against the cycle deadline.
//
// Clients are created with the injected pooled *http.Client via
// option.WithHTTPClient, so SDK requests:
//   - reuse connections alongside watchdog's own traffic,
//   - inherit the pooled client's timeouts,
//   - are captured by http_outgoing_request_duration_seconds
//     (latencyTrackingRoundTripper).
type ObaSDKClientCache struct {
	client  *http.Client
	mu      sync.Mutex
	clients map[obaSDKKey]*onebusaway.Client
}

// NewObaSDKClientCache returns a cache that builds clients on top of the given
// pooled HTTP client.
func NewObaSDKClientCache(client *http.Client) *ObaSDKClientCache {
	return &ObaSDKClientCache{
		client:  client,
		clients: make(map[obaSDKKey]*onebusaway.Client),
	}
}

// For returns the SDK client for the given server, creating and caching it on
// first use. Safe for concurrent use.
func (c *ObaSDKClientCache) For(server models.ObaServer) *onebusaway.Client {
	key := obaSDKKey{baseURL: server.ObaBaseURL, apiKey: server.ObaApiKey}

	c.mu.Lock()
	defer c.mu.Unlock()

	if client, ok := c.clients[key]; ok {
		return client
	}

	opts := []option.RequestOption{
		option.WithAPIKey(server.ObaApiKey),
		option.WithBaseURL(sdkBaseURL(server.ObaBaseURL)),
		option.WithMaxRetries(0),
	}
	if c.client != nil {
		opts = append(opts, option.WithHTTPClient(utils.ClientWithoutQueryReferer(c.client)))
	}

	client := onebusaway.NewClient(opts...)
	c.clients[key] = client
	return client
}

// sdkBaseURL returns base with its path ending in a slash. The SDK resolves
// request paths as relative links, which would otherwise drop the last segment
// of the base path. Only the SDK gets this form: the configured value is part of
// the server key and the server_url label.
func sdkBaseURL(base string) string {
	end := strings.IndexAny(base, "?#")
	if end == -1 {
		end = len(base)
	}
	if strings.HasSuffix(base[:end], "/") {
		return base
	}
	return base[:end] + "/" + base[end:]
}
