package connhealth

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	natslib "github.com/nats-io/nats.go"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/domain"
)

// workerConcurrency bounds how many integrations a single RunOnce pass probes at
// once, so a fleet-wide tick never floods the RPA agent with parallel sessions.
const workerConcurrency = 4

type natsRequester interface {
	RequestMsgWithContext(ctx context.Context, msg *natslib.Msg) (*natslib.Msg, error)
}

type integrationLister interface {
	ListAllActiveByPlatforms(ctx context.Context, platforms []string) ([]domain.Integration, error)
	SetMetadataKeys(ctx context.Context, id uuid.UUID, keys map[string]interface{}) error
}

// Worker periodically refreshes connection health for all active integrations.
type Worker struct {
	integRepo integrationLister
	checker   *Checker
	nc        natsRequester
	locker    domain.PassLocker
}

func NewWorker(integRepo integrationLister, checker *Checker, nc natsRequester) *Worker {
	return &Worker{integRepo: integRepo, checker: checker, nc: nc}
}

func (w *Worker) SetPassLocker(locker domain.PassLocker) {
	w.locker = locker
}

// RunOnce skips Mongo-only deployments and passes owned by another replica.
func (w *Worker) RunOnce(ctx context.Context) error {
	if w == nil || w.nc == nil {
		return nil
	}
	if w.locker != nil {
		_, err := w.locker.WithLock(ctx, func() error { return w.runPass(ctx) })
		return err
	}
	return w.runPass(ctx)
}

func (w *Worker) runPass(ctx context.Context) error {
	integrations, err := w.integRepo.ListAllActiveByPlatforms(ctx,
		[]string{a2a.AgentYandexBusiness, a2a.AgentTelegram, a2a.AgentVK})
	if err != nil {
		return fmt.Errorf("connhealth worker: list integrations: %w", err)
	}

	sem := make(chan struct{}, workerConcurrency)
	var wg sync.WaitGroup
	for i := range integrations {
		integ := integrations[i]
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			effective, fresh, err := w.checker.CheckIntegration(ctx, integ)
			if err != nil {
				slog.ErrorContext(ctx, "connhealth worker: integration pass failed",
					"business_id", integ.BusinessID, "platform", integ.Platform, "error", err)
			} else if effective.Status == StatusActive && !ReadNudgedAt(fresh).IsZero() {
				w.clearNudge(ctx, integ, fresh)
			}
		}()
	}
	wg.Wait()
	return nil
}

// clearNudge removes the legacy owner notification stamp on recovery.
func (w *Worker) clearNudge(ctx context.Context, integ domain.Integration, fresh map[string]interface{}) {
	cleared := MergeNudgedAt(fresh, time.Time{})
	if err := w.integRepo.SetMetadataKeys(ctx, integ.ID, cleared); err != nil {
		slog.WarnContext(ctx, "connhealth worker: nudge clear failed",
			"business_id", integ.BusinessID, "error", err)
	}
}
