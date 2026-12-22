package metrics

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type observedMetricsBody struct {
	reader    io.Reader
	bytesRead int
	closed    bool
}

func (b *observedMetricsBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.bytesRead += n
	return n, err
}

func (b *observedMetricsBody) Close() error {
	b.closed = true
	return nil
}

type metricsErrorReader struct{}

func (metricsErrorReader) Read([]byte) (int, error) {
	return 0, errors.New("read failed")
}

func metricsHTTPResponse(body io.ReadCloser, contentLength int64) *http.Response {
	return &http.Response{Body: body, ContentLength: contentLength}
}

func TestDecodeOBAMetricsResponseEnforcesBodyLimit(t *testing.T) {
	const maxSize = int64(16)
	validJSON := `{"code":200}`
	if int64(len(validJSON)) > maxSize {
		t.Fatal("test JSON exceeds test limit")
	}

	tests := []struct {
		name          string
		body          string
		contentLength int64
		wantErr       bool
		wantRead      int
	}{
		{
			name:          "below limit",
			body:          validJSON,
			contentLength: int64(len(validJSON)),
			wantRead:      len(validJSON),
		},
		{
			name:          "exactly at limit",
			body:          validJSON + strings.Repeat(" ", int(maxSize)-len(validJSON)),
			contentLength: maxSize,
			wantRead:      int(maxSize),
		},
		{
			name:          "one byte above limit with unknown content length",
			body:          validJSON + strings.Repeat(" ", int(maxSize)-len(validJSON)+1),
			contentLength: -1,
			wantErr:       true,
			wantRead:      int(maxSize + 1),
		},
		{
			name:          "actual body exceeds declared content length",
			body:          validJSON + strings.Repeat(" ", int(maxSize)-len(validJSON)+1),
			contentLength: maxSize,
			wantErr:       true,
			wantRead:      int(maxSize + 1),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := &observedMetricsBody{reader: strings.NewReader(tt.body)}
			decoded, err := decodeOBAMetricsResponse(metricsHTTPResponse(body, tt.contentLength), maxSize)
			if (err != nil) != tt.wantErr {
				t.Fatalf("decodeOBAMetricsResponse() error = %v, wantErr %v", err, tt.wantErr)
			}
			if body.bytesRead != tt.wantRead {
				t.Errorf("read %d bytes, want %d", body.bytesRead, tt.wantRead)
			}
			if body.bytesRead > int(maxSize+1) {
				t.Errorf("read %d bytes, exceeded limit+1 (%d)", body.bytesRead, maxSize+1)
			}
			if !tt.wantErr && decoded.Code != http.StatusOK {
				t.Errorf("decoded code = %d, want %d", decoded.Code, http.StatusOK)
			}
		})
	}
}

func TestDecodeOBAMetricsResponseRejectsDeclaredOversizeWithoutReading(t *testing.T) {
	body := &observedMetricsBody{reader: strings.NewReader(`{"code":200}`)}
	_, err := decodeOBAMetricsResponse(metricsHTTPResponse(body, 9), 8)
	if err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
		t.Fatalf("error = %v, want response-size error", err)
	}
	if body.bytesRead != 0 {
		t.Errorf("read %d bytes from a declared oversized response, want 0", body.bytesRead)
	}
}

func TestDecodeOBAMetricsResponsePropagatesReadError(t *testing.T) {
	body := &observedMetricsBody{reader: metricsErrorReader{}}
	_, err := decodeOBAMetricsResponse(metricsHTTPResponse(body, -1), 8)
	if err == nil || !strings.Contains(err.Error(), "read OBA metrics response") {
		t.Fatalf("error = %v, want response read error", err)
	}
}

func TestDecodeOBAMetricsResponseRejectsTrailingJSON(t *testing.T) {
	body := &observedMetricsBody{reader: strings.NewReader(`{"code":200}{"code":200}`)}
	_, err := decodeOBAMetricsResponse(metricsHTTPResponse(body, -1), 64)
	if err == nil || !strings.Contains(err.Error(), "decode OBA metrics response") {
		t.Fatalf("error = %v, want complete-document decode error", err)
	}
}

func TestDecodeOBAMetricsResponseRejectsNilResponse(t *testing.T) {
	if _, err := DecodeOBAMetricsResponse(nil); err == nil {
		t.Fatal("expected nil response error")
	}
}
