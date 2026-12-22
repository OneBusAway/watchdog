package metrics

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestOBAMetricsValidateAgencyCoverage(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		wantErr string
	}{
		{
			name:    "explicit empty agency list is valid",
			payload: `{"code":200,"data":{"entry":{"agencyIDs":[]}}}`,
		},
		{
			name:    "populated agency list is valid",
			payload: `{"code":200,"data":{"entry":{"agencyIDs":["agency-a"]}}}`,
		},
		{
			name:    "missing agency list",
			payload: `{"code":200,"data":{"entry":{}}}`,
			wantErr: "missing data.entry.agencyIDs",
		},
		{
			name:    "null agency list",
			payload: `{"code":200,"data":{"entry":{"agencyIDs":null}}}`,
			wantErr: "missing data.entry.agencyIDs",
		},
		{
			name:    "missing entry",
			payload: `{"code":200,"data":{}}`,
			wantErr: "missing data.entry.agencyIDs",
		},
		{
			name:    "missing data",
			payload: `{"code":200}`,
			wantErr: "missing data.entry.agencyIDs",
		},
		{
			name:    "non-success application code",
			payload: `{"code":500,"data":{"entry":{"agencyIDs":[]}}}`,
			wantErr: "unexpected OBA metrics response code: 500",
		},
		{
			name:    "null response",
			payload: `null`,
			wantErr: "unexpected OBA metrics response code: 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var response OBAMetrics
			if err := json.Unmarshal([]byte(tt.payload), &response); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}

			err := response.ValidateAgencyCoverage()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateAgencyCoverage() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ValidateAgencyCoverage() error = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}

	var nilResponse *OBAMetrics
	if err := nilResponse.ValidateAgencyCoverage(); err == nil || !strings.Contains(err.Error(), "response is nil") {
		t.Fatalf("nil response validation error = %v, want nil-response error", err)
	}
}
