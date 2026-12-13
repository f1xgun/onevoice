package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/services/api/internal/repository"
)

type claimOutcome struct {
	status, reason string
	next           time.Time
}

type testSyncStore struct {
	pending         chan *repository.ExternalOperation
	outcomes        chan claimOutcome
	enqueueErr      error
	recoveredBefore time.Time
	claimedID       uuid.UUID
	owner           string
}

func newTestSyncStore() *testSyncStore {
	return &testSyncStore{pending: make(chan *repository.ExternalOperation, 1), outcomes: make(chan claimOutcome, 1)}
}

func (s *testSyncStore) Enqueue(ctx context.Context, id uuid.UUID, kind repository.ExternalOperationKind, payload json.RawMessage) error {
	if s.enqueueErr != nil {
		return s.enqueueErr
	}
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
		return errors.New("expected a live, bounded enqueue context")
	}
	s.pending <- &repository.ExternalOperation{ID: uuid.New(), BusinessID: id, Kind: kind, Payload: payload}
	return nil
}

func (s *testSyncStore) ClaimNext(_ context.Context, owner string) (*repository.ExternalOperation, error) {
	select {
	case op := <-s.pending:
		s.claimedID, s.owner = op.ID, owner
		return op, nil
	default:
		return nil, nil
	}
}

func (s *testSyncStore) RecoverStaleProcessing(_ context.Context, before time.Time) (int64, error) {
	s.recoveredBefore = before
	return 0, nil
}

func (s *testSyncStore) finish(ctx context.Context, id uuid.UUID, owner string, outcome claimOutcome) error {
	deadline, ok := ctx.Deadline()
	if !ok || ctx.Err() != nil || time.Until(deadline) > 5*time.Second || id != s.claimedID || owner == "" || owner != s.owner {
		return errors.New("invalid claim or persist context")
	}
	s.outcomes <- outcome
	return nil
}

func (s *testSyncStore) Complete(ctx context.Context, id uuid.UUID, owner string) error {
	return s.finish(ctx, id, owner, claimOutcome{status: "done"})
}
func (s *testSyncStore) ReleaseToPending(ctx context.Context, id uuid.UUID, owner string) error {
	return s.finish(ctx, id, owner, claimOutcome{status: "released"})
}
func (s *testSyncStore) Retry(ctx context.Context, id uuid.UUID, owner, reason string, next time.Time) error {
	return s.finish(ctx, id, owner, claimOutcome{status: "retry", reason: reason, next: next})
}
func (s *testSyncStore) Cancel(ctx context.Context, id uuid.UUID, owner, reason string) error {
	return s.finish(ctx, id, owner, claimOutcome{status: "canceled", reason: reason})
}

type syncBusinessLoader struct {
	business *domain.Business
	err      error
}

func (l syncBusinessLoader) GetByID(_ context.Context, id uuid.UUID) (*domain.Business, error) {
	if l.business != nil && id != l.business.ID {
		return nil, errors.New("unexpected business")
	}
	return l.business, l.err
}

type syncListStub struct {
	fakeIntegrations
	listFn func(context.Context) ([]domain.Integration, error)
}

func (s *syncListStub) ListByBusinessID(ctx context.Context, _ uuid.UUID) ([]domain.Integration, error) {
	return s.listFn(ctx)
}

func startTestSyncRunner(t *testing.T, runner *SyncRunner, store *testSyncStore) context.CancelFunc {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	runner.Start(ctx, 1, &wg)
	t.Cleanup(func() { stop(); wg.Wait() })
	require.WithinDuration(t, time.Now().Add(-5*time.Minute), store.recoveredBefore, time.Second)
	return stop
}

func (s *testSyncStore) outcome(t *testing.T) claimOutcome {
	t.Helper()
	select {
	case result := <-s.outcomes:
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("no outcome before fallback poll")
		return claimOutcome{}
	}
}

type syncTitleProbe struct{ name string }

func (p *syncTitleProbe) SyncTitle(_ context.Context, business *domain.Business, _ domain.Integration) error {
	p.name = business.Name
	return errors.New("revoked token")
}

func TestDurableSyncRunnerReloadsAndRecordsCapabilityFailure(t *testing.T) {
	store, probe, tasks := newTestSyncStore(), &syncTitleProbe{}, &fakeTaskRecorder{}
	provider := &fakeIntegrations{list: []domain.Integration{{Platform: "test", Status: "active"}}}
	syncer := NewSyncer(provider, tasks, nil, map[string]any{"test": probe})
	live := &domain.Business{ID: uuid.New(), Name: "current"}
	runner := NewSyncRunner(syncer, 1).WithDurableOutbox(store, syncBusinessLoader{business: live})
	startTestSyncRunner(t, runner, store)
	runner.SyncBusiness(&domain.Business{ID: live.ID, Name: "stale"})
	require.Equal(t, "done", store.outcome(t).status)
	require.Equal(t, "current", probe.name)
	require.Len(t, tasks.snapshot(), 1)
	require.Equal(t, "error", tasks.snapshot()[0].Status)
}

func TestDurableSyncRunnerExplicitChanges(t *testing.T) {
	store, pub := newTestSyncStore(), &fakeTaskPublisher{resp: &a2a.ToolResponse{Success: true}}
	provider := &fakeIntegrations{list: []domain.Integration{{Platform: "yandex_business", Status: "active", ExternalID: "123"}}}
	syncer := newYandexOnlySyncer(provider, &fakeTaskRecorder{}, pub)
	live := &domain.Business{ID: uuid.New(), Settings: map[string]any{"schedule": []map[string]any{{"day": "mon", "open": "09:00", "close": "17:00"}}}}
	runner := NewSyncRunner(syncer, 1).WithDurableOutbox(store, syncBusinessLoader{business: live})
	stop := startTestSyncRunner(t, runner, store)
	b := &domain.Business{ID: live.ID}
	require.NoError(t, runner.SyncSchedule(b))
	require.Equal(t, "done", store.outcome(t).status)
	change := domain.SpecialDateHoursChange{Previous: []domain.SpecialDateHours{{Date: "2026-12-25", Closed: true}}}
	runner.SyncSpecialDates(b, change)
	change.Previous[0].Date = "edited"
	require.Equal(t, "done", store.outcome(t).status)
	require.Len(t, pub.calls, 2)
	require.Contains(t, pub.calls[0].Args["hours"], "09:00")
	require.JSONEq(t, `{"previous":[{"date":"2026-12-25","closed":true}],"current":[]}`, pub.calls[1].Args["special_dates"].(string))
	stop()
	require.ErrorIs(t, runner.SyncSchedule(b), domain.ErrServiceUnavailable)
}

func TestDurableSyncRunnerFailureOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name           string
		loadErr        error
		status, reason string
	}{
		{"deleted", fmt.Errorf("lookup: %w", domain.ErrBusinessNotFound), "canceled", "business not found or deleted"},
		{"database unavailable", errors.New("read unavailable"), "retry", "read unavailable"},
		{"integration lookup", nil, "retry", "list integrations: offline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestSyncStore()
			b := &domain.Business{ID: uuid.New()}
			provider := &syncListStub{listFn: func(context.Context) ([]domain.Integration, error) { return nil, errors.New("offline") }}
			runner := NewSyncRunner(NewSyncer(provider, &fakeTaskRecorder{}, nil, nil), 1).
				WithDurableOutbox(store, syncBusinessLoader{business: b, err: tc.loadErr})
			startTestSyncRunner(t, runner, store)
			runner.SyncBusiness(b)
			got := store.outcome(t)
			require.Equal(t, tc.status, got.status)
			require.Equal(t, tc.reason, got.reason)
			if tc.status == "retry" {
				require.WithinDuration(t, time.Now().Add(time.Minute), got.next, time.Second)
			}
		})
	}
	require.Equal(t, 16*time.Minute, syncBackoff(4))
	require.Equal(t, 30*time.Minute, syncBackoff(5))
	require.Equal(t, 30*time.Minute, syncBackoff(100))
}

func TestDurableSyncRunnerShutdownReleasesInFlightClaim(t *testing.T) {
	store := newTestSyncStore()
	b := &domain.Business{ID: uuid.New()}
	started := make(chan struct{})
	provider := &syncListStub{listFn: func(ctx context.Context) ([]domain.Integration, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	runner := NewSyncRunner(NewSyncer(provider, &fakeTaskRecorder{}, nil, nil), 1).WithDurableOutbox(store, syncBusinessLoader{business: b})
	stop := startTestSyncRunner(t, runner, store)
	runner.SyncBusiness(b)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start")
	}
	stop()
	require.Equal(t, "released", store.outcome(t).status)
}

func TestDurableScheduleEnqueueUnavailable(t *testing.T) {
	store := newTestSyncStore()
	store.enqueueErr = errors.New("database unavailable")
	runner := NewSyncRunner(nil, 1).WithDurableOutbox(store, syncBusinessLoader{})
	startTestSyncRunner(t, runner, store)
	require.ErrorIs(t, runner.SyncSchedule(&domain.Business{ID: uuid.New()}), domain.ErrServiceUnavailable)
}
