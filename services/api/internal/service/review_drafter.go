package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/audit"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/orchestratorclient"
	"github.com/f1xgun/onevoice/pkg/ratelimit"
	"github.com/f1xgun/onevoice/pkg/security"
	"github.com/f1xgun/onevoice/pkg/tools"
	apiplatform "github.com/f1xgun/onevoice/services/api/internal/platform"
)

// Drafter tunable defaults / safety limits.
const (
	// defaultDraftMaxExamples / defaultDraftPerPassLimit are the fallback
	// values applied when the constructor receives zero/negative inputs from
	// config.
	defaultDraftMaxExamples  = 5
	defaultDraftPerPassLimit = 10
	yandexAutoRepliesPerHour = 10
	yandexAutoReplyMaxAge    = 7 * 24 * time.Hour

	// yandexReplyMaxRunes caps a stored draft targeting Yandex.Business. The RPA
	// reply form accepts at most this many runes, so a draft is clamped before it
	// is persisted rather than failing at publish time. The single-draft path
	// (and the on-demand batch path, which reuses generateOne) share this bound
	// because the orchestrator's max-token budget is a soft byte-ish limit, not a
	// hard rune count.
	yandexReplyMaxRunes = 2500

	// exampleMaxRunes caps a single few-shot review/reply string, and
	// fewShotTotalRuneBudget caps the combined size of the whole few-shot block.
	// Together they bound the token cost and the indirect-injection surface a
	// pathologically long (or crafted) review/reply could add to the drafter
	// prompt: an example that overflows either bound is truncated or dropped
	// rather than forwarded verbatim.
	exampleMaxRunes        = 600
	fewShotTotalRuneBudget = 3000
)

// DraftReplyClient is the narrow surface of *orchestratorclient.Client that
// ReviewDrafter consumes. *orchestratorclient.Client satisfies it; tests pass
// a stub that returns canned responses without binding sockets.
type DraftReplyClient interface {
	DraftReply(ctx context.Context, in orchestratorclient.DraftReplyRequest) (*orchestratorclient.DraftReplyResponse, error)
}

// AutoPublisher is the narrow slice of the review service the autopilot calls to
// publish a drafted reply. *reviewService satisfies it via Reply, which reuses
// the persisted HITL dedupe key so a retry re-sends the SAME key (agent returns
// its cached result, no double public post) and enforces the tenant + soft-delete
// gates. Kept an interface so tests pass a fake without a NATS connection.
type AutoPublisher interface {
	Reply(ctx context.Context, businessID uuid.UUID, id, replyText string) error
}

// ReviewDrafter generates AI reply drafts for pending reviews. It is wired
// into ReviewSyncer as a post-upsert hook (see review_sync.go) and runs
// once per (business, platform) per sync pass.
//
// LLM access is via the orchestrator's POST /internal/draft-reply endpoint —
// the api service intentionally does not import pkg/llm, keeping the
// orchestrator as the single source of truth for provider routing, rate
// limiting, and billing.
//
// HTTP plumbing lives in pkg/orchestratorclient so every api→orchestrator
// call shares a single Client + Transport pool.
type ReviewDrafter struct {
	reviewRepo   domain.ReviewRepository
	businessRepo domain.BusinessRepository
	planResolver PlanResolver
	orch         DraftReplyClient
	maxExamples  int
	perPassLimit int

	// autoPublisher is nil when the review-reply autopilot is not wired: every
	// drafted review then stays pending for HITL, exactly as before. When set,
	// an opted-in positive draft is auto-published best-effort after
	// it is persisted ready. auditLog records the 152-ФЗ auto-publish event;
	// nil falls back to a no-op logger.
	autoPublisher    AutoPublisher
	auditLog         audit.Logger
	autoPublishRedis *redis.Client
}

type deferredAutoReplyRepository interface {
	SetAutoReplyDeferred(context.Context, string, string, bool) error
	ListDeferredAutoReplies(context.Context, string, string, int) ([]domain.Review, error)
}

// SetPlanResolver enables per-business rate limits for draft requests.
func (d *ReviewDrafter) SetPlanResolver(r PlanResolver) {
	d.planResolver = r
}

// SetAutoPublishRedis supplies the shared hourly RPA counter. Without Redis,
// Yandex auto-replies stay manual rather than bypassing the rate cap.
func (d *ReviewDrafter) SetAutoPublishRedis(client *redis.Client) {
	d.autoPublishRedis = client
}

// SetAutoPublisher wires the review-reply autopilot after construction (the
// drafter is built before the review service it publishes through, so the
// dependency is injected post-hoc, matching the nil-drafter/nil-nc conventions).
// A nil publisher leaves the autopilot disabled. A nil audit logger is replaced
// with a no-op so an auto-publish still fires but is not recorded.
func (d *ReviewDrafter) SetAutoPublisher(p AutoPublisher, auditLog audit.Logger) {
	d.autoPublisher = p
	if auditLog == nil {
		auditLog = audit.Nop()
	}
	d.auditLog = auditLog
}

// NewReviewDrafter constructs a drafter. The supplied client must already be
// bound to the orchestrator base URL — typically svcs.OrchClient (the
// shared client). maxExamples and perPassLimit are clamped to sensible
// defaults when ≤0. orch must be non-nil; passing nil panics so a wiring
// regression surfaces at boot, not on the first sync tick.
func NewReviewDrafter(
	reviewRepo domain.ReviewRepository,
	businessRepo domain.BusinessRepository,
	orch DraftReplyClient,
	maxExamples, perPassLimit int,
) *ReviewDrafter {
	if orch == nil {
		panic("NewReviewDrafter: orch DraftReplyClient cannot be nil")
	}
	if maxExamples <= 0 {
		maxExamples = defaultDraftMaxExamples
	}
	if perPassLimit <= 0 {
		perPassLimit = defaultDraftPerPassLimit
	}
	return &ReviewDrafter{
		reviewRepo:   reviewRepo,
		businessRepo: businessRepo,
		orch:         orch,
		maxExamples:  maxExamples,
		perPassLimit: perPassLimit,
	}
}

// GenerateForBusiness drafts replies for every pending review of the given
// (businessID, platform) that doesn't yet have a draft. Errors on individual
// reviews are recorded as failed. Permanent failures wait for manual
// regeneration. Only errors setting up the pass fail the whole operation.
func (d *ReviewDrafter) GenerateForBusiness(ctx context.Context, businessID uuid.UUID, platform string) error {
	pending, err := d.reviewRepo.ListPendingWithoutDraft(ctx, businessID.String(), platform, d.perPassLimit)
	if err != nil {
		return fmt.Errorf("list pending without draft: %w", err)
	}
	var deferred []domain.Review
	if platform == a2a.AgentYandexBusiness || platform == "" {
		if repo, ok := d.reviewRepo.(deferredAutoReplyRepository); ok {
			deferred, err = repo.ListDeferredAutoReplies(ctx, businessID.String(), a2a.AgentYandexBusiness, d.perPassLimit)
			if err != nil {
				return fmt.Errorf("list deferred auto-replies: %w", err)
			}
		}
	}
	if len(pending) == 0 && len(deferred) == 0 {
		return nil
	}

	business, err := d.businessRepo.GetByID(ctx, businessID)
	if err != nil {
		return fmt.Errorf("get business: %w", err)
	}
	for i := range deferred {
		review := &deferred[i]
		if !autopilotShouldPublish(apiplatform.ReviewAutopilotFromSettings(business.Settings), review, review.DraftReply, review.NeedsReview, business.Phone) {
			if err := d.reviewRepo.(deferredAutoReplyRepository).SetAutoReplyDeferred(ctx, businessID.String(), review.ID, false); err != nil {
				return fmt.Errorf("clear ineligible auto-reply deferral: %w", err)
			}
			continue
		}
		d.maybeAutoPublish(ctx, business, review, review.DraftReply, review.NeedsReview)
	}
	if len(pending) == 0 {
		return nil
	}

	examples, err := d.reviewRepo.ListRepliedExamples(ctx, businessID.String(), platform, d.maxExamples)
	if err != nil {
		slog.Warn("review draft: replied examples lookup failed",
			"business_id", businessID,
			"platform", platform,
			"error", err,
		)
		examples = nil
	}

	for i := range pending {
		review := &pending[i]
		if err := d.generateOne(ctx, business, review, examples, true); err != nil {
			slog.Warn("review draft: per-review generation failed",
				"review_id", review.ID,
				"business_id", businessID,
				"platform", platform,
				"error", err,
			)
		}
	}
	return nil
}

const draftReplyTimeout = 60 * time.Second
const draftFailureTimeout = 5 * time.Second

var ErrReviewDraftAlreadyClaimed = errors.New("review draft already claimed")

// DraftReviewByID drafts a reply for a single review the caller has already
// resolved and authorized (the batch-draft endpoint passes a review it loaded
// under RequireBusinessAccess + soft-delete gate). It funnels through the exact
// single-draft path generateOne uses — the same orchestrator call, so it
// inherits transborder-PDn redaction and per-draft metering — plus the Yandex
// clamp and needs_review flag applied on the shared store path. business and
// examples are fetched once by the caller and passed in so a batch does not
// re-load them per review.
//
// It returns generateOne's outcome directly: the claim compare-and-swap means a
// review another pass is already drafting returns ErrReviewDraftAlreadyClaimed without a second LLM
// call, so a batch never double-meters a review the sync ticker is mid-drafting.
func (d *ReviewDrafter) DraftReviewByID(ctx context.Context, business *domain.Business, review *domain.Review, examples []domain.Review) error {
	return d.generateOne(ctx, business, review, examples, false)
}

// generateOne claims a single review row, calls the orchestrator, and
// persists the outcome. Returns the orchestrator/HTTP error so callers can
// log it; the draft_status update is best-effort and not part of the error.
//
// The claim is a compare-and-swap: two overlapping sync passes (the periodic
// ReviewSyncer ticker and a manual SyncForBusiness call) can each read the same
// pending row before either writes "generating". ClaimDraftForGenerating only
// wins for one of them; the loser observes claimed=false and returns without
// calling the orchestrator, so the LLM never drafts the same review twice.
func (d *ReviewDrafter) generateOne(ctx context.Context, business *domain.Business, review *domain.Review, examples []domain.Review, allowAutopilot bool) error {
	cfg := apiplatform.ReviewAutopilotFromSettings(business.Settings)
	if allowAutopilot && cfg.IgnoreFourStar && review.ReplyStatus == domain.ReviewReplyStatusPending && review.Rating == apiplatform.ReviewAutopilotMinRatingFloor {
		repo, ok := d.reviewRepo.(interface {
			SkipPending(context.Context, string, string) error
		})
		if !ok {
			return fmt.Errorf("four-star disposition storage unavailable")
		}
		return repo.SkipPending(ctx, business.ID.String(), review.ID)
	}
	claimed, err := d.reviewRepo.ClaimDraftForGenerating(ctx, review.ID)
	if err != nil {
		return fmt.Errorf("claim row: %w", err)
	}
	if !claimed {
		if !allowAutopilot {
			return ErrReviewDraftAlreadyClaimed
		}
		return nil
	}

	if allowAutopilot && cfg.AutoAnswerFacts {
		if reply, ok := factualCommentReply(business, review); ok {
			if err := d.reviewRepo.UpdateDraft(ctx, review.ID, reply, domain.ReviewDraftStatusReady, "", false); err != nil {
				return fmt.Errorf("persist factual draft: %w", err)
			}
			d.publishAutomaticReply(ctx, business.ID, review, reply, false, true)
			return nil
		}
	}

	reqBody := orchestratorclient.DraftReplyRequest{
		BusinessID:          business.ID.String(),
		BusinessName:        business.Name,
		BusinessPhone:       business.Phone,
		BusinessCategory:    business.Category,
		BusinessDescription: business.Description,
		VoiceProfile:        apiplatform.VoiceInstructionsFromSettings(business.Settings),
		Platform:            review.Platform,
		ReviewText:          review.Text,
		Rating:              review.Rating,
		AuthorName:          review.AuthorName,
		Examples:            buildExamples(examples, review.ID),
	}

	if d.planResolver != nil {
		reqBody.Tier = d.planResolver.Resolve(ctx, business.ID).RateLimitTier
	}
	draftCtx, cancel := context.WithTimeout(ctx, draftReplyTimeout)
	draft, err := d.callOrchestrator(draftCtx, reqBody)
	cancel()
	if err != nil {
		saveCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), draftFailureTimeout)
		defer stop()
		var status *orchestratorclient.HTTPStatusError
		var updErr error
		if errors.As(err, &status) && status.StatusCode >= http.StatusBadRequest &&
			status.StatusCode < http.StatusInternalServerError && status.StatusCode != http.StatusTooManyRequests {
			updErr = d.reviewRepo.FailDraftPermanently(saveCtx, review.ID, err.Error())
		} else {
			updErr = d.reviewRepo.UpdateDraft(saveCtx, review.ID, "", domain.ReviewDraftStatusFailed, err.Error(), false)
		}
		if updErr != nil {
			slog.Warn("review draft: failed to persist failure status",
				"review_id", review.ID,
				"original_error", err,
				"persist_error", updErr,
			)
		}
		return err
	}

	draft = clampDraftForPlatform(review.Platform, draft)
	needsReview := review.Rating <= domain.ReviewNeedsReviewMaxRating
	if err := d.reviewRepo.UpdateDraft(ctx, review.ID, draft, domain.ReviewDraftStatusReady, "", needsReview); err != nil {
		return fmt.Errorf("persist draft: %w", err)
	}

	if allowAutopilot {
		d.maybeAutoPublish(ctx, business, review, draft, needsReview)
	}
	return nil
}

// maybeAutoPublish publishes the freshly-drafted reply when the business opted
// into the review-reply autopilot AND the review is a positive, non-needs_review
// draft AND its rating clears the business-configured minRating floor. Everything else
// stays pending for HITL — the default. The publish is best-effort: an error is
// logged and never fails the draft pass, so the draft remains ready and the
// operator can still approve it by hand. Publication reuses the review service's
// idempotent Reply path (persisted dispatch key, tenant + soft-delete gates), so
// a retry over the same review stays exec-1.
func (d *ReviewDrafter) maybeAutoPublish(ctx context.Context, business *domain.Business, review *domain.Review, draft string, needsReview bool) {
	if d.autoPublisher == nil {
		return
	}
	cfg := apiplatform.ReviewAutopilotFromSettings(business.Settings)
	if !autopilotShouldPublish(cfg, review, draft, needsReview, business.Phone) {
		return
	}

	d.publishAutomaticReply(ctx, business.ID, review, draft, needsReview, false)
}

func (d *ReviewDrafter) publishAutomaticReply(ctx context.Context, businessID uuid.UUID, review *domain.Review, draft string, needsReview, factual bool) {
	if d.autoPublisher == nil {
		return
	}
	tool := replyToolForPlatform(review.Platform)
	if tool == "" {
		return
	}
	business, err := d.businessRepo.GetByID(ctx, businessID)
	if err != nil || business == nil {
		slog.WarnContext(ctx, "review autopilot: cannot refresh business", "business_id", businessID, "error", err)
		return
	}
	cfg := apiplatform.ReviewAutopilotFromSettings(business.Settings)
	if factual {
		current, ok := factualCommentReply(business, review)
		if !cfg.AutoAnswerFacts || !ok || current != draft {
			return
		}
	} else if !autopilotShouldPublish(cfg, review, draft, needsReview, business.Phone) {
		return
	}
	if floor, explicit := business.ToolApprovals()[tool]; explicit && floor != domain.ToolFloorAuto {
		return
	}
	if review.Platform == a2a.AgentYandexBusiness {
		if d.autoPublishRedis == nil {
			return
		}
		count, err := ratelimit.IncrWithHeal(ctx, d.autoPublishRedis, "reviews:auto:yandex:"+business.ID.String(), time.Hour)
		if err != nil {
			slog.WarnContext(ctx, "review autopilot: hourly counter unavailable", "business_id", business.ID, "error", err)
		}
		if err != nil || count > yandexAutoRepliesPerHour {
			if repo, ok := d.reviewRepo.(deferredAutoReplyRepository); ok {
				if err := repo.SetAutoReplyDeferred(ctx, business.ID.String(), review.ID, true); err != nil {
					slog.WarnContext(ctx, "review autopilot: could not defer reply", "review_id", review.ID, "error", err)
				}
			}
			return
		}
	}
	if err := d.autoPublisher.Reply(withAutoPublishSignal(ctx, autoPublishSnapshot{Text: review.Text, Rating: review.Rating, Draft: draft}), business.ID, review.ID, draft); err != nil {
		slog.Warn("review autopilot: auto-publish failed, leaving draft for HITL",
			"review_id", review.ID,
			"business_id", business.ID,
			"platform", review.Platform,
			"error", err,
		)
		return
	}

	audit.LogReviewAutoReplied(ctx, d.auditLog, business.ID, review.Platform, replyToolForPlatform(review.Platform), review.ExternalID)
}

// autopilotShouldPublish is the full auto-publish gate. It is intentionally the
// conjunction of independent guards so reverting any single one still blocks a
// forbidden auto-publish:
//   - opt-in: the business enabled the autopilot;
//   - positive + ready: a ready non-empty non-needs_review draft above the
//     negative rating threshold (isPositiveDraftReady, shared with bulk-approve);
//   - content safety: the draft carries no link / external call-to-action and is
//     not suspiciously long (isDraftSafeForAutoPublish) — an unreviewed reply
//     that an indirect injection steered off-topic is held for HITL;
//   - rating floor: the rating clears the business-configured minRating (already
//     clamped to at least ReviewAutopilotMinRatingFloor at read time);
//   - Yandex: a known publication date within the past seven days.
//
// draft and needsReview are the values just persisted, so the gate reads the
// exact stored draft rather than re-loading the row.
func autopilotShouldPublish(cfg apiplatform.ReviewAutopilotConfig, review *domain.Review, draft string, needsReview bool, businessPhone string) bool {
	if cfg.IgnoreFourStar && review.Rating == apiplatform.ReviewAutopilotMinRatingFloor {
		return false
	}
	if !cfg.Enabled || review.Rating > 5 || strings.Contains(review.Text, "?") {
		return false
	}
	gate := *review
	gate.DraftStatus = domain.ReviewDraftStatusReady
	gate.DraftReply = draft
	gate.NeedsReview = needsReview
	if !isPositiveDraftReady(&gate) {
		return false
	}
	if !isDraftSafeForAutoPublish(draft, businessPhone) {
		return false
	}
	if review.Rating < cfg.MinRating {
		return false
	}
	if review.Platform == a2a.AgentYandexBusiness {
		if strings.HasPrefix(review.ExternalID, "yreview-") {
			return false
		}
		value, _ := review.PlatformMeta[apiplatform.YandexReviewPublishedAtKey].(string)
		published, err := time.Parse(time.RFC3339, value)
		age := time.Since(published)
		if err != nil || age < 0 || age > yandexAutoReplyMaxAge {
			return false
		}
	}
	return true
}

// autoPublishMaxRunes caps the length of a draft eligible for automatic
// publication. A positive thank-you reply is short; unusual length is a weak
// signal of a derailed or injected draft, so a longer one is held for HITL.
const autoPublishMaxRunes = 800

// Link probes for isDraftSafeForAutoPublish. These are substrings, not request
// targets, so the nourl check does not apply — they never name a host.
const (
	urlSchemeSeparator = "://"
	bareDomainPrefix   = "www."
	markdownLinkOpen   = "]("
)

// Use Unicode boundaries so Cyrillic domains, shorteners, and .рф are covered too.
var bareDomain = regexp.MustCompile(`(?i)[\pL0-9-]+\.(?:ru|com|rf|рф|net|org|io|me|cc|ly|co|su|gl|be|pro|app|site|shop|store|online)(?:$|[^\pL0-9-])`)

// isDraftSafeForAutoPublish reports whether a drafted reply is safe to publish
// WITHOUT a human in the loop. It rejects drafts that carry a link / external
// call-to-action or that are suspiciously long — an autopilot reply is a short,
// link-free acknowledgement by construction. A rejected draft is not lost: it
// stays ready for the owner to approve by hand, so the guard only declines to
// send automatically.
func isDraftSafeForAutoPublish(draft, businessPhone string) bool {
	if utf8.RuneCountInString(draft) > autoPublishMaxRunes {
		return false
	}
	lower := strings.ToLower(draft)
	if strings.Contains(lower, urlSchemeSeparator) ||
		strings.Contains(lower, bareDomainPrefix) ||
		strings.Contains(draft, markdownLinkOpen) ||
		strings.Contains(lower, "[скрыто]") || bareDomain.MatchString(draft) {
		return false
	}
	var allow []string
	if phone := strings.TrimSpace(businessPhone); phone != "" && !strings.Contains(phone, "@") {
		allow = []string{phone}
	}
	return security.RedactPIIExcept(draft, allow) == draft
}

// replyToolForPlatform maps a platform to the canonical reply tool name recorded
// in the auto-publish audit event. It is derived from buildPlatformReply's tool
// selection so the audit Tool field matches the tool the dispatch actually used.
// An unknown platform yields "" (the autopilot never reaches an unknown platform
// because the shared publication path refuses an unknown reply tool).
func replyToolForPlatform(platform string) string {
	switch platform {
	case a2a.AgentVK:
		return tools.VKReplyComment
	case a2a.AgentTelegram:
		return tools.TelegramReplyToComment
	case a2a.AgentGoogleBusiness:
		return tools.GoogleBusinessReplyReview
	case a2a.AgentYandexBusiness:
		return tools.YandexBusinessReplyReview
	}
	return ""
}

// clampDraftForPlatform trims a generated draft to the target platform's reply
// length ceiling before it is persisted. Only Yandex.Business enforces a hard
// rune cap today; other platforms pass through unchanged. Sharing this on the
// single-draft store path means every draft (sync-triggered or batch-triggered,
// which reuses generateOne) is stored within the platform's limit.
func clampDraftForPlatform(platform, draft string) string {
	if platform == a2a.AgentYandexBusiness && utf8.RuneCountInString(draft) > yandexReplyMaxRunes {
		return string([]rune(draft)[:yandexReplyMaxRunes])
	}
	return draft
}

// callOrchestrator POSTs to /internal/draft-reply via the shared
// orchestratorclient.Client and returns the draft text.
func (d *ReviewDrafter) callOrchestrator(ctx context.Context, body orchestratorclient.DraftReplyRequest) (string, error) {
	out, err := d.orch.DraftReply(ctx, body)
	if err != nil {
		return "", fmt.Errorf("post draft-reply: %w", err)
	}
	draft := strings.TrimSpace(out.DraftReply)
	if draft == "" {
		return "", fmt.Errorf("orchestrator returned empty draft")
	}
	return draft, nil
}

// buildExamples projects domain.Review records into the wire shape and drops
// the row matching skipID (so a row that just transitioned reply_status the
// other way doesn't feed itself back as an example). Each example's review and
// reply text is clamped to exampleMaxRunes, and the running total is bounded by
// fewShotTotalRuneBudget so one oversized (or crafted) row cannot bloat the
// prompt or widen the indirect-injection surface — once the budget is spent no
// further examples are appended.
func buildExamples(src []domain.Review, skipID string) []orchestratorclient.DraftReplyExample {
	out := make([]orchestratorclient.DraftReplyExample, 0, len(src))
	remaining := fewShotTotalRuneBudget
	for i := range src {
		ex := src[i]
		if ex.ID == skipID {
			continue
		}
		reviewText := clampRunes(strings.TrimSpace(ex.Text), exampleMaxRunes)
		replyText := clampRunes(strings.TrimSpace(ex.ReplyText), exampleMaxRunes)
		if reviewText == "" || replyText == "" {
			continue
		}
		cost := utf8.RuneCountInString(reviewText) + utf8.RuneCountInString(replyText)
		if cost > remaining {
			break
		}
		remaining -= cost
		out = append(out, orchestratorclient.DraftReplyExample{
			ReviewText: reviewText,
			ReplyText:  replyText,
			Rating:     ex.Rating,
		})
	}
	return out
}

// clampRunes truncates s to at most maxRunes runes. maxRunes <= 0 returns s
// unchanged.
func clampRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes])
}
