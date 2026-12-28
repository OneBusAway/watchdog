package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RetryPolicy says how OpenWithRetry retries.
type RetryPolicy struct {
	// AttemptTimeout bounds one attempt at connecting and migrating.
	AttemptTimeout time.Duration
	// InitialWait is the wait after the first failure. It doubles after each
	// further one, up to MaxWait.
	InitialWait time.Duration
	MaxWait     time.Duration
	// GiveUpAfter is how long failed attempts go on for.
	GiveUpAfter time.Duration
	// OnFirstRetry, when set, is called once, with the first error that will
	// be retried.
	OnFirstRetry func(error)
}

// DefaultRetryPolicy is the policy Watchdog connects with.
var DefaultRetryPolicy = RetryPolicy{
	AttemptTimeout: 30 * time.Second,
	InitialWait:    5 * time.Second,
	MaxWait:        5 * time.Minute,
	GiveUpAfter:    24 * time.Hour,
}

// OpenWithRetry calls open until it succeeds. It returns an error when
// retrying cannot help (IsPermanent), after policy.GiveUpAfter, or when ctx is
// canceled.
func OpenWithRetry(ctx context.Context, open func(context.Context) (*pgxpool.Pool, error), policy RetryPolicy, logger *slog.Logger) (*pgxpool.Pool, error) {
	start := time.Now()
	wait := policy.InitialWait
	for attempt := 1; ; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, policy.AttemptTimeout)
		pool, err := open(attemptCtx)
		cancel()
		if err == nil {
			return pool, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if IsPermanent(err) {
			return nil, fmt.Errorf("retrying cannot fix this: %w", err)
		}
		elapsed := time.Since(start)
		if elapsed >= policy.GiveUpAfter {
			return nil, fmt.Errorf("gave up after %d attempts over %s: %w", attempt, elapsed.Round(time.Second), err)
		}
		if attempt == 1 && policy.OnFirstRetry != nil {
			policy.OnFirstRetry(err)
		}
		next := min(wait, policy.GiveUpAfter-elapsed)
		logger.Warn("Investigation database unavailable; will retry",
			"attempt", attempt, "elapsed", elapsed.Round(time.Second), "retry_in", next, "err", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(next):
		}
		wait = min(wait*2, policy.MaxWait)
	}
}

// IsPermanent reports whether an error from Open will happen again however
// often it is retried: a malformed URL, a refused login, an unknown database,
// or a statement the server rejects, as a broken migration does. Anything
// else, including every network error, counts as temporary.
func IsPermanent(err error) bool {
	var parseErr *pgconn.ParseConfigError
	if errors.As(err, &parseErr) {
		return true
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || len(pgErr.Code) != 5 {
		return false
	}
	switch pgErr.Code[:2] {
	case "0A", // feature not supported
		"22", // data exception
		"23", // integrity constraint violation
		"28", // invalid authorization
		"3D", // invalid catalog name
		"42": // syntax error or access rule violation
		return true
	}
	return false
}
