// Package backup watches the OneBusAway sidecar's Litestream replica from the
// outside.
//
// The sidecar streams its SQLite database to an S3-compatible bucket
// (Cloudflare R2 in production) with Litestream 0.5. When uploads fail -- a
// revoked key, a changed bucket policy -- Litestream only logs, and the
// sidecar's /healthz stays green. This package lists the bucket on a timer and
// exports how old the newest backup object is, so a stalled replica alerts.
//
// # Listing strategy
//
// Litestream 0.5 writes LTX files under <prefix>/<level as %04x>/, named
// <minTXID>-<maxTXID>.ltx in fixed-width hex. Every sync uploads a new level-0
// file (<prefix>/0000/), so level 0 is where "is the replica still moving?" is
// answered; higher levels are compactions and periodic snapshots that move
// every 30 s, 5 min, 1 h or 24 h and would only blur the signal.
//
// The check lists only <prefix>/0000/, never the whole bucket, and does so from
// the start of that prefix each time. That is bounded by Litestream itself: its
// L0 retention (EnforceL0RetentionByTime, default l0-retention 5m) deletes
// every L0 file that has been compacted into L1 and is older than the retention
// window, and it never deletes the newest L0 file. So level 0 holds roughly the
// last five minutes of syncs -- at most a few hundred keys, one ListObjectsV2
// page -- and is never empty once anything has been replicated. The check takes
// the maximum LastModified over everything it lists rather than trusting key
// order, so it does not depend on TXIDs being monotonic (a restored or
// re-initialized database restarts them).
//
// A StartAfter cursor (resume after the last key seen) was considered and
// rejected: it saves nothing when L0 is one page, and it goes silently wrong
// when TXIDs restart below the cursor, which is exactly when an operator most
// needs the check to be right. Instead, listing is capped at maxPages pages. If
// level 0 ever grows past the cap, Litestream's compaction or retention is
// broken, and the check reports failure (success=0) rather than an age computed
// from a partial, oldest-first listing.
//
// # Metric semantics
//
//   - sidecar_backup_check_success is 1 when the level-0 prefix was listed to
//     the end, 0 when listing failed or hit the page cap.
//   - sidecar_backup_newest_object_age_seconds is now minus the newest
//     LastModified from the last successful listing. On a failed check it is
//     left at its previous value; the check-failure alert owns that case. An
//     empty level 0 is a successful listing with nothing in it -- Litestream
//     has never replicated to this prefix, or the prefix is wrong -- and is
//     exported as +Inf so the staleness alert fires.
package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/report"
)

const (
	// DefaultCheckInterval is how often the bucket is listed.
	DefaultCheckInterval = time.Minute
	// checkTimeout bounds one check, including every page it lists.
	checkTimeout = 30 * time.Second
	// defaultMaxPages caps the pages one check may list (pageSize keys each).
	defaultMaxPages = 5
	// pageSize is the ListObjectsV2 MaxKeys value; 1000 is the S3 maximum.
	pageSize = 1000
	// level0Dir is Litestream 0.5's directory for level-0 LTX files
	// (fmt.Sprintf("%04x", 0)).
	level0Dir = "0000"
)

// errPageCapReached means the level-0 prefix had more pages than one check is
// allowed to list, so the newest object could not be determined.
var errPageCapReached = errors.New("sidecar backup listing reached the page cap")

// page is one ListObjectsV2 page, reduced to what the check needs: the
// LastModified of each object. An empty nextToken means it is the last page.
type page struct {
	modified  []time.Time
	nextToken string
}

// lister lists one page of objects under prefix, continuing from token ("" for
// the first page).
type lister interface {
	listPage(ctx context.Context, prefix, token string) (page, error)
}

// findNewest lists every page under prefix, up to maxPages, and returns the
// newest LastModified, or the zero time when the prefix is empty. It returns
// errPageCapReached when a further page remains after maxPages.
func findNewest(ctx context.Context, l lister, prefix string, maxPages int) (time.Time, error) {
	var newest time.Time
	token := ""
	for pages := 0; ; pages++ {
		if pages >= maxPages {
			return time.Time{}, fmt.Errorf("%w (%d pages of up to %d keys under %q)", errPageCapReached, maxPages, pageSize, prefix)
		}
		p, err := l.listPage(ctx, prefix, token)
		if err != nil {
			return time.Time{}, fmt.Errorf("list %q: %w", prefix, err)
		}
		for _, m := range p.modified {
			if m.After(newest) {
				newest = m
			}
		}
		if p.nextToken == "" {
			return newest, nil
		}
		token = p.nextToken
	}
}

// Service runs the sidecar backup freshness check.
type Service struct {
	// bucket and prefix label the metrics; level0Prefix is what is listed.
	// The credentials live only inside lister.
	bucket       string
	prefix       string
	level0Prefix string
	logger       *slog.Logger
	lister       lister
	now          func() time.Time
	maxPages     int
	// failing is whether the previous check failed, so a persistent failure
	// is reported to Sentry once rather than every minute.
	failing bool
}

// NewService returns a Service that lists cfg's bucket over S3 using
// httpClient (Watchdog's shared pooled client in production).
func NewService(cfg Config, logger *slog.Logger, httpClient *http.Client) *Service {
	return newServiceWithLister(cfg, logger, newS3Lister(cfg, httpClient))
}

func newServiceWithLister(cfg Config, logger *slog.Logger, l lister) *Service {
	// Label with the same slash-trimmed prefix that is listed, so the metric
	// label, Sentry tag and log attribute all name one path, and the alert's
	// "<prefix>/0000/" annotation never renders a doubled slash.
	prefix := strings.Trim(cfg.Prefix, "/")
	return &Service{
		bucket:       cfg.Bucket,
		prefix:       prefix,
		level0Prefix: cfg.level0Prefix(),
		logger:       logger.With("bucket", cfg.Bucket, "prefix", prefix),
		lister:       l,
		now:          time.Now,
		maxPages:     defaultMaxPages,
	}
}

// Run checks immediately and then every interval until ctx is cancelled.
func (s *Service) Run(ctx context.Context, interval time.Duration) {
	s.logger.Info("Sidecar backup freshness check enabled", "interval", interval)
	s.Check(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.Check(ctx)
		}
	}
}

// Check lists the level-0 prefix once and updates the metrics.
func (s *Service) Check(ctx context.Context) {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()

	success := metrics.SidecarBackupCheckSuccess.WithLabelValues(s.bucket, s.prefix)
	newest, err := findNewest(ctx, s.lister, s.level0Prefix, s.maxPages)
	if err != nil && parent.Err() != nil {
		// Watchdog is shutting down: the listing was cancelled, not refused.
		// Reporting it would send a spurious error to Sentry on every
		// shutdown that overlaps a check.
		return
	}
	if err != nil {
		success.Set(0)
		s.logger.Error("Sidecar backup freshness check failed", "err", err)
		if !s.failing {
			report.ReportErrorWithSentryOptions(fmt.Errorf("sidecar backup freshness check: %w", err), report.SentryReportOptions{
				Tags:  map[string]string{"bucket": s.bucket, "prefix": s.prefix},
				Level: sentry.LevelError,
			})
		}
		s.failing = true
		return
	}
	s.failing = false

	age := math.Inf(1)
	if newest.IsZero() {
		s.logger.Warn("Sidecar backup level-0 prefix is empty; Litestream has not replicated here")
	} else {
		// Clamp clock skew between Watchdog and the bucket to zero.
		age = max(s.now().Sub(newest).Seconds(), 0)
	}
	success.Set(1)
	metrics.SidecarBackupNewestObjectAge.WithLabelValues(s.bucket, s.prefix).Set(age)
	s.logger.Debug("Sidecar backup freshness checked", "age_seconds", age)
}

// Config locates the sidecar's Litestream replica.
type Config struct {
	Bucket string
	// Prefix is the Litestream replica path inside the bucket.
	Prefix   string
	Endpoint string
	Region   string
	// AccessKeyID and SecretAccessKey should belong to a read-only token
	// scoped to the backup bucket. Never log them.
	AccessKeyID     string
	SecretAccessKey string
}

// level0Prefix is the key prefix Litestream writes level-0 LTX files under.
func (c Config) level0Prefix() string {
	p := strings.Trim(c.Prefix, "/")
	if p == "" {
		return level0Dir + "/"
	}
	return p + "/" + level0Dir + "/"
}

// Environment variables read by ConfigFromEnv.
const (
	EnvBucket          = "WATCHDOG_SIDECAR_BACKUP_BUCKET"
	EnvPrefix          = "WATCHDOG_SIDECAR_BACKUP_PREFIX"
	EnvEndpoint        = "WATCHDOG_SIDECAR_BACKUP_ENDPOINT"
	EnvRegion          = "WATCHDOG_SIDECAR_BACKUP_REGION"
	EnvAccessKeyID     = "WATCHDOG_SIDECAR_BACKUP_ACCESS_KEY_ID"
	EnvSecretAccessKey = "WATCHDOG_SIDECAR_BACKUP_SECRET_ACCESS_KEY"
)

// ConfigFromEnv reads the check's configuration. The check is enabled only
// when the bucket, endpoint and both credentials are set. With none of them
// set it returns nil, nil (disabled); with some but not all, it returns nil
// and an error naming the missing variables (never their values).
func ConfigFromEnv(getenv func(string) string) (*Config, error) {
	cfg := Config{
		Bucket:          strings.TrimSpace(getenv(EnvBucket)),
		Prefix:          strings.TrimSpace(getenv(EnvPrefix)),
		Endpoint:        strings.TrimSpace(getenv(EnvEndpoint)),
		Region:          strings.TrimSpace(getenv(EnvRegion)),
		AccessKeyID:     strings.TrimSpace(getenv(EnvAccessKeyID)),
		SecretAccessKey: strings.TrimSpace(getenv(EnvSecretAccessKey)),
	}
	if cfg.Prefix == "" {
		cfg.Prefix = "sidecar"
	}
	if cfg.Region == "" {
		cfg.Region = "auto"
	}

	required := []struct{ name, value string }{
		{EnvBucket, cfg.Bucket},
		{EnvEndpoint, cfg.Endpoint},
		{EnvAccessKeyID, cfg.AccessKeyID},
		{EnvSecretAccessKey, cfg.SecretAccessKey},
	}
	var missing []string
	for _, r := range required {
		if r.value == "" {
			missing = append(missing, r.name)
		}
	}
	switch len(missing) {
	case 0:
		return &cfg, nil
	case len(required):
		return nil, nil
	default:
		return nil, fmt.Errorf("sidecar backup freshness check is partially configured; missing %s", strings.Join(missing, ", "))
	}
}
