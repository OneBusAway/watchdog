package db

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// hungUnlock stands for a database that never answers the unlock.
type hungUnlock struct{}

func (hungUnlock) SessionLock(context.Context, *sql.Conn) error { return nil }

func (hungUnlock) SessionUnlock(ctx context.Context, _ *sql.Conn) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestBoundedUnlock_ReturnsWhenTheDatabaseHangs(t *testing.T) {
	locker := boundedUnlock{hungUnlock{}, 10 * time.Millisecond}
	// goose passes a context that cannot be canceled.
	err := locker.SessionUnlock(context.WithoutCancel(context.Background()), nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want a deadline", err)
	}
}
