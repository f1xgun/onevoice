// Package platform pushes business info updates to connected third-party
// platforms (Telegram, VK, Yandex.Business). The Syncer orchestrates dispatch
// across capability-segregated interfaces so each platform implements only the
// capabilities it supports — no no-op stub methods.
package platform

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/tools"
	"github.com/f1xgun/onevoice/services/api/internal/taskhub"
)

// Reason values passed to GetDecryptedToken from the platform syncers, recorded
// on the token-decrypt audit row for forensic correlation.
const (
	reasonTelegramSyncChats       = "telegram_sync_chats"
	reasonTelegramSyncChannelMeta = "telegram_sync_channel_meta"
	reasonTelegramSyncUsers       = "telegram_sync_users"
	reasonVKSyncGroups            = "vk_sync_groups"
	reasonTelegramReconcile       = "telegram_reconcile_read"
	reasonVKReconcile             = "vk_reconcile_read"
)

// Capability-segregated platform sync interfaces. Each platform implements
// only the capabilities it supports; SyncBusiness performs a type-assertion
// dispatch per capability so absence of an interface means "platform doesn't
// support this", with no no-op methods required.
type (
	// TitleSyncer pushes the business name to the platform's title field.
	TitleSyncer interface {
		SyncTitle(ctx context.Context, b *domain.Business, integ domain.Integration) error
	}

	// DescriptionSyncer pushes the business description (with formatting).
	DescriptionSyncer interface {
		SyncDescription(ctx context.Context, b *domain.Business, integ domain.Integration) error
	}

	// PhotoSyncer pushes the business logo to the platform's profile photo.
	PhotoSyncer interface {
		SyncPhoto(ctx context.Context, b *domain.Business, integ domain.Integration) error
	}

	// ScheduleSyncer pushes opening-hours / schedule data.
	ScheduleSyncer interface {
		SyncSchedule(ctx context.Context, b *domain.Business, integ domain.Integration) error
	}

	// InfoSyncer is for batched-update platforms (e.g. VK groups.edit) where
	// description + phone + website ship in a single API call. Do NOT split
	// a batched mutation into per-capability calls.
	InfoSyncer interface {
		SyncInfo(ctx context.Context, b *domain.Business, integ domain.Integration) error
	}

	// RemoteFetcher reads the current live profile of a connected channel so the
	// reconciler can compare it against what OneVoice pushed. It is the READ dual
	// of the write-side sync capabilities — the direct-API platforms (Telegram,
	// VK) implement it; Yandex.Business is fetched by the reconciler via a NATS
	// tool dispatch instead because the RPA agent owns the browser session.
	RemoteFetcher interface {
		FetchRemote(ctx context.Context, b *domain.Business, integ domain.Integration) (RemoteSnapshot, error)
	}
)

// Synced-field keys. The stored side (SyncedSnapshot) and every remote side
// (RemoteFetcher / the Yandex dispatch) MUST use these exact keys so the diff
// compares like-for-like. Only the fields OneVoice actually writes to a platform
// appear here — the reconciler never flags a field it does not push.
const (
	FieldTitle       = "title"
	FieldDescription = "description"
	FieldWebsite     = "website"
	FieldPhone       = "phone"
	FieldSchedule    = "schedule"
)

// RemoteSnapshot is one platform's live profile as read back for reconciliation.
// Fields holds the synced-field values keyed by the Field* constants. Err is a
// non-empty, already-redacted platform/API error string when the platform
// returned an error envelope (as opposed to a transport error, which the fetch
// method returns as a Go error). A snapshot with a non-empty Err is "unknown"
// and MUST never be treated as drift.
type RemoteSnapshot struct {
	Fields map[string]string
	Err    string
}

// SyncedSnapshot builds the STORED side of the reconciliation comparison for a
// platform, using the SAME formatters the write path uses (renderBusiness
// Description with its per-business template override and 255-rune truncation,
// scheduleToYandexJSON). Building the stored side through the writer's formatter
// is the core false-positive guard: a value OneVoice just pushed reads back
// identical, so it never surfaces as drift. The returned map is keyed by the
// Field* constants and contains only the fields the platform's writer actually
// pushes.
func SyncedSnapshot(b *domain.Business, platformID string) map[string]string {
	switch platformID {
	case a2a.AgentTelegram:
		return map[string]string{
			FieldTitle:       b.Name,
			FieldDescription: renderBusinessDescription(b, maxTelegramDescription),
		}
	case a2a.AgentVK:
		out := map[string]string{
			FieldTitle:       b.Name,
			FieldDescription: b.Description,
		}
		if b.Website != nil {
			out[FieldWebsite] = *b.Website
		} else {
			out[FieldWebsite] = ""
		}
		return out
	case a2a.AgentYandexBusiness:
		return map[string]string{
			FieldSchedule: scheduleToYandexJSON(b.Settings),
		}
	default:
		return map[string]string{}
	}
}

// integrationProvider fetches integration data for a business.
type integrationProvider interface {
	ListByBusinessID(ctx context.Context, businessID uuid.UUID) ([]domain.Integration, error)
	GetDecryptedToken(ctx context.Context, businessID uuid.UUID, platform, externalID, reason string) (accessToken string, err error)
}

// taskRecorder creates AgentTask records for sync operations.
type taskRecorder interface {
	Create(ctx context.Context, task *domain.AgentTask) error
	Update(ctx context.Context, task *domain.AgentTask) error
}
type verificationQueue interface {
	Enqueue(businessID, taskID string, attempt int64) error
}

// TaskPublisher dispatches an A2A ToolRequest to a platform agent over NATS
// (or any equivalent transport in tests) and waits for the reply. Reply
// timeout is the responsibility of the implementation.
type TaskPublisher interface {
	RequestTool(ctx context.Context, subject string, req a2a.ToolRequest, timeout time.Duration) (*a2a.ToolResponse, error)
}

// capabilityDispatch describes a per-capability dispatch entry: the AgentTask
// type, its Russian display name + i18n key, an input-builder that may
// differ between the success and error branches (matching the verbatim
// shape of the prior switch-based dispatch), and the function that
// executes the call.
//
// displayName is the legacy RU literal kept on AgentTask.DisplayName for
// backwards compatibility (consumers that haven't migrated to the key
// fall back to the literal). displayNameKey is the
// `agentTasks.displayName.<key>` segment under which the frontend
// resolves the localized title via next-intl.
type capabilityDispatch struct {
	taskType       string
	displayName    string
	displayNameKey string
	input          func(err error) map[string]string
	fn             func(ctx context.Context, b *domain.Business, integ domain.Integration) error
}

// Syncer fans business updates out to every active platform integration via
// per-capability dispatch.
type Syncer struct {
	integrations integrationProvider
	tasks        taskRecorder
	hub          *taskhub.Hub   // optional; may be nil
	perPlatform  map[string]any // platform identifier → capability-implementing impl
	verification verificationQueue
}

// NewSyncer wires the Syncer with required collaborators. integrations and
// tasks are required (panic on nil to fail fast at startup); hub is optional.
// perPlatform may be empty (the dispatch loop simply finds no implementations
// and exits cleanly).
func NewSyncer(integrations integrationProvider, tasks taskRecorder, hub *taskhub.Hub, perPlatform map[string]any, verification ...verificationQueue) *Syncer {
	if integrations == nil {
		panic("platform.NewSyncer: integrations cannot be nil")
	}
	if tasks == nil {
		panic("platform.NewSyncer: tasks cannot be nil")
	}
	if perPlatform == nil {
		perPlatform = map[string]any{}
	}
	s := &Syncer{
		integrations: integrations,
		tasks:        tasks,
		hub:          hub,
		perPlatform:  perPlatform,
	}
	if len(verification) > 0 {
		s.verification = verification[0]
	}
	return s
}

// SyncBusiness pushes the updated business info to all active connected
// platforms. Designed to run in a goroutine (fire-and-forget); errors are
// only logged. Each capability runs independently — a failure in one does
// not skip the others.
func (s *Syncer) SyncBusiness(business *domain.Business) {
	s.SyncBusinessContext(context.Background(), business)
}

// SyncBusinessContext runs the fan-out under a lifecycle-owned context. Each
// platform operation applies its own bound (including Yandex's 90 seconds).
func (s *Syncer) SyncBusinessContext(ctx context.Context, business *domain.Business) {
	if err := s.ExecuteBusinessSync(ctx, business); err != nil {
		slog.ErrorContext(ctx, "platform sync failed", "business_id", business.ID, "error", err)
	}
}

func (s *Syncer) ExecuteBusinessSync(ctx context.Context, business *domain.Business) error {
	return s.forActiveIntegrations(ctx, business.ID, func(integ domain.Integration, impl any) {
		s.dispatchCapabilities(ctx, business, integ, impl)
	})
}

// Capability failures are recorded on their AgentTasks. Retrying the whole
// fan-out for one revoked token would duplicate every other platform's work.
func (s *Syncer) forActiveIntegrations(ctx context.Context, id uuid.UUID, dispatch func(domain.Integration, any)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	integrations, err := s.integrations.ListByBusinessID(ctx, id)
	if err != nil {
		return fmt.Errorf("list integrations: %w", err)
	}
	for _, integ := range integrations {
		if err := ctx.Err(); err != nil {
			return err
		}
		if impl, ok := s.perPlatform[integ.Platform]; ok && integ.Status == domain.IntegrationStatusActive {
			dispatch(integ, impl)
		}
	}
	return ctx.Err()
}

// dispatchCapabilities runs each capability the platform impl supports. The
// per-capability AgentTask records (start time, status, input fields) are
// preserved verbatim from the prior switch-based dispatch — same display
// names, same task types, same input shapes.
func (s *Syncer) dispatchCapabilities(ctx context.Context, b *domain.Business, integ domain.Integration, platImpl any) {
	if t, ok := platImpl.(TitleSyncer); ok {
		s.runWithTask(ctx, b, integ, capabilityDispatch{
			taskType:       "sync_title",
			displayName:    "Синхронизация названия",
			displayNameKey: "sync.business_name",
			input: func(err error) map[string]string {
				if err != nil {
					return map[string]string{"channel_id": integ.ExternalID}
				}
				return map[string]string{"channel_id": integ.ExternalID, "name": b.Name}
			},
			fn: t.SyncTitle,
		})
	}
	if d, ok := platImpl.(DescriptionSyncer); ok {
		s.runWithTask(ctx, b, integ, capabilityDispatch{
			taskType:       "sync_description",
			displayName:    "Синхронизация описания",
			displayNameKey: "sync.business_description",
			input: func(error) map[string]string {
				return map[string]string{"channel_id": integ.ExternalID, "description": renderBusinessDescription(b, maxTelegramDescription)}
			},
			fn: d.SyncDescription,
		})
	}
	if p, ok := platImpl.(PhotoSyncer); ok && b.LogoURL != "" {
		s.runWithTask(ctx, b, integ, capabilityDispatch{
			taskType:       "sync_photo",
			displayName:    "Синхронизация фото",
			displayNameKey: "sync.photo",
			input:          func(error) map[string]string { return map[string]string{"channel_id": integ.ExternalID} },
			fn:             p.SyncPhoto,
		})
	}
	if i, ok := platImpl.(InfoSyncer); ok {
		input := vkInfoInput(b, integ)
		s.runWithTask(ctx, b, integ, capabilityDispatch{
			taskType:       "sync_info",
			displayName:    "Синхронизация данных",
			displayNameKey: "sync.data",
			input:          func(error) map[string]string { return input },
			fn:             i.SyncInfo,
		})
	}
	if schedule, ok := platImpl.(ScheduleSyncer); ok {
		s.dispatchSchedule(ctx, b, integ, schedule)
	}
}

// SyncScheduleContext repairs only supported weekly hours, without other profile fields.
func (s *Syncer) SyncScheduleContext(ctx context.Context, business *domain.Business) {
	if err := s.ExecuteScheduleSync(ctx, business); err != nil {
		slog.ErrorContext(ctx, "schedule sync failed", "business_id", business.ID, "error", err)
	}
}

func (s *Syncer) ExecuteScheduleSync(ctx context.Context, business *domain.Business) error {
	return s.forActiveIntegrations(ctx, business.ID, func(integ domain.Integration, impl any) {
		if schedule, ok := impl.(ScheduleSyncer); ok {
			s.dispatchSchedule(ctx, business, integ, schedule)
		}
	})
}

func (s *Syncer) dispatchSchedule(ctx context.Context, b *domain.Business, integ domain.Integration, schedule ScheduleSyncer) {
	hours := scheduleToYandexJSON(b.Settings)
	if hours == "" {
		return
	}
	input := map[string]string{"permalink": integ.ExternalID, "hours": hours}
	s.runWithTask(ctx, b, integ, capabilityDispatch{taskType: "sync_hours", displayName: "Синхронизация часов работы", displayNameKey: "sync.hours", input: func(error) map[string]string { return input }, fn: schedule.SyncSchedule})
}

// runWithTask wraps a capability invocation with start time, error capture,
// AgentTask creation, and taskhub publish. Lifted from the prior recordTask
// helper — preserves the existing AgentTask shape verbatim.
func (s *Syncer) runWithTask(ctx context.Context, b *domain.Business, integ domain.Integration, dispatch capabilityDispatch) {
	if ctx.Err() != nil {
		return
	}
	started := time.Now()
	input := dispatch.input(nil)
	expected, target, verificationStatus := VerificationIntent(integ.Platform, dispatch.taskType, input)
	task := &domain.AgentTask{BusinessID: b.ID.String(), Type: dispatch.taskType, DisplayName: dispatch.displayName, DisplayNameKey: dispatch.displayNameKey, Status: "running", Platform: integ.Platform, Input: input, StartedAt: &started, VerificationExpected: expected, VerificationTarget: target}
	if verificationStatus != domain.VerificationPending {
		task.VerificationStatus = verificationStatus
	}
	if verificationStatus == domain.VerificationPending {
		task.VerificationAttempt = 1
	}
	if err := s.tasks.Create(ctx, task); err != nil {
		slog.ErrorContext(ctx, "platform sync: failed to record running task", "error", err)
		return
	}
	if s.hub != nil {
		s.hub.Publish(b.ID.String(), taskhub.Event{Kind: taskhub.KindCreated, Task: *task})
	}
	err := dispatch.fn(ctx, b, integ)
	status := "done"
	errMsg := ""
	if err != nil {
		status = "error"
		errMsg = err.Error()
	}
	task.Status, task.Error = status, errMsg
	now := time.Now()
	task.CompletedAt = &now
	if err == nil {
		task.VerificationStatus = verificationStatus
		task.VerificationUpdatedAt = &now
	} else {
		task.VerificationStatus = ""
	}
	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer persistCancel()
	if updateErr := s.tasks.Update(persistCtx, task); updateErr != nil {
		slog.ErrorContext(ctx, "platform sync: failed to update task", "task_id", task.ID, "error", updateErr)
		return
	}
	if s.hub != nil {
		s.hub.Publish(b.ID.String(), taskhub.Event{Kind: taskhub.KindUpdated, Task: *task})
	}
	if err == nil && task.VerificationStatus == domain.VerificationPending && s.verification != nil {
		if enqueueErr := s.verification.Enqueue(task.BusinessID, task.ID, task.VerificationAttempt); enqueueErr != nil {
			slog.WarnContext(ctx, "platform sync: verification queue full", "task_id", task.ID)
		}
	}
}

// VerificationIntent captures the fields to read back after a sync or a tool retry.
// Keep nonempty VK phones even though the remote API cannot read them back.
func VerificationIntent(platformID, taskType string, input interface{}) (expected map[string]string, target, status string) {
	var str func(string) (string, bool)
	switch args := input.(type) {
	case map[string]string:
		// Full syncs historically send zero values for missing required fields.
		// Website is optional, and a blank phone is filtered below.
		str = func(key string) (string, bool) {
			value, ok := args[key]
			return value, ok || (strings.HasPrefix(taskType, "sync_") && key != "website")
		}
	case map[string]interface{}:
		str = func(key string) (string, bool) { value, ok := args[key].(string); return value, ok }
	case nil:
		return nil, "", domain.VerificationUnsupported
	default:
		return nil, "", domain.VerificationUnverifiable
	}
	switch platformID + "__" + taskType {
	case "telegram__sync_title":
		target, ok1 := str("channel_id")
		value, ok2 := str("name")
		if ok1 && ok2 {
			return map[string]string{FieldTitle: value}, target, domain.VerificationPending
		}
	case "telegram__sync_description":
		target, ok1 := str("channel_id")
		value, ok2 := str("description")
		if ok1 && ok2 {
			return map[string]string{FieldDescription: value}, target, domain.VerificationPending
		}
	case tools.VKUpdateGroupInfo, "vk__sync_info":
		target, ok := str("group_id")
		if !ok {
			break
		}
		expected := map[string]string{}
		for key, field := range map[string]string{"title": FieldTitle, "description": FieldDescription, "website": FieldWebsite} {
			if value, found := str(key); found {
				expected[field] = value
			}
		}
		if phone, found := str("phone"); found && phone != "" {
			expected[FieldPhone] = phone
		}
		if len(expected) > 0 {
			return expected, target, domain.VerificationPending
		}
	case tools.YandexBusinessUpdateHours, "yandex_business__sync_hours":
		target, ok1 := str("permalink")
		hours, ok2 := str("hours")
		if ok1 && ok2 {
			return map[string]string{FieldSchedule: hours}, target, domain.VerificationPending
		}
	}
	return nil, "", domain.VerificationUnsupported
}

// vkInfoInput builds the AgentTask input map for VK groups.edit. Kept here
// (not inside vk_syncer.go) because the dispatcher must populate the input
// before invoking the capability — same shape the previous switch wrote to
// recordTask.
func vkInfoInput(b *domain.Business, integ domain.Integration) map[string]string {
	input := map[string]string{
		"group_id":    integ.ExternalID,
		"title":       b.Name,
		"description": b.Description,
		"phone":       b.Phone,
	}
	if b.Website != nil {
		input["website"] = *b.Website
	}
	return input
}
