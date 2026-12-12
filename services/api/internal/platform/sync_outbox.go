package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/services/api/internal/repository"
)

const (
	syncPersistTimeout = 5 * time.Second
	syncPollInterval   = 5 * time.Second
	syncStaleAfter     = 5 * time.Minute
)

type ExternalOperationStore interface {
	Enqueue(context.Context, uuid.UUID, repository.ExternalOperationKind, json.RawMessage) error
	ClaimNext(context.Context, string) (*repository.ExternalOperation, error)
	Complete(context.Context, uuid.UUID, string) error
	Cancel(context.Context, uuid.UUID, string, string) error
	Retry(context.Context, uuid.UUID, string, string, time.Time) error
	ReleaseToPending(context.Context, uuid.UUID, string) error
	RecoverStaleProcessing(context.Context, time.Time) (int64, error)
}

type BusinessLoader interface {
	GetByID(context.Context, uuid.UUID) (*domain.Business, error)
}

// WithDurableOutbox configures the runner before Start.
func (r *SyncRunner) WithDurableOutbox(store ExternalOperationStore, businesses BusinessLoader) *SyncRunner {
	r.store, r.businesses = store, businesses
	r.wake = make(chan struct{}, 1)
	return r
}

func (r *SyncRunner) enqueue(id uuid.UUID, kind repository.ExternalOperationKind, payload json.RawMessage) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), syncPersistTimeout)
	defer cancel()
	if err := r.store.Enqueue(ctx, id, kind, payload); err != nil {
		return err
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return nil
}

func (r *SyncRunner) startDurable(ctx context.Context, workers int, wg *sync.WaitGroup) {
	r.recoverStale(ctx)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.recoverStale(ctx)
			}
		}
	}()
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.durableWorker(ctx)
		}()
	}
}

func (r *SyncRunner) recoverStale(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, syncPersistTimeout)
	defer cancel()
	if _, err := r.store.RecoverStaleProcessing(ctx, time.Now().Add(-syncStaleAfter)); err != nil {
		slog.ErrorContext(ctx, "recover stale platform sync claims", "error", err)
	}
}

func (r *SyncRunner) durableWorker(ctx context.Context) {
	ticker := time.NewTicker(syncPollInterval)
	defer ticker.Stop()
	for {
		// Drain immediately on boot as well as after each wake or poll.
		for ctx.Err() == nil {
			owner := uuid.NewString()
			op, err := r.store.ClaimNext(ctx, owner)
			if err != nil {
				if ctx.Err() == nil {
					slog.ErrorContext(ctx, "claim platform sync", "error", err)
				}
				break
			}
			if op == nil {
				break
			}
			if err := r.processClaim(ctx, op, owner); err != nil {
				slog.ErrorContext(ctx, "persist platform sync outcome", "operation_id", op.ID, "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-r.wake:
		}
	}
}

func (r *SyncRunner) processClaim(ctx context.Context, op *repository.ExternalOperation, owner string) error {
	business, err := r.businesses.GetByID(ctx, op.BusinessID)
	missing := errors.Is(err, domain.ErrBusinessNotFound)
	if err == nil {
		err = r.execute(ctx, business, op)
	}

	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncPersistTimeout)
	defer cancel()
	switch {
	case missing:
		return r.store.Cancel(persistCtx, op.ID, owner, "business not found or deleted")
	case err == nil:
		return r.store.Complete(persistCtx, op.ID, owner)
	case ctx.Err() != nil:
		return r.store.ReleaseToPending(persistCtx, op.ID, owner)
	default:
		return r.store.Retry(persistCtx, op.ID, owner, err.Error(), time.Now().Add(syncBackoff(op.Attempts)))
	}
}

func syncBackoff(attempts int) time.Duration {
	const maxDelay = 30 * time.Minute
	delay := time.Minute
	for i := 0; i < attempts && delay < maxDelay; i++ {
		delay *= 2
	}
	return min(delay, maxDelay)
}

func (r *SyncRunner) execute(ctx context.Context, business *domain.Business, op *repository.ExternalOperation) error {
	switch op.Kind {
	case repository.OpKindSyncBusiness:
		return r.syncer.ExecuteBusinessSync(ctx, business)
	case repository.OpKindSyncSchedule:
		return r.syncer.ExecuteScheduleSync(ctx, business)
	case repository.OpKindSyncSpecialDates:
		change, err := domain.ParseSpecialDateHoursChange(op.Payload)
		if err != nil {
			return fmt.Errorf("decode sync operation: %w", err)
		}
		return r.syncer.ExecuteSpecialDatesSync(ctx, business, change)
	default:
		return fmt.Errorf("unknown sync operation %q", op.Kind)
	}
}
