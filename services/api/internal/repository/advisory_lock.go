package repository

import (
	"context"
	"fmt"

	"github.com/f1xgun/onevoice/pkg/domain"
)

type advisoryLocker struct {
	pool pgxPool
	name string
}

func NewAdvisoryLocker(pool pgxPool, name string) domain.PassLocker {
	return &advisoryLocker{pool: pool, name: name}
}

// WithLock pins a connection for the pass. PostgreSQL releases the lock at
// transaction end, including rollback after contention or callback failure.
func (l *advisoryLocker) WithLock(ctx context.Context, fn func() error) (bool, error) {
	tx, err := l.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin lock %s: %w", l.name, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var locked bool
	if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtext($1))", l.name).Scan(&locked); err != nil {
		return false, fmt.Errorf("acquire lock %s: %w", l.name, err)
	}
	if !locked {
		return false, nil
	}
	if err := fn(); err != nil {
		return true, err
	}
	if err := tx.Commit(ctx); err != nil {
		return true, fmt.Errorf("commit lock %s: %w", l.name, err)
	}
	return true, nil
}
