package history

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/report"
	"watchdog.onebusaway.org/internal/utils"
)

// writeTimeout bounds one history write, so a slow database cannot hold up
// collection for long.
const writeTimeout = 5 * time.Second

// writeTags identifies the server, and the agency when the step runs per
// agency, that a write belongs to. It feeds the log line, the Sentry tags and
// the failure counter's labels.
type writeTags struct {
	serverName string
	// serverURL is the sanitized base URL; it is only used as a metric
	// label, never sent to Sentry.
	serverURL  string
	agencyID   string
	agencyName string
}

// serverTags returns the tags for a step that runs once per server.
func serverTags(server models.ObaServer) writeTags {
	return writeTags{
		serverName: server.ServerName,
		serverURL:  utils.SanitizeServerURL(server.ObaBaseURL),
	}
}

// agencyTags returns the tags for a step that runs once per agency.
func agencyTags(server models.ObaServer, agencyID, agencyName string) writeTags {
	tags := serverTags(server)
	tags.agencyID = agencyID
	tags.agencyName = agencyName
	return tags
}

// sentryTags follows the collector's convention: server_name always, plus
// agency_id and agency_name when the step runs per agency.
func (t writeTags) sentryTags() map[string]string {
	tags := map[string]string{"server_name": t.serverName}
	if t.agencyID != "" {
		tags["agency_id"] = t.agencyID
		tags["agency_name"] = t.agencyName
	}
	return tags
}

// txBeginner is the part of *pgxpool.Pool that write needs. Tests substitute
// a failing implementation to exercise the error path without PostgreSQL.
type txBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// write runs fn in one read-write transaction and reports whether it
// committed. It never returns an error to collection: a failure is logged,
// reported to Sentry and counted. The callers that retry (#590) use
// writeOutcome instead, to tell a failure worth retrying from one that is
// not.
func (h *HistoryService) write(ctx context.Context, step string, tags writeTags, fn func(*dbgen.Queries) error) bool {
	return h.writeOutcome(ctx, step, tags, fn) == writeCommitted
}

// writeResult is how a write ended.
type writeResult uint8

const (
	writeCommitted writeResult = iota
	// writeRetryable is a failure that may pass later: the database was
	// unreachable, or reported a transient condition.
	writeRetryable
	// writeTimedOut is a retryable failure in which the write ran out of
	// time. It may pass later, but a write too large to commit in time
	// fails the same way every time, so callers that retry it bound how
	// often (maxPollTimeouts).
	writeTimedOut
	// writeRejected is a failure that would happen again: the database
	// refused the data itself, a constraint violation for example.
	writeRejected
)

// retryable reports whether a failed write may succeed if tried again.
func (r writeResult) retryable() bool {
	return r == writeRetryable || r == writeTimedOut
}

func (h *HistoryService) writeOutcome(ctx context.Context, step string, tags writeTags, fn func(*dbgen.Queries) error) writeResult {
	if h == nil || h.pool == nil {
		return writeRejected
	}
	return writeWithOutcome(ctx, h.pool, h.logger, step, tags, fn)
}

func write(ctx context.Context, db txBeginner, logger *slog.Logger, step string, tags writeTags, fn func(*dbgen.Queries) error) bool {
	return writeWithOutcome(ctx, db, logger, step, tags, fn) == writeCommitted
}

func writeWithOutcome(ctx context.Context, db txBeginner, logger *slog.Logger, step string, tags writeTags, fn func(*dbgen.Queries) error) writeResult {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()

	if err := runInTx(ctx, db, fn); err != nil {
		reportWriteFailure(logger, step, tags, err)
		switch {
		case !retryableWriteError(err):
			return writeRejected
		case timeoutWriteError(err):
			return writeTimedOut
		default:
			return writeRetryable
		}
	}
	return writeCommitted
}

// retryableWriteError reports whether a failed write may succeed if tried
// again later (decision D32 in docs/investigation-api.md).
//
// Retryable: Watchdog couldn't complete the write with the database. The
// connection couldn't be opened or was lost (a network error, a closed
// connection, an unexpected end of the stream), the timeout ran out or the
// context was canceled, or PostgreSQL reported a transient condition in
// SQLSTATE class 08, 40, 53, 57 or 58, except 08P01 (protocol violation),
// which is deterministic.
//
// Rejected: everything else. That is every other PostgreSQL error, such as
// a constraint violation, and every error from Watchdog's own code. The
// database refused the data itself, so a retry would fail the same way and,
// for a queue, hold back every write behind it for good. Treating an unknown
// error as rejected is the safe default: the caller then falls back to the
// behaviour Watchdog had before retries (#590).
func retryableWriteError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "08P01": // protocol violation: fails the same way again
			return false
		case strings.HasPrefix(pgErr.Code, "08"), // connection exception
			strings.HasPrefix(pgErr.Code, "40"), // transaction rollback (serialization, deadlock)
			strings.HasPrefix(pgErr.Code, "53"), // insufficient resources
			strings.HasPrefix(pgErr.Code, "57"), // operator intervention (shutdown, cancel)
			strings.HasPrefix(pgErr.Code, "58"): // system error
			return true
		}
		return false
	}
	var connectErr *pgconn.ConnectError
	var netErr net.Error
	return errors.As(err, &connectErr) ||
		errors.As(err, &netErr) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		pgconn.Timeout(err) ||
		pgconn.SafeToRetry(err)
}

// timeoutWriteError reports whether a retryable failure is the write running
// out of time, as opposed to the database being unreachable. A connection
// attempt that times out counts as unreachable, whether pgconn reports it as
// *pgconn.ConnectError or pgxpool hits the context deadline while dialing or
// waiting for a free pool connection in Begin. A server-side statement_timeout
// (SQLSTATE 57014) counts as a timeout, even if returned during Begin.
func timeoutWriteError(err error) bool {
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "57014" {
		return true
	}
	var beginErr *beginTxError
	if errors.As(err, &beginErr) {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err)
}

// beginTxError marks a failure from db.Begin so timeoutWriteError classifies
// a deadline spent dialing or acquiring a pool connection as unreachable, while
// still letting server-side SQLSTATE 57014 count as a timeout.
type beginTxError struct {
	err error
}

func (e *beginTxError) Error() string {
	return "begin transaction: " + e.err.Error()
}

func (e *beginTxError) Unwrap() error {
	return e.err
}

func runInTx(ctx context.Context, db txBeginner, fn func(*dbgen.Queries) error) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return &beginTxError{err: err}
	}
	// Rollback after a successful Commit is a no-op. Use a short bounded timeout
	// on a detached context so a non-responsive DB cannot hang past writeTimeout.
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 1*time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()

	if err := fn(dbgen.New(tx)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

func reportWriteFailure(logger *slog.Logger, step string, tags writeTags, err error) {
	logger.Error("Failed to write investigation history",
		"step", step,
		"server_name", tags.serverName,
		"agency_id", tags.agencyID,
		"agency_name", tags.agencyName,
		"error", err)
	report.ReportErrorWithSentryOptions(fmt.Errorf("write investigation history (%s): %w", step, err), report.SentryReportOptions{
		Tags:  tags.sentryTags(),
		Level: sentry.LevelError,
	})
	metrics.InvestigationHistoryWriteFailures.WithLabelValues(step, tags.serverName, tags.serverURL).Inc()
}

// reportWriteFailureUnlessCanceled is reportWriteFailure for work that is
// redone after a restart, such as trigger 2. A failure caused by the caller
// canceling ctx (shutdown) is only logged at debug level. Pass the caller's
// context, not one bounded by a write timeout, so that timeouts are reported.
func reportWriteFailureUnlessCanceled(ctx context.Context, logger *slog.Logger, step string, tags writeTags, err error) {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		logger.Debug("Investigation history work canceled",
			"step", step,
			"server_name", tags.serverName,
			"error", err)
		return
	}
	reportWriteFailure(logger, step, tags, err)
}

func reportReadFailure(logger *slog.Logger, step string, tags writeTags, err error) {
	if logger != nil {
		logger.Error("Failed to read investigation history",
			"step", step,
			"server_name", tags.serverName,
			"agency_id", tags.agencyID,
			"agency_name", tags.agencyName,
			"error", err)
	}
	report.ReportErrorWithSentryOptions(fmt.Errorf("read investigation history (%s): %w", step, err), report.SentryReportOptions{
		Tags:  tags.sentryTags(),
		Level: sentry.LevelError,
	})
}
