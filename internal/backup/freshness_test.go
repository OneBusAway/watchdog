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
)

// fakeLister serves canned pages keyed by continuation token ("" is the
// first page) and records every request it receives.
type fakeLister struct {
	pages    map[string]Page
	err      error
	requests []listRequest
}

type listRequest struct {
	prefix string
	token  string
}

func (f *fakeLister) ListPage(_ context.Context, prefix, token string) (Page, error) {
	f.requests = append(f.requests, listRequest{prefix: prefix, token: token})
	if f.err != nil {
		return Page{}, f.err
	}
	page, ok := f.pages[token]
	if !ok {
		return Page{}, fmt.Errorf("unexpected continuation token %q", token)
	}
	return page, nil
}

func ltxKey(prefix string, txid int) string {
	return fmt.Sprintf("%s/0000/%016x-%016x.ltx", prefix, txid, txid)
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestFindNewestPicksLatestLastModifiedAcrossPages(t *testing.T) {
	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	lister := &fakeLister{pages: map[string]Page{
		"": {
			Objects: []Object{
				{Key: ltxKey("sidecar", 1), LastModified: base},
				{Key: ltxKey("sidecar", 2), LastModified: base.Add(3 * time.Second)},
			},
			NextContinuationToken: "t1",
		},
		"t1": {
			Objects: []Object{
				// Deliberately out of key order: the newest LastModified wins,
				// not the last key.
				{Key: ltxKey("sidecar", 4), LastModified: base.Add(10 * time.Second)},
				{Key: ltxKey("sidecar", 3), LastModified: base.Add(5 * time.Second)},
			},
		},
	}}

	got, err := findNewest(context.Background(), lister, "sidecar/0000/", 5)
	if err != nil {
		t.Fatalf("findNewest: %v", err)
	}
	if !got.Found {
		t.Fatal("expected an object to be found")
	}
	if want := base.Add(10 * time.Second); !got.Newest.Equal(want) {
		t.Errorf("Newest = %v, want %v", got.Newest, want)
	}
	if got.Objects != 4 || got.Pages != 2 {
		t.Errorf("Objects/Pages = %d/%d, want 4/2", got.Objects, got.Pages)
	}
	if len(lister.requests) != 2 || lister.requests[0].prefix != "sidecar/0000/" || lister.requests[1].token != "t1" {
		t.Errorf("unexpected requests: %+v", lister.requests)
	}
}

func TestFindNewestEmptyPrefixIsNotFound(t *testing.T) {
	lister := &fakeLister{pages: map[string]Page{"": {}}}

	got, err := findNewest(context.Background(), lister, "sidecar/0000/", 5)
	if err != nil {
		t.Fatalf("findNewest: %v", err)
	}
	if got.Found {
		t.Errorf("expected Found=false for an empty prefix, got %+v", got)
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
	pages := map[string]Page{}
	for i := 0; i < 10; i++ {
		token := ""
		if i > 0 {
			token = fmt.Sprintf("t%d", i)
		}
		pages[token] = Page{
			Objects:               []Object{{Key: ltxKey("sidecar", i+1), LastModified: base.Add(time.Duration(i) * time.Second)}},
			NextContinuationToken: fmt.Sprintf("t%d", i+1),
		}
	}
	lister := &fakeLister{pages: pages}

	_, err := findNewest(context.Background(), lister, "sidecar/0000/", 3)
	if !errors.Is(err, ErrPageCapReached) {
		t.Fatalf("err = %v, want ErrPageCapReached", err)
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
	lister := &fakeLister{pages: map[string]Page{"": {Objects: []Object{
		{Key: ltxKey("sidecar", 7), LastModified: now.Add(-42 * time.Second)},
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
	svc := newServiceWithLister(cfg, discardLogger(), &fakeLister{pages: map[string]Page{"": {}}})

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
	lister := &fakeLister{pages: map[string]Page{"": {Objects: []Object{
		{Key: ltxKey("sidecar", 1), LastModified: now.Add(-10 * time.Second)},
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

func TestServiceCheckPageCapIsFailure(t *testing.T) {
	cfg := Config{Bucket: "bucket-cap", Prefix: "sidecar"}
	lister := &fakeLister{pages: map[string]Page{
		"":   {Objects: []Object{{Key: ltxKey("sidecar", 1), LastModified: time.Now()}}, NextContinuationToken: "t1"},
		"t1": {Objects: []Object{{Key: ltxKey("sidecar", 2), LastModified: time.Now()}}, NextContinuationToken: "t2"},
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
		"SIDECAR_BACKUP_BUCKET":            "oba-sidecar-backups",
		"SIDECAR_BACKUP_ENDPOINT":          "https://acct.r2.cloudflarestorage.com",
		"SIDECAR_BACKUP_ACCESS_KEY_ID":     "id",
		"SIDECAR_BACKUP_SECRET_ACCESS_KEY": "secret",
	}
	getenv := func(env map[string]string) func(string) string {
		return func(k string) string { return env[k] }
	}

	t.Run("nothing set is disabled without error", func(t *testing.T) {
		_, enabled, err := ConfigFromEnv(getenv(nil))
		if enabled || err != nil {
			t.Errorf("enabled=%v err=%v, want disabled and no error", enabled, err)
		}
	})

	t.Run("full config applies defaults", func(t *testing.T) {
		cfg, enabled, err := ConfigFromEnv(getenv(full))
		if !enabled || err != nil {
			t.Fatalf("enabled=%v err=%v", enabled, err)
		}
		if cfg.Prefix != "sidecar" || cfg.Region != "auto" {
			t.Errorf("defaults not applied: prefix=%q region=%q", cfg.Prefix, cfg.Region)
		}
	})

	t.Run("overrides", func(t *testing.T) {
		env := map[string]string{"SIDECAR_BACKUP_PREFIX": "other", "SIDECAR_BACKUP_REGION": "us-east-1"}
		for k, v := range full {
			env[k] = v
		}
		cfg, _, _ := ConfigFromEnv(getenv(env))
		if cfg.Prefix != "other" || cfg.Region != "us-east-1" {
			t.Errorf("overrides ignored: prefix=%q region=%q", cfg.Prefix, cfg.Region)
		}
	})

	t.Run("partial config is disabled with an error naming what is missing", func(t *testing.T) {
		_, enabled, err := ConfigFromEnv(getenv(map[string]string{
			"SIDECAR_BACKUP_BUCKET":            "b",
			"SIDECAR_BACKUP_SECRET_ACCESS_KEY": "do-not-leak",
		}))
		if enabled || err == nil {
			t.Fatalf("enabled=%v err=%v, want disabled with an error", enabled, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "SIDECAR_BACKUP_ENDPOINT") || !strings.Contains(msg, "SIDECAR_BACKUP_ACCESS_KEY_ID") {
			t.Errorf("error should name the missing variables: %v", err)
		}
		if strings.Contains(msg, "do-not-leak") {
			t.Errorf("error leaked a secret value: %v", err)
		}
	})
}
