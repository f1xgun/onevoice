// Package service — account_deletion.go.
//
// AccountDeletionService implements the 30-day soft-delete grace period that
// closes 152-ФЗ Art. 21 ("right to erasure") and the user-recovery window in
// a single timer. See docs/services/account-deletion.md for business rules,
// lifecycle, threat-model bindings (T-DEL-01..08), and transaction
// boundaries.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/f1xgun/onevoice/pkg/audit"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/email/templates"
	"github.com/f1xgun/onevoice/services/api/internal/repository"
)

const (
	// deletionGraceDays is the legal-ceiling-plus-user-recovery window
	// (152-ФЗ Art. 21 30-day operator deadline doubles as the
	// user-recoverable window).
	deletionGraceDays = 30
	// deletionT7OffsetDays is the offset from deletion_requested_at when
	// the T-7 warning email is enqueued via EnqueueDeferred (30 - 7).
	deletionT7OffsetDays = 23
	// defaultWarnScanWindow is the fallback width of the WarningSweeper scan
	// window when no tick interval is injected. It is set wide enough to never
	// be narrower than the production sweep cadence (see cmd/main.go
	// deletionWarningTick), so no user's T-7 moment can fall in a gap between
	// ticks. SetWarnScanWindow overrides it with the actual tick + jitter slack.
	defaultWarnScanWindow = 7 * time.Hour
	// systemOwnerRoleID — RBAC owner-role UUID seeded by migration 000007;
	// hardcoded because the FK target is fixed at migration time.
	systemOwnerRoleID = "00000000-0000-0000-0000-000000000001"
)

// SoleOwnerBusiness is one entry in the 409 response body when
// DELETE /users/me is rejected because the user is the sole OWNER.
type SoleOwnerBusiness struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// ErrSoleOwnerBusinesses is the typed error returned by RequestDeletion when
// the user is the sole OWNER of at least one business; carries the list so
// the handler can write the 409 body without a second query.
type ErrSoleOwnerBusinesses struct {
	Businesses []SoleOwnerBusiness
}

// Error implements error.
func (e *ErrSoleOwnerBusinesses) Error() string {
	return fmt.Sprintf("account deletion: user is sole owner of %d business(es)", len(e.Businesses))
}

// AccountDeletionUserRepo is the slice of UserRepository surface
// AccountDeletionService needs. Declared as an interface so integration
// tests can substitute the real adapter; production wires
// *repository.UserResetExtAdapter.
type AccountDeletionUserRepo interface {
	GetByIDIncludingDeleted(ctx context.Context, userID uuid.UUID) (*domain.User, error)
	GetByIDIncludingDeletedInTx(ctx context.Context, tx pgx.Tx, userID uuid.UUID) (*domain.User, error)
	RequestDeletionInTx(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error
	CancelDeletion(ctx context.Context, userID uuid.UUID, graceDays int) (bool, error)
	EnumeratePendingDeletionsInTx(ctx context.Context, tx pgx.Tx, before time.Time, limit int) ([]uuid.UUID, error)
	EnumerateUpcomingDeletions(ctx context.Context, fromTime, toTime time.Time, limit int) ([]*domain.User, error)
	HardDeleteInTx(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error
}

type ownerQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

type accountDeletionPool interface {
	PgxBeginner
	ownerQuerier
}

// AccountDeletionService orchestrates request/cancel/sweep flows.
// See docs/services/account-deletion.md.
type AccountDeletionService struct {
	pool          accountDeletionPool
	users         AccountDeletionUserRepo
	conversations domain.ConversationRepository
	outbox        *repository.EmailOutboxRepository
	auditLog      audit.Logger
	graceDays     int
	t7OffsetDays  int
	// warnScanWindow is the width of the WarningSweeper scan window. It must be
	// at least as wide as the sweep tick interval; otherwise a user whose T-7
	// moment falls between two ticks is never enumerated and never warned.
	warnScanWindow time.Duration
}

// NewAccountDeletionService constructs the service; all deps are required.
// graceDays / t7OffsetDays come from the package constants.
func NewAccountDeletionService(
	pool accountDeletionPool,
	users AccountDeletionUserRepo,
	conversations domain.ConversationRepository,
	outbox *repository.EmailOutboxRepository,
	auditLogger audit.Logger,
) *AccountDeletionService {
	return &AccountDeletionService{
		pool:           pool,
		users:          users,
		conversations:  conversations,
		outbox:         outbox,
		auditLog:       auditLogger,
		graceDays:      deletionGraceDays,
		t7OffsetDays:   deletionT7OffsetDays,
		warnScanWindow: defaultWarnScanWindow,
	}
}

// SetWarnScanWindow ties the WarningSweeper scan window to the actual sweep
// tick interval so the two cannot diverge: the window is set to tick + slack
// for tick jitter, guaranteeing every T-7 moment is covered by some tick.
// Callers should pass the same interval the sweeper is scheduled on. A
// non-positive interval is ignored, leaving the safe default in place.
func (s *AccountDeletionService) SetWarnScanWindow(tick time.Duration) {
	if tick <= 0 {
		return
	}
	const jitterSlack = time.Hour
	s.warnScanWindow = tick + jitterSlack
}

// WithGraceDays returns a copy of the service with custom grace + T-7 offset
// durations — for integration tests that compress the 30-day timeline.
func (s *AccountDeletionService) WithGraceDays(graceDays, t7OffsetDays int) *AccountDeletionService {
	cp := *s
	cp.graceDays = graceDays
	cp.t7OffsetDays = t7OffsetDays
	return &cp
}

// RequestDeletion verifies the password (unless reason="consent_withdrawn"),
// enumerates sole-owner businesses, and on success soft-deletes the user in
// one PG TX alongside invitation revoke + confirmation/T-7 outbox enqueue.
// See docs/services/account-deletion.md for the reason-branch semantics,
// returned errors, and audit hooks.
func (s *AccountDeletionService) RequestDeletion(ctx context.Context, userID uuid.UUID, password, clientIP, userAgent, reason string) error {
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		return s.RequestDeletionInTx(ctx, tx, userID, password, reason)
	})
	auditDeletionResult(ctx, s.auditLog, userID, clientIP, userAgent, err)
	return err
}

// Both entry points emit the request or refusal only after the transaction ends.
func auditDeletionResult(ctx context.Context, logger audit.Logger, userID uuid.UUID, ip, ua string, err error) {
	var blocked *ErrSoleOwnerBusinesses
	if err == nil {
		audit.LogDeletionRequested(ctx, logger, userID, ip, ua, nil)
	} else if errors.As(err, &blocked) {
		ids := make([]uuid.UUID, len(blocked.Businesses))
		for i, b := range blocked.Businesses {
			ids[i] = b.ID
		}
		audit.LogSoleOwnerBlocked(ctx, logger, userID, ip, ua, ids)
	}
}

// RequestDeletionInTx stages deletion and notifications in the caller's READ COMMITTED transaction.
func (s *AccountDeletionService) RequestDeletionInTx(ctx context.Context, tx pgx.Tx, userID uuid.UUID, password, reason string) error {
	user, err := s.users.GetByIDIncludingDeletedInTx(ctx, tx, userID)
	if err != nil {
		return err
	}
	if user.DeletionRequestedAt != nil && user.DeletionCanceledAt == nil {
		return domain.ErrDeletionAlreadyPending
	}

	if reason != "consent_withdrawn" {
		if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)); err != nil {
			return domain.ErrInvalidCredentials
		}
	}

	// Serialize co-owners in stable order. The following separate statement
	// gets a fresh snapshot after any competing deletion commits.
	const lockBusinesses = `SELECT b.id FROM businesses b
		JOIN business_members m ON m.business_id = b.id
		WHERE m.user_id = $1 AND m.role_id = $2::uuid AND b.deleted_at IS NULL
		ORDER BY b.id FOR UPDATE OF b`
	if _, err := tx.Exec(ctx, lockBusinesses, userID, systemOwnerRoleID); err != nil {
		return fmt.Errorf("lock owner businesses: %w", err)
	}
	soleOwners, err := enumerateSoleOwnerBusinesses(ctx, tx, userID)
	if err != nil {
		return fmt.Errorf("enumerate sole-owner businesses: %w", err)
	}
	if len(soleOwners) > 0 {
		return &ErrSoleOwnerBusinesses{Businesses: soleOwners}
	}

	if err := s.users.RequestDeletionInTx(ctx, tx, userID); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `UPDATE invitations
	                              SET revoked_at = NOW()
	                            WHERE created_by = $1
	                              AND revoked_at IS NULL
	                              AND accepted_at IS NULL`, userID); err != nil {
		return fmt.Errorf("revoke pending invitations: %w", err)
	}

	scheduledDeletionAt := time.Now().Add(time.Duration(s.graceDays) * 24 * time.Hour)

	confirmIn := repository.OutboxEnqueueInput{
		ToEmail:  user.Email,
		Subject:  templates.DeletionConfirmationSubject,
		BodyText: templates.DeletionConfirmationText(user.Email, scheduledDeletionAt),
		BodyHTML: templates.DeletionConfirmationHTML(user.Email, scheduledDeletionAt),
	}
	if _, err := s.outbox.Enqueue(ctx, tx, confirmIn); err != nil {
		return fmt.Errorf("enqueue confirmation email: %w", err)
	}

	warnIn := repository.OutboxEnqueueInput{
		ToEmail:  user.Email,
		Subject:  templates.DeletionT7WarningSubject,
		BodyText: templates.DeletionT7WarningText(user.Email, scheduledDeletionAt),
		BodyHTML: templates.DeletionT7WarningHTML(user.Email, scheduledDeletionAt),
	}
	t7At := time.Now().Add(time.Duration(s.t7OffsetDays) * 24 * time.Hour)
	if _, err := s.outbox.EnqueueDeferred(ctx, tx, warnIn, t7At); err != nil {
		return fmt.Errorf("enqueue T-7 warning email: %w", err)
	}

	return nil
}

// CancelDeletion atomically clears deleted_at when inside the 30-day window,
// best-effort cancels the pending T-7 outbox row, and audits the cancel.
// See docs/services/account-deletion.md for returned errors.
func (s *AccountDeletionService) CancelDeletion(ctx context.Context, userID uuid.UUID, clientIP, userAgent string) error {
	canceled, err := s.users.CancelDeletion(ctx, userID, s.graceDays)
	if err != nil {
		return err
	}
	if !canceled {
		return domain.ErrAlreadyPurged
	}

	user, getErr := s.users.GetByIDIncludingDeleted(ctx, userID)
	if getErr == nil && user != nil {
		if cancelErr := s.outbox.CancelPendingBySubjectAndRecipient(ctx, user.Email, templates.DeletionT7WarningSubject); cancelErr != nil {
			slog.WarnContext(ctx, "cancel pending T-7 warning failed (non-fatal)", "userID", userID, "err", cancelErr)
		}
	}

	audit.LogDeletionCanceled(ctx, s.auditLog, userID, clientIP, userAgent)
	return nil
}

// EnumerateSoleOwnerBusinesses lists live businesses with no other effective
// owner. Pending deletions still have memberships but cannot count as owners.
func (s *AccountDeletionService) EnumerateSoleOwnerBusinesses(ctx context.Context, userID uuid.UUID) ([]SoleOwnerBusiness, error) {
	return enumerateSoleOwnerBusinesses(ctx, s.pool, userID)
}

func enumerateSoleOwnerBusinesses(ctx context.Context, db ownerQuerier, userID uuid.UUID) ([]SoleOwnerBusiness, error) {
	const q = `SELECT b.id, b.name
	             FROM businesses b
	             JOIN business_members m ON m.business_id = b.id
	            WHERE m.user_id = $1
	              AND m.role_id = $2::uuid
	              AND b.deleted_at IS NULL
	              AND (
	                  SELECT COUNT(*) FROM business_members m2
	                   JOIN users u2 ON u2.id = m2.user_id
	                   WHERE m2.business_id = b.id
	                     AND m2.role_id = $2::uuid
	                     AND (u2.deletion_requested_at IS NULL OR u2.deletion_canceled_at IS NOT NULL)
	              ) = 1
	            ORDER BY b.name ASC`
	rows, err := db.Query(ctx, q, userID, systemOwnerRoleID)
	if err != nil {
		return nil, fmt.Errorf("sole-owner query: %w", err)
	}
	defer rows.Close()
	var out []SoleOwnerBusiness
	for rows.Next() {
		var b SoleOwnerBusiness
		if err := rows.Scan(&b.ID, &b.Name); err != nil {
			return nil, fmt.Errorf("sole-owner scan: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sole-owner rows: %w", err)
	}
	return out, nil
}

// GetScheduledDeletionAt returns deletion_requested_at + graceDays, or zero
// time + nil when no pending deletion exists. Used by the 423 body's
// deletionDate field for an already-pending deletion.
func (s *AccountDeletionService) GetScheduledDeletionAt(ctx context.Context, userID uuid.UUID) (time.Time, error) {
	user, err := s.users.GetByIDIncludingDeleted(ctx, userID)
	if err != nil {
		return time.Time{}, err
	}
	if user.DeletionRequestedAt == nil {
		return time.Time{}, nil
	}
	return user.DeletionRequestedAt.Add(time.Duration(s.graceDays) * 24 * time.Hour), nil
}

const (
	externalCleanupTimeout = 10 * time.Second
	maxCleanupFailures     = 3
)

// HardDeleteSweeper keeps a pending PG row for retry until Mongo cleanup succeeds.
func (s *AccountDeletionService) HardDeleteSweeper(ctx context.Context) (int, error) {
	before := time.Now().Add(-time.Duration(s.graceDays) * 24 * time.Hour)
	return sweepDeletions(ctx, s.pool, before, s.users.EnumeratePendingDeletionsInTx, s.deleteUser)
}

// deleteUser stages the PG deletion and returns cleanup only for a successful delete.
func (s *AccountDeletionService) deleteUser(ctx context.Context, sp pgx.Tx, id uuid.UUID) (func(context.Context) error, error) {
	user, err := s.users.GetByIDIncludingDeletedInTx(ctx, sp, id)
	if err != nil {
		return nil, fmt.Errorf("load user: %w", err)
	}
	if user.DeletionCanceledAt != nil {
		return nil, nil
	}
	if err := audit.LogUserSelfDeletedTx(ctx, sp, id, user.Email); err != nil {
		return nil, err
	}
	if err := s.users.HardDeleteInTx(ctx, sp, id); err != nil {
		return nil, fmt.Errorf("delete user: %w", err)
	}
	return func(ctx context.Context) error {
		_, err := s.conversations.MongoConversationsCleanup(ctx, id.String())
		return err
	}, nil
}

// sweepDeletions isolates each row in a savepoint. External writes cannot be
// rolled back, so cleanup must be idempotent even if the outer commit fails.
func sweepDeletions(ctx context.Context, pool PgxBeginner, before time.Time,
	enumerate func(context.Context, pgx.Tx, time.Time, int) ([]uuid.UUID, error),
	stage func(context.Context, pgx.Tx, uuid.UUID) (func(context.Context) error, error),
) (int, error) {
	const batchSize = 100
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, fmt.Errorf("begin sweeper tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	ids, err := enumerate(ctx, tx, before, batchSize)
	if err != nil {
		return 0, fmt.Errorf("enumerate pending deletions: %w", err)
	}

	purged, failures := 0, 0
	for _, id := range ids {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return 0, fmt.Errorf("begin deletion savepoint: %w", err)
		}
		cleanup, err := stage(ctx, sp, id)
		if err != nil || cleanup == nil {
			if err != nil {
				slog.WarnContext(ctx, "hard deletion failed", "id", id, "err", err)
			}
			if err := sp.Rollback(ctx); err != nil {
				return 0, fmt.Errorf("rollback deletion: %w", err)
			}
			continue
		}

		cleanupCtx, cancel := context.WithTimeout(ctx, externalCleanupTimeout)
		err = cleanup(cleanupCtx)
		cancel()
		if err != nil {
			slog.WarnContext(ctx, "external cleanup failed, deletion pending retry", "id", id, "err", err)
			if err := sp.Rollback(ctx); err != nil {
				return 0, fmt.Errorf("rollback failed cleanup: %w", err)
			}
			failures++
			if failures >= maxCleanupFailures {
				break
			}
			continue
		}
		failures = 0
		if err := sp.Commit(ctx); err != nil {
			return 0, fmt.Errorf("release deletion savepoint: %w", err)
		}
		purged++
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit sweeper tx: %w", err)
	}
	return purged, nil
}

// warningScanWindow returns the (fromTime, toTime] range the WarningSweeper
// enumerates for the given wall clock. toTime is the T-7 instant; fromTime is
// warnScanWindow earlier. The window width equals warnScanWindow, which is kept
// >= the sweep tick interval so no T-7 moment falls in a between-ticks gap.
func (s *AccountDeletionService) warningScanWindow(now time.Time) (fromTime, toTime time.Time) {
	toTime = now.Add(-time.Duration(s.t7OffsetDays) * 24 * time.Hour)
	fromTime = toTime.Add(-s.warnScanWindow)
	return fromTime, toTime
}

// WarningSweeper enqueues the T-7 warning for users whose
// deletion_requested_at falls inside the T-7 scan window; the window is at
// least as wide as the sweep tick so no due warning falls in a between-ticks
// gap. Dedupes via ExistsBySubjectAndRecipient. See
// docs/services/account-deletion.md.
func (s *AccountDeletionService) WarningSweeper(ctx context.Context) (int, error) {
	fromTime, toTime := s.warningScanWindow(time.Now())

	users, err := s.users.EnumerateUpcomingDeletions(ctx, fromTime, toTime, 1000)
	if err != nil {
		return 0, fmt.Errorf("enumerate upcoming deletions: %w", err)
	}

	enqueued := 0
	for _, u := range users {
		exists, err := s.outbox.ExistsBySubjectAndRecipient(ctx, u.Email, templates.DeletionT7WarningSubject)
		if err != nil {
			slog.WarnContext(ctx, "warning sweeper: exists check failed", "email", u.Email, "err", err)
			continue
		}
		if exists {
			continue
		}
		if u.DeletionRequestedAt == nil {
			continue
		}
		deletionAt := u.DeletionRequestedAt.Add(time.Duration(s.graceDays) * 24 * time.Hour)
		in := repository.OutboxEnqueueInput{
			ToEmail:  u.Email,
			Subject:  templates.DeletionT7WarningSubject,
			BodyText: templates.DeletionT7WarningText(u.Email, deletionAt),
			BodyHTML: templates.DeletionT7WarningHTML(u.Email, deletionAt),
		}
		if _, err := s.outbox.Enqueue(ctx, nil, in); err != nil {
			slog.WarnContext(ctx, "warning sweeper: enqueue failed", "email", u.Email, "err", err)
			continue
		}
		enqueued++
	}

	return enqueued, nil
}
