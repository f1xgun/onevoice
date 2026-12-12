package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/f1xgun/onevoice/pkg/audit"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/email/templates"
	"github.com/f1xgun/onevoice/services/api/internal/repository"
)

// BusinessDeletionRepo is the tx-aware slice of the business repository that
// BusinessDeletionService consumes. Declared as an interface so tests can
// substitute a double; production wires *repository.BusinessDeletionExtAdapter.
type BusinessDeletionRepo interface {
	GetByIDIncludingDeleted(ctx context.Context, businessID uuid.UUID) (*domain.Business, error)
	GetByIDIncludingDeletedInTx(ctx context.Context, tx pgx.Tx, businessID uuid.UUID) (*domain.Business, error)
	RequestDeletionInTx(ctx context.Context, tx pgx.Tx, businessID uuid.UUID) error
	CancelDeletion(ctx context.Context, businessID uuid.UUID, graceDays int) (bool, error)
	EnumeratePendingDeletionsInTx(ctx context.Context, tx pgx.Tx, before time.Time, limit int) ([]uuid.UUID, error)
	HardDeleteInTx(ctx context.Context, tx pgx.Tx, businessID uuid.UUID) error
}

// BusinessOwnerChecker reports whether userID holds the system OWNER role in
// businessID. Satisfied by domain.BusinessMembershipRepository.
type BusinessOwnerChecker interface {
	GetByBusinessUser(ctx context.Context, businessID, userID uuid.UUID) (*domain.BusinessMember, error)
}

// ObjectPurger removes a tenant's uploaded objects (e.g. logos) on hard-delete
// so 152-ФЗ erasure also reclaims the publicly-readable storage objects.
// Satisfied by *storage.MinioClient.
type ObjectPurger interface {
	DeletePrefix(ctx context.Context, prefix string) error
}

// BusinessPendingToolCallPurger removes a tenant's HITL approval batches on
// hard-delete so 152-ФЗ erasure also drops each batch's business_id + user_id +
// ModelMessages snapshot (a full conversation-history PII copy). Batches live in
// the pending_tool_calls collection that MongoBusinessCleanup never touches, are
// unreachable by any read path once the business is gone, and a "preparing"
// orphan carries no expires_at so the TTL sweep never reaps it. Satisfied by
// domain.PendingToolCallRepository.
type BusinessPendingToolCallPurger interface {
	DeleteByBusinessID(ctx context.Context, businessID string) (int64, error)
}

// BusinessOwnerEmailResolver resolves the requesting owner's email so the
// confirmation + T-7 emails can be addressed. Satisfied by
// domain.UserRepository. Member fan-out is intentionally NOT done — only the
// requesting owner is notified.
type BusinessOwnerEmailResolver interface {
	GetByID(ctx context.Context, userID uuid.UUID) (*domain.User, error)
}

// BusinessDeletionOutbox is the slice of the email outbox repository the
// deletion flows use: enqueue the confirmation + deferred T-7 rows on request,
// and cancel the pending T-7 row on cancel. Declared as an interface so tests
// can substitute a double; production wires *repository.EmailOutboxRepository.
type BusinessDeletionOutbox interface {
	Enqueue(ctx context.Context, tx pgx.Tx, in repository.OutboxEnqueueInput) (uuid.UUID, error)
	EnqueueDeferred(ctx context.Context, tx pgx.Tx, in repository.OutboxEnqueueInput, nextAttemptAt time.Time) (uuid.UUID, error)
	CancelPendingBusinessT7ByRecipient(ctx context.Context, toEmail, subject string, businessID uuid.UUID) error
}

// BusinessDeletionService orchestrates the organization request/cancel/sweep
// flows. Mirrors AccountDeletionService — same 30-day grace, same audit + email
// structure — but gated to members holding the system OWNER role.
type BusinessDeletionService struct {
	pool          PgxBeginner
	businesses    BusinessDeletionRepo
	members       BusinessOwnerChecker
	users         BusinessOwnerEmailResolver
	conversations domain.ConversationRepository
	pending       BusinessPendingToolCallPurger
	outbox        BusinessDeletionOutbox
	auditLog      audit.Logger
	objectStore   ObjectPurger // optional; reclaims uploaded objects on hard-delete
	graceDays     int
	t7OffsetDays  int
}

// SetObjectStore wires the object store used to purge a tenant's uploaded
// objects on hard-delete. Optional — when nil, hard-delete skips object
// cleanup (PG/Mongo rows are still removed). Set after construction so existing
// call sites don't churn.
func (s *BusinessDeletionService) SetObjectStore(p ObjectPurger) {
	s.objectStore = p
}

// NewBusinessDeletionService constructs the service; all deps are required.
// graceDays / t7OffsetDays come from the shared deletion constants.
func NewBusinessDeletionService(
	pool PgxBeginner,
	businesses BusinessDeletionRepo,
	members BusinessOwnerChecker,
	users BusinessOwnerEmailResolver,
	conversations domain.ConversationRepository,
	pending BusinessPendingToolCallPurger,
	outbox BusinessDeletionOutbox,
	auditLogger audit.Logger,
) *BusinessDeletionService {
	return &BusinessDeletionService{
		pool:          pool,
		businesses:    businesses,
		members:       members,
		users:         users,
		conversations: conversations,
		pending:       pending,
		outbox:        outbox,
		auditLog:      auditLogger,
		graceDays:     deletionGraceDays,
		t7OffsetDays:  deletionT7OffsetDays,
	}
}

// WithGraceDays returns a copy of the service with custom grace + T-7 offset
// durations — for integration tests that compress the 30-day timeline.
func (s *BusinessDeletionService) WithGraceDays(graceDays, t7OffsetDays int) *BusinessDeletionService {
	cp := *s
	cp.graceDays = graceDays
	cp.t7OffsetDays = t7OffsetDays
	return &cp
}

// requireOwner returns ErrNotBusinessOwner unless actorUserID holds the system
// OWNER role in businessID. ErrMembershipNotFound also maps to ErrNotBusinessOwner
// (the access middleware already verified membership; a missing row here means a
// non-owner role).
func (s *BusinessDeletionService) requireOwner(ctx context.Context, businessID, actorUserID uuid.UUID) error {
	member, err := s.members.GetByBusinessUser(ctx, businessID, actorUserID)
	if err != nil {
		if errors.Is(err, domain.ErrMembershipNotFound) {
			return domain.ErrNotBusinessOwner
		}
		return fmt.Errorf("load membership: %w", err)
	}
	if member.RoleID.String() != systemOwnerRoleID {
		return domain.ErrNotBusinessOwner
	}
	return nil
}

// RequestDeletion owner-gates then soft-deletes the organization in one PG TX,
// enqueueing the confirmation + deferred T-7 emails to the requesting owner.
// Returns ErrNotBusinessOwner (403), ErrBusinessDeletionAlreadyPending (423),
// or ErrBusinessNotFound (404).
func (s *BusinessDeletionService) RequestDeletion(ctx context.Context, actorUserID, businessID uuid.UUID, clientIP, userAgent string) error {
	if err := s.requireOwner(ctx, businessID, actorUserID); err != nil {
		if errors.Is(err, domain.ErrNotBusinessOwner) {
			audit.LogBusinessNotOwnerBlocked(ctx, s.auditLog, businessID, actorUserID, clientIP, userAgent)
		}
		return err
	}

	business, err := s.businesses.GetByIDIncludingDeleted(ctx, businessID)
	if err != nil {
		return err
	}
	if business.DeletionRequestedAt != nil && business.DeletionCanceledAt == nil {
		return domain.ErrBusinessDeletionAlreadyPending
	}

	ownerEmail := ""
	ownerLocale := ""
	if owner, ownerErr := s.users.GetByID(ctx, actorUserID); ownerErr == nil && owner != nil {
		ownerEmail = owner.Email
		ownerLocale = owner.PreferredLocale
	} else if ownerErr != nil {
		slog.WarnContext(ctx, "resolve owner email failed (sending no email)", "userID", actorUserID, "err", ownerErr)
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin business deletion tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := s.businesses.RequestDeletionInTx(ctx, tx, businessID); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `UPDATE invitations
	                              SET revoked_at = NOW()
	                            WHERE business_id = $1
	                              AND revoked_at IS NULL
	                              AND accepted_at IS NULL`, businessID); err != nil {
		return fmt.Errorf("revoke pending invitations: %w", err)
	}

	scheduledDeletionAt := time.Now().Add(time.Duration(s.graceDays) * 24 * time.Hour)

	if ownerEmail != "" {
		confirmIn := repository.OutboxEnqueueInput{
			ToEmail:    ownerEmail,
			Subject:    templates.BusinessDeletionConfirmationSubject(ownerLocale),
			BodyText:   templates.BusinessDeletionConfirmationText(ownerLocale, business.Name, scheduledDeletionAt),
			BodyHTML:   templates.BusinessDeletionConfirmationHTML(ownerLocale, business.Name, scheduledDeletionAt),
			BusinessID: &businessID,
		}
		if _, err := s.outbox.Enqueue(ctx, tx, confirmIn); err != nil {
			return fmt.Errorf("enqueue confirmation email: %w", err)
		}

		warnIn := repository.OutboxEnqueueInput{
			ToEmail:    ownerEmail,
			Subject:    templates.BusinessDeletionT7WarningSubject(ownerLocale),
			BodyText:   templates.BusinessDeletionT7WarningText(ownerLocale, business.Name, scheduledDeletionAt),
			BodyHTML:   templates.BusinessDeletionT7WarningHTML(ownerLocale, business.Name, scheduledDeletionAt),
			BusinessID: &businessID,
		}
		t7At := time.Now().Add(time.Duration(s.t7OffsetDays) * 24 * time.Hour)
		if _, err := s.outbox.EnqueueDeferred(ctx, tx, warnIn, t7At); err != nil {
			return fmt.Errorf("enqueue T-7 warning email: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit business deletion tx: %w", err)
	}

	audit.LogBusinessDeletionRequested(ctx, s.auditLog, businessID, actorUserID, clientIP, userAgent)
	return nil
}

// CancelDeletion owner-gates then atomically clears deleted_at when inside the
// 30-day window. Returns ErrNotBusinessOwner (403),
// ErrNoBusinessDeletionPending (404), or ErrBusinessAlreadyPurged (410).
func (s *BusinessDeletionService) CancelDeletion(ctx context.Context, actorUserID, businessID uuid.UUID, clientIP, userAgent string) error {
	if err := s.requireOwner(ctx, businessID, actorUserID); err != nil {
		if errors.Is(err, domain.ErrNotBusinessOwner) {
			audit.LogBusinessNotOwnerBlocked(ctx, s.auditLog, businessID, actorUserID, clientIP, userAgent)
		}
		return err
	}

	canceled, err := s.businesses.CancelDeletion(ctx, businessID, s.graceDays)
	if err != nil {
		return err
	}
	if !canceled {
		return domain.ErrBusinessAlreadyPurged
	}

	s.cancelPendingT7Warning(ctx, actorUserID, businessID)

	audit.LogBusinessDeletionCanceled(ctx, s.auditLog, businessID, actorUserID, clientIP, userAgent)
	return nil
}

// cancelPendingT7Warning best-effort cancels the deferred T-7 warning row that
// RequestDeletion enqueued, so the worker doesn't email "your organization will
// be deleted in 7 days" ~23 days after the owner cancels. The cancel is scoped
// to this organization's business_id so a sibling organization with its own
// still-scheduled T-7 warning (same owner email + subject) is left untouched —
// an owner with two pending organization deletions who restores one must not
// lose the other's advance-notice email. The T-7 subject is locale-dependent:
// when the owner's locale resolves, cancel that variant; when the owner email or
// locale can't be resolved, cancel both subject variants so the pending row is
// caught regardless. Non-fatal — never fails the cancel.
func (s *BusinessDeletionService) cancelPendingT7Warning(ctx context.Context, actorUserID, businessID uuid.UUID) {
	owner, ownerErr := s.users.GetByID(ctx, actorUserID)
	if ownerErr != nil || owner == nil || owner.Email == "" {
		if ownerErr != nil {
			slog.WarnContext(ctx, "resolve owner email failed (skipping T-7 cancel)", "businessID", businessID, "userID", actorUserID, "err", ownerErr)
		}
		return
	}

	subjects := []string{templates.BusinessDeletionT7WarningSubject(owner.PreferredLocale)}
	if owner.PreferredLocale == "" {
		subjects = []string{
			templates.BusinessDeletionT7WarningSubject("ru"),
			templates.BusinessDeletionT7WarningSubject("en"),
		}
	}
	for _, subject := range subjects {
		if cancelErr := s.outbox.CancelPendingBusinessT7ByRecipient(ctx, owner.Email, subject, businessID); cancelErr != nil {
			slog.WarnContext(ctx, "cancel pending T-7 warning failed (non-fatal)", "businessID", businessID, "userID", actorUserID, "err", cancelErr)
		}
	}
}

// GetScheduledDeletionAt returns deletion_requested_at + graceDays, or zero time
// + nil when no pending deletion exists. Used by the 423 body's deletionDate.
func (s *BusinessDeletionService) GetScheduledDeletionAt(ctx context.Context, businessID uuid.UUID) (time.Time, error) {
	business, err := s.businesses.GetByIDIncludingDeleted(ctx, businessID)
	if err != nil {
		return time.Time{}, err
	}
	if business.DeletionRequestedAt == nil {
		return time.Time{}, nil
	}
	return business.DeletionRequestedAt.Add(time.Duration(s.graceDays) * 24 * time.Hour), nil
}

// HardDeleteSweeper retries pending organizations until every datastore is clean.
func (s *BusinessDeletionService) HardDeleteSweeper(ctx context.Context) (int, error) {
	before := time.Now().Add(-time.Duration(s.graceDays) * 24 * time.Hour)
	return sweepDeletions(ctx, s.pool, before, s.businesses.EnumeratePendingDeletionsInTx, s.deleteBusiness)
}

func (s *BusinessDeletionService) deleteBusiness(ctx context.Context, sp pgx.Tx, id uuid.UUID) (func(context.Context) error, error) {
	business, err := s.businesses.GetByIDIncludingDeletedInTx(ctx, sp, id)
	if err != nil {
		return nil, fmt.Errorf("load business: %w", err)
	}
	if business.DeletionCanceledAt != nil {
		return nil, nil
	}
	if err := audit.LogBusinessSelfDeletedTx(ctx, sp, id, business.Name); err != nil {
		return nil, err
	}
	if err := s.businesses.HardDeleteInTx(ctx, sp, id); err != nil {
		return nil, fmt.Errorf("delete business: %w", err)
	}
	return func(ctx context.Context) error {
		return s.purgeDatastores(ctx, id, business.Name)
	}, nil
}

func (s *BusinessDeletionService) purgeDatastores(ctx context.Context, id uuid.UUID, name string) error {
	if _, err := s.conversations.MongoBusinessCleanup(ctx, id.String(), name); err != nil {
		return fmt.Errorf("clean business documents: %w", err)
	}
	if err := s.purgePendingToolCalls(ctx, id); err != nil {
		return fmt.Errorf("delete pending tool calls: %w", err)
	}
	return s.purgeObjects(ctx, id)
}

// Pending HITL batches contain separate copies of the conversation history.
func (s *BusinessDeletionService) purgePendingToolCalls(ctx context.Context, businessID uuid.UUID) error {
	if s.pending == nil {
		return nil
	}
	_, err := s.pending.DeleteByBusinessID(ctx, businessID.String())
	return err
}

func (s *BusinessDeletionService) purgeObjects(ctx context.Context, businessID uuid.UUID) error {
	if s.objectStore == nil {
		return nil
	}
	return s.objectStore.DeletePrefix(ctx, fmt.Sprintf("businesses/%s/", businessID))
}
