package chatturn

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/audit"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/metrics"
	"github.com/f1xgun/onevoice/pkg/tools"
	platformsync "github.com/f1xgun/onevoice/services/api/internal/platform"
	"github.com/f1xgun/onevoice/services/api/internal/service/valuetelemetry"
	"github.com/f1xgun/onevoice/services/api/internal/taskhub"
)

// taskStatusError is the AgentTask / PlatformResult status string written
// when a tool fan-out reports failure. Distinct from sseEventError (which
// is the SSE *event-type*) but happens to share the literal "error" — kept
// separate so goconst doesn't conflate them.
const taskStatusError = "error"

const postStatusPublished = "published"

// postingToolInfo describes how to extract post data from a platform tool call.
// scheduled marks tools that queue a delayed publish (vk__schedule_post) rather
// than posting immediately: those records are stored with status "scheduled"
// and ScheduledAt parsed from scheduleField instead of PublishedAt=now.
type postingToolInfo struct {
	platform      string
	contentField  string
	mediaField    string
	scheduled     bool
	scheduleField string
}

// parseScheduleTime best-effort parses a delayed-publish timestamp (ISO 8601 or
// Unix seconds, per the vk__schedule_post schema) into a *time.Time. Returns nil
// when absent or unparseable; the record still gets status "scheduled".
func parseScheduleTime(v interface{}) *time.Time {
	switch t := v.(type) {
	case string:
		if t == "" {
			return nil
		}
		if parsed, err := time.Parse(time.RFC3339, t); err == nil {
			return &parsed
		}
		if sec, err := strconv.ParseInt(t, 10, 64); err == nil {
			parsed := time.Unix(sec, 0).UTC()
			return &parsed
		}
	case float64:
		parsed := time.Unix(int64(t), 0).UTC()
		return &parsed
	}
	return nil
}

// resultURL extracts the published post's public permalink from a successful
// posting tool result. The agents populate "url" only when the platform
// exposes one (Telegram needs a public @username, Yandex.Business has none),
// so absence is normal and leaves PlatformResult.URL empty — the FE simply
// renders no "open" link then.
func resultURL(content map[string]interface{}) string {
	u, _ := content["url"].(string)
	return u
}

// resultPostID extracts the platform-assigned id of the created post from a
// successful posting tool result: "post_id" (VK) or "message_id" (Telegram).
// Agents emit numeric ids that arrive JSON-roundtripped as float64; string
// ids are kept verbatim. Returns "" when the payload carries neither.
func resultPostID(content map[string]interface{}) string {
	for _, key := range []string{"post_id", "message_id"} {
		switch v := content[key].(type) {
		case string:
			if v != "" {
				return v
			}
		case float64:
			if v != 0 {
				return strconv.FormatInt(int64(v), 10)
			}
		}
	}
	return ""
}

// postingTools maps tool names that publish content to their extraction info.
// Every content-publishing tool the agents expose must be listed here, or a
// successful publish leaves no Post record and the Posts feed silently omits it.
var postingTools = map[string]postingToolInfo{
	tools.TelegramSendChannelPost:  {platform: a2a.AgentTelegram, contentField: "text"},
	tools.TelegramSendChannelPhoto: {platform: a2a.AgentTelegram, contentField: "caption", mediaField: "photo_url"},
	tools.VKPublishPost:            {platform: a2a.AgentVK, contentField: "text"},
	tools.VKPostPhoto:              {platform: a2a.AgentVK, contentField: "caption", mediaField: "photo_url"},
	tools.VKSchedulePost:           {platform: a2a.AgentVK, contentField: "text", scheduled: true, scheduleField: "publish_date"},
	tools.YandexBusinessCreatePost: {platform: a2a.AgentYandexBusiness, contentField: "text"},
}

// onToolCall records a new AgentTask in "running" state and publishes a
// task.created event so the Tasks page can render the row before the tool
// has finished executing. Internal (non-platform) tools are skipped.
//
// idMap is per-stream state owned by Run (carried on the streamState) — passed
// in so a Turn instance can be reused across requests without per-stream
// fields on the receiver.
func (t *Turn) onToolCallWithOrigin(
	ctx context.Context,
	businessID string,
	conversationID string,
	userID string,
	toolCallID string,
	toolName string,
	toolDisplayName string,
	toolDisplayNameKey string,
	toolArgs map[string]interface{},
	approvalID string,
	idMap map[string]string,
) {
	if t.deps.AgentTasks == nil {
		return
	}
	sep := strings.Index(toolName, "__")
	if sep == -1 {
		return
	}
	if toolCallID == "" {
		slog.WarnContext(ctx, "chatturn: tool_call without tool_call_id", "tool", toolName)
		return
	}
	now := time.Now()
	task := &domain.AgentTask{
		BusinessID:           businessID,
		Type:                 toolName[sep+2:],
		Platform:             toolName[:sep],
		DisplayName:          toolDisplayName,
		DisplayNameKey:       toolDisplayNameKey,
		Status:               "running",
		Input:                toolArgs,
		DispatchApprovalID:   approvalID,
		OriginConversationID: conversationID,
		OriginUserID:         userID,
		StartedAt:            &now,
	}
	expected, target, verificationStatus := t.chatVerificationIntent(ctx, businessID, toolName, toolArgs)
	task.VerificationExpected, task.VerificationTarget = expected, target
	if verificationStatus != domain.VerificationPending {
		task.VerificationStatus = verificationStatus
	}
	if verificationStatus == domain.VerificationPending {
		task.VerificationAttempt = 1
	}
	if err := t.deps.AgentTasks.Create(ctx, task); err != nil {
		slog.ErrorContext(ctx, "chatturn: failed to create agent task record", "tool", toolName, "error", err)
		return
	}
	idMap[toolCallID] = task.ID
	t.stampReviewDispatch(ctx, businessID, toolName, toolArgs, approvalID)
	if t.deps.TaskHub != nil {
		t.deps.TaskHub.Publish(businessID, taskhub.Event{Kind: taskhub.KindCreated, Task: *task})
	}
}

// onToolCall is retained for focused postal tests and non-request callers.
// Request paths use onToolCallWithOrigin with the ownership already validated
// at the chat boundary.
func (t *Turn) onToolCall(ctx context.Context, businessID, toolCallID, toolName, toolDisplayName, toolDisplayNameKey string, toolArgs map[string]interface{}, approvalID string, idMap map[string]string) {
	t.onToolCallWithOrigin(ctx, businessID, "", "", toolCallID, toolName, toolDisplayName, toolDisplayNameKey, toolArgs, approvalID, idMap)
}

// stampReviewDispatch persists the approved dispatch key ("<batch_id>-<call_id>")
// onto the stored review the moment an approved review-reply tool is dispatched —
// BEFORE it executes. A lost NATS response records the reply as failed and skips
// reconciliation, so stamping only on the success branch would leave the key
// unset in exactly the lost-response case; stamping here (a partial $set that a
// later error-status write never clobbers) is what lets a manual retry reuse the
// key and dedupe an already-landed reply. No-op for non-reply tools, empty keys
// (initial-stream auto floor), or when the review store is not wired.
func (t *Turn) stampReviewDispatch(ctx context.Context, businessID, toolName string, toolArgs map[string]interface{}, approvalID string) {
	if t.deps.Reviews == nil || approvalID == "" {
		return
	}
	platform, isReply := replyReviewPlatform[toolName]
	if !isReply {
		return
	}
	externalID := replyReviewExternalID(toolName, toolArgs)
	if externalID == "" {
		return
	}
	if err := t.deps.Reviews.StampReplyDispatchApprovalID(ctx, businessID, platform, externalID, approvalID); err != nil {
		slog.WarnContext(ctx, "chatturn: failed to stamp review dispatch key",
			"tool", toolName, "platform", platform, "external_id", externalID, "error", err)
	}
}

// onToolResult transitions a previously created AgentTask to "done" or
// "error", stamps CompletedAt, and publishes task.updated so the UI can
// swap the badge and show the duration.
func (t *Turn) onToolResult(
	ctx context.Context,
	businessID string,
	toolCallID string,
	content map[string]interface{},
	toolArgs map[string]interface{},
	toolError string,
	toolErrorCode string,
	idMap map[string]string,
) {
	if t.deps.AgentTasks == nil {
		return
	}
	if toolCallID == "" {
		return
	}
	taskID, ok := idMap[toolCallID]
	if !ok {
		slog.WarnContext(ctx, "chatturn: tool_result without matching tool_call", "tool_call_id", toolCallID)
		return
	}
	now := time.Now()
	update := &domain.AgentTask{
		ID:          taskID,
		BusinessID:  businessID,
		Status:      domain.AgentTaskStatusDone,
		CompletedAt: &now,
	}
	if toolError != "" {
		update.Status = taskStatusError
		update.Error = toolError
		if msg, ok := content["error"].(string); ok && msg != "" {
			update.Error = msg
		}
		update.ErrorCode = toolErrorCode
	} else {
		update.Output = content
		update.VerificationStatus = freshVerificationStatus(ctx, t.deps.AgentTasks, businessID, taskID)
	}
	if err := t.deps.AgentTasks.Update(ctx, update); err != nil {
		slog.ErrorContext(ctx, "chatturn: failed to update agent task record", "task_id", taskID, "error", err)
		return
	}

	flipTokenStatus := toolErrorCode == integrationTokenInvalidCode && t.deps.Integrations != nil
	if t.deps.TaskHub == nil && !flipTokenStatus {
		return
	}

	fresh, err := t.deps.AgentTasks.GetByID(ctx, businessID, taskID)
	if err != nil {
		slog.ErrorContext(ctx, "chatturn: failed to reload agent task", "task_id", taskID, "error", err)
		return
	}

	if flipTokenStatus {
		externalID := externalIDFromToolArgs(fresh.Platform, toolArgs)
		t.markIntegrationTokenExpired(ctx, businessID, fresh.Platform, externalID)
	}
	if t.deps.TaskHub != nil {
		t.deps.TaskHub.Publish(businessID, taskhub.Event{Kind: taskhub.KindUpdated, Task: *fresh})
	}
	if fresh.Status == domain.AgentTaskStatusDone && fresh.VerificationStatus == domain.VerificationPending && t.deps.Verification != nil {
		_ = t.deps.Verification.Enqueue(fresh.BusinessID, fresh.ID, fresh.VerificationAttempt)
	}
}

func (t *Turn) chatVerificationIntent(ctx context.Context, businessID, toolName string, args map[string]interface{}) (expected map[string]string, target, status string) {
	platform, taskType, _ := strings.Cut(toolName, "__")
	switch toolName {
	case tools.VKUpdateGroupInfo:
		expected, target, status = platformsync.VerificationIntent(platform, taskType, args)
		if status == domain.VerificationUnsupported || target == "" {
			groupID, _ := args["group_id"].(string)
			return nil, groupID, domain.VerificationUnverifiable
		}
		return expected, target, status
	case tools.YandexBusinessUpdateHours:
		target = t.yandexTarget(ctx, businessID, args)
		if target == "" {
			return nil, "", domain.VerificationUnverifiable
		}
		return platformsync.VerificationIntent(platform, taskType, map[string]interface{}{
			"permalink": target, "hours": args["hours"],
		})
	case tools.YandexBusinessUpdateInfo:
		expected = map[string]string{}
		for _, field := range []string{platformsync.FieldPhone, platformsync.FieldDescription} {
			if value, ok := args[field].(string); ok {
				expected[field] = value
			}
		}
		target = t.yandexTarget(ctx, businessID, args)
		if target != "" && len(expected) > 0 {
			return expected, target, domain.VerificationPending
		}
		return expected, target, domain.VerificationUnverifiable
	default:
		return nil, "", domain.VerificationUnsupported
	}
}

func (t *Turn) yandexTarget(ctx context.Context, businessID string, args map[string]interface{}) string {
	id, err := uuid.Parse(businessID)
	if err != nil || t.deps.Integrations == nil {
		return ""
	}
	integrations, err := t.deps.Integrations.ListByBusinessID(ctx, id)
	if err != nil {
		return ""
	}
	// Match the Yandex agent's precedence when both hints are present.
	requested, _ := args["external_id"].(string)
	if requested == "" {
		requested, _ = args["permalink"].(string)
	}
	var sole string
	active := 0
	for _, integration := range integrations {
		if integration.Platform != a2a.AgentYandexBusiness || integration.Status != domain.IntegrationStatusActive {
			continue
		}
		if requested != "" && integration.ExternalID == requested {
			return requested
		}
		active++
		sole = integration.ExternalID
	}
	if requested == "" && active == 1 {
		return sole
	}
	return ""
}

func freshVerificationStatus(ctx context.Context, repo domain.AgentTaskRepository, businessID, taskID string) string {
	task, err := repo.GetByID(ctx, businessID, taskID)
	if err != nil {
		return ""
	}
	if task.VerificationStatus != "" {
		return task.VerificationStatus
	}
	if len(task.VerificationExpected) == 0 {
		return ""
	}
	if task.VerificationTarget == "" {
		return domain.VerificationUnverifiable
	}
	return domain.VerificationPending
}

// integrationTokenInvalidCode is the typed error code a platform agent emits
// when a token/session is rejected. onToolResult flips the integration's stored
// status to token_expired on this code so the dashboard prompts a reconnect.
const integrationTokenInvalidCode = "integration_token_invalid"

// markIntegrationTokenExpired flips the integration status for the channel that
// produced a rejected-token tool result. externalID scopes the flip to the one
// failing integration; when it is empty (the tool call did not carry an
// identifier) every active integration for the platform is flipped. Best-effort:
// a parse or write failure is logged and never fails the turn.
func (t *Turn) markIntegrationTokenExpired(ctx context.Context, businessID, platform, externalID string) {
	if platform == "" {
		return
	}
	bizUUID, err := uuid.Parse(businessID)
	if err != nil {
		slog.WarnContext(ctx, "chatturn: cannot mark token expired, invalid business id",
			"business_id", businessID, "error", err)
		return
	}
	if err := t.deps.Integrations.MarkTokenExpired(ctx, bizUUID, platform, externalID); err != nil {
		slog.WarnContext(ctx, "chatturn: failed to mark integration token expired",
			"business_id", businessID, "platform", platform, "external_id", externalID, "error", err)
	}
}

// tokenExpiryExternalIDFields maps a platform to the tool-call argument that
// carries the integration's external_id. The agents accept these as the channel
// / community selector and resolve the same external_id from them; reusing the
// mapping here scopes a token-expiry flip to the integration the failing call
// targeted. Google uses several possible fields and is handled separately.
var tokenExpiryExternalIDFields = map[string]string{
	a2a.AgentTelegram: "channel_id",
	a2a.AgentVK:       "group_id",
}

// externalIDFromToolArgs returns the failing integration's external_id taken
// from the tool-call arguments, or "" when the platform has no identifier field
// or the LLM omitted it (in which case the caller falls back to a platform-wide
// flip).
func externalIDFromToolArgs(platform string, toolArgs map[string]interface{}) string {
	if platform == a2a.AgentGoogleBusiness {
		for _, field := range []string{"location_name", "external_id"} {
			if id, _ := toolArgs[field].(string); id != "" {
				return id
			}
		}
		name, _ := toolArgs["review_name"].(string)
		if location, _, ok := strings.Cut(name, "/reviews/"); ok && strings.HasPrefix(location, "accounts/") && strings.Contains(location, "/locations/") {
			return location
		}
	}
	field, ok := tokenExpiryExternalIDFields[platform]
	if !ok {
		return ""
	}
	id, _ := toolArgs[field].(string)
	return id
}

// recordPostsAndReviews walks the accumulated ToolCalls / ToolResults after
// the SSE stream ends and:
//   - creates Post records for each successful posting tool call
//   - upserts Review records for each successful *__get_reviews tool call
//
// broadcastGroupID is the turn's assistant message id, stamped onto every Post
// so the records fanned out by one turn (a cross-platform broadcast) stay one
// group in history. Callers on the pause/resume paths of the SAME turn pass
// the SAME id, so a sequential HITL fan-out — recorded across several
// invocations — still lands in one group, while posts of different turns never
// share it.
func (t *Turn) recordPostsAndReviews(
	ctx context.Context,
	businessID string,
	broadcastGroupID string,
	toolCalls []domain.ToolCall,
	toolResults []domain.ToolResult,
) {
	if len(toolResults) == 0 {
		return
	}
	toolCallByID := make(map[string]domain.ToolCall, len(toolCalls))
	for _, tc := range toolCalls {
		toolCallByID[tc.ID] = tc
	}

	if t.deps.Posts != nil {
		t.reconcilePostMutations(ctx, businessID, toolResults, toolCallByID)
		for _, tr := range toolResults {
			tc, ok := toolCallByID[tr.ToolCallID]
			if !ok {
				continue
			}
			if date, scheduled := tc.Arguments["scheduled_at"].(string); scheduled && date != "" && tr.IsError && (tc.Name == tools.TelegramSendChannelPost || tc.Name == tools.TelegramSendChannelPhoto) {
				// The queue API owns schedule records; the existing task retains this failed attempt.
				continue
			}
			if owned, _ := tr.Content["api_owned_schedule"].(bool); owned && !tr.IsError {
				recordID, _ := tr.Content["post_record_id"].(string)
				recorded, err := t.deps.Posts.GetByID(ctx, recordID)
				externalID, _ := tr.Content["external_id"].(string)
				if err == nil && recorded != nil && externalID != "" && recorded.ID == recordID && recorded.BusinessID == businessID && recorded.BroadcastGroupID == broadcastGroupID && recorded.PlatformResults[a2a.AgentTelegram].ExternalID == externalID {
					continue
				}
				slog.WarnContext(ctx, "chatturn: scheduled receipt could not be verified", "post_id", recordID, "error", err)
				tr.IsError = true
				tr.Content = map[string]interface{}{"error": "scheduled post receipt could not be verified"}
			}
			info, isPost := postingTools[tc.Name]
			if !isPost {
				continue
			}

			content, _ := tc.Arguments[info.contentField].(string)
			var mediaURLs []string
			if info.mediaField != "" {
				if u, ok := tc.Arguments[info.mediaField].(string); ok && u != "" {
					mediaURLs = []string{u}
				}
			}

			status := postStatusPublished
			var publishedAt, scheduledAt *time.Time
			if info.scheduled {
				scheduledAt = parseScheduleTime(tc.Arguments[info.scheduleField])
			}
			switch {
			case tr.IsError:
				status = taskStatusError
			case info.scheduled:
				status = "scheduled"
			default:
				now := time.Now()
				publishedAt = &now
			}
			platformResult := domain.PlatformResult{Status: status}
			platformResult.ExternalID, _ = tr.Content["external_id"].(string)
			if tr.IsError && tr.Code != "" && tr.Code != "transient" {
				platformResult.ExternalID = t.failedPostTarget(ctx, businessID, info.platform, tc.Arguments)
			}
			if tr.IsError {
				if errMsg, ok := tr.Content["error"].(string); ok {
					platformResult.Error = errMsg
				}
			} else {
				platformResult.URL = resultURL(tr.Content)
				platformResult.PostID = resultPostID(tr.Content)
			}

			post := &domain.Post{
				BusinessID: businessID,
				Content:    content,
				MediaURLs:  mediaURLs,
				PlatformResults: map[string]domain.PlatformResult{
					info.platform: platformResult,
				},
				Status:           status,
				ScheduledAt:      scheduledAt,
				PublishedAt:      publishedAt,
				BroadcastGroupID: broadcastGroupID,
			}
			if err := t.deps.Posts.Create(ctx, post); err != nil {
				slog.ErrorContext(ctx, "chatturn: failed to create post record", "tool", tc.Name, "error", err)
			} else if status == postStatusPublished && t.valueTelemetry != nil {
				if bizID, err := uuid.Parse(businessID); err == nil {
					t.valueTelemetry.RecordValue(ctx, valuetelemetry.Event{
						Action: valuetelemetry.PostPublished, SourceID: businessID + ":" + broadcastGroupID + ":" + tc.ID,
						BusinessID: bizID, Platform: info.platform, Kind: "post",
					})
				}
			}
			metrics.IncPostsPublished(info.platform, status)
		}
	}

	if t.deps.Reviews != nil {
		t.reconcileReviewReplies(ctx, businessID, toolResults, toolCallByID)
		for _, tr := range toolResults {
			tc, ok := toolCallByID[tr.ToolCallID]
			if !ok {
				continue
			}
			if !strings.HasSuffix(tc.Name, "__get_reviews") {
				continue
			}
			platform := tc.Name[:len(tc.Name)-len("__get_reviews")]

			if tr.IsError {
				metrics.IncReviewsReplied(platform, domain.ReviewReplyStatusError)
				continue
			}

			reviewsRaw, ok := tr.Content["reviews"]
			if !ok {
				continue
			}
			reviewsList, ok := reviewsRaw.([]interface{})
			if !ok {
				continue
			}
			for _, r := range reviewsList {
				m, ok := r.(map[string]interface{})
				if !ok {
					continue
				}
				review := reviewFromToolResult(m, businessID, platform)
				if review.ExternalID == "" {
					continue
				}
				if err := t.deps.Reviews.Upsert(ctx, review); err != nil {
					slog.ErrorContext(ctx, "chatturn: failed to upsert review", "tool", tc.Name, "error", err)
					metrics.IncReviewsReplied(platform, domain.ReviewReplyStatusError)
					continue
				}
				metrics.IncReviewsReplied(platform, review.ReplyStatus)
			}
		}
	}
}

// reviewFromToolResult converts a raw review map from a *__get_reviews tool
// result into a domain.Review ready to be upserted.
func reviewFromToolResult(m map[string]interface{}, businessID, platform string) *domain.Review {
	externalID, _ := m["id"].(string)
	author, _ := m["author"].(string)
	text, _ := m["text"].(string)
	reply, _ := m["reply"].(string)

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
		if published, known := platformsync.YandexReviewPublishedAt(m, time.Now()); known {
			review.PlatformMeta[platformsync.YandexReviewPublishedAtKey] = published.Format(time.RFC3339)
			review.CreatedAt = published
		}
	}
	return review
}

// replyReviewExternalID extracts, from a successful reply tool's arguments, the
// external_id of the review that was answered — the same natural-key component
// the get_reviews reconciliation stores. Returns "" when the platform has no
// reply tool here or the identifying argument is absent, in which case the
// caller skips reconciliation (a later get_reviews sync still self-heals).
//
//   - Yandex.Business / Google Business: the review id is carried verbatim
//     (review_id / review_name) and equals the stored external_id.
//   - VK: the comment is addressed by post_id + comment_id; external_id is the
//     composite "{post_id}_{comment_id}" reviewFromMap builds on ingest.
//   - Telegram: the message is addressed by chat_id + message_id; external_id is
//     the composite "{chat_id}_{message_id}" the agent emits as the review id.
func replyReviewExternalID(toolName string, args map[string]interface{}) string {
	switch toolName {
	case tools.YandexBusinessReplyReview:
		id, _ := args["review_id"].(string)
		return id
	case tools.GoogleBusinessReplyReview:
		id, _ := args["review_name"].(string)
		return id
	case tools.VKReplyComment:
		postID, okPost := argInt(args, "post_id")
		commentID, okComment := argInt(args, "comment_id")
		if !okPost || !okComment {
			return ""
		}
		return strconv.FormatInt(postID, 10) + "_" + strconv.FormatInt(commentID, 10)
	case tools.TelegramReplyToComment:
		chatID, okChat := argInt(args, "chat_id")
		messageID, okMessage := argInt(args, "message_id")
		if !okChat || !okMessage {
			return ""
		}
		return strconv.FormatInt(chatID, 10) + "_" + strconv.FormatInt(messageID, 10)
	}
	return ""
}

// replyReviewPlatform maps each reply tool to the platform whose stored reviews
// it answers. A reply tool not listed here is skipped by the reconciler.
var replyReviewPlatform = map[string]string{
	tools.YandexBusinessReplyReview: a2a.AgentYandexBusiness,
	tools.GoogleBusinessReplyReview: a2a.AgentGoogleBusiness,
	tools.VKReplyComment:            a2a.AgentVK,
	tools.TelegramReplyToComment:    a2a.AgentTelegram,
}

// argInt reads an integer-coerced tool argument, tolerating the JSON-roundtripped
// float64 the orchestrator forwards as well as native int / string shapes.
func argInt(args map[string]interface{}, key string) (int64, bool) {
	switch v := args[key].(type) {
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

// reconcileReviewReplies flips the stored review's reply_status to "replied"
// after a SUCCESSFUL LLM-dispatched *__reply_review / reply-comment tool. Without
// this the chat path posts a public reply but leaves the Mongo review "pending",
// so the manual /reviews/{id}/reply guard does not fire and an operator can
// double-post a second public reply before the next get_reviews sync (up to the
// syncer window) heals it. Best-effort: an unresolvable review or a write error
// is logged and never fails the turn.
func (t *Turn) reconcileReviewReplies(
	ctx context.Context,
	businessID string,
	toolResults []domain.ToolResult,
	toolCallByID map[string]domain.ToolCall,
) {
	for _, tr := range toolResults {
		if tr.IsError {
			continue
		}
		tc, ok := toolCallByID[tr.ToolCallID]
		if !ok {
			continue
		}
		platform, isReply := replyReviewPlatform[tc.Name]
		if !isReply {
			continue
		}
		externalID := replyReviewExternalID(tc.Name, tc.Arguments)
		if externalID == "" {
			continue
		}
		replyText, _ := tc.Arguments["text"].(string)

		review, err := t.deps.Reviews.GetByExternalID(ctx, businessID, platform, externalID)
		if err != nil {
			slog.WarnContext(ctx, "chatturn: cannot reconcile chat reply, review not resolved",
				"tool", tc.Name, "platform", platform, "external_id", externalID, "error", err)
			continue
		}
		if err := t.deps.Reviews.UpdateReplyDispatched(ctx, review.ID, replyText, domain.ReviewReplyStatusReplied, tc.ApprovalID); err != nil {
			slog.WarnContext(ctx, "chatturn: failed to reconcile chat reply into review",
				"tool", tc.Name, "review_id", review.ID, "error", err)
			continue
		}
		if t.valueTelemetry != nil {
			if bizID, err := uuid.Parse(businessID); err == nil {
				t.valueTelemetry.RecordValue(ctx, valuetelemetry.Event{
					Action: valuetelemetry.ReviewReplied, SourceID: businessID + ":" + review.ID,
					BusinessID: bizID, Platform: platform, Kind: "review_reply",
				})
			}
		}
	}
}

// rpaMutationTools maps each RPA (Playwright) write tool to the audit action it
// records. Reads (get_info / get_reviews / list_companies) are absent: only
// mutations of the third-party public listing are audited.
var rpaMutationTools = map[string]string{
	tools.YandexBusinessReplyReview: audit.ActionRPAReviewReplied,
	tools.YandexBusinessCreatePost:  audit.ActionRPAPostPublished,
	tools.YandexBusinessUploadPhoto: audit.ActionRPAPhotoUploaded,
	tools.YandexBusinessUpdateInfo:  audit.ActionRPAInfoUpdated,
	tools.YandexBusinessUpdateHours: audit.ActionRPAHoursUpdated,
}

// auditRPAMutations writes one audit row per successful RPA mutation in the
// turn, attributing the change to the business and (when resolvable) the actor.
// RPA writes land on a third-party public listing via the owner's session, so
// the trail is what makes "who changed what, when" answerable for incident
// investigation and 152-FZ minimization evidence. No-op without an Audit
// logger. Errors are skipped — only landed writes are recorded.
func (t *Turn) auditRPAMutations(ctx context.Context, businessID, actorUserID string, toolCalls []domain.ToolCall, toolResults []domain.ToolResult) {
	if t.deps.Audit == nil || len(toolResults) == 0 {
		return
	}
	bizID, err := uuid.Parse(businessID)
	if err != nil {
		return
	}
	var actor *uuid.UUID
	if a, perr := uuid.Parse(actorUserID); perr == nil {
		actor = &a
	}

	callByID := make(map[string]domain.ToolCall, len(toolCalls))
	for _, tc := range toolCalls {
		callByID[tc.ID] = tc
	}
	for _, tr := range toolResults {
		if tr.IsError {
			continue
		}
		tc, ok := callByID[tr.ToolCallID]
		if !ok {
			continue
		}
		action, isMutation := rpaMutationTools[tc.Name]
		if !isMutation {
			continue
		}
		audit.LogRPAMutation(ctx, t.deps.Audit, action, bizID, actor,
			tc.Name, a2a.AgentYandexBusiness, rpaTargetID(tc.Name, tc.Arguments))
	}
}

// rpaTargetID extracts a non-PII external identifier of the mutated object from
// the tool arguments. Only the review-reply tool carries one (review_id); the
// other mutations target the listing as a whole and have no per-object id in
// args. Never returns review text, photo URLs, hours, or author data.
func rpaTargetID(toolName string, args map[string]interface{}) string {
	if toolName == tools.YandexBusinessReplyReview {
		if id, ok := args["review_id"].(string); ok {
			return id
		}
	}
	return ""
}

// platformMutation binds a direct-API (non-RPA) write tool to the audit action
// it records and the platform whose listing it mutates.
type platformMutation struct {
	action   string
	platform string
}

// platformMutationTools maps each direct-API write tool the agents expose to its
// audit action. Posts, owner DMs, and public review/comment replies dispatched
// through the chat turn land real changes on Telegram/VK (and Google Business)
// via the owner's token, so the trail is what makes "who changed what, when"
// answerable for incident investigation and 152-FZ minimization evidence. This
// is the direct-API counterpart to rpaMutationTools (which audits the
// Yandex.Business RPA path). Reads (get_reviews / get_comments / get_info) are
// absent: only mutations are audited.
var platformMutationTools = map[string]platformMutation{
	tools.TelegramSendChannelPost:   {audit.ActionPlatformPostPublished, a2a.AgentTelegram},
	tools.TelegramSendChannelPhoto:  {audit.ActionPlatformPostPublished, a2a.AgentTelegram},
	tools.TelegramSendNotification:  {audit.ActionPlatformDMSent, a2a.AgentTelegram},
	tools.TelegramReplyToComment:    {audit.ActionPlatformReviewReplied, a2a.AgentTelegram},
	tools.VKPublishPost:             {audit.ActionPlatformPostPublished, a2a.AgentVK},
	tools.VKPostPhoto:               {audit.ActionPlatformPostPublished, a2a.AgentVK},
	tools.VKSchedulePost:            {audit.ActionPlatformPostPublished, a2a.AgentVK},
	tools.VKReplyComment:            {audit.ActionPlatformReviewReplied, a2a.AgentVK},
	tools.GoogleBusinessReplyReview: {audit.ActionPlatformReviewReplied, a2a.AgentGoogleBusiness},
}

// auditPlatformMutations writes one audit row per successful direct-API platform
// mutation in the turn, attributing the change to the business and (when
// resolvable) the actor. Mirrors auditRPAMutations for the Telegram/VK/Google
// direct-API tools. No-op without an Audit logger. Errors are skipped — only
// landed writes are recorded.
func (t *Turn) auditPlatformMutations(ctx context.Context, businessID, actorUserID string, toolCalls []domain.ToolCall, toolResults []domain.ToolResult) {
	if t.deps.Audit == nil || len(toolResults) == 0 {
		return
	}
	bizID, err := uuid.Parse(businessID)
	if err != nil {
		return
	}
	var actor *uuid.UUID
	if a, perr := uuid.Parse(actorUserID); perr == nil {
		actor = &a
	}

	callByID := make(map[string]domain.ToolCall, len(toolCalls))
	for _, tc := range toolCalls {
		callByID[tc.ID] = tc
	}
	for _, tr := range toolResults {
		if tr.IsError {
			continue
		}
		tc, ok := callByID[tr.ToolCallID]
		if !ok {
			continue
		}
		mut, isMutation := platformMutationTools[tc.Name]
		if !isMutation {
			continue
		}
		audit.LogPlatformMutation(ctx, t.deps.Audit, mut.action, bizID, actor,
			tc.Name, mut.platform, platformMutationTarget(tc.Name, tc.Arguments, tr.Content))
	}
}

// platformMutationTarget extracts a non-PII external identifier of the mutated
// object: the answered review's external_id for a reply tool, else the created
// post/message id from the tool result. Returns "" when neither is present.
// Never returns post text, DM body, or author data.
func platformMutationTarget(toolName string, args, content map[string]interface{}) string {
	if _, isReply := replyReviewPlatform[toolName]; isReply {
		return replyReviewExternalID(toolName, args)
	}
	return resultPostID(content)
}
