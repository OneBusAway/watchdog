package db

import (
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PoolRef is the investigation pool every service reads, so a pool that
// connects after startup reaches all of them with one Store. A nil *PoolRef
// means no database is configured, and an empty one that it has not connected
// yet. It is safe for concurrent use.
type PoolRef struct {
	pool atomic.Pointer[pgxpool.Pool]
}

// NewPoolRef returns a reference to pool, or nil when pool is nil.
func NewPoolRef(pool *pgxpool.Pool) *PoolRef {
	if pool == nil {
		return nil
	}
	ref := &PoolRef{}
	ref.Store(pool)
	return ref
}

// Load returns the pool, or nil while there is none.
func (r *PoolRef) Load() *pgxpool.Pool {
	if r == nil {
		return nil
	}
	return r.pool.Load()
}

// Store sets the pool.
func (r *PoolRef) Store(pool *pgxpool.Pool) {
	r.pool.Store(pool)
}
