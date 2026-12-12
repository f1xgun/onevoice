package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type ExternalOperationKind string

const (
	OpKindSyncBusiness     ExternalOperationKind = "sync_business"
	OpKindSyncSchedule     ExternalOperationKind = "sync_schedule"
	OpKindSyncSpecialDates ExternalOperationKind = "sync_special_dates"
)

// ExternalOperation contains the data a worker needs after claiming a row.
type ExternalOperation struct {
	ID         uuid.UUID
	BusinessID uuid.UUID
	Kind       ExternalOperationKind
	Payload    json.RawMessage
	Attempts   int
}

type ExternalOperationRepository struct {
	pool pgxPool
}

func NewExternalOperationRepository(pool pgxPool) *ExternalOperationRepository {
	return &ExternalOperationRepository{pool: pool}
}

func (r *ExternalOperationRepository) Enqueue(ctx context.Context, businessID uuid.UUID, kind ExternalOperationKind, payload json.RawMessage) error {
	const q = `
		INSERT INTO external_operations (business_id, kind, payload)
		VALUES ($1, $2, COALESCE($3::jsonb, '{}'::jsonb))
		ON CONFLICT (business_id, kind) WHERE status = 'pending' DO UPDATE
		SET payload = CASE WHEN EXCLUDED.kind = 'sync_special_dates' THEN
			jsonb_build_object('previous', COALESCE(external_operations.payload->'previous', EXCLUDED.payload->'previous'),
			                   'current', EXCLUDED.payload->'current')
			ELSE EXCLUDED.payload END,
		    next_attempt_at = NOW(), updated_at = NOW()`
	if _, err := r.pool.Exec(ctx, q, businessID, kind, payload); err != nil {
		return fmt.Errorf("enqueue external operation: %w", err)
	}
	return nil
}

func (r *ExternalOperationRepository) ClaimNext(ctx context.Context, owner string) (*ExternalOperation, error) {
	const q = `
		WITH due AS (
			SELECT o.id FROM external_operations o
			WHERE o.status = 'pending' AND o.next_attempt_at <= NOW()
			  AND NOT EXISTS (
				SELECT 1 FROM external_operations active
				WHERE active.business_id = o.business_id AND active.status = 'processing'
			  )
			ORDER BY o.next_attempt_at, o.created_at, o.id
			LIMIT 1 FOR UPDATE SKIP LOCKED
		)
		UPDATE external_operations o
		SET status = 'processing', claimed_at = NOW(), claim_owner = $1, updated_at = NOW()
		FROM due WHERE o.id = due.id
		RETURNING o.id, o.business_id, o.kind, o.payload, o.attempts`
	for {
		var op ExternalOperation
		err := r.pool.QueryRow(ctx, q, owner).Scan(&op.ID, &op.BusinessID, &op.Kind, &op.Payload, &op.Attempts)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil, nil
		case indexConflict(err, "idx_external_operations_one_active"):
			// Another kind won the race after our snapshot. Look for a different business.
			continue
		case err != nil:
			return nil, fmt.Errorf("claim external operation: %w", err)
		default:
			return &op, nil
		}
	}
}

func indexConflict(err error, index string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == index
}

func (r *ExternalOperationRepository) Complete(ctx context.Context, id uuid.UUID, owner string) error {
	const q = `UPDATE external_operations
		SET status = 'done', claimed_at = NULL, claim_owner = NULL, last_error = NULL, updated_at = NOW()
		WHERE id = $1 AND status = 'processing' AND claim_owner = $2`
	if _, err := r.pool.Exec(ctx, q, id, owner); err != nil {
		return fmt.Errorf("complete external operation: %w", err)
	}
	return nil
}

func (r *ExternalOperationRepository) Cancel(ctx context.Context, id uuid.UUID, owner, reason string) error {
	const q = `UPDATE external_operations
		SET status = 'canceled', claimed_at = NULL, claim_owner = NULL, last_error = $3, updated_at = NOW()
		WHERE id = $1 AND status = 'processing' AND claim_owner = $2`
	if _, err := r.pool.Exec(ctx, q, id, owner, truncateOutboxErr(reason)); err != nil {
		return fmt.Errorf("cancel external operation: %w", err)
	}
	return nil
}

func (r *ExternalOperationRepository) Retry(ctx context.Context, id uuid.UUID, owner, lastErr string, nextAttemptAt time.Time) error {
	truncated := truncateOutboxErr(lastErr)
	_, err := r.requeue(ctx, id, owner, &truncated, &nextAttemptAt, nil)
	return err
}

func (r *ExternalOperationRepository) ReleaseToPending(ctx context.Context, id uuid.UUID, owner string) error {
	_, err := r.requeue(ctx, id, owner, nil, nil, nil)
	return err
}

func (r *ExternalOperationRepository) RecoverStaleProcessing(ctx context.Context, staleBefore time.Time) (int64, error) {
	reason := "recovered stale processing claim"
	return r.requeue(ctx, uuid.Nil, "", &reason, nil, &staleBefore)
}

// A newer edit can already occupy the pending slot. Fold it into the returning
// claim atomically, retaining the original deletion baseline and the latest edit.
// A terminal failure leaves the newer edit independent. Only failures cost an attempt.
func (r *ExternalOperationRepository) requeue(ctx context.Context, id uuid.UUID, owner string, lastErr *string, next, staleBefore *time.Time) (int64, error) {
	const q = `
		WITH claimed AS (
			SELECT id, business_id, kind, attempts + ($3::text IS NOT NULL)::int AS tries, max_attempts
			FROM external_operations
			WHERE status = 'processing' AND (
				($5::timestamptz IS NULL AND id = $1 AND claim_owner = $2)
				OR claimed_at < $5
			)
			FOR UPDATE
		), merged AS (
			UPDATE external_operations p
			SET status = 'canceled', last_error = 'merged into returning claim', updated_at = NOW()
			FROM claimed c
			WHERE p.business_id = c.business_id AND p.kind = c.kind
			  AND p.status = 'pending' AND c.tries < c.max_attempts
			RETURNING c.id, p.payload
		)
		UPDATE external_operations o
		SET status = CASE WHEN c.tries >= c.max_attempts THEN 'failed' ELSE 'pending' END,
		    attempts = c.tries, claimed_at = NULL, claim_owner = NULL,
		    last_error = COALESCE($3, o.last_error), updated_at = NOW(),
		    next_attempt_at = CASE WHEN $5 IS NOT NULL THEN NOW() + INTERVAL '1 minute'
		                           ELSE COALESCE($4::timestamptz, NOW()) END,
		    payload = CASE WHEN m.id IS NULL THEN o.payload
		                   WHEN o.kind = 'sync_special_dates' THEN
		                       jsonb_build_object('previous', COALESCE(o.payload->'previous', m.payload->'previous'),
		                                          'current', m.payload->'current')
		                   ELSE m.payload END
		FROM claimed c LEFT JOIN merged m ON m.id = c.id
		WHERE o.id = c.id`
	for {
		tag, err := r.pool.Exec(ctx, q, id, owner, lastErr, next, staleBefore)
		if indexConflict(err, "idx_external_operations_pending_coalesce") {
			// A new enqueue committed after the snapshot. Include it in the merge.
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("requeue external operation: %w", err)
		}
		return tag.RowsAffected(), nil
	}
}
