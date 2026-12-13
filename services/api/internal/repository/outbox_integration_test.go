//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// Drains are unscoped, so every connection must see only this test's schema.
func outboxTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	schema := "outbox_" + uuid.NewString()[:8]
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	// Open both worker connections before the race, avoiding connection startup skew.
	cfg.MinConns = 2
	cfg.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	_, err = pool.Exec(t.Context(), "CREATE TABLE businesses (id uuid PRIMARY KEY)")
	require.NoError(t, err)
	for _, name := range []string{"000011_phase_21_email_outbox", "000028_email_outbox_business_id", "000047_external_operations", "000048_email_outbox_claim"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "migrations", "postgres", name+".up.sql"))
		require.NoError(t, err)
		_, err = pool.Exec(t.Context(), string(raw))
		require.NoError(t, err)
	}
	return pool
}

func outboxBusiness(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := pool.Exec(t.Context(), "INSERT INTO businesses VALUES ($1)", id)
	require.NoError(t, err)
	return id
}

func TestExternalOperationCoalescing(t *testing.T) {
	pool := outboxTestPool(t)
	r := NewExternalOperationRepository(pool)
	ctx, id := t.Context(), outboxBusiness(t, pool)
	for _, kind := range []ExternalOperationKind{OpKindSyncBusiness, OpKindSyncSchedule, OpKindSyncSpecialDates} {
		first, second, want := `{"v":1}`, `{"v":2}`, `{"v":2}`
		if kind == OpKindSyncSpecialDates {
			first = `{"previous":["a"],"current":["b"]}`
			second = `{"previous":["b"],"current":[]}`
			want = `{"previous":["a"],"current":[]}`
		}
		require.NoError(t, r.Enqueue(ctx, id, kind, json.RawMessage(first)))
		_, err := pool.Exec(ctx, "UPDATE external_operations SET next_attempt_at = NOW() + INTERVAL '1 hour' WHERE status = 'pending'")
		require.NoError(t, err)
		require.NoError(t, r.Enqueue(ctx, id, kind, json.RawMessage(second)))
		op, err := r.ClaimNext(ctx, "worker")
		require.NoError(t, err)
		require.NotNil(t, op)
		require.Equal(t, kind, op.Kind)
		require.JSONEq(t, want, string(op.Payload))
		require.NoError(t, r.Complete(ctx, op.ID, "worker"))
		empty, err := r.ClaimNext(ctx, "other")
		require.NoError(t, err)
		require.Nil(t, empty)
	}
}

func TestExternalOperationConcurrentClaims(t *testing.T) {
	pool := outboxTestPool(t)
	r := NewExternalOperationRepository(pool)
	ctx, a, b := t.Context(), outboxBusiness(t, pool), outboxBusiness(t, pool)
	require.NoError(t, r.Enqueue(ctx, a, OpKindSyncBusiness, nil))
	require.NoError(t, r.Enqueue(ctx, a, OpKindSyncSchedule, nil))
	// Hold the row lock briefly so both workers can see a snapshot without
	// an active claim, even on an otherwise idle test server.
	_, err := pool.Exec(ctx, `
		CREATE FUNCTION delay_claim() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_sleep(0.02);
			RETURN NEW;
		END $$;
		CREATE TRIGGER overlap_claims BEFORE UPDATE ON external_operations
			FOR EACH ROW WHEN (NEW.status = 'processing') EXECUTE FUNCTION delay_claim()`)
	require.NoError(t, err)
	type result struct {
		op    *ExternalOperation
		owner string
		err   error
	}
	start, results := make(chan struct{}), make(chan result, 2)
	for _, owner := range []string{"one", "two"} {
		go func() {
			<-start
			op, err := r.ClaimNext(ctx, owner)
			results <- result{op, owner, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	if first.op == nil {
		first, second = second, first
	}
	require.NotNil(t, first.op)
	require.Nil(t, second.op)
	require.Equal(t, a, first.op.BusinessID)
	require.NoError(t, r.Enqueue(ctx, b, OpKindSyncBusiness, nil))
	other, err := r.ClaimNext(ctx, second.owner)
	require.NoError(t, err)
	require.NotNil(t, other)
	require.Equal(t, b, other.BusinessID)
	require.NoError(t, r.Complete(ctx, first.op.ID, first.owner))
	next, err := r.ClaimNext(ctx, first.owner)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, a, next.BusinessID)
	require.NotEqual(t, first.op.Kind, next.Kind)
}

func TestExternalOperationFencingAndRetry(t *testing.T) {
	pool := outboxTestPool(t)
	r := NewExternalOperationRepository(pool)
	ctx, id := t.Context(), outboxBusiness(t, pool)
	require.NoError(t, r.Enqueue(ctx, id, OpKindSyncSpecialDates, json.RawMessage(`{"previous":["a"],"current":["b"]}`)))
	op, err := r.ClaimNext(ctx, "old")
	require.NoError(t, err)
	require.NotNil(t, op)
	require.NoError(t, r.Enqueue(ctx, id, op.Kind, json.RawMessage(`{"previous":["b"],"current":["c"]}`)))
	require.NoError(t, r.ReleaseToPending(ctx, op.ID, "old"))
	again, err := r.ClaimNext(ctx, "new")
	require.NoError(t, err)
	require.NotNil(t, again)
	require.Equal(t, op.ID, again.ID)
	require.Zero(t, again.Attempts)
	require.JSONEq(t, `{"previous":["a"],"current":["c"]}`, string(again.Payload))
	require.NoError(t, r.Complete(ctx, op.ID, "old"))
	require.NoError(t, r.Cancel(ctx, op.ID, "old", "late"))
	require.NoError(t, r.ReleaseToPending(ctx, op.ID, "old"))
	require.NoError(t, r.Retry(ctx, op.ID, "old", "late", time.Now()))
	var good bool
	check := func(predicate string) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, "SELECT "+predicate+" FROM external_operations WHERE id=$1", op.ID).Scan(&good))
		require.True(t, good, predicate)
	}
	check("status='processing' AND claim_owner='new' AND attempts=0 AND last_error IS NULL")
	require.NoError(t, r.Retry(ctx, op.ID, "new", "transient", time.Now().Add(time.Hour)))
	check("status='pending' AND claimed_at IS NULL AND claim_owner IS NULL AND attempts=1 AND last_error='transient'")
	empty, err := r.ClaimNext(ctx, "later")
	require.NoError(t, err)
	require.Nil(t, empty)
	_, err = pool.Exec(ctx, "UPDATE external_operations SET next_attempt_at=NOW(), max_attempts=2 WHERE id=$1", op.ID)
	require.NoError(t, err)
	again, err = r.ClaimNext(ctx, "last")
	require.NoError(t, err)
	require.NotNil(t, again)
	require.NoError(t, r.Retry(ctx, op.ID, "last", "final", time.Now()))
	check("status='failed' AND attempts=2 AND last_error='final' AND claim_owner IS NULL AND claimed_at IS NULL")
}

func TestExternalOperationRecovery(t *testing.T) {
	pool := outboxTestPool(t)
	r := NewExternalOperationRepository(pool)
	ctx := t.Context()
	ops := make([]*ExternalOperation, 0, 3)
	for i := 0; i < 3; i++ {
		require.NoError(t, r.Enqueue(ctx, outboxBusiness(t, pool), OpKindSyncBusiness, nil))
		op, err := r.ClaimNext(ctx, "crashed")
		require.NoError(t, err)
		require.NotNil(t, op)
		ops = append(ops, op)
	}
	_, err := pool.Exec(ctx, `UPDATE external_operations SET claimed_at=NOW()-INTERVAL '10 minutes',
		attempts=CASE WHEN id=$1 THEN max_attempts-1 ELSE 0 END WHERE id<>$2`, ops[1].ID, ops[2].ID)
	require.NoError(t, err)
	n, err := r.RecoverStaleProcessing(ctx, time.Now().Add(-5*time.Minute))
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	for i, status := range []string{"pending", "failed"} {
		var ok bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT status=$2 AND attempts=$3 AND claimed_at IS NULL
			AND claim_owner IS NULL AND last_error='recovered stale processing claim'
			AND next_attempt_at=updated_at+INTERVAL '1 minute' FROM external_operations WHERE id=$1`,
			ops[i].ID, status, []int{1, 5}[i]).Scan(&ok))
		require.True(t, ok)
	}
	require.NoError(t, r.Cancel(ctx, ops[2].ID, "crashed", "missing"))
	var canceled bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT status='canceled' AND last_error='missing' AND claim_owner IS NULL
		AND claimed_at IS NULL FROM external_operations WHERE id=$1`, ops[2].ID).Scan(&canceled))
	require.True(t, canceled)
}

func TestEmailOutboxConcurrentDrainAndRecovery(t *testing.T) {
	pool := outboxTestPool(t)
	r := NewEmailOutboxRepository(pool)
	ctx := t.Context()
	in := OutboxEnqueueInput{ToEmail: "user@example.test", Subject: "test", BodyText: "body", BodyHTML: "html"}
	for i := 0; i < 8; i++ {
		_, err := r.Enqueue(ctx, nil, in)
		require.NoError(t, err)
	}
	_, err := r.EnqueueDeferred(ctx, nil, in, time.Now().Add(time.Hour))
	require.NoError(t, err)
	type result struct {
		rows []OutboxRow
		err  error
	}
	start, results := make(chan struct{}), make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			rows, err := r.DrainPending(ctx, 4)
			results <- result{rows, err}
		}()
	}
	close(start)
	claims := map[uuid.UUID]*time.Time{}
	seen := map[uuid.UUID]bool{}
	ids := make([]uuid.UUID, 0, 8)
	for i := 0; i < 2; i++ {
		got := <-results
		require.NoError(t, got.err)
		require.Len(t, got.rows, 4)
		for _, row := range got.rows {
			require.False(t, seen[row.ID])
			seen[row.ID] = true
			require.NotNil(t, row.ClaimedAt)
			claims[row.ID] = row.ClaimedAt
			ids = append(ids, row.ID)
		}
	}
	rows, err := r.DrainPending(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, rows)
	var claimed int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM email_outbox WHERE status='processing' AND claimed_at IS NOT NULL").Scan(&claimed))
	require.Equal(t, 8, claimed)

	require.NoError(t, r.MarkSent(ctx, ids[0], "job", claims[ids[0]]))
	require.NoError(t, r.Reschedule(ctx, ids[1], 0, "temporary", 5, claims[ids[1]]))
	require.NoError(t, r.MarkFailed(ctx, ids[2], "permanent", claims[ids[2]]))
	require.NoError(t, r.MarkSentStranded(ctx, ids[3], claims[ids[3]]))
	require.NoError(t, r.Reschedule(ctx, ids[4], 4, "final", 5, claims[ids[4]]))
	require.NoError(t, r.MarkSentStranded(ctx, ids[5], claims[ids[5]]))
	for i, status := range []string{"sent", "pending", "failed", "sent", "failed", "sent"} {
		var ok bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT status=$2 AND claimed_at IS NULL
			AND (status <> 'pending' OR next_attempt_at > NOW()) AND body_text=$3
			FROM email_outbox WHERE id=$1`, ids[i], status, map[int]string{1: "body"}[i]).Scan(&ok))
		require.True(t, ok, "transition %d", i)
	}

	_, err = pool.Exec(ctx, "UPDATE email_outbox SET claimed_at=NOW()-INTERVAL '10 minutes' WHERE id=$1", ids[6])
	require.NoError(t, err)
	n, err := r.RecoverStaleProcessing(ctx, time.Now().Add(-5*time.Minute))
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	var recovered bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT status='pending' AND claimed_at IS NULL FROM email_outbox WHERE id=$1", ids[6]).Scan(&recovered))
	require.True(t, recovered)
	rows, err = r.DrainPending(ctx, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, ids[6], rows[0].ID)
	require.Equal(t, in.BodyText, rows[0].BodyText)
	require.Zero(t, rows[0].Attempts)
	require.NoError(t, r.MarkSent(ctx, ids[6], "late", claims[ids[6]]))
	require.NoError(t, r.MarkFailed(ctx, ids[6], "late", claims[ids[6]]))
	require.NoError(t, r.Reschedule(ctx, ids[6], 0, "late", 5, claims[ids[6]]))
	var intact bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT status='processing' AND claimed_at=$2 AND body_text='body' FROM email_outbox WHERE id=$1", ids[6], rows[0].ClaimedAt).Scan(&intact))
	require.True(t, intact)
}
