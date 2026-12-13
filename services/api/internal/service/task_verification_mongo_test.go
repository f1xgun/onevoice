package service

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/services/api/internal/platform"
	"github.com/f1xgun/onevoice/services/api/internal/repository"
)

func TestTaskVerificationRestartRecoversDeferredAndStaleMongoJobs(t *testing.T) {
	uri := os.Getenv("MONGODB_TEST_URI")
	if uri == "" {
		t.Skip("requires explicit MONGODB_TEST_URI")
	}
	ctx, cancelConnect := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelConnect()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	require.NoError(t, err)
	defer func() { _ = client.Disconnect(context.Background()) }()
	db := client.Database("ov_verification_shutdown_" + uuid.NewString())
	defer func() { _ = db.Drop(context.Background()) }()
	repo := repository.NewAgentTaskRepository(db)
	runner, fixture, reader, _ := verificationFixture(platform.RemoteSnapshot{Fields: map[string]string{platform.FieldTitle: "Frozen name"}}, nil)
	runner.repo = repo
	runner.jobs = make(chan verificationJob, 3)
	queued := fixture.task
	deferred := queued
	deferred.ID = "deferred"
	stale := queued
	stale.ID = "stale"
	stale.VerificationStatus = domain.VerificationRunning
	old := time.Now().Add(-time.Hour)
	stale.VerificationUpdatedAt = &old
	for _, task := range []*domain.AgentTask{&queued, &deferred, &stale} {
		require.NoError(t, repo.Create(ctx, task))
	}

	previous := NewTaskVerification(repo, nil, nil, nil, nil, nil, 1)
	previous.accepting = true
	require.NoError(t, previous.Enqueue(queued.BusinessID, queued.ID, 1))
	require.ErrorIs(t, previous.Enqueue(deferred.BusinessID, deferred.ID, 1), ErrVerificationQueueFull)
	stopped, stop := context.WithCancel(ctx)
	stop()
	previous.maintain(stopped)
	require.Empty(t, previous.jobs)
	require.ErrorIs(t, previous.Enqueue(queued.BusinessID, queued.ID, 1), ErrVerificationQueueFull)
	for _, id := range []string{queued.ID, deferred.ID} {
		task, err := repo.GetByID(ctx, queued.BusinessID, id)
		require.NoError(t, err)
		require.Equal(t, domain.VerificationPending, task.VerificationStatus)
		require.Empty(t, task.VerificationErrorCode)
	}

	lifecycle, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	runner.Start(lifecycle, 1, &wg)
	defer func() { cancel(); wg.Wait() }()
	require.Eventually(t, func() bool {
		for _, id := range []string{queued.ID, deferred.ID, stale.ID} {
			task, err := repo.GetByID(ctx, queued.BusinessID, id)
			if err != nil || task.VerificationStatus != domain.VerificationVerified || task.VerificationAttempt != 2 {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	wg.Wait()
	require.Equal(t, 3, reader.calls)
}
