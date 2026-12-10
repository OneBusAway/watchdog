package metrics

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// MaxOBAMetricsResponseSize bounds the response-body bytes consumed from an
// OBA /api/where/metrics.json endpoint, after net/http's transparent content
// decompression. Metrics responses include per-agency
// maps and unmatched trip/stop identifier lists, so this limit is larger than
// the remote-configuration limit while still bounding concurrent collection
// memory use. Revisit it against representative production payloads if needed.
const MaxOBAMetricsResponseSize int64 = 16 << 20 // 16 MiB

// DecodeOBAMetricsResponse reads and decodes one complete OBA metrics response.
// It enforces the response-size limit even when Content-Length is unknown or
// the HTTP transport transparently decompresses the response body. The caller
// remains responsible for closing resp.Body.
func DecodeOBAMetricsResponse(resp *http.Response) (OBAMetrics, error) {
	return decodeOBAMetricsResponse(resp, MaxOBAMetricsResponseSize)
}

// decodeOBAMetricsResponse is parameterized by maxSize so its boundary
// behavior can be tested without allocating a production-sized body.
func decodeOBAMetricsResponse(resp *http.Response, maxSize int64) (OBAMetrics, error) {
	if resp == nil {
		return OBAMetrics{}, fmt.Errorf("OBA metrics response is nil")
	}
	if resp.Body == nil {
		return OBAMetrics{}, fmt.Errorf("OBA metrics response body is nil")
	}
	if maxSize < 0 {
		return OBAMetrics{}, fmt.Errorf("OBA metrics response maximum size must not be negative")
	}
	if resp.ContentLength > maxSize {
		return OBAMetrics{}, fmt.Errorf("OBA metrics response exceeds maximum size of %d bytes", maxSize)
	}

	// Read one extra byte so an exact-limit response is accepted while an
	// unknown-length or chunked response that crosses the limit is rejected.
	// Reading the complete bounded body also prevents decoding a valid JSON
	// prefix while silently ignoring oversized trailing content.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
	if err != nil {
		return OBAMetrics{}, fmt.Errorf("read OBA metrics response: %w", err)
	}
	if int64(len(body)) > maxSize {
		return OBAMetrics{}, fmt.Errorf("OBA metrics response exceeds maximum size of %d bytes", maxSize)
	}

	var decoded OBAMetrics
	if err := json.Unmarshal(body, &decoded); err != nil {
		return OBAMetrics{}, fmt.Errorf("decode OBA metrics response: %w", err)
	}
	return decoded, nil
}
