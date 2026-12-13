package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/authz"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/services/api/internal/storage"
)

const (
	postStatusScheduled   = "scheduled"
	postStatusCanceled    = "canceled"
	scheduledBatchSize    = 10
	stalePostClaimAge     = 5 * time.Minute
	unavailableChannel    = "original connected Telegram channel is unavailable"
	postStatusUncertain   = "uncertain"
	postOutcomeTransient  = "transient"
	postIntegrationActive = "active"
)

// WithPostScheduling attaches business-scoped integration validation.
func WithPostScheduling(svc PostService, integrations domain.IntegrationRepository) PostService {
	if s, ok := svc.(*postService); ok {
		s.integrations = integrations
	}
	return svc
}

// WithPostAttachmentStorage restricts scheduled photos to the business's uploads.
func WithPostAttachmentStorage(svc PostService, store storage.Uploader) PostService {
	if s, ok := svc.(*postService); ok {
		s.attachmentStorage = store
	}
	return svc
}

// Schedule records explicit authenticated intent; it never publishes immediately.
func (s *postService) Schedule(ctx context.Context, businessID uuid.UUID, externalID, content string, mediaURLs []string, at time.Time) (*domain.Post, error) {
	bc, ok := authz.BusinessContextFromCtx(ctx)
	if !ok || bc.BusinessID != businessID || !authz.Can(ctx, authz.PermContentCreate) {
		return nil, domain.ErrForbidden
	}
	return s.createSchedule(ctx, businessID, externalID, content, mediaURLs, at, "", "")
}

func (s *postService) createSchedule(ctx context.Context, businessID uuid.UUID, externalID, content string, mediaURLs []string, at time.Time, id, group string) (*domain.Post, error) {
	if id != "" {
		existing, err := s.repo.GetByID(ctx, id)
		if err == nil {
			if existing.BusinessID != businessID.String() {
				return nil, domain.ErrForbidden
			}
			return existing, nil
		}
		if !errors.Is(err, domain.ErrPostNotFound) {
			return nil, fmt.Errorf("lookup approved schedule: %w", err)
		}
	}
	if !at.After(time.Now()) || (strings.TrimSpace(content) == "" && len(mediaURLs) == 0) || len(mediaURLs) > 1 {
		return nil, fmt.Errorf("%w: choose a future time and text or one photo", domain.ErrPostConflict)
	}
	if s.attachmentStorage != nil {
		for _, url := range mediaURLs {
			if _, err := storage.OwnedMediaExtension(s.attachmentStorage, businessID, url); err != nil {
				return nil, domain.ErrForbidden
			}
		}
	}
	if s.integrations == nil || s.dispatch == nil {
		return nil, fmt.Errorf("%w: scheduling is unavailable", domain.ErrPostConflict)
	}
	integration, err := s.integrations.GetByBusinessPlatformExternal(ctx, businessID, a2a.AgentTelegram, externalID)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", domain.ErrPostConflict, unavailableChannel)
	}
	if !activeScheduledChannel(integration, businessID, externalID) {
		return nil, domain.ErrForbidden
	}
	at = at.UTC()
	post := &domain.Post{ID: id, BroadcastGroupID: group, BusinessID: businessID.String(), Content: content, MediaURLs: mediaURLs, ScheduledAt: &at, Status: postStatusScheduled, PlatformResults: map[string]domain.PlatformResult{a2a.AgentTelegram: {ExternalID: externalID, Status: postStatusScheduled}}}
	if err := s.repo.Create(ctx, post); err != nil {
		if id != "" {
			existing, lookupErr := s.repo.GetByID(ctx, id)
			if lookupErr == nil && existing.BusinessID == businessID.String() {
				return existing, nil
			}
		}
		return nil, fmt.Errorf("create scheduled post: %w", err)
	}
	return post, nil
}

// Reschedule changes a queued post only before a worker's atomic claim.
func (s *postService) Reschedule(ctx context.Context, businessID uuid.UUID, id string, at *time.Time, content *string) (*domain.Post, error) {
	bc, ok := authz.BusinessContextFromCtx(ctx)
	if !ok || bc.BusinessID != businessID || !authz.Can(ctx, authz.PermContentUpdate) {
		return nil, domain.ErrForbidden
	}
	if at != nil && !at.After(time.Now()) {
		return nil, fmt.Errorf("%w: scheduled time must be in the future", domain.ErrPostConflict)
	}
	post, err := s.GetByID(ctx, businessID, id)
	if err != nil {
		return nil, err
	}
	if post.Status != postStatusScheduled {
		return nil, fmt.Errorf("%w: only an unclaimed scheduled post can be rescheduled", domain.ErrPostConflict)
	}
	return s.updateScheduled(ctx, post, at, content, postStatusScheduled)
}

func (s *postService) updateScheduled(ctx context.Context, post *domain.Post, at *time.Time, content *string, status string) (*domain.Post, error) {
	if len(post.PlatformResults) != 1 || post.PlatformResults[a2a.AgentTelegram].ExternalID == "" {
		return nil, fmt.Errorf("%w: only OneVoice-held Telegram schedules can be changed", domain.ErrPostConflict)
	}
	if content != nil && strings.TrimSpace(*content) == "" && len(post.MediaURLs) == 0 {
		return nil, fmt.Errorf("%w: post content is required", domain.ErrPostConflict)
	}
	changed, err := s.repo.UpdateScheduled(ctx, post.BusinessID, post.ID, at, content, status)
	if err != nil {
		return nil, fmt.Errorf("update scheduled post: %w", err)
	}
	if !changed {
		return nil, domain.ErrPostConflict
	}
	if at != nil {
		utc := at.UTC()
		post.ScheduledAt = &utc
	}
	if content != nil {
		post.Content = *content
	}
	post.Status = status
	result := post.PlatformResults[a2a.AgentTelegram]
	result.Status = status
	post.PlatformResults[a2a.AgentTelegram] = result
	return post, nil
}

func activeScheduledChannel(channel *domain.Integration, id uuid.UUID, externalID string) bool {
	return channel != nil && channel.BusinessID == id && channel.Platform == a2a.AgentTelegram &&
		channel.ExternalID == externalID && channel.Status == postIntegrationActive
}

// A schedule can outlive the business or its original channel connection.
func (s *postService) checkScheduledTarget(ctx context.Context, business, externalID string) (status, message string) {
	id, err := uuid.Parse(business)
	if err != nil || id == uuid.Nil {
		return postStatusCanceled, "invalid scheduled business"
	}
	if s.business != nil {
		biz, lookupErr := s.business.GetByID(ctx, id)
		if errors.Is(lookupErr, domain.ErrBusinessNotFound) {
			return postStatusCanceled, "business no longer available"
		}
		if lookupErr != nil || biz == nil || biz.ID != id {
			return postStatusUncertain, "could not verify scheduled business"
		}
	}
	if s.integrations == nil {
		return postStatusUncertain, "could not verify Telegram connection"
	}
	channel, err := s.integrations.GetByBusinessPlatformExternal(ctx, id, a2a.AgentTelegram, externalID)
	if err != nil && !errors.Is(err, domain.ErrIntegrationNotFound) {
		return postStatusUncertain, "could not verify Telegram connection"
	}
	if err != nil || !activeScheduledChannel(channel, id, externalID) {
		return taskStatusError, unavailableChannel
	}
	return "", ""
}

// PublishDue claims each due record once. Interrupted sends are never requeued.
func (s *postService) PublishDue(ctx context.Context) (int, error) {
	cutoff := time.Now().UTC().Add(-stalePostClaimAge)
	if repo, ok := s.repo.(interface {
		SettleStaleManualOperations(context.Context, time.Time) (int64, error)
	}); ok {
		if _, err := repo.SettleStaleManualOperations(ctx, cutoff); err != nil {
			return 0, err
		}
	}
	if _, err := s.repo.RecoverStaleProcessing(ctx, cutoff); err != nil {
		return 0, fmt.Errorf("recover stale scheduled posts: %w", err)
	}
	if s.dispatch == nil {
		return 0, nil
	}
	published := 0
	for range scheduledBatchSize {
		if err := ctx.Err(); err != nil {
			return published, err
		}
		post, err := s.repo.ClaimDue(ctx, time.Now().UTC())
		if err != nil {
			return published, fmt.Errorf("claim due post: %w", err)
		}
		if post == nil {
			return published, nil
		}
		result := post.PlatformResults[a2a.AgentTelegram]
		post.Status, result.Error = s.checkScheduledTarget(ctx, post.BusinessID, result.ExternalID)
		if post.Status == "" {
			s.publishScheduled(ctx, post, &result)
			if post.Status == postStatusPublished {
				published++
			}
		}
		result.Status = post.Status
		post.PlatformResults[a2a.AgentTelegram] = result
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postDispatchTimeout)
		err = s.repo.CompleteOperation(saveCtx, post, post.OperationID)
		cancel()
		if err != nil {
			return published, fmt.Errorf("persist scheduled outcome: %w", err)
		}
	}
	return published, nil
}

func (s *postService) publishScheduled(ctx context.Context, post *domain.Post, result *domain.PlatformResult) {
	tool, args, err := postOperation(post, a2a.AgentTelegram, *result, postActionRetry, nil)
	var receipt a2a.ToolResponse
	if err == nil {
		receipt, err = dispatchToolWithApproval(ctx, s.dispatch, a2a.AgentTelegram, tool, args, post.BusinessID, post.OperationID, postDispatchTimeout)
	}
	post.Status = postStatusPublished
	if err == nil {
		if id := receipt.Result["message_id"]; id != nil {
			result.PostID = fmt.Sprint(id)
		}
		if result.PostID == "" {
			err = fmt.Errorf("telegram did not confirm a message ID")
		}
	}
	if err != nil {
		post.Status = taskStatusError
		if code := a2a.CodeOf(err); code == "" || code == postOutcomeTransient {
			post.Status = postStatusUncertain
		}
		result.Error = err.Error()
	} else {
		result.Error = ""
		if url, ok := receipt.Result["url"].(string); ok {
			result.URL = url
		}
		now := time.Now().UTC()
		post.PublishedAt = &now
	}
}
