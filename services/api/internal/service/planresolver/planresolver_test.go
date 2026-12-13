package planresolver

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/domain"
)

type fakeStore struct {
	activeCalls int
	freeCalls   int
	activePlan  Plan
	activeErr   error
	freePlan    Plan
	freeErr     error
}

func (f *fakeStore) ActivePlanForBusiness(_ context.Context, _ uuid.UUID) (Plan, error) {
	f.activeCalls++
	return f.activePlan, f.activeErr
}

func (f *fakeStore) FreePlan(_ context.Context) (Plan, error) {
	f.freeCalls++
	return f.freePlan, f.freeErr
}

// withClock swaps the resolver's clock for a controllable one and returns the
// pointer so the test can advance time.
func withClock(r *Resolver) *time.Time {
	now := time.Date(2026, 7, 5, 12, 0, 0, 0, time.UTC)
	clock := &now
	r.now = func() time.Time { return *clock }
	return clock
}

func TestResolve_ActiveSubscription(t *testing.T) {
	store := &fakeStore{activePlan: Plan{Code: "pro", RateLimitTier: "pro", MonthlyCredits: 2000}}
	r := New(store, time.Minute)

	got := r.Resolve(context.Background(), uuid.New())
	require.Equal(t, "pro", got.Code)
	require.Equal(t, "pro", got.RateLimitTier)
	require.Equal(t, 1, store.activeCalls)
	require.Equal(t, 0, store.freeCalls)
}

func TestResolve_CacheHit_OneStoreCall(t *testing.T) {
	store := &fakeStore{activePlan: Plan{Code: "pro", RateLimitTier: "pro"}}
	r := New(store, time.Minute)
	withClock(r)
	id := uuid.New()

	_ = r.Resolve(context.Background(), id)
	_ = r.Resolve(context.Background(), id)

	require.Equal(t, 1, store.activeCalls, "second Resolve must be served from cache")
}

func TestResolve_TTLExpiry_Refetches(t *testing.T) {
	store := &fakeStore{activePlan: Plan{Code: "pro", RateLimitTier: "pro"}}
	r := New(store, time.Minute)
	clock := withClock(r)
	id := uuid.New()

	_ = r.Resolve(context.Background(), id)
	require.Equal(t, 1, store.activeCalls)

	*clock = clock.Add(time.Minute + time.Second) // past TTL
	_ = r.Resolve(context.Background(), id)
	require.Equal(t, 2, store.activeCalls, "expired entry must refetch")
}

func TestResolve_NoSubscription_FallsBackToFree(t *testing.T) {
	store := &fakeStore{
		activeErr: domain.ErrSubscriptionNotFound,
		freePlan:  Plan{Code: "free", RateLimitTier: "free", MonthlyCredits: 100},
	}
	r := New(store, time.Minute)

	id := uuid.New()
	got := r.Resolve(t.Context(), id)
	cached, err := r.ResolveStrict(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, store.freePlan, cached)
	require.Equal(t, 1, store.activeCalls)
	require.Equal(t, "free", got.Code)
	require.Equal(t, "free", got.RateLimitTier)
	require.Equal(t, 1, store.freeCalls)
}

func TestResolve_StoreFailureIsNotCached(t *testing.T) {
	outage := errors.New("db down")
	for _, tc := range []struct {
		name  string
		store fakeStore
		want  Plan
	}{
		{"subscription", fakeStore{activeErr: outage}, Plan{Code: "pro", MonthlyCredits: 2000}},
		{"catalog", fakeStore{activeErr: domain.ErrSubscriptionNotFound, freeErr: outage}, Plan{Code: "free", MonthlyCredits: 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.New()
			r := New(&tc.store, time.Minute)
			require.Equal(t, freePlan, r.Resolve(t.Context(), id))
			got, err := r.ResolveStrict(t.Context(), id)
			require.ErrorIs(t, err, outage)
			require.Empty(t, got)

			if tc.store.activeErr == outage {
				require.Zero(t, tc.store.freeCalls)
				tc.store.activeErr = nil
				tc.store.activePlan = tc.want
			} else {
				tc.store.freeErr = nil
				tc.store.freePlan = tc.want
			}
			require.Equal(t, tc.want, r.Resolve(t.Context(), id))
			require.Equal(t, 3, tc.store.activeCalls)
		})
	}
}

func TestInvalidate_ForcesRefetch(t *testing.T) {
	store := &fakeStore{activePlan: Plan{Code: "pro", RateLimitTier: "pro"}}
	r := New(store, time.Minute)
	withClock(r)
	id := uuid.New()

	_ = r.Resolve(context.Background(), id)
	require.Equal(t, 1, store.activeCalls)

	r.Invalidate(id)
	_ = r.Resolve(context.Background(), id)
	require.Equal(t, 2, store.activeCalls, "Invalidate must drop the cached entry")
}
