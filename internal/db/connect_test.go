package db_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"watchdog.onebusaway.org/internal/db"
)

var (
	errRefused = fmt.Errorf("connect to database: %w", &net.OpError{Op: "dial", Err: errors.New("connection refused")})
	quietLog   = slog.New(slog.NewTextHandler(io.Discard, nil))
	fastRetry  = db.RetryPolicy{AttemptTimeout: time.Second, InitialWait: time.Millisecond, MaxWait: 2 * time.Millisecond, GiveUpAfter: time.Minute}
)

// openAfter fails with err the first failures times, then returns a pool.
func openAfter(failures int, err error, attempts *int) func(context.Context) (*pgxpool.Pool, error) {
	return func(context.Context) (*pgxpool.Pool, error) {
		*attempts++
		if *attempts <= failures {
			return nil, err
		}
		return &pgxpool.Pool{}, nil
	}
}

func TestOpenWithRetry_ConnectsOnceTheDatabaseComesUp(t *testing.T) {
	attempts := 0
	pool, err := db.OpenWithRetry(context.Background(), openAfter(3, errRefused, &attempts), fastRetry, quietLog)
	if err != nil || pool == nil || attempts != 4 {
		t.Fatalf("pool = %v, err = %v, attempts = %d, want a pool on attempt 4", pool, err, attempts)
	}
}

func TestOpenWithRetry_ReportsTheFirstRetryOnce(t *testing.T) {
	var reported []error
	policy := fastRetry
	policy.OnFirstRetry = func(err error) { reported = append(reported, err) }
	attempts := 0
	if _, err := db.OpenWithRetry(context.Background(), openAfter(3, errRefused, &attempts), policy, quietLog); err != nil {
		t.Fatal(err)
	}
	if len(reported) != 1 || !errors.Is(reported[0], errRefused) {
		t.Fatalf("reported = %v, want the first error once", reported)
	}

	reported, attempts = nil, 0
	denied := &pgconn.PgError{Code: "28P01"}
	if _, err := db.OpenWithRetry(context.Background(), openAfter(1, denied, &attempts), policy, quietLog); err == nil {
		t.Fatal("want the permanent error")
	}
	if len(reported) != 0 {
		t.Fatalf("reported = %v, want nothing for an error that is not retried", reported)
	}
}

func TestOpenWithRetry_StopsOnPermanentError(t *testing.T) {
	attempts := 0
	refused := fmt.Errorf("connect to database: %w", &pgconn.PgError{Code: "28P01"})
	_, err := db.OpenWithRetry(context.Background(), openAfter(10, refused, &attempts), fastRetry, quietLog)
	if !errors.Is(err, refused) || attempts != 1 {
		t.Fatalf("err = %v, attempts = %d, want the login error after one attempt", err, attempts)
	}
}

func TestOpenWithRetry_GivesUp(t *testing.T) {
	policy := fastRetry
	policy.GiveUpAfter = 20 * time.Millisecond
	attempts := 0
	_, err := db.OpenWithRetry(context.Background(), openAfter(1_000_000, errRefused, &attempts), policy, quietLog)
	if !errors.Is(err, errRefused) || attempts < 2 {
		t.Fatalf("err = %v, attempts = %d, want the last error after several attempts", err, attempts)
	}
}

func TestOpenWithRetry_StopsWhenCanceled(t *testing.T) {
	policy := fastRetry
	policy.InitialWait, policy.MaxWait = time.Hour, time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	attempts := 0
	_, err := db.OpenWithRetry(ctx, openAfter(10, errRefused, &attempts), policy, quietLog)
	if !errors.Is(err, context.DeadlineExceeded) || attempts != 1 {
		t.Fatalf("err = %v, attempts = %d, want cancellation during the first wait", err, attempts)
	}
}

func TestIsPermanent(t *testing.T) {
	_, parseErr := pgxpool.ParseConfig("postgres://%zz")
	pgError := func(code string) error {
		return fmt.Errorf("apply database migrations: %w", &pgconn.PgError{Code: code})
	}
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"malformed URL":        {parseErr, true},
		"wrong password":       {pgError("28P01"), true},
		"unknown database":     {pgError("3D000"), true},
		"broken migration":     {pgError("42601"), true},
		"server starting":      {pgError("57P03"), false},
		"too many connections": {pgError("53300"), false},
		"connection refused":   {errRefused, false},
		"timeout":              {context.DeadlineExceeded, false},
	} {
		if got := db.IsPermanent(tc.err); got != tc.want {
			t.Errorf("%s: IsPermanent(%v) = %v, want %v", name, tc.err, got, tc.want)
		}
	}
}
