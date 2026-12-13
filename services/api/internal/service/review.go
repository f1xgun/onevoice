package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	natslib "github.com/nats-io/nats.go"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/audit"
	"github.com/f1xgun/onevoice/pkg/authz"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/tools"
	"github.com/f1xgun/onevoice/services/api/internal/service/approvaltelemetry"
	"github.com/f1xgun/onevoice/services/api/internal/service/valuetelemetry"
)

// reviewDispatchTimeout caps the per-platform NATS request budget for
// review-reply dispatch. 90s leaves room for an RPA agent (Yandex.Business
// is the slow path) to chase a CAPTCHA / 2FA challenge before we give up.
const reviewDispatchTimeout = 90 * time.Second

// ReviewService defines the interface for review operations.
//
// List/GetByID/Reply take businessID extracted from /businesses/{id}/... URL
// path (gated by RequireBusinessAccess middleware). Refresh remains
// userID-scoped because /reviews/refresh kicks the cross-business sync.
type ReviewService interface {
	Skip(ctx context.Context, businessID uuid.UUID, id string) error
	List(ctx context.Context, businessID uuid.UUID, filter domain.ReviewFilter) ([]domain.Review, int, error)
	GetByID(ctx context.Context, businessID uuid.UUID, id string) (*domain.Review, error)
	Reply(ctx context.Context, businessID uuid.UUID, id string, replyText string) error
	// RetryReply re-sends the stored reply of a review whose previous send
	// failed. Allowed only from the error reply state; any other state returns
	// domain.ErrReviewReplyNotRetryable so a retry can never double-post an
	// already-delivered reply. The dispatch reuses the same idempotency key as
	// the original send (manualReplyApprovalID), so a reply that actually
	// landed at the platform but was recorded as an error is served from the
	// agent's dedupe cache instead of being posted a second time.
	RetryReply(ctx context.Context, businessID uuid.UUID, id string) error
	// Refresh triggers a synchronous pull from every supported platform
	// for the user's business. The endpoint exists so the operator can
	// shortcut the 30-min review-syncer ticker after replying directly
	// on a platform or connecting a new integration.
	Refresh(ctx context.Context, userID uuid.UUID) error
	// BatchDraft drafts replies for a bounded set of unanswered reviews and
	// returns a per-item result. See review_batch.go.
	BatchDraft(ctx context.Context, businessID uuid.UUID, reviewIDs []string) ([]BatchItemResult, error)
	// BulkApprove publishes stored drafts for positive reviews only and returns
	// a per-item result. See review_batch.go.
	BulkApprove(ctx context.Context, businessID uuid.UUID, reviewIDs []string) ([]BatchItemResult, error)
	// SLA returns aggregate-only response-SLA metrics for the business. See
	// reviewsla.go. targetHours <= 0 falls back to SLADefaultTargetHours.
	SLA(ctx context.Context, businessID uuid.UUID, targetHours int) (SLAStats, error)
	DelegationMetrics(ctx context.Context, businessID uuid.UUID) (DelegationMetrics, error)
}

// ReviewRefresher is the slice of ReviewSyncer that ReviewService needs
// for the manual-refresh endpoint. Kept as an interface so tests can pass
// a stub without standing up a real syncer.
type ReviewRefresher interface {
	SyncForBusiness(ctx context.Context, businessID uuid.UUID) error
}

// natsRequester is the slice of *natslib.Conn that ReviewService needs.
// Stays as an interface so future tests can stub the dispatch path
// without standing up an in-process NATS server.
type natsRequester interface {
	RequestMsgWithContext(ctx context.Context, msg *natslib.Msg) (*natslib.Msg, error)
}

type reviewService struct {
	approvalTelemetry approvaltelemetry.Sink
	repo              domain.ReviewRepository
	businessService   BusinessService
	nc                natsRequester // nil = no platform dispatch (Mongo-only mode)
	dispatchTimeout   time.Duration
	refresher         ReviewRefresher // nil = manual refresh disabled
	drafter           SingleDrafter   // nil = batch-draft disabled (returns configured error)
	auditLog          audit.Logger    // nil = manual-reply mutations not audited
	valueTelemetry    valuetelemetry.Sink
}

// WithReviewValueTelemetry attaches the server-owned completion sink.
func WithReviewValueTelemetry(svc ReviewService, sink valuetelemetry.Sink) ReviewService {
	if s, ok := svc.(*reviewService); ok {
		s.valueTelemetry = sink
	}
	return svc
}

// Compile-time check that reviewService implements ReviewService
var _ ReviewService = (*reviewService)(nil)

// Compile-time check that reviewService satisfies the narrow AutoPublisher the
// review-reply autopilot dispatches through (Reply reuses the idempotent
// dispatch-key path + tenant + soft-delete gates).
var _ AutoPublisher = (*reviewService)(nil)

// NewReviewService creates a new review service instance. A nil nc leaves reads available
// but fails publication explicitly.
// refresher may be nil — in that mode Refresh returns an error so the
// frontend can degrade gracefully. drafter may be nil — in that mode BatchDraft
// returns a configured error while the rest of the surface is unaffected (the
// on-demand batch-draft is an explicit user action, so it works even when the
// passive REVIEW_DRAFT_ENABLED auto-drafter is off, provided a drafter is wired).
//
// auditLog records the manual-reply platform mutation (who published which
// public reply, when). Nil disables that audit emission (Mongo-only / test
// callers) — it is defaulted to a no-op logger so the write path never nil-panics.
func NewReviewService(repo domain.ReviewRepository, businessService BusinessService, nc *natslib.Conn, refresher ReviewRefresher, drafter SingleDrafter, auditLog audit.Logger, telemetry ...approvaltelemetry.Sink) ReviewService {
	var requester natsRequester
	if nc != nil {
		requester = nc
	}
	if auditLog == nil {
		auditLog = audit.Nop()
	}
	var sink approvaltelemetry.Sink
	if len(telemetry) > 0 {
		sink = telemetry[0]
	}
	return &reviewService{
		approvalTelemetry: sink,
		repo:              repo,
		businessService:   businessService,
		nc:                requester,
		dispatchTimeout:   reviewDispatchTimeout,
		refresher:         refresher,
		drafter:           drafter,
		auditLog:          auditLog,
	}
}

func (s *reviewService) List(ctx context.Context, businessID uuid.UUID, filter domain.ReviewFilter) ([]domain.Review, int, error) {
	reviews, total, err := s.repo.ListByBusinessID(ctx, businessID.String(), filter)
	if err != nil {
		return nil, 0, fmt.Errorf("list reviews: %w", err)
	}

	return reviews, total, nil
}

func (s *reviewService) GetByID(ctx context.Context, businessID uuid.UUID, id string) (*domain.Review, error) {
	review, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get review: %w", err)
	}

	if review.BusinessID != businessID.String() {
		return nil, domain.ErrReviewNotFound
	}

	return review, nil
}

// gateBusiness re-loads the target business through the soft-delete-aware
// GetByID (deleted_at IS NULL) and rejects with domain.ErrBusinessNotFound when
// the organization is soft-deleted (pending erasure). Both write-class review
// paths (manual reply dispatch, manual refresh fanout) funnel through it before
// touching an external platform, so a business inside its deletion grace window
// — whose membership row still satisfies authz.RequireBusinessAccess — cannot
// drive fresh platform work or ingest new PII. It is a no-op when no business
// service is attached (in-process callers) or when businessID is the nil UUID.
func (s *reviewService) gateBusiness(ctx context.Context, businessID uuid.UUID) error {
	if s.businessService == nil || businessID == uuid.Nil {
		return nil
	}
	if _, err := s.businessService.GetByID(ctx, businessID); err != nil {
		if errors.Is(err, domain.ErrBusinessNotFound) {
			return domain.ErrBusinessNotFound
		}
		return fmt.Errorf("load review business: %w", err)
	}
	return nil
}

// Refresh resolves the request's business (from authz.BusinessContext) and
// triggers a synchronous sync across every active integration platform that
// supports reviews. The userID parameter is retained for logging / future
// audit-log entries.
func (s *reviewService) Refresh(ctx context.Context, userID uuid.UUID) error {
	_ = userID
	if s.refresher == nil {
		return fmt.Errorf("review refresh is not configured")
	}
	bc, ok := authz.BusinessContextFromCtx(ctx)
	if !ok {
		return fmt.Errorf("review refresh: missing BusinessContext (handler must run under RequireBusinessAccess)")
	}
	if err := s.gateBusiness(ctx, bc.BusinessID); err != nil {
		return err
	}
	return s.refresher.SyncForBusiness(ctx, bc.BusinessID)
}

// acceptedEditRatio is the fraction of the draft the owner may change while the
// reply still counts as "accepted": a light copy-edit (a typo, a swapped word)
// keeps the draft as a positive few-shot exemplar, whereas a substantial rewrite
// does not. Compared against the rune edit distance over the longer of the two
// texts.
const acceptedEditRatio = 0.1

// autoPublishCtxKey marks a publishReply call as originating from the review-
// reply autopilot.
type autoPublishCtxKey struct{}
type autoPublishSnapshot struct {
	Text   string
	Rating int
	Draft  string
}

// withAutoPublishSignal tags ctx as an autopilot auto-publish. publishReply then
// records NO owner-edit feedback for it: an automatic send is neither accepted
// nor rejected by the owner, so counting the verbatim draft as "accepted
// unedited" would bias the few-shot exemplar selection toward the model's own
// unreviewed output — a self-reinforcing drift that also amplifies a poisoned
// draft. Manual and bulk-approve replies (a real owner action) keep the signal.
func withAutoPublishSignal(ctx context.Context, snapshot autoPublishSnapshot) context.Context {
	return context.WithValue(ctx, autoPublishCtxKey{}, snapshot)
}

// isAutoPublishSignal reports whether ctx was tagged by withAutoPublishSignal.
func isAutoPublishSignal(ctx context.Context) bool {
	_, ok := ctx.Value(autoPublishCtxKey{}).(autoPublishSnapshot)
	return ok
}

// draftReplyFeedback derives the owner-edit signal by comparing the AI draft to
// the final reply. It returns nil when there was no draft (a manual reply to a
// never-drafted review carries no signal to learn from). A bulk-approve reply
// sends the draft verbatim after an explicit owner click, so it records as
// accepted; a fully-automatic auto-publish records no signal at all (see
// withAutoPublishSignal / publishReply).
func draftReplyFeedback(draft, final string) *domain.ReviewDraftFeedback {
	d := strings.TrimSpace(draft)
	if d == "" {
		return nil
	}
	f := strings.TrimSpace(final)
	if f == "" {
		return nil
	}
	dist := runeLevenshtein(d, f)
	longest := len([]rune(d))
	if l := len([]rune(f)); l > longest {
		longest = l
	}
	accepted := dist == 0 || (longest > 0 && float64(dist)/float64(longest) <= acceptedEditRatio)
	return &domain.ReviewDraftFeedback{AcceptedUnedited: accepted, EditDistance: dist}
}

func (s *reviewService) Reply(ctx context.Context, businessID uuid.UUID, id, replyText string) error {
	if replyText == "" {
		return fmt.Errorf("reply text cannot be empty")
	}

	review, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return fmt.Errorf("get review: %w", err)
	}

	if review.BusinessID != businessID.String() {
		return domain.ErrReviewNotFound
	}

	if snapshot, auto := ctx.Value(autoPublishCtxKey{}).(autoPublishSnapshot); auto && (snapshot.Text != review.Text || snapshot.Rating != review.Rating || snapshot.Draft != review.DraftReply || snapshot.Draft != replyText) {
		return domain.ErrReviewAlreadyAnswered
	}
	if (isAutoPublishSignal(ctx) && review.ReplyStatus == domain.ReviewReplyStatusSkipped) || review.ReplyStatus == domain.ReviewReplyStatusReplied ||
		(review.ReplyText != "" && review.ReplyStatus != domain.ReviewReplyStatusError && review.ReplyStatus != domain.ReviewReplyStatusPublishing) {
		return domain.ErrReviewAlreadyAnswered
	}

	if err := s.gateBusiness(ctx, businessID); err != nil {
		return err
	}

	return s.publishReply(ctx, review, replyText, true)
}

// Skip persists an operator's deliberate decision without sending anything externally.
// Refresh inserts pending only on new rows, so this disposition survives the next sync.
func (s *reviewService) Skip(ctx context.Context, businessID uuid.UUID, id string) error {
	review, err := s.GetByID(ctx, businessID, id)
	if err != nil {
		return err
	}
	if review.ReplyStatus == domain.ReviewReplyStatusSkipped {
		return nil
	}
	if review.ReplyStatus != domain.ReviewReplyStatusPending {
		return domain.ErrReviewAlreadyAnswered
	}
	if err := s.gateBusiness(ctx, businessID); err != nil {
		return err
	}
	repo, ok := s.repo.(interface {
		SkipPending(context.Context, string, string) error
	})
	if !ok {
		return fmt.Errorf("review skip not configured")
	}
	if err := repo.SkipPending(ctx, businessID.String(), id); err != nil {
		return fmt.Errorf("skip review: %w", err)
	}
	return nil
}

// RetryReply re-sends the stored reply text of a review whose previous send
// failed — the manual reply path persists the attempted text with the error
// reply status, so the operator's retry needs no body. State gate: only the
// error status with a non-empty stored reply is retryable; a replied or
// pending review returns domain.ErrReviewReplyNotRetryable. The already-answered
// guard in Reply intentionally does not apply here — the stored text on an
// error row is OUR failed attempt, not proof of delivery — while double
// publication stays excluded because the dispatch reuses the original
// idempotency key (manualReplyApprovalID): a reply that actually landed is
// answered from the agent's dedupe cache instead of being posted again.
func (s *reviewService) RetryReply(ctx context.Context, businessID uuid.UUID, id string) error {
	review, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return fmt.Errorf("get review: %w", err)
	}

	if review.BusinessID != businessID.String() {
		return domain.ErrReviewNotFound
	}

	if (review.ReplyStatus != domain.ReviewReplyStatusError && review.ReplyStatus != domain.ReviewReplyStatusPublishing) || review.ReplyText == "" {
		return domain.ErrReviewReplyNotRetryable
	}

	if err := s.gateBusiness(ctx, businessID); err != nil {
		return err
	}

	return s.publishReply(ctx, review, review.ReplyText, false)
}

// The Mongo repository claims and completes publication using the same owner.
// Legacy in-memory repositories support only UpdateReply.
type replyPublicationRepository interface {
	ClaimReplyForPublishing(ctx context.Context, review *domain.Review, opID, replyText, approvalID string, automatic bool) error
	CompleteReply(ctx context.Context, id, opID, replyText, status, approvalID string, feedback *domain.ReviewDraftFeedback) error
}

// publishReply is the shared dispatch-and-persist tail of Reply and RetryReply:
// send the text to the platform agent, then record the outcome — replied on
// success, error on a failed dispatch (the text is persisted either way so a
// failed send can be retried verbatim). Callers run their own state guards
// before this point.
func (s *reviewService) publishReply(ctx context.Context, review *domain.Review, replyText string, recordsDecision bool) error {
	attempt := *review
	if (review.ReplyStatus == domain.ReviewReplyStatusError || review.ReplyStatus == domain.ReviewReplyStatusPublishing) &&
		review.ReplyText != "" && strings.TrimSpace(replyText) != strings.TrimSpace(review.ReplyText) {
		// An edited response must never hit the cached receipt of the old text.
		sum := sha256.Sum256([]byte(strings.TrimSpace(replyText)))
		attempt.DispatchApprovalID = fmt.Sprintf("review-reply-%s-%x", review.ID, sum[:16])
	}
	approvalID := manualReplyApprovalID(&attempt)
	repo, supportsClaim := s.repo.(replyPublicationRepository)
	var opID string
	if supportsClaim {
		opID = uuid.NewString()
		if err := repo.ClaimReplyForPublishing(ctx, review, opID, replyText, approvalID, isAutoPublishSignal(ctx)); err != nil {
			return fmt.Errorf("claim reply: %w", err)
		}
	} else if review.ReplyStatus == domain.ReviewReplyStatusPublishing {
		return domain.ErrReviewAlreadyAnswered
	}
	review = &attempt
	if recordsDecision {
		s.recordReviewDecision(ctx, review, replyText)
	}
	toolName, dispatchErr := s.dispatchToPlatform(ctx, review, replyText)
	s.recordReviewResult(ctx, review, toolName, dispatchErr)
	finalStatus := domain.ReviewReplyStatusReplied
	if dispatchErr != nil {
		finalStatus = domain.ReviewReplyStatusError
	}

	if dispatchErr == nil && toolName != "" && !isAutoPublishSignal(ctx) {
		s.auditReviewReplied(ctx, review, toolName)
	}

	feedback := draftReplyFeedback(review.DraftReply, replyText)
	if isAutoPublishSignal(ctx) {
		feedback = nil
	}
	if dispatchErr == nil && toolName == "" {
		approvalID = ""
	}
	var err error
	if supportsClaim {
		err = repo.CompleteReply(ctx, review.ID, opID, replyText, finalStatus, approvalID, feedback)
	} else {
		err = s.repo.UpdateReply(ctx, review.ID, replyText, finalStatus, feedback)
	}
	if err != nil {
		return fmt.Errorf("update reply: %w", err)
	}
	if reviewEditSavedEligible(review, replyText, recordsDecision) {
		s.recordReviewEditSaved(ctx, review)
	}

	if dispatchErr != nil {
		return fmt.Errorf("publish to %s: %w", review.Platform, dispatchErr)
	}
	if toolName != "" && s.valueTelemetry != nil {
		if bizID, err := uuid.Parse(review.BusinessID); err == nil {
			s.valueTelemetry.RecordValue(ctx, valuetelemetry.Event{
				Action: valuetelemetry.ReviewReplied, SourceID: review.BusinessID + ":" + review.ID,
				BusinessID: bizID, Platform: review.Platform, Kind: "review_reply",
			})
		}
	}
	return nil
}

// dispatchToPlatform sends the manual reply to the platform agent over NATS.
// It returns the dispatched tool name (empty when no real dispatch happened) and
// nil error when the agent confirms success, an error otherwise. A nil NATS
// connection cannot confirm a send and is treated as an error.
// Unsupported platforms also return ("", nil) so business operators can still
// "mark as replied" for surfaces that don't have an agent yet. The returned tool
// name lets the caller audit only mutations that actually landed on a platform.
func (s *reviewService) dispatchToPlatform(ctx context.Context, review *domain.Review, replyText string) (string, error) {
	if s.nc == nil {
		return "", fmt.Errorf("platform dispatch unavailable: NATS is not configured")
	}

	toolName, args, err := buildPlatformReply(review, replyText)
	if err != nil {
		return "", err
	}
	if toolName == "" {
		return "", nil
	}

	_, err = dispatchToolWithApproval(ctx, s.nc, review.Platform, toolName, args,
		review.BusinessID, manualReplyApprovalID(review), s.dispatchTimeout)
	if err != nil {
		return "", err
	}
	return toolName, nil
}

// auditReviewReplied records a manual (or bulk-approve) review reply that landed
// a public mutation on a connected platform, attributing it to the business and
// the acting user (from the request's BusinessContext; nil when unresolved).
// Yandex.Business goes through the RPA path (rpa.review_replied); every other
// platform is a direct-API mutation (platform.review_replied). The autopilot
// path is excluded by the caller — it already emits review.auto_replied. Target
// is the review's non-PII external id; no review text or reply body is recorded.
// Fire-and-forget, mirroring the chat-turn platform-mutation audit.
func (s *reviewService) auditReviewReplied(ctx context.Context, review *domain.Review, toolName string) {
	if s.auditLog == nil {
		return
	}
	bizID, err := uuid.Parse(review.BusinessID)
	if err != nil {
		return
	}
	var actor *uuid.UUID
	if bc, ok := authz.BusinessContextFromCtx(ctx); ok {
		a := bc.UserID
		actor = &a
	}
	if review.Platform == a2a.AgentYandexBusiness {
		audit.LogRPAMutation(ctx, s.auditLog, audit.ActionRPAReviewReplied, bizID, actor,
			toolName, review.Platform, review.ExternalID)
		return
	}
	audit.LogPlatformMutation(ctx, s.auditLog, audit.ActionPlatformReviewReplied, bizID, actor,
		toolName, review.Platform, review.ExternalID)
}

// manualReplyApprovalID derives the HITL dedupe key for a manual review reply.
// It reuses the ORIGINAL approved dispatch's ApprovalID ("<batch_id>-<call_id>")
// persisted on the review when an LLM-dispatched reply first landed, so an
// operator's manual retry after a status-write blip (the public reply already
// posted, the "replied" write didn't) re-dispatches the SAME key and the agent
// returns the cached result instead of posting a second public reply — closing
// the retry-vs-original double-post window. Legacy rows and replies never
// dispatched through the chat path fall back to the stable per-review key, which
// stays retry-vs-retry safe.
func manualReplyApprovalID(review *domain.Review) string {
	if review.DispatchApprovalID != "" {
		return review.DispatchApprovalID
	}
	return "review-reply-" + review.ID
}

// buildPlatformReply maps a Review + reply text to the platform-agent tool
// name and its argument map. Argument shapes mirror the registrations in
// services/orchestrator/cmd/main.go so the same agent handlers work whether
// the LLM dispatches them or the manual /reviews/{id}/reply path does.
//
// Returns ("", nil, nil) for platforms with no reply tool (currently none)
// and ("", nil, err) when required identifiers are missing on the review
// (manual replies for malformed rows are refused rather than silently lost).
func buildPlatformReply(review *domain.Review, replyText string) (toolName string, args map[string]interface{}, err error) {
	args = map[string]interface{}{"text": replyText}
	if config, ok := reviewToolByPlatform[review.Platform]; ok {
		if target, present := metaString(review.PlatformMeta, config.targetArg); present {
			args[config.targetArg] = target
			args["strict_target"] = true
		}
	}
	switch review.Platform {
	case a2a.AgentVK:
		parts := strings.SplitN(review.ExternalID, "_", 2)
		if len(parts) != 2 {
			return "", nil, fmt.Errorf("vk external_id %q is not <post>_<comment>", review.ExternalID)
		}
		postID, err := strconv.Atoi(parts[0])
		if err != nil {
			return "", nil, fmt.Errorf("vk post_id %q: %w", parts[0], err)
		}
		commentID, err := strconv.Atoi(parts[1])
		if err != nil {
			return "", nil, fmt.Errorf("vk comment_id %q: %w", parts[1], err)
		}
		args["post_id"] = float64(postID)
		args["comment_id"] = float64(commentID)
		return tools.VKReplyComment, args, nil

	case a2a.AgentTelegram:
		chatID, ok := metaString(review.PlatformMeta, "chat_id")
		if !ok {
			return "", nil, fmt.Errorf("telegram review %q: missing chat_id in platform_meta", review.ID)
		}
		messageID, ok := metaInt(review.PlatformMeta, "message_id")
		if !ok {
			return "", nil, fmt.Errorf("telegram review %q: missing message_id in platform_meta", review.ID)
		}
		args["chat_id"] = chatID
		args["message_id"] = float64(messageID)
		return tools.TelegramReplyToComment, args, nil

	case a2a.AgentYandexBusiness:
		if review.ExternalID == "" {
			return "", nil, fmt.Errorf("yandex review %q: empty external_id", review.ID)
		}
		args["review_id"] = review.ExternalID
		return tools.YandexBusinessReplyReview, args, nil

	case a2a.AgentGoogleBusiness:
		if review.ExternalID == "" {
			return "", nil, fmt.Errorf("google review %q: empty external_id", review.ID)
		}
		args["review_name"] = review.ExternalID
		return tools.GoogleBusinessReplyReview, args, nil
	}

	return "", nil, nil
}

// metaString reads a string-coerced value from platform_meta, accepting both
// native string and numeric-as-string representations (the agents serialize
// JSON, so int → float64 round-trips through Mongo).
func metaString(m map[string]interface{}, key string) (string, bool) {
	if m == nil {
		return "", false
	}
	switch v := m[key].(type) {
	case string:
		if v == "" {
			return "", false
		}
		return v, true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case int:
		return strconv.Itoa(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	}
	return "", false
}

// metaInt reads an int-coerced value from platform_meta. Tolerates the
// JSON-roundtripped float64 representation that's the default after
// agent → NATS → BSON.
func metaInt(m map[string]interface{}, key string) (int64, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		return int64(v), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	case string:
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

// Regenerate uses the existing drafter after an atomic, tenant-scoped reset.
func (s *reviewService) Regenerate(ctx context.Context, businessID uuid.UUID, id string) error {
	if _, err := s.GetByID(ctx, businessID, id); err != nil {
		return err
	}
	if err := s.gateBusiness(ctx, businessID); err != nil {
		return err
	}
	repo, ok := s.repo.(interface {
		PrepareRegeneration(context.Context, string, string) error
	})
	if !ok {
		return fmt.Errorf("review regeneration not configured")
	}
	if err := repo.PrepareRegeneration(ctx, businessID.String(), id); err != nil {
		return err
	}
	results, err := s.BatchDraft(ctx, businessID, []string{id})
	if err != nil {
		return err
	}
	for _, item := range results {
		if item.Status != BatchItemStatusDrafted {
			return fmt.Errorf("review regeneration failed: %s", item.Error)
		}
	}
	return nil
}
