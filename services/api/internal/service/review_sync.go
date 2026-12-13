package service

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	natslib "github.com/nats-io/nats.go"

	"github.com/google/uuid"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/tools"
	apiplatform "github.com/f1xgun/onevoice/services/api/internal/platform"
)

// reviewSyncBatchSize is the per-call review/comment fetch limit. 50 matches
// the upper bound that platform agents accept and gives the syncer headroom
// to ingest a backlog after a long disconnect without paging.
const reviewSyncBatchSize = 50

// reviewSyncDispatchTimeout caps the per-platform NATS request budget for a
// single sync fetch.
const reviewSyncDispatchTimeout = 60 * time.Second

// reviewSyncConcurrency bounds concurrent integration fetches across a pass.
const reviewSyncConcurrency = 4

// ingestedTextMaxRunes bounds the review/reply text stored from a sync fetch.
// Real reviews on the supported platforms sit far below this, so it only trims
// pathologically large (or crafted) payloads before they enter storage and, from
// there, the few-shot drafter prompt — one more bound on the indirect-injection
// surface alongside the drafter's per-example clamp.
const ingestedTextMaxRunes = 8000

// The target argument also identifies the source integration in PlatformMeta.
var reviewToolByPlatform = map[string]struct{ tool, targetArg string }{
	a2a.AgentTelegram:       {tools.TelegramGetReviews, "channel_id"},
	a2a.AgentYandexBusiness: {tools.YandexBusinessGetReviews, "external_id"},
	a2a.AgentVK:             {tools.VKGetComments, "group_id"},
}

// reviewSupportedPlatforms lists the platforms the syncer should poll.
// Derived from reviewToolByPlatform.
var reviewSupportedPlatforms = func() []string {
	out := make([]string, 0, len(reviewToolByPlatform))
	for p := range reviewToolByPlatform {
		out = append(out, p)
	}
	return out
}()

// DraftPassRunner is the post-upsert hook surface ReviewSyncer calls into.
// *ReviewDrafter satisfies it; tests can pass a fake or nil to disable.
type DraftPassRunner interface {
	GenerateForBusiness(ctx context.Context, businessID uuid.UUID, platform string) error
}

// ReviewSyncer periodically fetches reviews from all active integrations
// that support reviews and upserts them into MongoDB.
type ReviewSyncer struct {
	nc           natsRequester
	integRepo    domain.IntegrationRepository
	reviewRepo   domain.ReviewRepository
	drafter      DraftPassRunner // nil = AI drafts disabled
	syncInterval time.Duration
	locker       domain.PassLocker
}

// NewReviewSyncer creates a ReviewSyncer. syncInterval 0 disables the ticker
// but SyncAll can still be called manually. Pass drafter=nil to disable the
// AI-draft post-hook (matches REVIEW_DRAFT_ENABLED=false in config).
func NewReviewSyncer(
	nc *natslib.Conn,
	integRepo domain.IntegrationRepository,
	reviewRepo domain.ReviewRepository,
	drafter DraftPassRunner,
	syncInterval time.Duration,
) *ReviewSyncer {
	var requester natsRequester
	if nc != nil {
		requester = nc
	}
	return &ReviewSyncer{
		nc:           requester,
		integRepo:    integRepo,
		reviewRepo:   reviewRepo,
		drafter:      drafter,
		syncInterval: syncInterval,
	}
}

func (s *ReviewSyncer) SetPassLocker(locker domain.PassLocker) {
	s.locker = locker
}

// Start runs an initial pass and repeats it only when background sync is enabled.
func (s *ReviewSyncer) Start(ctx context.Context) {
	if s.syncInterval <= 0 {
		return
	}
	s.runOnce(ctx)
	ticker := time.NewTicker(s.syncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.runOnce(ctx)
		case <-ctx.Done():
			return
		}
	}
}

func (s *ReviewSyncer) runOnce(ctx context.Context) {
	var err error
	if s.locker != nil {
		_, err = s.locker.WithLock(ctx, func() error { return s.SyncAll(ctx) })
	} else {
		err = s.SyncAll(ctx)
	}
	if err != nil {
		slog.Error("review sync failed", "error", err)
	}
}

// SyncAll fetches reviews for every active integration on supported platforms.
func (s *ReviewSyncer) SyncAll(ctx context.Context) error {
	integrations, err := s.integRepo.ListAllActiveByPlatforms(ctx, reviewSupportedPlatforms)
	if err != nil {
		return fmt.Errorf("list integrations: %w", err)
	}
	s.syncIntegrations(ctx, integrations)
	return nil
}

// SyncForBusiness refreshes all supported integrations on a manual request.
func (s *ReviewSyncer) SyncForBusiness(ctx context.Context, businessID uuid.UUID) error {
	integrations, err := s.integRepo.ListByBusinessID(ctx, businessID)
	if err != nil {
		return fmt.Errorf("list integrations: %w", err)
	}
	syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer cancel()
	s.syncIntegrations(syncCtx, integrations)
	return nil
}

func (s *ReviewSyncer) syncIntegrations(ctx context.Context, integrations []domain.Integration) {
	type pair struct {
		businessID uuid.UUID
		platform   string
	}
	groups := make(map[pair]map[string]struct{})
	for _, integ := range integrations {
		if _, supported := reviewToolByPlatform[integ.Platform]; !supported || integ.Status != domain.IntegrationStatusActive {
			continue
		}
		key := pair{integ.BusinessID, integ.Platform}
		if groups[key] == nil {
			groups[key] = make(map[string]struct{})
		}
		groups[key][integ.ExternalID] = struct{}{}
	}

	sem := make(chan struct{}, reviewSyncConcurrency)
	var wg sync.WaitGroup
	for key, targets := range groups {
		// The last branch to finish drafts for the whole pair, even if that
		// branch failed and another branch was the one that upserted.
		var remaining atomic.Int64
		var succeeded atomic.Bool
		remaining.Store(int64(len(targets)))
		for externalID := range targets {
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				if err := s.syncOne(ctx, key.businessID, key.platform, externalID); err != nil {
					slog.ErrorContext(ctx, "review sync: error syncing integration",
						"business_id", key.businessID, "platform", key.platform, "external_id", externalID, "error", err)
				} else {
					succeeded.Store(true)
				}
				if remaining.Add(-1) != 0 || !succeeded.Load() || s.drafter == nil {
					return
				}
				draftCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
				defer cancel()
				if err := s.drafter.GenerateForBusiness(draftCtx, key.businessID, key.platform); err != nil {
					slog.WarnContext(ctx, "review sync: draft pass failed",
						"business_id", key.businessID, "platform", key.platform, "error", err)
				}
			})
		}
	}
	wg.Wait()
}

// syncOne fetches and upserts reviews for a single integration.
func (s *ReviewSyncer) syncOne(ctx context.Context, businessID uuid.UUID, platform, externalID string) error {
	config, ok := reviewToolByPlatform[platform]
	if !ok {
		return fmt.Errorf("no review tool registered for platform %q", platform)
	}

	limit := reviewSyncBatchSize
	if platform == a2a.AgentTelegram {
		// Re-read the full retained window, including any previous failed Mongo batch.
		limit = domain.TelegramReviewLimitMax
	}
	args := map[string]interface{}{"limit": float64(limit)}
	if externalID != "" {
		// A disconnected branch must not silently fetch a different branch's reviews.
		args[config.targetArg] = externalID
		args["strict_target"] = true
	}
	resp, err := dispatchTool(ctx, s.nc, platform, config.tool, args, businessID.String(), reviewSyncDispatchTimeout)
	if err != nil {
		return err
	}

	reviewsRaw, hasReviews := resp.Result["reviews"]
	if !hasReviews {
		reviewsRaw, hasReviews = resp.Result["comments"]
	}
	if !hasReviews {
		return fmt.Errorf("missing review list from %s", config.tool)
	}
	var reviewsList []interface{}
	if reviewsRaw != nil {
		var ok bool
		reviewsList, ok = reviewsRaw.([]interface{})
		if !ok {
			return fmt.Errorf("invalid review list from %s", config.tool)
		}
	}

	reviews := dedupeReviewsByExternalID(reviewsList, businessID.String(), platform, externalID)

	upsertCtx, upsertCancel := context.WithTimeout(ctx, 10*time.Second)
	defer upsertCancel()

	if err := s.reviewRepo.BulkUpsert(upsertCtx, reviews); err != nil {
		return fmt.Errorf("bulk upsert %d reviews: %w", len(reviews), err)
	}

	return nil
}

// dedupeReviewsByExternalID converts a tool result's raw review list into
// domain.Reviews, dropping entries with an empty external_id and collapsing
// duplicates on external_id (keep-last, so the freshest copy wins). Platform is
// constant within a single syncOne call, so external_id alone is the natural
// key here. The live Yandex RPA get_reviews re-queries every visible card from
// index 0 on each 'load more' pass, so the same external_id is emitted more than
// once in one batch; without this collapse an unordered BulkWrite would insert
// the same review twice on any non-unique-index path.
func dedupeReviewsByExternalID(reviewsList []interface{}, businessID, platform, integrationExternalID string) []*domain.Review {
	seen := make(map[string]int, len(reviewsList))
	out := make([]*domain.Review, 0, len(reviewsList))
	for _, r := range reviewsList {
		m, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		review := reviewFromMap(m, businessID, platform, integrationExternalID)
		if review.ExternalID == "" {
			continue
		}
		if idx, ok := seen[review.ExternalID]; ok {
			out[idx] = review
			continue
		}
		seen[review.ExternalID] = len(out)
		out = append(out, review)
	}
	return out
}

// reviewFromMap converts a raw map from a tool result into a domain.Review.
// Handles two shapes:
//   - native review shape (Telegram, Yandex.Business): id, author, rating,
//     text, reply, created_at.
//   - VK comment shape: id (int), from_id, text, date (unix), post_id.
func reviewFromMap(m map[string]interface{}, businessID, platform, integrationExternalID string) *domain.Review {
	externalID := externalIDFromMap(m, platform)
	text, _ := m["text"].(string)
	reply, _ := m["reply"].(string)
	text = clampRunes(text, ingestedTextMaxRunes)
	reply = clampRunes(reply, ingestedTextMaxRunes)

	author, _ := m["author"].(string)
	if platform == a2a.AgentVK {
		fromID, _ := metaInt(m, "from_id")
		author = domain.VKReviewAuthorName(author, fromID)
	}

	rating := 0
	switch v := m["rating"].(type) {
	case float64:
		rating = int(v)
	case int:
		rating = v
	case string:
		parsed, err := strconv.Atoi(v)
		if err == nil && parsed >= 1 && parsed <= 5 {
			rating = parsed
		}
	}

	createdAt := time.Now()
	if ts, ok := m["created_at"].(string); ok && ts != "" {
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			createdAt = t
		}
	} else if unix, ok := metaInt(m, "date"); ok && unix > 0 {
		createdAt = time.Unix(unix, 0).UTC()
	}

	replyStatus := "pending"
	if reply != "" {
		replyStatus = "replied"
	}

	review := &domain.Review{
		ID:           uuid.NewString(),
		BusinessID:   businessID,
		Platform:     platform,
		ExternalID:   externalID,
		AuthorName:   author,
		Rating:       rating,
		Text:         text,
		ReplyText:    reply,
		ReplyStatus:  replyStatus,
		CreatedAt:    createdAt,
		PlatformMeta: domain.PlatformMetaFromMap(m),
	}
	if platform == a2a.AgentYandexBusiness {
		review.PlatformMeta = map[string]interface{}{}
		if published, known := apiplatform.YandexReviewPublishedAt(m, time.Now()); known {
			review.PlatformMeta[apiplatform.YandexReviewPublishedAtKey] = published.Format(time.RFC3339)
			review.CreatedAt = published
		}
	}
	if config, ok := reviewToolByPlatform[platform]; ok && integrationExternalID != "" {
		if review.PlatformMeta == nil {
			review.PlatformMeta = make(map[string]interface{})
		}
		review.PlatformMeta[config.targetArg] = integrationExternalID
	}
	return review
}

// externalIDFromMap returns a stable, unique-per-platform identifier for the
// comment/review. For VK the native id is an int scoped to a post, so it must
// be composed with post_id to avoid collisions across posts.
func externalIDFromMap(m map[string]interface{}, platform string) string {
	if s, ok := m["id"].(string); ok && s != "" {
		return s
	}
	id, hasID := metaInt(m, "id")
	if !hasID {
		return ""
	}
	if platform == a2a.AgentVK {
		if postID, ok := metaInt(m, "post_id"); ok {
			return fmt.Sprintf("%d_%d", postID, id)
		}
	}
	return fmt.Sprintf("%d", id)
}
