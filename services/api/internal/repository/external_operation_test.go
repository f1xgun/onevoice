package repository

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v4"
	"github.com/stretchr/testify/require"
)

func TestExternalOperationClaimRetriesOnlyConcurrentBusinessConflict(t *testing.T) {
	mock, err := pgxmock.NewPool()
	require.NoError(t, err)
	t.Cleanup(mock.Close)
	r := NewExternalOperationRepository(mock)
	const claim = "WITH due AS"
	mock.ExpectQuery(claim).WithArgs("worker").WillReturnError(&pgconn.PgError{
		Code: "23505", ConstraintName: "idx_external_operations_one_active",
	})
	mock.ExpectQuery(claim).WithArgs("worker").WillReturnError(pgx.ErrNoRows)
	op, err := r.ClaimNext(t.Context(), "worker")
	require.NoError(t, err)
	require.Nil(t, op)

	other := &pgconn.PgError{Code: "23505", ConstraintName: "unrelated"}
	mock.ExpectQuery(claim).WithArgs("worker").WillReturnError(other)
	_, err = r.ClaimNext(t.Context(), "worker")
	require.ErrorIs(t, err, other)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestExternalOperationReleaseRetriesConcurrentEnqueue(t *testing.T) {
	mock, err := pgxmock.NewPool()
	require.NoError(t, err)
	t.Cleanup(mock.Close)
	id := uuid.New()
	args := []any{id, "worker", pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()}
	mock.ExpectExec("WITH claimed AS").WithArgs(args...).WillReturnError(&pgconn.PgError{
		Code: "23505", ConstraintName: "idx_external_operations_pending_coalesce",
	})
	mock.ExpectExec("WITH claimed AS").WithArgs(args...).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	require.NoError(t, NewExternalOperationRepository(mock).ReleaseToPending(t.Context(), id, "worker"))
	require.NoError(t, mock.ExpectationsWereMet())
}
