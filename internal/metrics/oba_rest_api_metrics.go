package metrics

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/report"
	"watchdog.onebusaway.org/internal/utils"
)

// metricsEndpoint is the OBA API metrics endpoint probed by fetchObaAPIMetrics.
const metricsEndpoint = "/api/where/metrics.json"

const maxAcceptedRealtimeAgeSeconds = 365 * 24 * 60 * 60

type OBAMetrics struct {
	Code        int    `json:"code"`
	CurrentTime int64  `json:"currentTime"`
	Text        string `json:"text"`
	Version     int    `json:"version"`
	Data        struct {
		Entry struct {
			AgenciesWithCoverageCount   int            `json:"agenciesWithCoverageCount"`
			AgencyIDs                   []string       `json:"agencyIDs"`
			RealtimeRecordsTotal        map[string]int `json:"realtimeRecordsTotal"`
			RealtimeTripCountsMatched   map[string]int `json:"realtimeTripCountsMatched"`
			RealtimeTripCountsUnmatched map[string]int `json:"realtimeTripCountsUnmatched"`
			// RealtimeTripIDsUnmatched is recorded as unmatched-trip episodes in
			// investigation history (internal/history), not as Prometheus labels.
			RealtimeTripIDsUnmatched    map[string][]string `json:"realtimeTripIDsUnmatched"`
			ScheduledTripsCount         map[string]int      `json:"scheduledTripsCount"`
			StopIDsMatchedCount         map[string]int      `json:"stopIDsMatchedCount"`
			StopIDsUnmatched            map[string][]string `json:"stopIDsUnmatched"`
			StopIDsUnmatchedCount       map[string]int      `json:"stopIDsUnmatchedCount"`
			TimeSinceLastRealtimeUpdate map[string]int      `json:"timeSinceLastRealtimeUpdate"`
		} `json:"entry"`
	} `json:"data"`
}

// ValidateAgencyCoverage checks the parts of an OBA metrics response that
// must be present before its agency list can be used to retire agency state.
// A non-nil empty AgencyIDs slice is valid; nil means the field was omitted or
// explicitly set to null and must not be interpreted as an empty agency set.
func (m *OBAMetrics) ValidateAgencyCoverage() error {
	if m == nil {
		return fmt.Errorf("OBA metrics response is nil")
	}
	if m.Code != http.StatusOK {
		return fmt.Errorf("unexpected OBA metrics response code: %d", m.Code)
	}
	if m.Data.Entry.AgencyIDs == nil {
		return fmt.Errorf("OBA metrics response is missing data.entry.agencyIDs")
	}
	return nil
}

// fetchObaAPIMetrics retrieves and records metrics from the OneBusAway metrics
// API for a given agency on a given server and updates corresponding
// Prometheus metrics.
//
// It populates per-agency Prometheus metrics (real-time and scheduled trip
// counts, stop match ratios, time-since-update, etc.) from a metrics
// response it either fetches itself via HTTP GET or receives already
// decoded via prefetchedMetrics.
//
// Unmatched stop IDs are resolved against the shared merged GTFS bundle. Each
// ID resolves to at most one stop because the merge keeps the first occurrence
// of duplicate stop IDs.
//
// Unmatched stop IDs are resolved against the stored static snapshot. Each
// ID resolves to at most one stop because the merge keeps the first occurrence
// of duplicate stop IDs.
//
// Server availability is *not* set here — that's the responsibility of the
// server-ping routine, which labels ObaApiStatus with (server_name, server_url)
// only. This function only emits per-agency metrics.
//
// In server-mode this function is called once per OBA-reported agency per tick,
// but reuses the response cached by probeReportedAgencies instead of
// issuing another HTTP request. Agency-mode callers pass nil and fetch
// their own response.
//
// Parameters:
//   - agencyID: a string identifier used for metric labels and to look up the
//     API-reported counts.
//   - agencyName: the human-readable agency name, used as a metric label so
//     observers can identify the agency without decoding its ID.
//   - serverName: the human-readable server name, used as a metric label so
//     observers can group agencies by server.
//   - serverBaseUrl: the base URL of the OBA server (e.g., https://example.org).
//   - apiKey: the API key used to authenticate with the OBA server.
//   - client: the HTTP client used for the request. Required only when prefetchedMetrics
//     is nil, in which case it must be non-nil; injected (via MetricsService)
//     so requests flow through the instrumented transport.
//     A nil client is treated as a programming error.
//   - prefetchedMetrics: an already-decoded metrics response to use instead of fetching.
//     Pass nil to have the function fetch the endpoint itself.
//   - prefetchedAt: when Watchdog received prefetchedMetrics. Ignored when
//     prefetchedMetrics is nil.
// Returns:
//   - the response used (fetched or prefetched) and the time Watchdog
//     received it, so the caller can record it in history. Both are zero
//     when error is non-nil.
//   - error: any error encountered during request or decoding. Nil when
//     prefetchedMetrics is supplied and the per-agency metrics are recorded.

// reportUnlessCanceled reports err to Sentry unless ctx was already
// canceled. An interrupted request is incomplete collection, not an upstream
// failure, so cancellation stays silent while genuine failures keep reporting.
func reportUnlessCanceled(ctx context.Context, err error, opts report.SentryReportOptions) {
	if ctx.Err() != nil {
		return
	}
	report.ReportErrorWithSentryOptions(err, opts)
}

func fetchObaAPIMetrics(ctx context.Context, agencyID, agencyName, serverName, serverBaseUrl, apiKey string, client *http.Client, staticStore *gtfs.StaticStore, logger *slog.Logger, unmatchedStopTracker *UnmatchedStopTracker, prefetchedMetrics *OBAMetrics, prefetchedAt time.Time, staticWithheld bool) (*OBAMetrics, time.Time, error) {
	serverKey := models.ServerKey(serverBaseUrl, agencyID)
	serverURL := utils.SanitizeServerURL(serverBaseUrl)

	endpoint := fmt.Sprintf("%s%s?key=%s", strings.TrimRight(serverBaseUrl, "/"), metricsEndpoint, url.QueryEscape(apiKey))
	sanitizedURL := utils.SanitizeServerURL(endpoint)
	receivedAt := prefetchedAt
	// If prefetchedMetrics is nil, fetch the metrics from the OBA server. Otherwise, use the provided prefetchedMetrics data.
	if prefetchedMetrics == nil {
		if client == nil {
			err := fmt.Errorf("nil http client passed to fetchObaAPIMetrics for agency %s", agencyID)
			report.ReportErrorWithSentryOptions(err, report.SentryReportOptions{
				Tags: map[string]string{
					"agency_id":   agencyID,
					"agency_name": agencyName,
					"server_name": serverName,
				},
			})
			return nil, time.Time{}, err
		}

		logger.Info("Fetching metrics from OBA server", "agency_id", agencyID, "server_name", serverName, "url", sanitizedURL)

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			// The parse error can echo the request URL, which carries the API key.
			err = utils.SanitizeErrorURL(fmt.Errorf("failed to create metrics request: %w", err), serverBaseUrl, apiKey)
			report.ReportErrorWithSentryOptions(err, report.SentryReportOptions{
				Tags: map[string]string{"agency_id": agencyID, "agency_name": agencyName, "server_name": serverName},
				ExtraContext: map[string]interface{}{
					"url": sanitizedURL,
				},
			})
			return nil, time.Time{}, err
		}
		// Go sets Referer to the previous URL, query included, so a redirect
		// would otherwise send the API key to the next host.
		resp, err := utils.ClientWithoutQueryReferer(client).Do(req)
		if err != nil {
			// The *url.Error from client.Do repeats the raw request URL,
			// including ?key=, so sanitize the whole message.
			err = utils.SanitizeErrorURL(fmt.Errorf("failed to fetch metrics from %s: %v", sanitizedURL, err), serverBaseUrl, apiKey)
			reportUnlessCanceled(ctx, err, report.SentryReportOptions{
				Tags: map[string]string{"agency_id": agencyID, "agency_name": agencyName, "server_name": serverName},
				ExtraContext: map[string]interface{}{
					"url": sanitizedURL,
				},
			})
			return nil, time.Time{}, err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			var wrappedErr error
			if resp.StatusCode == http.StatusNotFound {
				wrappedErr = fmt.Errorf("server %s does not support metrics API", serverURL)
			} else {
				wrappedErr = fmt.Errorf("unexpected status code from %s: %d", sanitizedURL, resp.StatusCode)
			}
			report.ReportErrorWithSentryOptions(wrappedErr, report.SentryReportOptions{
				Tags: map[string]string{"agency_id": agencyID, "agency_name": agencyName, "server_name": serverName},
				ExtraContext: map[string]interface{}{
					"url":         sanitizedURL,
					"status_code": resp.StatusCode,
				},
			})
			return nil, time.Time{}, wrappedErr
		}

		var metrics OBAMetrics
		if err := json.NewDecoder(resp.Body).Decode(&metrics); err != nil {
			err = utils.SanitizeErrorURL(fmt.Errorf("failed to decode metrics from %s: %v", sanitizedURL, err), serverBaseUrl, apiKey)
			reportUnlessCanceled(ctx, err, report.SentryReportOptions{
				Tags: map[string]string{"agency_id": agencyID, "agency_name": agencyName, "server_name": serverName},
				ExtraContext: map[string]interface{}{
					"url": sanitizedURL,
				},
			})
			return nil, time.Time{}, err
		}

		prefetchedMetrics = &metrics
		receivedAt = time.Now().UTC()
	}

	// Do not let an incomplete response flow into per-agency metrics or
	// investigation history. In particular, a nil AgencyIDs slice is not the
	// same as an explicitly empty agency list: only the latter is authoritative
	// enough to indicate that no agencies are reported.
	if err := prefetchedMetrics.ValidateAgencyCoverage(); err != nil {
		err = fmt.Errorf("invalid metrics response from %s: %w", sanitizedURL, err)
		reportUnlessCanceled(ctx, err, report.SentryReportOptions{
			Tags:         map[string]string{"agency_id": agencyID, "agency_name": agencyName, "server_name": serverName},
			ExtraContext: map[string]interface{}{"url": sanitizedURL},
		})
		return nil, time.Time{}, err
	}

	if fetchTime, ok := staticStore.GetFetchTime(serverKey); ok {
		GtfsBundleLastFetchedTimestamp.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(float64(fetchTime.Unix()))
	}

	entry := prefetchedMetrics.Data.Entry

	// The per-agency metrics below are only valid when the configured agencyID
	// is actually one of the agencies the OBA server reports in entry.AgencyIDs.
	// If it isn't, the server has no data for this agency, so report the
	// mismatch and skip every per-agency metric for this cycle.
	agencyFound := false
	for _, reportedAgencyID := range entry.AgencyIDs {
		if reportedAgencyID == agencyID {
			agencyFound = true
			break
		}
	}
	if !agencyFound {
		err := fmt.Errorf("configured agency %s not found in OBA metrics response for %s", agencyID, sanitizedURL)
		logger.Error("Configured agency not found in OBA metrics response",
			"agency_id", agencyID, "server_name", serverName, "url", sanitizedURL, "reported_agency_ids", entry.AgencyIDs)
		report.ReportErrorWithSentryOptions(err, report.SentryReportOptions{
			Tags: map[string]string{"agency_id": agencyID, "agency_name": agencyName, "server_name": serverName},
			ExtraContext: map[string]interface{}{
				"url":                 sanitizedURL,
				"reported_agency_ids": entry.AgencyIDs,
			},
		})
		// ValidateAgencyCoverage above has confirmed the response carries a
		// real agency list, so this agency is genuinely omitted: the values from
		// the last tick it was listed are stale rather than merely unrefreshed.
		// Retire them instead of leaving them frozen on /metrics for alerts to
		// keep reading.
		RetireDelistedAgencyAPIMetrics(serverName, serverURL, agencyID)
		return prefetchedMetrics, receivedAt, nil
	}

	ObaMetricsLastSuccessfulFetch.WithLabelValues(agencyID, agencyName, serverName, serverURL).
		Set(float64(time.Now().UTC().Unix()))

	// Per-agency metrics below. Index the response maps with the configured
	// agencyID so every series is labeled with it, and only report values when
	// the server carries data for that agency.
	if count, ok := entry.RealtimeRecordsTotal[agencyID]; ok {
		ObaRealtimeRecords.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(float64(count))
	}

	if count, ok := entry.RealtimeTripCountsMatched[agencyID]; ok {
		ObaRealtimeTripsMatched.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(float64(count))
	}

	if count, ok := entry.RealtimeTripCountsUnmatched[agencyID]; ok {
		ObaRealtimeTripsUnmatched.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(float64(count))
	}

	matched := entry.RealtimeTripCountsMatched[agencyID]
	unmatched := entry.RealtimeTripCountsUnmatched[agencyID]
	total := matched + unmatched
	if total > 0 {
		TripMatchRatio.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(float64(matched) / float64(total))
	} else {
		TripMatchRatio.DeleteLabelValues(agencyID, agencyName, serverName, serverURL)
	}

	if count, ok := entry.ScheduledTripsCount[agencyID]; ok {
		ObaScheduledTrips.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(float64(count))
	}

	realtimeRecords := entry.RealtimeRecordsTotal[agencyID]
	scheduledTrips := entry.ScheduledTripsCount[agencyID]
	if scheduledTrips > 0 {
		BusesInServicePercent.WithLabelValues(agencyID, agencyName, serverName, serverURL).
			Set(float64(realtimeRecords) / float64(scheduledTrips) * 100)
	} else {
		BusesInServicePercent.DeleteLabelValues(agencyID, agencyName, serverName, serverURL)
	}

	if count, ok := entry.StopIDsMatchedCount[agencyID]; ok {
		ObaStopsMatched.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(float64(count))
	}

	if count, ok := entry.StopIDsUnmatchedCount[agencyID]; ok {
		ObaStopsUnmatched.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(float64(count))
	}

	stopMatched := entry.StopIDsMatchedCount[agencyID]
	stopUnmatched := entry.StopIDsUnmatchedCount[agencyID]
	stopTotal := stopMatched + stopUnmatched
	if stopTotal > 0 {
		StopMatchRatio.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(float64(stopMatched) / float64(stopTotal))
	} else {
		StopMatchRatio.DeleteLabelValues(agencyID, agencyName, serverName, serverURL)
	}

	if seconds, ok := entry.TimeSinceLastRealtimeUpdate[agencyID]; ok && validRealtimeAge(seconds) {
		ObaTimeSinceUpdate.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(float64(seconds))
	} else {
		// OBA reports currentTime/1000 when no realtime update has ever been
		// received (the last-update timestamp is still zero). Publishing that as
		// an age produces a misleading ~56-year duration, so expose no freshness
		// sample until OBA has a real update timestamp.
		ObaTimeSinceUpdate.DeleteLabelValues(agencyID, agencyName, serverName, serverURL)
		if ok {
			logger.Warn("Ignoring invalid OBA realtime update age",
				"agency_id", agencyID, "server_name", serverName, "age_seconds", seconds)
		}
	}

	// The stop lookup below reads the static bundle. While that bundle is
	// withheld, resolve nothing against it and report the unresolved count as
	// unknown. Info and cluster series already recorded age out on their 24h TTL.
	if staticWithheld {
		ObaUnmatchedStopUnresolved.DeleteLabelValues(agencyID, agencyName, serverName, serverURL)
		return prefetchedMetrics, receivedAt, nil
	}

	unmatchedStopIDs := entry.StopIDsUnmatched[agencyID]
	if len(unmatchedStopIDs) == 0 {
		ObaUnmatchedStopUnresolved.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(0)
		return prefetchedMetrics, receivedAt, nil
	}

	uniqueUnmatchedStopIDs := make([]string, 0, len(unmatchedStopIDs))
	seenStops := make(map[string]struct{}, len(unmatchedStopIDs))
	for _, id := range unmatchedStopIDs {
		if _, seen := seenStops[id]; !seen {
			seenStops[id] = struct{}{}
			uniqueUnmatchedStopIDs = append(uniqueUnmatchedStopIDs, id)
		}
	}

	stopInfoMap, err := gtfs.GetStopLocationsByIDs(serverKey, uniqueUnmatchedStopIDs, staticStore)
	if err != nil {
		ObaUnmatchedStopUnresolved.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(float64(len(uniqueUnmatchedStopIDs)))
		report.ReportErrorWithSentryOptions(err, report.SentryReportOptions{
			Tags:         map[string]string{"agency_id": agencyID, "server_name": serverName},
			ExtraContext: map[string]interface{}{"reason": "failed to match stop IDs to GTFS"},
		})
		return prefetchedMetrics, receivedAt, nil
	}

	resolved := 0
	for stopID, stop := range stopInfoMap {
		if stop.Latitude == nil || stop.Longitude == nil {
			continue
		}
		resolved++
		latStr := fmt.Sprintf("%.6f", *stop.Latitude)
		lonStr := fmt.Sprintf("%.6f", *stop.Longitude)
		ObaUnmatchedStopInfo.WithLabelValues(
			agencyID,
			agencyName,
			serverName,
			serverURL,
			stopID,
			stop.Name,
			latStr,
			lonStr,
		).Set(1)
		// A changed name or location replaces the previous label set for this
		// stop ID; expose only the merged bundle's current stop.
		unmatchedStopTracker.RecordLastSeen(serverKey, agencyID, agencyName, serverName, serverURL, stopID, stop.Name, latStr, lonStr)
	}

	unresolved := len(uniqueUnmatchedStopIDs) - resolved
	ObaUnmatchedStopUnresolved.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(float64(unresolved))
	if unresolved > 0 {
		logger.Warn("OBA unmatched stop IDs could not be resolved against the local GTFS bundle",
			"agency_id", agencyID, "server_name", serverName, "requested", len(uniqueUnmatchedStopIDs), "resolved", resolved)
	}
	reportUnmatchedStopClusters(serverKey, agencyID, agencyName, serverName, serverURL, stopInfoMap, unmatchedStopTracker)
	return prefetchedMetrics, receivedAt, nil
}

func validRealtimeAge(seconds int) bool {
	return seconds >= 0 && seconds <= maxAcceptedRealtimeAgeSeconds
}
