package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// emptyReferences is the references block every OBA response carries.
var emptyReferences = map[string]any{
	"agencies": []any{}, "routes": []any{}, "situations": []any{},
	"stopTimes": []any{}, "stops": []any{}, "trips": []any{},
}

func obaEnvelope(now time.Time, data any) map[string]any {
	return map[string]any{
		"code": 200, "currentTime": now.UnixMilli(), "text": "OK", "version": 2, "data": data,
	}
}

// serveOBA fakes the parts of the OBA REST API that feed consumers call:
// current-time, metrics, vehicles-for-agency and v2 metadata.
// It returns what serveResource returns.
func (sim *Simulator) serveOBA(w http.ResponseWriter, r *http.Request, s *Scenario, phase *Phase, gen int, p string, now time.Time) error {
	if written, err := applyFault(r.Context(), w, phase.Faults.OBA); written {
		return err
	}
	var body any
	switch {
	case p == "/api/where/current-time.json":
		body = obaEnvelope(now, map[string]any{
			"entry":      map[string]any{"readableTime": now.UTC().Format(time.RFC3339), "time": now.UnixMilli()},
			"references": emptyReferences,
		})
	case p == "/api/where/metrics.json":
		body = metricsResponse(s, phase, now)
	case strings.HasPrefix(p, "/api/where/vehicles-for-agency/"):
		body = obaEnvelope(now, map[string]any{
			"limitExceeded": false,
			"list":          vehicleStatusList(s, phase, now),
			"references":    emptyReferences,
		})
	case p == "/api/v2/metadata.json":
		// The hash of the static bundle the phase serves, so a consumer
		// that compares it with its own copy notices a change on its next
		// collection, as it would with a backend that loaded a new bundle.
		zip, err := sim.staticZip(s, phase, gen)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return err
		}
		sum := sha256.Sum256(zip)
		body = map[string]any{"staticGtfsHash": hex.EncodeToString(sum[:])}
	default:
		http.NotFound(w, r)
		return nil
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return err
	}
	writeBody(w, phase.Faults.OBA, "application/json", buf.Bytes())
	return nil
}

// metricsResponse builds /api/where/metrics.json from the scenario and the
// phase's unmatched stops and trips.
func metricsResponse(s *Scenario, p *Phase, now time.Time) map[string]any {
	if !p.OBA.agencyListed() {
		return obaEnvelope(now, map[string]any{
			"entry": map[string]any{
				"agenciesWithCoverageCount":   0,
				"agencyIDs":                   []string{},
				"realtimeRecordsTotal":        map[string]int{},
				"realtimeTripCountsMatched":   map[string]int{},
				"realtimeTripCountsUnmatched": map[string]int{},
				"realtimeTripIDsUnmatched":    map[string][]string{},
				"scheduledTripsCount":         map[string]int{},
				"stopIDsMatchedCount":         map[string]int{},
				"stopIDsUnmatched":            map[string][]string{},
				"stopIDsUnmatchedCount":       map[string]int{},
				"timeSinceLastRealtimeUpdate": map[string]int{},
			},
			"references": emptyReferences,
		})
	}
	a := s.Agency.ID
	vehicles := currentVehicles(s, p)
	unmatchedTrips := uniq(p.OBA.UnmatchedTrips)
	unmatchedStops := uniq(p.OBA.UnmatchedStops)
	matched := len(vehicles) - len(unmatchedTrips)
	if matched < 0 {
		matched = 0
	}
	matchedStops := len(s.Stops)
	for _, id := range unmatchedStops {
		for _, st := range s.Stops {
			if st.ID == id {
				matchedStops--
			}
		}
	}
	return obaEnvelope(now, map[string]any{
		"entry": map[string]any{
			"agenciesWithCoverageCount":   1,
			"agencyIDs":                   []string{a},
			"realtimeRecordsTotal":        map[string]int{a: len(vehicles)},
			"realtimeTripCountsMatched":   map[string]int{a: matched},
			"realtimeTripCountsUnmatched": map[string]int{a: len(unmatchedTrips)},
			"realtimeTripIDsUnmatched":    map[string][]string{a: unmatchedTrips},
			"scheduledTripsCount":         map[string]int{a: len(s.Trips)},
			"stopIDsMatchedCount":         map[string]int{a: matchedStops},
			"stopIDsUnmatched":            map[string][]string{a: unmatchedStops},
			"stopIDsUnmatchedCount":       map[string]int{a: len(unmatchedStops)},
			"timeSinceLastRealtimeUpdate": map[string]int{a: 0},
		},
		"references": emptyReferences,
	})
}

func vehicleStatusList(s *Scenario, p *Phase, now time.Time) []map[string]any {
	list := []map[string]any{}
	for _, v := range currentVehicles(s, p) {
		item := map[string]any{
			"vehicleId":              s.Agency.ID + "_" + v.ID,
			"tripId":                 s.Agency.ID + "_" + v.Trip,
			"lastUpdateTime":         now.UnixMilli(),
			"lastLocationUpdateTime": now.UnixMilli(),
			"status":                 "SCHEDULED",
			"phase":                  "in_progress",
		}
		if v.state.NoPosition == nil || !*v.state.NoPosition {
			item["location"] = map[string]float64{"lat": *v.state.Lat, "lon": *v.state.Lon}
		}
		list = append(list, item)
	}
	return list
}

func uniq(in []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
