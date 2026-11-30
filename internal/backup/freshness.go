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

// ErrPageCapReached means the level-0 prefix had more pages than one check is
// allowed to list, so the newest object could not be determined.
var ErrPageCapReached = errors.New("sidecar backup listing reached the page cap")

// Object is the part of a listed object the check needs.
type Object struct {
	Key          string
	LastModified time.Time
}

// Page is one ListObjectsV2 page. An empty NextContinuationToken means it is
// the last page.
type Page struct {
	Objects               []Object
	NextContinuationToken string
}

// Lister lists one page of objects under prefix, continuing from token ("" for
// the first page).
type Lister interface {
	ListPage(ctx context.Context, prefix, token string) (Page, error)
}

// Result summarizes a complete listing.
type Result struct {
	// Newest is the latest LastModified seen; meaningful only when Found.
	Newest time.Time
	Found  bool
	// Objects and Pages count what was listed, for logging.
	Objects int
	Pages   int
}

// findNewest lists every page under prefix, up to maxPages, and returns the
// newest LastModified. It returns ErrPageCapReached when a further page
// remains after maxPages.
func findNewest(ctx context.Context, lister Lister, prefix string, maxPages int) (Result, error) {
	var res Result
	token := ""
	for {
		if res.Pages >= maxPages {
			return res, fmt.Errorf("%w (%d pages of up to %d keys under %q)", ErrPageCapReached, maxPages, pageSize, prefix)
		}
		page, err := lister.ListPage(ctx, prefix, token)
		if err != nil {
			return res, fmt.Errorf("list %q: %w", prefix, err)
		}
		res.Pages++
		for _, obj := range page.Objects {
			res.Objects++
			if !res.Found || obj.LastModified.After(res.Newest) {
				res.Newest = obj.LastModified
				res.Found = true
			}
		}
		if page.NextContinuationToken == "" {
			return res, nil
		}
		token = page.NextContinuationToken
	}
}

// Service runs the sidecar backup freshness check.
type Service struct {
	cfg      Config
	logger   *slog.Logger
	lister   Lister
	now      func() time.Time
	maxPages int
	// failing is whether the previous check failed, so a persistent failure
	// is reported to Sentry once rather than every minute.
	failing bool
}

// NewService returns a Service that lists cfg's bucket over S3.
func NewService(cfg Config, logger *slog.Logger) *Service {
	return newServiceWithLister(cfg, logger, NewS3Lister(cfg, nil))
}

func newServiceWithLister(cfg Config, logger *slog.Logger, lister Lister) *Service {
	return &Service{
		cfg:      cfg,
		logger:   logger,
		lister:   lister,
		now:      time.Now,
		maxPages: defaultMaxPages,
	}
}

// Run checks immediately and then every interval until ctx is cancelled.
func (s *Service) Run(ctx context.Context, interval time.Duration) {
	s.logger.Info("Sidecar backup freshness check enabled",
		"bucket", s.cfg.Bucket, "prefix", s.cfg.level0Prefix(), "interval", interval)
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
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()

	labels := []string{s.cfg.Bucket, s.cfg.Prefix}
	res, err := findNewest(ctx, s.lister, s.cfg.level0Prefix(), s.maxPages)
	if err != nil {
		metrics.SidecarBackupCheckSuccess.WithLabelValues(labels...).Set(0)
		s.logger.Error("Sidecar backup freshness check failed",
			"bucket", s.cfg.Bucket, "prefix", s.cfg.level0Prefix(), "err", err)
		if !s.failing {
			report.ReportErrorWithSentryOptions(fmt.Errorf("sidecar backup freshness check: %w", err), report.SentryReportOptions{
				Tags:  map[string]string{"bucket": s.cfg.Bucket, "prefix": s.cfg.Prefix},
				Level: sentry.LevelError,
			})
		}
		s.failing = true
		return
	}
	s.failing = false

	age := math.Inf(1)
	if res.Found {
		age = s.now().Sub(res.Newest).Seconds()
		if age < 0 {
			// Clock skew between Watchdog and the bucket.
			age = 0
		}
	} else {
		s.logger.Warn("Sidecar backup level-0 prefix is empty; Litestream has not replicated here",
			"bucket", s.cfg.Bucket, "prefix", s.cfg.level0Prefix())
	}
	metrics.SidecarBackupCheckSuccess.WithLabelValues(labels...).Set(1)
	metrics.SidecarBackupNewestObjectAge.WithLabelValues(labels...).Set(age)
	s.logger.Debug("Sidecar backup freshness checked",
		"bucket", s.cfg.Bucket, "objects", res.Objects, "pages", res.Pages, "age_seconds", age)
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
	EnvBucket          = "SIDECAR_BACKUP_BUCKET"
	EnvPrefix          = "SIDECAR_BACKUP_PREFIX"
	EnvEndpoint        = "SIDECAR_BACKUP_ENDPOINT"
	EnvRegion          = "SIDECAR_BACKUP_REGION"
	EnvAccessKeyID     = "SIDECAR_BACKUP_ACCESS_KEY_ID"
	EnvSecretAccessKey = "SIDECAR_BACKUP_SECRET_ACCESS_KEY"
)

// ConfigFromEnv reads the check's configuration. The check is enabled only
// when the bucket, endpoint and both credentials are set. With none of them
// set it is quietly disabled; with some but not all, it is disabled and err
// names the missing variables (never their values).
func ConfigFromEnv(getenv func(string) string) (cfg Config, enabled bool, err error) {
	cfg = Config{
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
		return cfg, true, nil
	case len(required):
		return cfg, false, nil
	default:
		return cfg, false, fmt.Errorf("sidecar backup freshness check is partially configured; missing %s", strings.Join(missing, ", "))
	}
}
