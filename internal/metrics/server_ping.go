package metrics

import (
	"context"
	"fmt"

	onebusaway "github.com/OneBusAway/go-sdk"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/report"
	"watchdog.onebusaway.org/internal/utils"
)

// serverPing pings the `/api/where/current-time.json` endpoint of the given
// OneBusAway server to verify the API is reachable and returning valid data.
//
// The ping is server-wide (the endpoint takes no agency parameter), so the
// ObaApiStatus gauge is labeled with server identity only. Every failure except
// cancellation is reported to Sentry here, with server context.
//
// Parameters:
//   - client: the shared OneBusAway SDK client for the server, injected by
//     the caller so the client's connection pool and instrumentation are
//     reused across collection ticks.
//   - server: a models.ObaServer object containing the base URL, API key,
//     and server name.
//
// Returns:
//   - bool: true when the server returned a readable time; the caller uses
//     this to gate subsequent steps (any non-true value aborts the per-server
//     collection cycle and triggers a backoff update).
func serverPing(ctx context.Context, client *onebusaway.Client, server models.ObaServer) bool {
	response, err := client.CurrentTime.Get(ctx)

	// Label with the bare sanitized base URL — the same value every per-agency
	// metric and the dashboard's $server_url variable use. Appending the probed
	// endpoint here would produce a server_url that never joins with the rest.
	serverURL := utils.SanitizeServerURL(server.ObaBaseURL)

	if err != nil {
		if ctx.Err() != nil {
			// The ping was canceled by the cycle deadline or shutdown:
			// incomplete collection, not a server outage. Leave the
			// availability gauge and backoff state untouched.
			return false
		}
		err := fmt.Errorf("failed to ping OBA server %s: %v", server.ObaBaseURL, err)
		reportPingFailure(err, server, serverURL)
		ObaApiStatus.WithLabelValues(server.ServerName, serverURL).Set(0)
		return false
	}

	if response == nil {
		reportPingFailure(fmt.Errorf("OBA server %s returned a null response", server.ObaBaseURL), server, serverURL)
		ObaApiStatus.WithLabelValues(server.ServerName, serverURL).Set(0)
		return false
	}

	if response.Data.Entry.ReadableTime != "" {
		ObaApiStatus.WithLabelValues(server.ServerName, serverURL).Set(1)
		return true
	}
	reportPingFailure(fmt.Errorf("OBA server %s returned no readable time", server.ObaBaseURL), server, serverURL)
	ObaApiStatus.WithLabelValues(server.ServerName, serverURL).Set(0)
	return false
}

// reportPingFailure sends a failed ping to Sentry with the credentials removed.
// The collector only logs a failed ping, so this is its only report.
func reportPingFailure(err error, server models.ObaServer, serverURL string) {
	report.ReportErrorWithSentryOptions(utils.SanitizeErrorURL(err, server.ObaBaseURL, server.ObaApiKey), report.SentryReportOptions{
		Tags: utils.MakeMap("server_name", server.ServerName),
		ExtraContext: map[string]interface{}{
			"oba_base_url": serverURL,
		},
	})
}
