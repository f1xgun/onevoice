package service

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/tools"
	"github.com/f1xgun/onevoice/services/api/internal/platform"
	"github.com/f1xgun/onevoice/services/api/internal/taskhub"
)

const verificationReadTimeout = 90 * time.Second
const verificationPendingStaleAfter = 2 * time.Minute
const verificationRunningStaleAfter = 5 * time.Minute
const verificationRecoveryInterval = time.Minute
const verificationMaxAttempts = 3

var (
	ErrVerificationBusy        = errors.New("task verification already queued or running")
	ErrVerificationUnavailable = errors.New("task verification unavailable")
	ErrVerificationQueueFull   = errors.New("task verification queue full")
)

type verificationJob struct {
	businessID, taskID string
	attempt            int64
}

// TaskVerification runs bounded readbacks. Start is called exactly once at
// process startup, so its fixed workers can be joined without WaitGroup races.
type TaskVerification struct {
	repo         domain.AgentTaskRepository
	businesses   domain.BusinessRepository
	integrations domain.IntegrationRepository
	readers      map[string]platform.RemoteFetcher
	nc           natsRequester
	hub          *taskhub.Hub
	jobs         chan verificationJob
	mu           sync.Mutex
	accepting    bool
}

func NewTaskVerification(repo domain.AgentTaskRepository, businesses domain.BusinessRepository, integrations domain.IntegrationRepository, readers map[string]platform.RemoteFetcher, nc natsRequester, hub *taskhub.Hub, queueSize int) *TaskVerification {
	if queueSize <= 0 {
		queueSize = 64
	}
	return &TaskVerification{repo: repo, businesses: businesses, integrations: integrations, readers: readers, nc: nc, hub: hub, jobs: make(chan verificationJob, queueSize)}
}

func (v *TaskVerification) Start(ctx context.Context, workers int, wg *sync.WaitGroup) {
	v.mu.Lock()
	v.accepting = true
	v.mu.Unlock()
	v.recoverAndEnqueue(ctx, time.Time{})
	if workers <= 0 {
		workers = 2
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); v.worker(ctx) }()
	}
	wg.Add(1)
	go func() { defer wg.Done(); v.maintain(ctx) }()
}

func (v *TaskVerification) Enqueue(businessID, taskID string, attempt int64) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.accepting {
		return ErrVerificationQueueFull
	}
	select {
	case v.jobs <- verificationJob{businessID: businessID, taskID: taskID, attempt: attempt}:
		return nil
	default:
		// MongoDB retains the pending verification for the next recovery pass.
		return ErrVerificationQueueFull
	}
}

func (v *TaskVerification) recoverAndEnqueue(ctx context.Context, pendingBefore time.Time) {
	if repo, ok := v.repo.(interface {
		SettleStaleRunningRetries(context.Context, time.Time) (int64, error)
	}); ok {
		settleCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		_, err := repo.SettleStaleRunningRetries(settleCtx, time.Now().UTC().Add(-verificationRunningStaleAfter))
		stop()
		if err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "task retry recovery failed", "error", err)
		}
	}
	available := cap(v.jobs) - len(v.jobs)
	if available == 0 || ctx.Err() != nil {
		return
	}
	recoveryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tasks, err := v.repo.ClaimRecoverableVerifications(recoveryCtx, pendingBefore, time.Now().Add(-verificationRunningStaleAfter), verificationMaxAttempts, available)
	if err != nil && ctx.Err() == nil {
		slog.ErrorContext(ctx, "task verification: recovery failed", "error", err)
	}
	// A later claim may have failed after earlier ones already succeeded.
	for _, task := range tasks {
		if err := v.Enqueue(task.BusinessID, task.ID, task.VerificationAttempt); err != nil {
			return
		}
	}
}

func (v *TaskVerification) maintain(ctx context.Context) {
	ticker := time.NewTicker(verificationRecoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			v.recoverAndEnqueue(ctx, time.Now().Add(-verificationPendingStaleAfter))
		case <-ctx.Done():
			v.mu.Lock()
			v.accepting = false
			v.mu.Unlock()
			for {
				select {
				case <-v.jobs:
				default:
					return
				}
			}
		}
	}
}

func (v *TaskVerification) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-v.jobs:
			if ctx.Err() != nil {
				return
			}
			v.verify(ctx, job)
		}
	}
}

func (v *TaskVerification) verify(parent context.Context, job verificationJob) {
	task, err := v.repo.GetByID(parent, job.businessID, job.taskID)
	if err != nil {
		return
	}
	if task.VerificationAttempt != job.attempt {
		return
	}
	fields := sortedVerificationKeys(task.VerificationExpected)
	if err := v.repo.UpdateVerification(parent, job.businessID, job.taskID, domain.AgentTaskVerificationUpdate{ExpectedStatus: domain.VerificationPending, Attempt: job.attempt, Status: domain.VerificationRunning, Fields: fields}); err != nil {
		return
	}
	v.publish(parent, job.businessID, job.taskID)

	status, mismatches, code := domain.VerificationUnverifiable, []string(nil), ""
	if task.VerificationTarget != "" && len(task.VerificationExpected) > 0 {
		ctx, cancel := context.WithTimeout(parent, verificationReadTimeout)
		defer cancel()
		bizID, parseErr := uuid.Parse(job.businessID)
		if parseErr != nil {
			code = "invalid_intent"
		} else {
			biz, bizErr := v.businesses.GetByID(ctx, bizID)
			integ, integErr := v.integrations.GetByBusinessPlatformExternal(ctx, bizID, task.Platform, task.VerificationTarget)
			switch {
			case bizErr != nil || integErr != nil || integ == nil || integ.Status != domain.IntegrationStatusActive:
				status, code = domain.VerificationError, "readback_unavailable"
			case task.Platform == a2a.AgentYandexBusiness && (task.Type == "sync_hours" || task.Type == "update_hours"):
				// Hours await moderation. Immediate readback cannot verify this edit.
				status = domain.VerificationUnverifiable
			case task.Platform == a2a.AgentYandexBusiness:
				snapshot, readErr := v.fetchYandex(ctx, biz, task.VerificationTarget)
				switch {
				case readErr != nil:
					status, code = domain.VerificationError, "readback_failed"
				case snapshot.Err != "":
					status, code = domain.VerificationError, "platform_error"
				default:
					status, mismatches = CompareVerification(task.VerificationExpected, snapshot.Fields)
				}
			default:
				reader := v.readers[task.Platform]
				if reader == nil {
					code = "readback_unavailable"
				} else {
					snapshot, readErr := reader.FetchRemote(ctx, biz, *integ)
					switch {
					case readErr != nil:
						status, code = domain.VerificationError, "readback_failed"
					case snapshot.Err != "":
						status, code = domain.VerificationError, "platform_error"
					default:
						status, mismatches = CompareVerification(task.VerificationExpected, snapshot.Fields)
					}
				}
			}
		}
	}
	now := time.Now()
	checkedAt := &now
	if parent.Err() != nil {
		// Release an interrupted readback immediately. A crash before this
		// write is covered by the stale-running recovery path.
		status, mismatches, code, checkedAt = domain.VerificationPending, nil, "", nil
	}
	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(parent), 3*time.Second)
	defer persistCancel()
	if err := v.repo.UpdateVerification(persistCtx, job.businessID, job.taskID, domain.AgentTaskVerificationUpdate{ExpectedStatus: domain.VerificationRunning, Attempt: job.attempt, Status: status, Fields: fields, Mismatches: mismatches, ErrorCode: code, CheckedAt: checkedAt}); err != nil {
		slog.ErrorContext(persistCtx, "task verification: failed to persist readback result", "business_id", job.businessID, "task_id", job.taskID, "status", status, "error", err)
		return
	}
	v.publish(persistCtx, job.businessID, job.taskID)
}

func (v *TaskVerification) fetchYandex(ctx context.Context, business *domain.Business, target string) (platform.RemoteSnapshot, error) {
	if v.nc == nil {
		return platform.RemoteSnapshot{}, errors.New("nats unavailable")
	}
	resp, err := dispatchTool(ctx, v.nc, a2a.AgentYandexBusiness, tools.YandexBusinessGetInfo, yandexGetInfoArgs(target), business.ID.String(), verificationReadTimeout)
	if err != nil {
		return platform.RemoteSnapshot{}, err
	}
	fields := map[string]string{}
	for key, field := range map[string]string{"name": platform.FieldTitle, "description": platform.FieldDescription, "phone": platform.FieldPhone, "hours": platform.FieldSchedule} {
		if value, present := resp.Result[key].(string); present {
			fields[field] = value
		}
	}
	return platform.RemoteSnapshot{Fields: fields}, nil
}

func (v *TaskVerification) publish(ctx context.Context, businessID, taskID string) {
	if v.hub == nil {
		return
	}
	task, err := v.repo.GetByID(ctx, businessID, taskID)
	if err == nil {
		v.hub.Publish(businessID, taskhub.Event{Kind: taskhub.KindUpdated, Task: *task})
	}
}

// CompareVerification uses exact comparison and requires field presence.
func CompareVerification(expected, remote map[string]string) (status string, mismatches []string) {
	if len(expected) == 0 {
		return domain.VerificationUnverifiable, nil
	}
	mismatch := make([]string, 0)
	for field, want := range expected {
		got, present := remote[field]
		if !present {
			return domain.VerificationUnverifiable, nil
		}
		if got != want {
			mismatch = append(mismatch, field)
		}
	}
	sort.Strings(mismatch)
	if len(mismatch) > 0 {
		return domain.VerificationMismatch, mismatch
	}
	return domain.VerificationVerified, nil
}

func sortedVerificationKeys(values map[string]string) []string {
	out := make([]string, 0, len(values))
	for key := range values {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}
