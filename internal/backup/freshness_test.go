package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/report"
)

// fakeLister serves canned pages keyed by continuation token ("" is the
// first page) and records every request it receives.
type fakeLister struct {
	pages    map[string]page
	err      error
	requests []listRequest
}

type listRequest struct {
	prefix string
	token  string
}

func (f *fakeLister) listPage(_ context.Context, prefix, token string) (page, error) {
	f.requests = append(f.requests, listRequest{prefix: prefix, token: token})
	if f.err != nil {
		return page{}, f.err
	}
	p, ok := f.pages[token]
	if !ok {
		return page{}, fmt.Errorf("unexpected continuation token %q", token)
	}
	return p, nil
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestFindNewestPicksLatestLastModifiedAcrossPages(t *testing.T) {
	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	lister := &fakeLister{pages: map[string]page{
		"": {
			modified: []time.Time{
				base,
				base.Add(3 * time.Second),
			},
			nextToken: "t1",
		},
		"t1": {
			modified: []time.Time{
				// Deliberately out of key order: the newest LastModified wins,
				// not the last key.
				base.Add(10 * time.Second),
				base.Add(5 * time.Second),
			},
		},
	}}

	got, err := findNewest(context.Background(), lister, "sidecar/0000/", 5)
	if err != nil {
		t.Fatalf("findNewest: %v", err)
	}
	if want := base.Add(10 * time.Second); !got.Equal(want) {
		t.Errorf("newest = %v, want %v", got, want)
	}
	if len(lister.requests) != 2 || lister.requests[0].prefix != "sidecar/0000/" || lister.requests[1].token != "t1" {
		t.Errorf("unexpected requests: %+v", lister.requests)
	}
}

func TestFindNewestEmptyPrefixIsNotFound(t *testing.T) {
	lister := &fakeLister{pages: map[string]page{"": {}}}

	got, err := findNewest(context.Background(), lister, "sidecar/0000/", 5)
	if err != nil {
		t.Fatalf("findNewest: %v", err)
	}
	if !got.IsZero() {
		t.Errorf("expected the zero time for an empty prefix, got %v", got)
	}
}

func TestFindNewestListErrorIsReturned(t *testing.T) {
	lister := &fakeLister{err: errors.New("AccessDenied")}

	if _, err := findNewest(context.Background(), lister, "sidecar/0000/", 5); err == nil {
		t.Fatal("expected an error")
	}
}

func TestFindNewestStopsAtPageCap(t *testing.T) {
	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	pages := map[string]page{}
	for i := 0; i < 10; i++ {
		token := ""
		if i > 0 {
			token = fmt.Sprintf("t%d", i)
		}
		pages[token] = page{
			modified:  []time.Time{base.Add(time.Duration(i) * time.Second)},
			nextToken: fmt.Sprintf("t%d", i+1),
		}
	}
	lister := &fakeLister{pages: pages}

	_, err := findNewest(context.Background(), lister, "sidecar/0000/", 3)
	if !errors.Is(err, errPageCapReached) {
		t.Fatalf("err = %v, want errPageCapReached", err)
	}
	if len(lister.requests) != 3 {
		t.Errorf("made %d requests, want exactly the cap of 3", len(lister.requests))
	}
}

func TestLevel0Prefix(t *testing.T) {
	for _, tc := range []struct{ prefix, want string }{
		{"sidecar", "sidecar/0000/"},
		{"sidecar/", "sidecar/0000/"},
		{"backups/sidecar", "backups/sidecar/0000/"},
		{"", "0000/"},
	} {
		if got := (Config{Prefix: tc.prefix}).level0Prefix(); got != tc.want {
			t.Errorf("level0Prefix(%q) = %q, want %q", tc.prefix, got, tc.want)
		}
	}
}

// gauges returns the age and success gauge values for cfg's labels.
func gauges(cfg Config) (age, success float64) {
	return testutil.ToFloat64(metrics.SidecarBackupNewestObjectAge.WithLabelValues(cfg.Bucket, cfg.Prefix)),
		testutil.ToFloat64(metrics.SidecarBackupCheckSuccess.WithLabelValues(cfg.Bucket, cfg.Prefix))
}

func TestServiceCheckSetsAgeAndSuccess(t *testing.T) {
	cfg := Config{Bucket: "bucket-fresh", Prefix: "sidecar"}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	lister := &fakeLister{pages: map[string]page{"": {modified: []time.Time{
		now.Add(-42 * time.Second),
	}}}}
	svc := newServiceWithLister(cfg, discardLogger(), lister)
	svc.now = func() time.Time { return now }

	svc.Check(context.Background())

	age, success := gauges(cfg)
	if success != 1 {
		t.Errorf("success = %v, want 1", success)
	}
	if age != 42 {
		t.Errorf("age = %v, want 42", age)
	}
	if lister.requests[0].prefix != "sidecar/0000/" {
		t.Errorf("listed %q, want the level-0 prefix", lister.requests[0].prefix)
	}
}

// An empty level 0 means Litestream has never uploaded anything under this
// prefix (it always keeps its newest L0 file). The bucket was listable, so
// success stays 1, and the age is +Inf so the staleness alert fires.
func TestServiceCheckEmptyPrefixIsInfinitelyStale(t *testing.T) {
	cfg := Config{Bucket: "bucket-empty", Prefix: "sidecar"}
	svc := newServiceWithLister(cfg, discardLogger(), &fakeLister{pages: map[string]page{"": {}}})

	svc.Check(context.Background())

	age, success := gauges(cfg)
	if success != 1 {
		t.Errorf("success = %v, want 1", success)
	}
	if !math.IsInf(age, 1) {
		t.Errorf("age = %v, want +Inf", age)
	}
}

// A failed listing sets success=0 and leaves the age at its last observed
// value instead of inventing one: the check-failure alert owns that case.
func TestServiceCheckListErrorSetsSuccessZeroAndKeepsAge(t *testing.T) {
	cfg := Config{Bucket: "bucket-error", Prefix: "sidecar"}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	lister := &fakeLister{pages: map[string]page{"": {modified: []time.Time{
		now.Add(-10 * time.Second),
	}}}}
	svc := newServiceWithLister(cfg, discardLogger(), lister)
	svc.now = func() time.Time { return now }
	svc.Check(context.Background())

	lister.err = errors.New("403 AccessDenied")
	svc.now = func() time.Time { return now.Add(time.Hour) }
	svc.Check(context.Background())

	age, success := gauges(cfg)
	if success != 0 {
		t.Errorf("success = %v, want 0", success)
	}
	if age != 10 {
		t.Errorf("age = %v, want the last observed 10", age)
	}

	// Recovery flips success back.
	lister.err = nil
	svc.Check(context.Background())
	if _, success := gauges(cfg); success != 1 {
		t.Errorf("success after recovery = %v, want 1", success)
	}
}

// A persistent failure is reported to Sentry once per failure streak, not on
// every check; a recovery re-arms the report.
func TestServiceCheckReportsFailureOncePerStreak(t *testing.T) {
	rec := report.CaptureSentry(t)
	cfg := Config{Bucket: "bucket-sentry", Prefix: "sidecar"}
	lister := &fakeLister{pages: map[string]page{"": {modified: []time.Time{time.Now()}}}, err: errors.New("403 AccessDenied")}
	svc := newServiceWithLister(cfg, discardLogger(), lister)

	svc.Check(context.Background())
	svc.Check(context.Background())
	if n := len(rec.Events()); n != 1 {
		t.Fatalf("Sentry events after two failed checks = %d, want 1", n)
	}

	lister.err = nil
	svc.Check(context.Background())
	lister.err = errors.New("403 AccessDenied")
	svc.Check(context.Background())
	if n := len(rec.Events()); n != 2 {
		t.Errorf("Sentry events after recovery and a new failure = %d, want 2", n)
	}
}

func TestServiceCheckPageCapIsFailure(t *testing.T) {
	cfg := Config{Bucket: "bucket-cap", Prefix: "sidecar"}
	lister := &fakeLister{pages: map[string]page{
		"":   {modified: []time.Time{time.Now()}, nextToken: "t1"},
		"t1": {modified: []time.Time{time.Now()}, nextToken: "t2"},
	}}
	svc := newServiceWithLister(cfg, discardLogger(), lister)
	svc.maxPages = 2

	svc.Check(context.Background())

	if _, success := gauges(cfg); success != 0 {
		t.Errorf("success = %v, want 0 when the page cap is hit", success)
	}
}

func TestConfigFromEnv(t *testing.T) {
	full := map[string]string{
		"WATCHDOG_SIDECAR_BACKUP_BUCKET":            "oba-sidecar-backups",
		"WATCHDOG_SIDECAR_BACKUP_ENDPOINT":          "https://acct.r2.cloudflarestorage.com",
		"WATCHDOG_SIDECAR_BACKUP_ACCESS_KEY_ID":     "id",
		"WATCHDOG_SIDECAR_BACKUP_SECRET_ACCESS_KEY": "secret",
	}
	getenv := func(env map[string]string) func(string) string {
		return func(k string) string { return env[k] }
	}

	t.Run("nothing set is disabled without error", func(t *testing.T) {
		cfg, err := ConfigFromEnv(getenv(nil))
		if cfg != nil || err != nil {
			t.Errorf("cfg=%+v err=%v, want disabled and no error", cfg, err)
		}
	})

	t.Run("full config applies defaults", func(t *testing.T) {
		cfg, err := ConfigFromEnv(getenv(full))
		if cfg == nil || err != nil {
			t.Fatalf("cfg=%v err=%v, want enabled", cfg, err)
		}
		if cfg.Prefix != "sidecar" || cfg.Region != "auto" {
			t.Errorf("defaults not applied: prefix=%q region=%q", cfg.Prefix, cfg.Region)
		}
	})

	t.Run("overrides", func(t *testing.T) {
		env := map[string]string{"WATCHDOG_SIDECAR_BACKUP_PREFIX": "other", "WATCHDOG_SIDECAR_BACKUP_REGION": "us-east-1"}
		for k, v := range full {
			env[k] = v
		}
		cfg, err := ConfigFromEnv(getenv(env))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Prefix != "other" || cfg.Region != "us-east-1" {
			t.Errorf("overrides ignored: prefix=%q region=%q", cfg.Prefix, cfg.Region)
		}
	})

	// The sidecar's Litestream config uses the unprefixed SIDECAR_BACKUP_*
	// names with a read-write token. Watchdog must never pick those up, even
	// when a copied env group sets every one of them.
	t.Run("the sidecar's own SIDECAR_BACKUP_* names are ignored", func(t *testing.T) {
		cfg, err := ConfigFromEnv(getenv(map[string]string{
			"SIDECAR_BACKUP_BUCKET":            "oba-sidecar-backups",
			"SIDECAR_BACKUP_ENDPOINT":          "https://acct.r2.cloudflarestorage.com",
			"SIDECAR_BACKUP_ACCESS_KEY_ID":     "litestream-id",
			"SIDECAR_BACKUP_SECRET_ACCESS_KEY": "litestream-secret",
			"SIDECAR_BACKUP_PREFIX":            "sidecar",
			"SIDECAR_BACKUP_PATH":              "sidecar",
			"SIDECAR_BACKUP_REGION":            "auto",
		}))
		if cfg != nil || err != nil {
			t.Errorf("cfg=%+v err=%v, want disabled with no error", cfg, err)
		}
	})

	t.Run("partial config is disabled with an error naming what is missing", func(t *testing.T) {
		cfg, err := ConfigFromEnv(getenv(map[string]string{
			"WATCHDOG_SIDECAR_BACKUP_BUCKET":            "b",
			"WATCHDOG_SIDECAR_BACKUP_SECRET_ACCESS_KEY": "do-not-leak",
		}))
		if cfg != nil || err == nil {
			t.Fatalf("cfg=%+v err=%v, want disabled with an error", cfg, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "WATCHDOG_SIDECAR_BACKUP_ENDPOINT") || !strings.Contains(msg, "WATCHDOG_SIDECAR_BACKUP_ACCESS_KEY_ID") {
			t.Errorf("error should name the missing variables: %v", err)
		}
		if strings.Contains(msg, "do-not-leak") {
			t.Errorf("error leaked a secret value: %v", err)
		}
	})
}

// A check cancelled by shutdown is not a failed check: it must not flip
// success to 0 or send an error to Sentry.
func TestServiceCheckCancelledByShutdownIsNotReported(t *testing.T) {
	rec := report.CaptureSentry(t)
	cfg := Config{Bucket: "bucket-shutdown", Prefix: "sidecar"}
	lister := &fakeLister{pages: map[string]page{"": {modified: []time.Time{time.Now()}}}}
	svc := newServiceWithLister(cfg, discardLogger(), lister)
	svc.Check(context.Background())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	lister.err = context.Canceled
	svc.Check(ctx)

	if n := len(rec.Events()); n != 0 {
		t.Errorf("Sentry events after a shutdown-cancelled check = %d, want 0", n)
	}
	if _, success := gauges(cfg); success != 1 {
		t.Errorf("success = %v, want it left at 1", success)
	}
}

// A trailing slash on the configured prefix must not leak into the metric
// label, where the alert annotation would render "<prefix>//0000/".
func TestServiceLabelsWithTrimmedPrefix(t *testing.T) {
	svc := newServiceWithLister(Config{Bucket: "bucket-trim", Prefix: "sidecar/"}, discardLogger(), &fakeLister{pages: map[string]page{"": {}}})
	if svc.prefix != "sidecar" || svc.level0Prefix != "sidecar/0000/" {
		t.Errorf("prefix=%q level0Prefix=%q, want sidecar and sidecar/0000/", svc.prefix, svc.level0Prefix)
	}
}
