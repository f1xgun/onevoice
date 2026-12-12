package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/audit"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/email/templates"
	"github.com/f1xgun/onevoice/services/api/internal/repository"
)

// fakeOwnerResolver returns a configurable owner user for the T-7 cancel path.
type fakeOwnerResolver struct {
	user *domain.User
	err  error
}

func (f *fakeOwnerResolver) GetByID(_ context.Context, _ uuid.UUID) (*domain.User, error) {
	return f.user, f.err
}

// fakeDeletionOutbox records the (toEmail, subject) pairs passed to the cancel
// call so a test can assert the pending T-7 row was targeted, and tallies the
// per-business cancel calls so a test can assert sibling organizations are not
// over-canceled. Enqueue paths are no-ops — they're only exercised by
// integration tests.
type fakeDeletionOutbox struct {
	canceledSubjectsByEmail map[string][]string
	canceledByBusiness      map[uuid.UUID]int
}

func (f *fakeDeletionOutbox) Enqueue(_ context.Context, _ pgx.Tx, _ repository.OutboxEnqueueInput) (uuid.UUID, error) {
	return uuid.Nil, nil
}

func (f *fakeDeletionOutbox) EnqueueDeferred(_ context.Context, _ pgx.Tx, _ repository.OutboxEnqueueInput, _ time.Time) (uuid.UUID, error) {
	return uuid.Nil, nil
}

func (f *fakeDeletionOutbox) CancelPendingBusinessT7ByRecipient(_ context.Context, toEmail, subject string, businessID uuid.UUID) error {
	if f.canceledSubjectsByEmail == nil {
		f.canceledSubjectsByEmail = map[string][]string{}
	}
	if f.canceledByBusiness == nil {
		f.canceledByBusiness = map[uuid.UUID]int{}
	}
	f.canceledSubjectsByEmail[toEmail] = append(f.canceledSubjectsByEmail[toEmail], subject)
	f.canceledByBusiness[businessID]++
	return nil
}

// The production adapter must satisfy BusinessDeletionRepo, including the
// tx-aware read the sweeper now uses. A compile-time check so a signature
// drift between the interface and the adapter fails the build, not at runtime.
var _ BusinessDeletionRepo = (*repository.BusinessDeletionExtAdapter)(nil)

// fakeBusinessDeletionRepo is an in-memory BusinessDeletionRepo double.
type fakeBusinessDeletionRepo struct {
	business        *domain.Business
	canceled        bool
	cancelErr       error
	getErr          error
	requestCalled   bool
	enumerateResult []uuid.UUID
	blocked         uuid.UUID
}

func (f *fakeBusinessDeletionRepo) GetByIDIncludingDeleted(_ context.Context, _ uuid.UUID) (*domain.Business, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.business, nil
}

func (f *fakeBusinessDeletionRepo) GetByIDIncludingDeletedInTx(_ context.Context, _ pgx.Tx, _ uuid.UUID) (*domain.Business, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.business, nil
}

func (f *fakeBusinessDeletionRepo) RequestDeletionInTx(_ context.Context, _ pgx.Tx, _ uuid.UUID) error {
	f.requestCalled = true
	return nil
}

func (f *fakeBusinessDeletionRepo) CancelDeletion(_ context.Context, _ uuid.UUID, _ int) (bool, error) {
	return f.canceled, f.cancelErr
}

func (f *fakeBusinessDeletionRepo) EnumeratePendingDeletionsInTx(_ context.Context, _ pgx.Tx, _ time.Time, _ int) ([]uuid.UUID, error) {
	return f.enumerateResult, nil
}

func (f *fakeBusinessDeletionRepo) HardDeleteInTx(_ context.Context, _ pgx.Tx, id uuid.UUID) error {
	if id == f.blocked {
		return errors.New("foreign key")
	}
	return nil
}

// fakeOwnerChecker returns a configurable membership for requireOwner tests.
type fakeOwnerChecker struct {
	member *domain.BusinessMember
	err    error
}

func (f *fakeOwnerChecker) GetByBusinessUser(_ context.Context, _, _ uuid.UUID) (*domain.BusinessMember, error) {
	return f.member, f.err
}

func ownerMember(roleID string) *domain.BusinessMember {
	return &domain.BusinessMember{RoleID: uuid.MustParse(roleID)}
}

// TestRequireOwner_OwnerRolePasses verifies the OWNER role UUID passes the gate.
func TestRequireOwner_OwnerRolePasses(t *testing.T) {
	s := &BusinessDeletionService{
		members:   &fakeOwnerChecker{member: ownerMember(systemOwnerRoleID)},
		graceDays: 30,
	}
	require.NoError(t, s.requireOwner(context.Background(), uuid.New(), uuid.New()))
}

// TestRequireOwner_NonOwnerRoleBlocked verifies a non-owner role is rejected.
func TestRequireOwner_NonOwnerRoleBlocked(t *testing.T) {
	s := &BusinessDeletionService{
		members:   &fakeOwnerChecker{member: ownerMember(uuid.NewString())},
		graceDays: 30,
	}
	err := s.requireOwner(context.Background(), uuid.New(), uuid.New())
	require.ErrorIs(t, err, domain.ErrNotBusinessOwner)
}

// TestRequireOwner_MissingMembershipBlocked maps ErrMembershipNotFound to the
// owner sentinel.
func TestRequireOwner_MissingMembershipBlocked(t *testing.T) {
	s := &BusinessDeletionService{
		members:   &fakeOwnerChecker{err: domain.ErrMembershipNotFound},
		graceDays: 30,
	}
	err := s.requireOwner(context.Background(), uuid.New(), uuid.New())
	require.ErrorIs(t, err, domain.ErrNotBusinessOwner)
}

// TestCancelDeletion_NonOwnerBlocked verifies CancelDeletion gates on owner.
func TestCancelDeletion_NonOwnerBlocked(t *testing.T) {
	s := &BusinessDeletionService{
		businesses: &fakeBusinessDeletionRepo{},
		members:    &fakeOwnerChecker{member: ownerMember(uuid.NewString())},
		auditLog:   audit.Nop(),
		graceDays:  30,
	}
	err := s.CancelDeletion(context.Background(), uuid.New(), uuid.New(), "1.2.3.4", "ua")
	require.ErrorIs(t, err, domain.ErrNotBusinessOwner)
}

// TestCancelDeletion_OwnerSuccess clears deletion for an owner inside the window.
func TestCancelDeletion_OwnerSuccess(t *testing.T) {
	s := &BusinessDeletionService{
		businesses: &fakeBusinessDeletionRepo{canceled: true},
		members:    &fakeOwnerChecker{member: ownerMember(systemOwnerRoleID)},
		users:      &fakeOwnerResolver{user: &domain.User{Email: "owner@example.com", PreferredLocale: "ru"}},
		outbox:     &fakeDeletionOutbox{},
		auditLog:   audit.Nop(),
		graceDays:  30,
	}
	require.NoError(t, s.CancelDeletion(context.Background(), uuid.New(), uuid.New(), "1.2.3.4", "ua"))
}

// TestCancelDeletion_CancelsPendingT7Warning is the fail-on-revert guard: a
// successful cancel must cancel the pending deferred T-7 warning row for the
// owner's resolved locale, so the worker doesn't email a live organization 7
// days "before" a deletion that was already called off. Reverting the
// cancelPendingT7Warning call leaves the row uncanceled and fails this test.
func TestCancelDeletion_CancelsPendingT7Warning(t *testing.T) {
	owner := &domain.User{Email: "owner@example.com", PreferredLocale: "ru"}
	outbox := &fakeDeletionOutbox{}
	s := &BusinessDeletionService{
		businesses: &fakeBusinessDeletionRepo{canceled: true},
		members:    &fakeOwnerChecker{member: ownerMember(systemOwnerRoleID)},
		users:      &fakeOwnerResolver{user: owner},
		outbox:     outbox,
		auditLog:   audit.Nop(),
		graceDays:  30,
	}

	require.NoError(t, s.CancelDeletion(context.Background(), uuid.New(), uuid.New(), "1.2.3.4", "ua"))

	require.Contains(t, outbox.canceledSubjectsByEmail, owner.Email,
		"T-7 warning was not canceled for the owner on cancel")
	require.Contains(t, outbox.canceledSubjectsByEmail[owner.Email],
		templates.BusinessDeletionT7WarningSubject("ru"),
		"the ru-locale T-7 subject was not canceled")
}

// TestCancelDeletion_UnknownLocaleCancelsBothVariants verifies the safety net:
// when the owner's locale can't be resolved, BOTH the ru and en T-7 subject
// variants are canceled so the locale-dependent pending row is caught.
func TestCancelDeletion_UnknownLocaleCancelsBothVariants(t *testing.T) {
	owner := &domain.User{Email: "owner@example.com"}
	outbox := &fakeDeletionOutbox{}
	s := &BusinessDeletionService{
		businesses: &fakeBusinessDeletionRepo{canceled: true},
		members:    &fakeOwnerChecker{member: ownerMember(systemOwnerRoleID)},
		users:      &fakeOwnerResolver{user: owner},
		outbox:     outbox,
		auditLog:   audit.Nop(),
		graceDays:  30,
	}

	require.NoError(t, s.CancelDeletion(context.Background(), uuid.New(), uuid.New(), "1.2.3.4", "ua"))

	subjects := outbox.canceledSubjectsByEmail[owner.Email]
	require.Contains(t, subjects, templates.BusinessDeletionT7WarningSubject("ru"))
	require.Contains(t, subjects, templates.BusinessDeletionT7WarningSubject("en"))
}

// TestCancelDeletion_CancelScopedToOwnBusiness is the fail-on-revert guard for
// the sibling-overcancel bug: an owner with two pending organization deletions
// (orgA + orgB, same owner email + identical locale-keyed T-7 subject) restores
// orgA; the cancel must target ONLY orgA's business_id so orgB's still-scheduled
// T-7 warning survives. Reverting cancelPendingT7Warning to the unscoped
// (to_email, subject)-only cancel makes a single CancelDeletion call address
// both rows; the per-business tally would then be wrong and this test fails.
func TestCancelDeletion_CancelScopedToOwnBusiness(t *testing.T) {
	owner := &domain.User{Email: "owner@example.com", PreferredLocale: "ru"}
	outbox := &fakeDeletionOutbox{}
	s := &BusinessDeletionService{
		businesses: &fakeBusinessDeletionRepo{canceled: true},
		members:    &fakeOwnerChecker{member: ownerMember(systemOwnerRoleID)},
		users:      &fakeOwnerResolver{user: owner},
		outbox:     outbox,
		auditLog:   audit.Nop(),
		graceDays:  30,
	}

	orgA := uuid.New()
	orgB := uuid.New()

	require.NoError(t, s.CancelDeletion(context.Background(), uuid.New(), orgA, "1.2.3.4", "ua"))

	require.Equal(t, 1, outbox.canceledByBusiness[orgA],
		"restoring orgA must cancel exactly orgA's T-7 warning row")
	require.Equal(t, 0, outbox.canceledByBusiness[orgB],
		"orgB's still-scheduled T-7 warning must survive orgA's restore")
}

// TestCancelDeletion_NotCanceledMapsToPurged returns ErrBusinessAlreadyPurged
// when the repo reports no row was canceled.
func TestCancelDeletion_NotCanceledMapsToPurged(t *testing.T) {
	s := &BusinessDeletionService{
		businesses: &fakeBusinessDeletionRepo{canceled: false},
		members:    &fakeOwnerChecker{member: ownerMember(systemOwnerRoleID)},
		auditLog:   audit.Nop(),
		graceDays:  30,
	}
	err := s.CancelDeletion(context.Background(), uuid.New(), uuid.New(), "1.2.3.4", "ua")
	require.ErrorIs(t, err, domain.ErrBusinessAlreadyPurged)
}

// TestGetScheduledDeletionAt computes requestedAt + graceDays.
func TestGetScheduledDeletionAt(t *testing.T) {
	requestedAt := time.Now().Add(-2 * 24 * time.Hour)
	s := &BusinessDeletionService{
		businesses: &fakeBusinessDeletionRepo{business: &domain.Business{DeletionRequestedAt: &requestedAt}},
		graceDays:  30,
	}
	got, err := s.GetScheduledDeletionAt(context.Background(), uuid.New())
	require.NoError(t, err)
	require.WithinDuration(t, requestedAt.Add(30*24*time.Hour), got, time.Second)
}

// TestGetScheduledDeletionAt_NoPending returns the zero time.
func TestGetScheduledDeletionAt_NoPending(t *testing.T) {
	s := &BusinessDeletionService{
		businesses: &fakeBusinessDeletionRepo{business: &domain.Business{}},
		graceDays:  30,
	}
	got, err := s.GetScheduledDeletionAt(context.Background(), uuid.New())
	require.NoError(t, err)
	require.True(t, got.IsZero())
}

// fakeObjectPurger records the prefixes passed to DeletePrefix so a test can
// assert hard-delete reclaims the businesses/{id}/ object-storage prefix.
type fakeObjectPurger struct {
	prefixes []string
	err      error
}

func (f *fakeObjectPurger) DeletePrefix(_ context.Context, prefix string) error {
	f.prefixes = append(f.prefixes, prefix)
	return f.err
}

// TestPurgeObjects_DeletesBusinessPrefix is the fail-on-revert guard for the
// 152-ФЗ erasure-completeness gap: hard-deleting an organization must remove its
// publicly-readable storage objects under the businesses/{id}/ prefix. Reverting
// the purgeObjects call in HardDeleteSweeper leaves DeletePrefix uncalled and
// fails this test.
func TestPurgeObjects_DeletesBusinessPrefix(t *testing.T) {
	purger := &fakeObjectPurger{}
	s := &BusinessDeletionService{objectStore: purger}

	businessID := uuid.New()
	require.NoError(t, s.purgeObjects(context.Background(), businessID))

	require.Equal(t, []string{"businesses/" + businessID.String() + "/"}, purger.prefixes)
}

// TestPurgeObjects_NoStoreIsNoOp verifies the cleanup is skipped (no panic) when
// no object store is wired.
func TestPurgeObjects_NoStoreIsNoOp(t *testing.T) {
	s := &BusinessDeletionService{}
	require.NoError(t, s.purgeObjects(context.Background(), uuid.New()))
}

// spyPendingPurger records every businessID passed to DeleteByBusinessID so a
// test can assert the sweeper's cleanup purged the org's HITL
// pending tool-call batches.
type spyPendingPurger struct {
	deletedBusinessIDs []string
	err                error
}

func (s *spyPendingPurger) DeleteByBusinessID(_ context.Context, businessID string) (int64, error) {
	s.deletedBusinessIDs = append(s.deletedBusinessIDs, businessID)
	return 1, s.err
}

type cleanupSpy struct {
	domain.ConversationRepository
	calls []string
	fail  map[string]bool
}

func (s *cleanupSpy) MongoConversationsCleanup(ctx context.Context, id string) (int64, error) {
	s.calls = append(s.calls, id)
	if _, ok := ctx.Deadline(); !ok {
		return 0, errors.New("missing cleanup deadline")
	}
	if s.fail[id] {
		return 0, errors.New("mongo unreachable")
	}
	return 1, nil
}

func (s *cleanupSpy) MongoBusinessCleanup(ctx context.Context, id, _ string) (int64, error) {
	return s.MongoConversationsCleanup(ctx, id)
}

// TestPurgePendingToolCalls_DeletesBusinessBatches is the fail-on-revert guard
// for the 152-ФЗ business-granularity erasure gap: hard-deleting an organization
// must purge its HITL pending tool-call batches, which carry business_id +
// user_id + a ModelMessages conversation-history PII snapshot and have no live
// read path once the business is gone. Reverting the purgePendingToolCalls call
// in the sweeper's cleanup leaves DeleteByBusinessID uncalled and
// fails this test.
func TestPurgePendingToolCalls_DeletesBusinessBatches(t *testing.T) {
	pending := &spyPendingPurger{}
	s := &BusinessDeletionService{
		conversations: &cleanupSpy{},
		pending:       pending,
	}

	businessID := uuid.New()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, s.purgeDatastores(ctx, businessID, "Acme"))

	require.Equal(t, []string{businessID.String()}, pending.deletedBusinessIDs,
		"business hard-delete must purge the org's pending tool-call batches")
}

// TestPurgePendingToolCalls_NoRepoIsNoOp verifies the cleanup is skipped (no
// panic) when no pending repo is wired.
func TestPurgePendingToolCalls_NoRepoIsNoOp(t *testing.T) {
	s := &BusinessDeletionService{}
	require.NoError(t, s.purgePendingToolCalls(context.Background(), uuid.New()))
}

// TestBusinessWithGraceDays_ReturnsCopy mirrors the account-deletion test:
// the override returns a NEW value, leaving the original at defaults.
func TestBusinessWithGraceDays_ReturnsCopy(t *testing.T) {
	s := &BusinessDeletionService{graceDays: 30, t7OffsetDays: 23}
	cp := s.WithGraceDays(1, 0)
	require.Equal(t, 30, s.graceDays, "original mutated")
	require.Equal(t, 23, s.t7OffsetDays, "original mutated")
	require.Equal(t, 1, cp.graceDays)
	require.Equal(t, 0, cp.t7OffsetDays)
}

func TestBusinessSweeperIsolatesDeleteAndCleanupFailures(t *testing.T) {
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	tx := &deletionTestTx{}
	mongo := &cleanupSpy{fail: map[string]bool{}}
	for _, i := range []int{1, 3, 4, 5} {
		mongo.fail[ids[i].String()] = true
	}
	store := &fakeObjectPurger{}
	s := &BusinessDeletionService{
		pool:          &deletionTestPool{tx: tx},
		businesses:    &fakeBusinessDeletionRepo{business: &domain.Business{}, enumerateResult: ids, blocked: ids[0]},
		conversations: mongo, pending: &spyPendingPurger{}, objectStore: store,
	}
	count, err := s.HardDeleteSweeper(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.True(t, tx.committed)
	require.Len(t, tx.children, 6, "stop after three consecutive cleanup failures")
	for i, sp := range tx.children {
		require.Equal(t, 1, sp.audits)
		require.Equal(t, i == 2, sp.committed)
		require.Equal(t, i != 2, sp.rolledBack)
	}
	require.Equal(t, []string{ids[1].String(), ids[2].String(), ids[3].String(), ids[4].String(), ids[5].String()}, mongo.calls)
	require.Equal(t, []string{"businesses/" + ids[2].String() + "/"}, store.prefixes)
}

func TestBusinessSweeperRollsBackOnStorageFailure(t *testing.T) {
	failure := errors.New("storage unavailable")
	for _, tc := range []struct {
		name                  string
		pendingErr, objectErr error
	}{
		{"pending batches", failure, nil},
		{"object storage", nil, failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &deletionTestTx{}
			s := &BusinessDeletionService{
				pool:          &deletionTestPool{tx: tx},
				businesses:    &fakeBusinessDeletionRepo{business: &domain.Business{}, enumerateResult: []uuid.UUID{uuid.New()}},
				conversations: &cleanupSpy{}, pending: &spyPendingPurger{err: tc.pendingErr},
				objectStore: &fakeObjectPurger{err: tc.objectErr},
			}
			count, err := s.HardDeleteSweeper(context.Background())
			require.NoError(t, err)
			require.Zero(t, count)
			require.True(t, tx.children[0].rolledBack)
			require.False(t, tx.children[0].committed)
		})
	}
}
