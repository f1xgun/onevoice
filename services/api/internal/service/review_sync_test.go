package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	natslib "github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/tools"
	apiplatform "github.com/f1xgun/onevoice/services/api/internal/platform"
)

// fakeSyncReviewRepo is a minimal ReviewRepository for syncOne tests. Only
// BulkUpsert is exercised; the rest panic so an unexpected dependency surfaces.
type fakeSyncReviewRepo struct {
	domain.ReviewRepository
	bulkUpsertErr   error
	bulkUpsertCalls int
}

func (f *fakeSyncReviewRepo) BulkUpsert(_ context.Context, _ []*domain.Review) error {
	f.bulkUpsertCalls++
	return f.bulkUpsertErr
}

// stubReviewsRequester replies to every NATS request with a success
// ToolResponse carrying a single review, so syncOne reaches the BulkUpsert step.
type stubReviewsRequester struct{}

func (stubReviewsRequester) RequestMsgWithContext(_ context.Context, _ *natslib.Msg) (*natslib.Msg, error) {
	resp, _ := json.Marshal(a2a.ToolResponse{
		Success: true,
		Result: map[string]interface{}{
			"reviews": []interface{}{
				map[string]interface{}{"id": "rev-1", "text": "Отличный сервис", "rating": float64(5)},
			},
		},
	})
	return &natslib.Msg{Data: resp}, nil
}

// A failed write must surface so a later tick can retry the same inbox.
func TestSyncOne_BulkUpsertErrorSurfaces(t *testing.T) {
	bulkErr := errors.New("mongo step-down: not primary")
	repo := &fakeSyncReviewRepo{bulkUpsertErr: bulkErr}
	s := &ReviewSyncer{nc: stubReviewsRequester{}, reviewRepo: repo}

	businessID := uuid.New()
	err := s.syncOne(context.Background(), businessID, a2a.AgentTelegram, "")
	if err == nil {
		t.Fatal("syncOne returned nil despite BulkUpsert failing — a persistence failure must surface, not be reported as a clean sync")
	}
	if !errors.Is(err, bulkErr) {
		t.Errorf("returned error must wrap the BulkUpsert error, got %v", err)
	}
	if repo.bulkUpsertCalls != 1 {
		t.Errorf("BulkUpsert calls = %d, want 1", repo.bulkUpsertCalls)
	}
	repo.bulkUpsertErr = nil
	if err := s.syncOne(context.Background(), businessID, a2a.AgentTelegram, ""); err != nil || repo.bulkUpsertCalls != 2 {
		t.Fatalf("retry failed: calls=%d, err=%v", repo.bulkUpsertCalls, err)
	}
}

// A successful BulkUpsert completes the integration sync.
func TestSyncOne_HappyPathReturnsNil(t *testing.T) {
	repo := &fakeSyncReviewRepo{}
	s := &ReviewSyncer{nc: stubReviewsRequester{}, reviewRepo: repo}

	if err := s.syncOne(context.Background(), uuid.New(), a2a.AgentTelegram, ""); err != nil {
		t.Fatalf("happy path must return nil, got %v", err)
	}
	if repo.bulkUpsertCalls != 1 {
		t.Errorf("BulkUpsert calls = %d, want 1", repo.bulkUpsertCalls)
	}
}

func TestReviewFromMap_VKAuthor(t *testing.T) {
	for _, tt := range []struct {
		name   string
		fromID int
		want   string
	}{
		{"Иван Петров", 123, "Иван Петров"},
		{"", 123, domain.VKUnknownUserName},
		{"", -123, domain.VKUnknownCommunityName},
	} {
		t.Run(tt.want, func(t *testing.T) {
			review := reviewFromMap(map[string]interface{}{"id": float64(2), "post_id": float64(3), "author": tt.name, "from_id": float64(tt.fromID)}, "business", a2a.AgentVK, "")
			if review.AuthorName != tt.want {
				t.Fatalf("author = %q, want %q", review.AuthorName, tt.want)
			}
			if review.ExternalID != "3_2" {
				t.Fatalf("external ID changed: %q", review.ExternalID)
			}
		})
	}
}

type branchSyncRecorder struct {
	domain.ReviewRepository
	mu       sync.Mutex
	requests []a2a.ToolRequest
	reviews  []*domain.Review
	drafts   []string
	fail     map[string]bool
}

func (r *branchSyncRecorder) RequestMsgWithContext(_ context.Context, msg *natslib.Msg) (*natslib.Msg, error) {
	var req a2a.ToolRequest
	if err := json.Unmarshal(msg.Data, &req); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.requests = append(r.requests, req)
	r.mu.Unlock()

	var row map[string]any
	key := "reviews"
	switch req.Tool {
	case tools.YandexBusinessGetReviews:
		id, _ := req.Args["external_id"].(string)
		if id == "" {
			id = "legacy-review"
		}
		row = map[string]any{"id": id, "date": "3 ноября 2025"}
	case tools.VKGetComments:
		key = "comments"
		row = map[string]any{"id": 42, "post_id": req.Args["group_id"]}
	case tools.TelegramGetReviews:
		row = map[string]any{"id": req.Args["channel_id"], "chat_id": -22, "message_id": 7}
	default:
		return nil, errors.New("unexpected review tool")
	}
	data, err := json.Marshal(a2a.ToolResponse{Success: true, Result: map[string]any{key: []any{row, row}}})
	return &natslib.Msg{Data: data}, err
}

func (r *branchSyncRecorder) BulkUpsert(_ context.Context, reviews []*domain.Review) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reviews = append(r.reviews, reviews...)
	if len(reviews) > 0 && r.fail[reviews[0].ExternalID] {
		return errors.New("write failed")
	}
	return nil
}

func (r *branchSyncRecorder) GenerateForBusiness(_ context.Context, businessID uuid.UUID, platform string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	completed := 0
	for _, review := range r.reviews {
		if review.BusinessID == businessID.String() && review.Platform == platform {
			completed++
		}
	}
	r.drafts = append(r.drafts, fmt.Sprintf("%s/%s/%d", businessID, platform, completed))
	return nil
}

func TestReviewSyncer_MultipleIntegrations(t *testing.T) {
	biz := uuid.New()
	targetKeys := map[string]string{a2a.AgentYandexBusiness: "external_id", a2a.AgentVK: "group_id", a2a.AgentTelegram: "channel_id"}
	integrations := make([]domain.Integration, 0, 4*len(targetKeys)+2)
	wantRequests := make([]string, 0, 2*len(targetKeys))
	wantReviews := make([]string, 0, 2*len(targetKeys))
	for p, key := range targetKeys {
		for _, id := range []string{"101", "102"} {
			integ := domain.Integration{BusinessID: biz, Platform: p, Status: domain.IntegrationStatusActive, ExternalID: id}
			integrations = append(integrations, integ, integ)
			wantRequests = append(wantRequests, p+"/"+key+"/"+id)
			reviewID := id
			if p == a2a.AgentVK {
				reviewID += "_42"
			}
			wantReviews = append(wantReviews, p+"/"+id+"/"+reviewID)
		}
	}
	integrations = append(integrations,
		domain.Integration{BusinessID: biz, Platform: a2a.AgentVK, Status: "disconnected", ExternalID: "103"},
		domain.Integration{BusinessID: biz, Platform: "unsupported", Status: domain.IntegrationStatusActive},
	)

	for _, method := range []string{"SyncAll", "SyncForBusiness"} {
		for _, tc := range []struct {
			name       string
			fail       map[string]bool
			wantDrafts []string
		}{
			{"success", nil, []string{a2a.AgentYandexBusiness, a2a.AgentTelegram, a2a.AgentVK}},
			{"partial Yandex and Telegram failures and both VK writes failed", map[string]bool{"101": true, "101_42": true, "102_42": true}, []string{a2a.AgentYandexBusiness, a2a.AgentTelegram}},
			{"all failed", map[string]bool{"101": true, "102": true, "101_42": true, "102_42": true}, nil},
		} {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				r := &branchSyncRecorder{fail: tc.fail}
				s := &ReviewSyncer{nc: r, reviewRepo: r, drafter: r}
				if method == "SyncAll" {
					s.integRepo = &fakeReconcileIntegRepo{active: integrations}
					require.NoError(t, s.SyncAll(t.Context()))
				} else {
					s.integRepo = adoptionIntegrationRepo{integrations: integrations}
					require.NoError(t, s.SyncForBusiness(t.Context(), biz))
				}
				var requests, reviews, drafts []string
				for _, req := range r.requests {
					require.Equal(t, biz.String(), req.BusinessID)
					p, _, _ := strings.Cut(req.Tool, "__")
					key := targetKeys[p]
					require.Equal(t, true, req.Args["strict_target"])
					requests = append(requests, fmt.Sprintf("%s/%s/%v", p, key, req.Args[key]))
				}
				require.ElementsMatch(t, wantRequests, requests)
				for _, review := range r.reviews {
					require.Equal(t, biz.String(), review.BusinessID)
					meta := review.PlatformMeta
					switch review.Platform {
					case a2a.AgentYandexBusiness:
						require.Equal(t, "2025-11-03T00:00:00+03:00", meta[apiplatform.YandexReviewPublishedAtKey])
					case a2a.AgentTelegram:
						require.Equal(t, int64(-22), meta["chat_id"])
						require.Equal(t, int64(7), meta["message_id"])
					}
					reviews = append(reviews, fmt.Sprintf("%s/%v/%s", review.Platform, meta[targetKeys[review.Platform]], review.ExternalID))
				}
				require.ElementsMatch(t, wantReviews, reviews)
				for _, p := range tc.wantDrafts {
					drafts = append(drafts, biz.String()+"/"+p+"/2")
				}
				require.ElementsMatch(t, drafts, r.drafts)
			})
		}
	}
}

func TestReviewSyncer_SyncAllScopesLegacyTargetsByBusiness(t *testing.T) {
	first, second := uuid.New(), uuid.New()
	repo := &fakeReconcileIntegRepo{active: []domain.Integration{
		{BusinessID: first, Platform: a2a.AgentYandexBusiness, Status: domain.IntegrationStatusActive},
		{BusinessID: second, Platform: a2a.AgentYandexBusiness, Status: domain.IntegrationStatusActive},
	}}
	r := &branchSyncRecorder{}
	s := &ReviewSyncer{integRepo: repo, nc: r, reviewRepo: r, drafter: r}
	require.NoError(t, s.SyncAll(t.Context()))
	require.Len(t, r.requests, 2)
	for _, req := range r.requests {
		require.Equal(t, map[string]any{"limit": float64(reviewSyncBatchSize)}, req.Args)
	}
	for _, review := range r.reviews {
		require.Equal(t, "legacy-review", review.ExternalID)
		require.NotContains(t, review.PlatformMeta, "external_id")
	}
	require.ElementsMatch(t, []string{first.String() + "/yandex_business/1", second.String() + "/yandex_business/1"}, r.drafts)
}

type rawResultRequester map[string]any

func (r rawResultRequester) RequestMsgWithContext(_ context.Context, _ *natslib.Msg) (*natslib.Msg, error) {
	data, err := json.Marshal(a2a.ToolResponse{Success: true, Result: r})
	return &natslib.Msg{Data: data}, err
}

func TestReviewSyncer_HandlesNullAndMalformedReviewsPayloads(t *testing.T) {
	biz := uuid.New()
	repo := &fakeSyncReviewRepo{}
	s := &ReviewSyncer{nc: rawResultRequester{"reviews": nil, "count": 0}, reviewRepo: repo}
	require.NoError(t, s.syncOne(t.Context(), biz, a2a.AgentYandexBusiness, "org-empty"))
	require.Equal(t, 1, repo.bulkUpsertCalls)

	s.nc = rawResultRequester{"count": 0}
	require.Error(t, s.syncOne(t.Context(), biz, a2a.AgentYandexBusiness, "org-missing"))

	s.nc = rawResultRequester{"reviews": "not-a-list"}
	require.Error(t, s.syncOne(t.Context(), biz, a2a.AgentYandexBusiness, "org-invalid"))
}

type reviewPassLocker struct{ calls int }

func (l *reviewPassLocker) WithLock(context.Context, func() error) (bool, error) {
	l.calls++
	return false, nil
}

func TestReviewSyncerDisabledSkipsBootButAllowsManualSync(t *testing.T) {
	for _, interval := range []time.Duration{0, -time.Minute} {
		s := NewReviewSyncer(nil, nil, nil, nil, interval)
		s.Start(context.Background()) // Any fleet enumeration would dereference the nil repo.
		s.integRepo = &fakeReconcileIntegRepo{}
		require.NoError(t, s.SyncAll(context.Background()))
	}
}

func TestReviewSyncerContendedPassSkipsFleet(t *testing.T) {
	s := NewReviewSyncer(nil, nil, nil, nil, time.Minute)
	locker := &reviewPassLocker{}
	s.SetPassLocker(locker)
	s.runOnce(context.Background())
	require.Equal(t, 1, locker.calls)
}
