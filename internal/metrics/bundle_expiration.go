package metrics

import (
	"fmt"
	"time"

	"github.com/getsentry/sentry-go"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/report"
	"watchdog.onebusaway.org/internal/utils"
)

// checkBundleExpiration calculates the number of days remaining until the earliest and latest
// service end dates in the GTFS static bundle associated with a given server.
//
// It retrieves the static GTFS data from the provided StaticStore using the server ID,
// and then computes the number of days remaining until both the earliest and latest service
// end dates based on the provided current time.
//
// Both dates use the last date each service actually runs. The earliest end
// date skips services whose last run date has already passed, so a finished
// one-day special does not make it negative while the bundle still has
// service. The latest end date is when the bundle runs out of service.
//
// Parameters:
//   - staticStore: a pointer to StaticStore that holds GTFS data for multiple servers.
//   - currentTime: the current time used to calculate the expiration durations (converted to UTC).
//   - server: the ObaServer whose bundle expiration should be checked.
//
// Returns:
//   - int: days until the earliest service end date.
//   - int: days until the latest service end date.
//   - error: any error encountered during processing.
func checkBundleExpiration(staticStore *gtfs.StaticStore, currentTime time.Time, server models.ObaServer) (int, int, error) {
	currentTime = currentTime.UTC()
	staticData, hasStaticData := staticStore.Get(server.ServerKey())
	if !hasStaticData {
		err := fmt.Errorf("there is no bundle for server key %s", server.ServerKey())
		report.ReportErrorWithSentryOptions(err, report.SentryReportOptions{
			Tags:  bundleReportTags(server),
			Level: sentry.LevelWarning,
		})
		return 0, 0, err
	}
	if staticData == nil {
		err := fmt.Errorf("static data is nil for server key %s", server.ServerKey())
		report.ReportErrorWithSentryOptions(err, report.SentryReportOptions{
			Tags:  bundleReportTags(server),
			Level: sentry.LevelWarning,
		})
		return 0, 0, err
	}
	scheduleStore := staticStore.ScheduleStore()
	earliestEndDate, latestEndDate, hasScheduleRange := scheduleStore.ServiceDateRange(server.ServerKey())
	var err error
	if hasScheduleRange {
		// ServiceEndDates finds nothing only when no service ever runs; the
		// schedule's end date is then the best answer for both.
		earliestEndDate = latestEndDate
		if nextEndDate, lastEndDate, ok := scheduleStore.ServiceEndDates(server.ServerKey(), currentTime); ok {
			earliestEndDate, latestEndDate = nextEndDate, lastEndDate
		}
	} else {
		earliestEndDate, latestEndDate, err = gtfs.GetEarliestAndLatestServiceDates(staticData, currentTime)
	}

	if err != nil {
		report.ReportErrorWithSentryOptions(err, report.SentryReportOptions{
			Tags:  bundleReportTags(server),
			Level: sentry.LevelWarning,
		})
		return 0, 0, err
	}

	daysUntilEarliestExpiration := int(earliestEndDate.Sub(currentTime).Hours() / 24)
	daysUntilLatestExpiration := int(latestEndDate.Sub(currentTime).Hours() / 24)

	BundleEarliestExpirationGauge.WithLabelValues(server.AgencyID, server.AgencyName, server.ServerName, utils.SanitizeServerURL(server.ObaBaseURL)).Set(float64(daysUntilEarliestExpiration))
	BundleLatestExpirationGauge.WithLabelValues(server.AgencyID, server.AgencyName, server.ServerName, utils.SanitizeServerURL(server.ObaBaseURL)).Set(float64(daysUntilLatestExpiration))

	return daysUntilEarliestExpiration, daysUntilLatestExpiration, nil
}

// bundleReportTags returns the tags for checkBundleExpiration's Sentry reports.
// The collector only logs the returned error, so these are the only tags the
// event gets.
func bundleReportTags(server models.ObaServer) map[string]string {
	return map[string]string{
		"agency_id":   server.AgencyID,
		"agency_name": server.AgencyName,
		"server_name": server.ServerName,
	}
}
