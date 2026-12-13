package repository

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/f1xgun/onevoice/pkg/domain"
)

func TestAgentTaskRepository_Update_StampsErrorCode(t *testing.T) {
	db := setupMongoTestDB(t)
	repo := NewAgentTaskRepository(db)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	task := &domain.AgentTask{
		BusinessID: "biz-1",
		Type:       "send_channel_post",
		Status:     "running",
		Platform:   "telegram",
		StartedAt:  &now,
	}
	require.NoError(t, repo.Create(ctx, task))
	require.NotEmpty(t, task.ID)

	completed := now.Add(2 * time.Second)
	update := &domain.AgentTask{
		ID:          task.ID,
		BusinessID:  task.BusinessID,
		Status:      "error",
		Error:       "Unauthorized: bot kicked",
		ErrorCode:   "integration_token_invalid",
		CompletedAt: &completed,
	}
	require.NoError(t, repo.Update(ctx, update))

	fetched, err := repo.GetByID(ctx, task.BusinessID, task.ID)
	require.NoError(t, err)
	assert.Equal(t, "error", fetched.Status)
	assert.Equal(t, "Unauthorized: bot kicked", fetched.Error)
	assert.Equal(t, "integration_token_invalid", fetched.ErrorCode)
}

func TestAgentTaskRepository_DismissFailedTaskExcludesItFromList(t *testing.T) {
	db := setupMongoTestDB(t)
	repo := NewAgentTaskRepository(db)
	ctx := context.Background()

	failed := &domain.AgentTask{BusinessID: "biz-dismiss", Type: "publish", Status: domain.AgentTaskStatusError, Platform: "vk"}
	done := &domain.AgentTask{BusinessID: "biz-dismiss", Type: "publish", Status: "done", Platform: "vk"}
	require.NoError(t, repo.Create(ctx, failed))
	require.NoError(t, repo.Create(ctx, done))
	require.NoError(t, repo.Dismiss(ctx, failed.BusinessID, failed.ID))

	tasks, total, err := repo.ListByBusinessID(ctx, failed.BusinessID, domain.TaskFilter{Limit: 20})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, tasks, 1)
	require.Equal(t, done.ID, tasks[0].ID)

	stored, err := repo.GetByID(ctx, failed.BusinessID, failed.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.DismissedAt, "dismissal keeps the audit record and timestamps it")
}

func TestAgentTaskRepository_DismissScopesBusinessAndFailedStatus(t *testing.T) {
	db := setupMongoTestDB(t)
	repo := NewAgentTaskRepository(db)
	ctx := context.Background()

	done := &domain.AgentTask{BusinessID: "biz-dismiss", Type: "publish", Status: "done", Platform: "vk"}
	require.NoError(t, repo.Create(ctx, done))
	require.ErrorIs(t, repo.Dismiss(ctx, "other-business", done.ID), domain.ErrAgentTaskNotFound)
	require.ErrorIs(t, repo.Dismiss(ctx, done.BusinessID, done.ID), domain.ErrAgentTaskNotFound)

	failed := &domain.AgentTask{BusinessID: "biz-dismiss", Type: "publish", Status: domain.AgentTaskStatusError, Platform: "vk"}
	require.NoError(t, repo.Create(ctx, failed))
	require.NoError(t, repo.Dismiss(ctx, failed.BusinessID, failed.ID))
	require.ErrorIs(t, repo.Dismiss(ctx, failed.BusinessID, failed.ID), domain.ErrAgentTaskNotFound)
}

func TestAgentTaskRepository_RestartVerificationCASAllowsOneRerun(t *testing.T) {
	db := setupMongoTestDB(t)
	repo := NewAgentTaskRepository(db)
	ctx := context.Background()
	task := &domain.AgentTask{BusinessID: "biz-cas", Type: "sync_title", Status: "done", Platform: "telegram", VerificationStatus: domain.VerificationVerified, VerificationExpected: map[string]string{"title": "Cafe"}, VerificationTarget: "channel", VerificationAttempt: 1}
	require.NoError(t, repo.Create(ctx, task))
	var wg sync.WaitGroup
	wg.Add(2)
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			_, err := repo.RestartVerification(ctx, task.BusinessID, task.ID)
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	assert.Equal(t, 1, successes)
	fetched, err := repo.GetByID(ctx, task.BusinessID, task.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.VerificationPending, fetched.VerificationStatus)
	assert.EqualValues(t, 2, fetched.VerificationAttempt)
}

func TestAgentTaskRepository_ClaimRecoverableVerifications(t *testing.T) {
	repo := NewAgentTaskRepository(setupMongoTestDB(t))
	ctx := context.Background()
	now := time.Now()
	old := now.Add(-time.Hour)
	create := func(status, verification string, attempt int64, updated time.Time) string {
		t.Helper()
		task := &domain.AgentTask{BusinessID: "biz", Status: status, VerificationStatus: verification,
			VerificationAttempt: attempt, VerificationUpdatedAt: &updated}
		require.NoError(t, repo.Create(ctx, task))
		return task.ID
	}
	stale := create("done", domain.VerificationRunning, 1, old)
	pending := create("done", domain.VerificationPending, 2, now)
	current := create("done", domain.VerificationRunning, 3, now)
	notDone := create("running", domain.VerificationPending, 1, old)
	exhausted := []string{
		create("done", domain.VerificationPending, 3, old),
		create("done", domain.VerificationRunning, 4, old),
	}

	// Steady-state recovery skips freshly queued pending tasks so in-flight queues aren't churned.
	periodicClaimed, err := repo.ClaimRecoverableVerifications(ctx, now.Add(-2*time.Minute), now.Add(-5*time.Minute), 3, 2)
	require.NoError(t, err)
	require.Len(t, periodicClaimed, 1)
	require.Equal(t, stale, periodicClaimed[0].ID)
	require.Equal(t, domain.VerificationPending, periodicClaimed[0].VerificationStatus)
	require.EqualValues(t, 2, periodicClaimed[0].VerificationAttempt)

	// Even after the replacement starts running, the prior worker cannot settle it.
	require.NoError(t, repo.UpdateVerification(ctx, "biz", stale, domain.AgentTaskVerificationUpdate{
		ExpectedStatus: domain.VerificationPending, Status: domain.VerificationRunning, Attempt: 2,
	}))
	require.ErrorIs(t, repo.UpdateVerification(ctx, "biz", stale, domain.AgentTaskVerificationUpdate{
		ExpectedStatus: domain.VerificationRunning, Status: domain.VerificationVerified, Attempt: 1,
	}), domain.ErrAgentTaskNotFound)

	// Startup recovery (zero pendingBefore) immediately claims surviving pending tasks.
	startupClaimed, err := repo.ClaimRecoverableVerifications(ctx, time.Time{}, now.Add(-5*time.Minute), 3, 2)
	require.NoError(t, err)
	require.Len(t, startupClaimed, 1)
	require.Equal(t, pending, startupClaimed[0].ID)
	require.Equal(t, domain.VerificationPending, startupClaimed[0].VerificationStatus)
	require.EqualValues(t, 3, startupClaimed[0].VerificationAttempt)
	for _, id := range exhausted {
		task, err := repo.GetByID(ctx, "biz", id)
		require.NoError(t, err)
		require.Equal(t, domain.VerificationError, task.VerificationStatus)
		require.Equal(t, "interrupted", task.VerificationErrorCode)
		require.NotNil(t, task.VerificationCheckedAt)
	}
	active, err := repo.GetByID(ctx, "biz", current)
	require.NoError(t, err)
	require.Equal(t, domain.VerificationRunning, active.VerificationStatus)
	unfinished, err := repo.GetByID(ctx, "biz", notDone)
	require.NoError(t, err)
	require.EqualValues(t, 1, unfinished.VerificationAttempt)
}

func TestAgentTaskRepository_ResolveOriginConversationIDsScopesAndFailsClosed(t *testing.T) {
	db := setupMongoTestDB(t)
	ctx := context.Background()
	repo := NewAgentTaskRepository(db)
	conversations := []interface{}{
		bson.M{"_id": "owned", "business_id": "biz", "user_id": "user"},
		bson.M{"_id": "other-user", "business_id": "biz", "user_id": "other"},
		bson.M{"_id": "other-business", "business_id": "elsewhere", "user_id": "user"},
		bson.M{"_id": "legacy-owned", "business_id": "biz", "user_id": "user"},
	}
	_, err := db.Collection("conversations").InsertMany(ctx, conversations)
	require.NoError(t, err)
	_, err = db.Collection("messages").InsertMany(ctx, []interface{}{
		bson.M{"_id": "unique", "business_id": "biz", "conversation_id": "legacy-owned", "tool_calls": bson.A{bson.M{"approval_id": "approval-unique"}}},
		bson.M{"_id": "same-key-other-business", "business_id": "elsewhere", "conversation_id": "other-business", "tool_calls": bson.A{bson.M{"approval_id": "approval-unique"}}},
		bson.M{"_id": "old-unscoped", "conversation_id": "owned", "tool_calls": bson.A{bson.M{"approval_id": "approval-unique"}}},
		bson.M{"_id": "ambiguous-1", "business_id": "biz", "conversation_id": "owned", "tool_calls": bson.A{bson.M{"approval_id": "approval-ambiguous"}}},
		bson.M{"_id": "ambiguous-2", "business_id": "biz", "conversation_id": "legacy-owned", "tool_calls": bson.A{bson.M{"approval_id": "approval-ambiguous"}}},
	})
	require.NoError(t, err)

	got, err := repo.ResolveOriginConversationIDs(ctx, "biz", "user", []domain.AgentTask{
		{ID: "explicit", OriginConversationID: "owned"},
		{ID: "deleted", OriginConversationID: "deleted"},
		{ID: "wrong-user", OriginConversationID: "other-user"},
		{ID: "wrong-business", OriginConversationID: "other-business"},
		{ID: "legacy", DispatchApprovalID: "approval-unique"},
		{ID: "ambiguous", DispatchApprovalID: "approval-ambiguous"},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"explicit": "owned", "legacy": "legacy-owned"}, got)
}

func TestAgentTaskRepository_ResolveOriginWithoutApprovalDoesNotQueryMessages(t *testing.T) {
	db := setupMongoTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.Collection("messages").Drop(ctx))
	_, err := db.Collection("origin_query_trap").InsertOne(ctx, bson.M{"x": 1})
	require.NoError(t, err)
	require.NoError(t, db.CreateView(ctx, "messages", "origin_query_trap", mongo.Pipeline{
		bson.D{{Key: "$project", Value: bson.M{"boom": bson.M{"$divide": bson.A{1, 0}}}}},
	}))
	_, err = db.Collection("conversations").InsertOne(ctx, bson.M{"_id": "owned", "business_id": "biz", "user_id": "user"})
	require.NoError(t, err)
	repo := NewAgentTaskRepository(db)
	got, err := repo.ResolveOriginConversationIDs(ctx, "biz", "user", []domain.AgentTask{{ID: "explicit", OriginConversationID: "owned"}})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"explicit": "owned"}, got)
}

// TestAgentTaskRepository_Update_DoneClearsError proves a retried task that
// succeeds no longer carries its prior failure: transitioning to "done" unsets
// error/error_code so the tasks list shows a clean success. Reverting the
// $unset on the done transition leaves the stale error and fails this test.
func TestAgentTaskRepository_Update_DoneClearsError(t *testing.T) {
	db := setupMongoTestDB(t)
	repo := NewAgentTaskRepository(db)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	task := &domain.AgentTask{
		BusinessID: "biz-1",
		Type:       "send_channel_post",
		Status:     "error",
		Platform:   "telegram",
		Error:      "temporary network blip",
		ErrorCode:  "transient",
		StartedAt:  &now,
	}
	require.NoError(t, repo.Create(ctx, task))

	completed := now.Add(3 * time.Second)
	require.NoError(t, repo.Update(ctx, &domain.AgentTask{
		ID:          task.ID,
		BusinessID:  task.BusinessID,
		Status:      "done",
		Output:      map[string]interface{}{"message_id": int64(7)},
		CompletedAt: &completed,
	}))

	fetched, err := repo.GetByID(ctx, task.BusinessID, task.ID)
	require.NoError(t, err)
	assert.Equal(t, "done", fetched.Status)
	assert.Empty(t, fetched.Error, "a done retry must clear the prior error text")
	assert.Empty(t, fetched.ErrorCode, "a done retry must clear the prior error code")
}

func TestAgentTaskRepository_SparseCompletionPreservesFrozenVerificationIntent(t *testing.T) {
	db := setupMongoTestDB(t)
	repo := NewAgentTaskRepository(db)
	ctx := context.Background()
	task := &domain.AgentTask{BusinessID: "biz-verification", Type: "update_group_info", Status: "running", Platform: "vk", VerificationExpected: map[string]string{"title": "Exact Name", "phone": "+7 900 000-00-00"}, VerificationTarget: "group-42", VerificationAttempt: 7}
	require.NoError(t, repo.Create(ctx, task))
	require.NoError(t, repo.Update(ctx, &domain.AgentTask{ID: task.ID, BusinessID: task.BusinessID, Status: "done", VerificationStatus: domain.VerificationPending}))

	fetched, err := repo.GetByID(ctx, task.BusinessID, task.ID)
	require.NoError(t, err)
	assert.Equal(t, task.VerificationExpected, fetched.VerificationExpected)
	assert.Equal(t, "group-42", fetched.VerificationTarget)
	assert.EqualValues(t, 7, fetched.VerificationAttempt)
	assert.Equal(t, domain.VerificationPending, fetched.VerificationStatus)

	now := time.Now()
	require.NoError(t, repo.UpdateVerification(ctx, task.BusinessID, task.ID, domain.AgentTaskVerificationUpdate{ExpectedStatus: domain.VerificationPending, Attempt: 7, Status: domain.VerificationError, Fields: []string{"phone", "title"}, ErrorCode: "readback_failed", CheckedAt: &now}))
	fetched, err = repo.GetByID(ctx, task.BusinessID, task.ID)
	require.NoError(t, err)
	assert.Equal(t, "readback_failed", fetched.VerificationErrorCode)
	assert.Equal(t, task.VerificationExpected, fetched.VerificationExpected)
}

func TestAgentTaskRepository_FailedUnsupportedWriteClearsVerificationWithoutConflict(t *testing.T) {
	db := setupMongoTestDB(t)
	repo := NewAgentTaskRepository(db)
	ctx := context.Background()
	task := &domain.AgentTask{BusinessID: "biz-failed", Type: "sync_photo", Status: "running", Platform: "telegram", VerificationStatus: domain.VerificationUnsupported}
	require.NoError(t, repo.Create(ctx, task))
	require.NoError(t, repo.Update(ctx, &domain.AgentTask{ID: task.ID, BusinessID: task.BusinessID, Status: "error", Error: "write failed", VerificationStatus: domain.VerificationUnsupported}))
	fetched, err := repo.GetByID(ctx, task.BusinessID, task.ID)
	require.NoError(t, err)
	assert.Empty(t, fetched.VerificationStatus)
	assert.Equal(t, "error", fetched.Status)
}

func TestAgentTaskRepository_Update_EmptyErrorCode_LeavesExisting(t *testing.T) {
	db := setupMongoTestDB(t)
	repo := NewAgentTaskRepository(db)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	task := &domain.AgentTask{
		BusinessID: "biz-1",
		Type:       "send_channel_post",
		Status:     "error",
		Platform:   "telegram",
		Error:      "first failure",
		ErrorCode:  "rate_limit_exceeded",
		StartedAt:  &now,
	}
	require.NoError(t, repo.Create(ctx, task))

	update := &domain.AgentTask{
		ID:         task.ID,
		BusinessID: task.BusinessID,
		Status:     "running",
	}
	require.NoError(t, repo.Update(ctx, update))

	fetched, err := repo.GetByID(ctx, task.BusinessID, task.ID)
	require.NoError(t, err)
	assert.Equal(t, "running", fetched.Status)
	assert.Equal(t, "rate_limit_exceeded", fetched.ErrorCode,
		"empty ErrorCode on update must preserve the existing value")
}

func TestAgentTaskRepository_Find_Queryable_ByErrorCode(t *testing.T) {
	db := setupMongoTestDB(t)
	repo := NewAgentTaskRepository(db)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	matching := &domain.AgentTask{
		BusinessID: "biz-q",
		Type:       "send_channel_post",
		Status:     "running",
		Platform:   "telegram",
		StartedAt:  &now,
	}
	require.NoError(t, repo.Create(ctx, matching))

	other := &domain.AgentTask{
		BusinessID: "biz-q",
		Type:       "send_channel_post",
		Status:     "running",
		Platform:   "vk",
		StartedAt:  &now,
	}
	require.NoError(t, repo.Create(ctx, other))

	completed := now.Add(time.Second)
	require.NoError(t, repo.Update(ctx, &domain.AgentTask{
		ID:          matching.ID,
		BusinessID:  matching.BusinessID,
		Status:      "error",
		Error:       "Unauthorized",
		ErrorCode:   "integration_token_invalid",
		CompletedAt: &completed,
	}))

	cursor, err := db.Collection("agent_tasks").Find(ctx, bson.M{
		"business_id": "biz-q",
		"error_code":  "integration_token_invalid",
	})
	require.NoError(t, err)
	var out []domain.AgentTask
	require.NoError(t, cursor.All(ctx, &out))
	require.Len(t, out, 1)
	assert.Equal(t, matching.ID, out[0].ID)
}

func TestEnsureAgentTaskIndexes_Idempotent(t *testing.T) {
	db := setupMongoTestDB(t)
	ctx := context.Background()

	require.NoError(t, EnsureAgentTaskIndexes(ctx, db), "first call")
	require.NoError(t, EnsureAgentTaskIndexes(ctx, db), "second call (idempotent)")

	specs, err := db.Collection("agent_tasks").Indexes().ListSpecifications(ctx)
	require.NoError(t, err)
	names := map[string]bool{}
	for _, s := range specs {
		names[s.Name] = true
	}
	assert.True(t, names["agent_tasks_business_created_desc"],
		"named index agent_tasks_business_created_desc must exist")
}

func TestAgentTaskClaimForRetryHasOneWinner(t *testing.T) {
	repo := NewAgentTaskRepository(setupMongoTestDB(t))
	ctx := t.Context()
	task := &domain.AgentTask{BusinessID: "biz", Status: domain.AgentTaskStatusError}
	require.NoError(t, repo.Create(ctx, task))
	require.ErrorIs(t, repo.ClaimForRetry(ctx, "other", task.ID), domain.ErrAgentTaskNotFailed)
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- repo.ClaimForRetry(ctx, task.BusinessID, task.ID) }()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	require.ErrorIs(t, second, domain.ErrAgentTaskNotFailed)
	stored, err := repo.GetByID(ctx, task.BusinessID, task.ID)
	require.NoError(t, err)
	require.Equal(t, domain.AgentTaskStatusRunning, stored.Status)
	require.NoError(t, repo.Update(ctx, task))
	require.NoError(t, repo.Dismiss(ctx, task.BusinessID, task.ID))
	require.ErrorIs(t, repo.ClaimForRetry(ctx, task.BusinessID, task.ID), domain.ErrAgentTaskNotFailed)
}

func TestStaleRetrySettlementPreservesApproval(t *testing.T) {
	repo := NewAgentTaskRepository(setupMongoTestDB(t)).(*agentTaskRepository)
	ctx := t.Context()
	task := &domain.AgentTask{BusinessID: "biz", Status: "error", DispatchApprovalID: "approval"}
	require.NoError(t, repo.Create(ctx, task))
	require.NoError(t, repo.ClaimForRetry(ctx, "biz", task.ID))
	current, err := repo.GetByID(ctx, "biz", task.ID)
	require.NoError(t, err)
	require.NotNil(t, current.ClaimedAt)
	count, err := repo.SettleStaleRunningRetries(ctx, *current.ClaimedAt)
	require.NoError(t, err)
	require.Zero(t, count)
	for _, want := range []int64{1, 0} {
		count, err := repo.SettleStaleRunningRetries(ctx, current.ClaimedAt.Add(time.Minute))
		require.NoError(t, err)
		require.Equal(t, want, count)
	}
	got, err := repo.GetByID(ctx, "biz", task.ID)
	require.NoError(t, err)
	require.Equal(t, "error", got.Status)
	require.Equal(t, "retry_interrupted", got.ErrorCode)
	require.Equal(t, "retry interrupted before confirmation", got.Error)
	require.Equal(t, "approval", got.DispatchApprovalID)
	require.Nil(t, got.ClaimedAt)
}
