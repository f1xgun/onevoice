package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/services/api/internal/repository"
	"github.com/f1xgun/onevoice/services/api/internal/service/approvaltelemetry"
	"github.com/f1xgun/onevoice/services/api/internal/service/valuetelemetry"
)

type fakeTelemetryRepo struct {
	calls int
	rows  []repository.TelemetryEventRow
	err   error
}

func TestTelemetryService_RecordValue_ClosedTrustedAndPrivate(t *testing.T) {
	repo := &channelTelemetryRepo{rows: make(chan []repository.TelemetryEventRow, 2)}
	svc := NewTelemetryService(repo)
	userID, businessID := uuid.New(), uuid.New()
	svc.RecordValue(context.Background(), valuetelemetry.Event{
		Action: valuetelemetry.IntegrationConnected, SourceID: "internal-integration-id",
		UserID: userID, BusinessID: businessID, Platform: "telegram", Kind: "integration",
	})
	select {
	case rows := <-repo.rows:
		require.Len(t, rows, 1)
		row := rows[0]
		assert.Equal(t, "value", row.EventType)
		assert.Equal(t, valuetelemetry.IntegrationConnected, row.Action)
		require.NotNil(t, row.UserID)
		require.NotNil(t, row.BusinessID)
		assert.Equal(t, userID, *row.UserID)
		assert.Equal(t, businessID, *row.BusinessID)
		assert.JSONEq(t, `{"kind":"integration","platform":"telegram"}`, string(row.Metadata))
		require.NotNil(t, row.ServerDedupeKey)
		assert.NotContains(t, string(row.Metadata), "internal-integration-id")
	case <-time.After(time.Second):
		t.Fatal("value event was not queued")
	}

	svc.RecordValue(context.Background(), valuetelemetry.Event{Action: "forged", SourceID: "x", UserID: userID})
	select {
	case <-repo.rows:
		t.Fatal("unknown server action was accepted")
	case <-time.After(20 * time.Millisecond):
	}
}

func TestTelemetryService_Ingest_DropsForgedValueFamily(t *testing.T) {
	repo := &fakeTelemetryRepo{}
	svc := NewTelemetryService(repo)
	require.NoError(t, svc.Ingest(context.Background(), uuid.New(), []TelemetryEvent{{
		EventType: "value", Action: valuetelemetry.PostPublished,
	}}))
	assert.Zero(t, repo.calls)
}

func TestTelemetryService_RecordValue_StableDedupeKey(t *testing.T) {
	repo := &channelTelemetryRepo{rows: make(chan []repository.TelemetryEventRow, 2)}
	svc := NewTelemetryService(repo)
	event := valuetelemetry.Event{Action: valuetelemetry.SignupCompleted, SourceID: uuid.NewString(), UserID: uuid.New()}
	svc.RecordValue(context.Background(), event)
	first := <-repo.rows
	svc.RecordValue(context.Background(), event)
	second := <-repo.rows
	require.NotNil(t, first[0].ServerDedupeKey)
	require.NotNil(t, second[0].ServerDedupeKey)
	assert.Equal(t, *first[0].ServerDedupeKey, *second[0].ServerDedupeKey)
}

func (f *fakeTelemetryRepo) InsertBatch(_ context.Context, rows []repository.TelemetryEventRow) error {
	f.calls++
	f.rows = rows
	return f.err
}

func TestTelemetryService_Ingest_StampsUserAndMaps(t *testing.T) {
	repo := &fakeTelemetryRepo{}
	svc := NewTelemetryService(repo)
	uid := uuid.New()

	err := svc.Ingest(context.Background(), uid, []TelemetryEvent{
		{EventType: "page_view", Action: "load", Page: "/x", CorrelationID: "c1", ClientTS: "2026-01-01T00:00:00Z"},
		{EventType: "button_click", Action: "save", Page: "/y", Metadata: map[string]string{"k": "v"}},
	})
	require.NoError(t, err)
	require.Len(t, repo.rows, 2)

	require.NotNil(t, repo.rows[0].UserID)
	assert.Nil(t, repo.rows[0].BusinessID)
	assert.Equal(t, uid, *repo.rows[0].UserID)
	assert.Equal(t, "page_view", repo.rows[0].EventType)
	require.NotNil(t, repo.rows[0].CorrelationID)
	assert.Equal(t, "c1", *repo.rows[0].CorrelationID)
	require.NotNil(t, repo.rows[0].ClientTS)
	assert.Nil(t, repo.rows[0].Metadata)

	assert.JSONEq(t, `{"k":"v"}`, string(repo.rows[1].Metadata))
}

func TestTelemetryService_IngestForBusiness_StampsBusinessAndKeepsApprovalGlobal(t *testing.T) {
	repo := &fakeTelemetryRepo{}
	svc := NewTelemetryService(repo)
	userID, businessID := uuid.New(), uuid.New()

	err := svc.IngestForBusiness(context.Background(), userID, businessID, []TelemetryEvent{
		{EventType: "page_view", Action: "open", Metadata: map[string]string{"business_id": uuid.NewString(), "user_id": uuid.NewString()}},
		{EventType: "approval", Action: "draft_shown", Metadata: map[string]string{
			"draft_id": strings.Repeat("a", 64), "kind": "post", "source": "chat",
		}},
	})
	require.NoError(t, err)
	require.Len(t, repo.rows, 2)
	require.NotNil(t, repo.rows[0].UserID)
	require.NotNil(t, repo.rows[0].BusinessID)
	assert.Equal(t, userID, *repo.rows[0].UserID)
	assert.Equal(t, businessID, *repo.rows[0].BusinessID)
	assert.Nil(t, repo.rows[1].UserID)
	assert.Nil(t, repo.rows[1].BusinessID)
}

func TestTelemetryService_Ingest_NilUserStoredAsNull(t *testing.T) {
	repo := &fakeTelemetryRepo{}
	svc := NewTelemetryService(repo)

	require.NoError(t, svc.Ingest(context.Background(), uuid.Nil, []TelemetryEvent{{EventType: "page_view", Action: "/chat"}}))
	require.Len(t, repo.rows, 1)
	assert.Nil(t, repo.rows[0].UserID)
}

func TestTelemetryService_Ingest_EmptyNoCall(t *testing.T) {
	repo := &fakeTelemetryRepo{}
	svc := NewTelemetryService(repo)

	require.NoError(t, svc.Ingest(context.Background(), uuid.New(), nil))
	assert.Zero(t, repo.calls)
}

func TestTelemetryService_Ingest_RepoError(t *testing.T) {
	repo := &fakeTelemetryRepo{err: errors.New("boom")}
	svc := NewTelemetryService(repo)

	err := svc.Ingest(context.Background(), uuid.New(), []TelemetryEvent{{EventType: "api_error", Action: "500 GET /api/v1/businesses"}})
	require.Error(t, err)
}

func TestTelemetryService_Ingest_AllowsCurrentClientEventTypes(t *testing.T) {
	repo := &fakeTelemetryRepo{}
	svc := NewTelemetryService(repo)
	known := []TelemetryEvent{
		{EventType: "page_view", Action: "/chat"},
		{EventType: "api_error", Action: "500 GET /api/v1/businesses"},
		{EventType: "chat_send", Action: "send_message"},
		{EventType: "button_click", Action: "connect_integration"},
		{EventType: "activation", Action: "open_wizard"},
		{EventType: "value_recap", Action: "shown", Metadata: map[string]string{"private": "drop"}},
		{EventType: "approval", Action: "draft_shown", Metadata: map[string]string{
			"draft_id": strings.Repeat("a", 64), "kind": "post", "source": "chat",
		}},
	}

	require.NoError(t, svc.Ingest(context.Background(), uuid.New(), known))
	require.Len(t, repo.rows, len(known))
	for i, event := range known {
		assert.Equal(t, event.EventType, repo.rows[i].EventType)
	}
}

func TestTelemetryService_WeeklyRecapClosedTaxonomyAndPrivacy(t *testing.T) {
	repo := &fakeTelemetryRepo{}
	svc := NewTelemetryService(repo)
	require.NoError(t, svc.Ingest(context.Background(), uuid.New(), []TelemetryEvent{
		{EventType: "value_recap", Action: "shown", Metadata: map[string]string{"business_id": "drop"}, CorrelationID: "drop"},
		{EventType: "value_recap", Action: "dismissed", Metadata: map[string]string{"counts": "drop"}},
		{EventType: "value_recap", Action: "clicked_private_text"},
	}))
	require.Len(t, repo.rows, 2)
	for _, row := range repo.rows {
		assert.Nil(t, row.Metadata)
		assert.Nil(t, row.CorrelationID)
	}
}

func TestTelemetryService_Ingest_DropsUnknownAndReservedTypesFromMixedBatch(t *testing.T) {
	repo := &fakeTelemetryRepo{}
	svc := NewTelemetryService(repo)
	uid := uuid.New()

	require.NoError(t, svc.Ingest(context.Background(), uid, []TelemetryEvent{
		{EventType: "unknown_from_extension", Action: "private"},
		{EventType: "approval_server", Action: "decision_recorded"},
		{EventType: "unknown_report", Action: "generated"},
		{EventType: "page_view", Action: "/businesses/dynamic-path"},
		{EventType: "button_click", Action: "future_dynamic_action"},
	}))
	require.Equal(t, 1, repo.calls)
	require.Len(t, repo.rows, 2)
	assert.Equal(t, "/businesses/dynamic-path", repo.rows[0].Action)
	assert.Equal(t, "future_dynamic_action", repo.rows[1].Action)
	for _, row := range repo.rows {
		require.NotNil(t, row.UserID)
		assert.Equal(t, uid, *row.UserID)
	}
}

func TestTelemetryService_Ingest_AllInvalidDoesNotInsert(t *testing.T) {
	repo := &fakeTelemetryRepo{}
	svc := NewTelemetryService(repo)

	require.NoError(t, svc.Ingest(context.Background(), uuid.New(), []TelemetryEvent{
		{EventType: "", Action: "missing_type"},
		{EventType: "unknown", Action: "anything"},
		{EventType: "approval_server", Action: "send_result"},
		{EventType: "unknown_report", Action: "generated"},
		{EventType: "approval", Action: "send_result"},
	}))
	assert.Zero(t, repo.calls)
	assert.Empty(t, repo.rows)
}

func TestTelemetryService_ApprovalPrivacy(t *testing.T) {
	repo := &fakeTelemetryRepo{}
	svc := NewTelemetryService(repo)
	err := svc.Ingest(context.Background(), uuid.New(), []TelemetryEvent{
		{EventType: "approval", Action: "draft_shown", Page: "/reviews/private@example.com", CorrelationID: "private@example.com", ClientTS: "PRIVATE", Metadata: map[string]string{
			"draft_id": strings.Repeat("a", 64), "kind": "review_reply", "source": "reviews", "text": "PRIVATE", "args": "SECRET", "author": "private@example.com", "approval_id": strings.Repeat("b", 64),
		}},
		{EventType: "approval", Action: "send_result", Metadata: map[string]string{"draft_id": strings.Repeat("a", 64)}},
	})
	require.NoError(t, err)
	require.Len(t, repo.rows, 1)
	row := repo.rows[0]
	assert.Nil(t, row.UserID)
	assert.Nil(t, row.ClientTS)
	assert.Equal(t, "/reviews", row.Page)
	require.NotNil(t, row.CorrelationID)
	assert.Equal(t, strings.Repeat("a", 64), *row.CorrelationID)
	assert.JSONEq(t, `{"draft_id":"`+strings.Repeat("a", 64)+`","kind":"review_reply","source":"reviews"}`, string(row.Metadata))
}

func TestTelemetryService_ServerApprovalCorrelation(t *testing.T) {
	repo := &channelTelemetryRepo{rows: make(chan []repository.TelemetryEventRow, 1)}
	svc := NewTelemetryService(repo)
	svc.RecordApproval(context.Background(), approvaltelemetry.Event{
		DraftID: "batch-1-tc_a", ApprovalID: "batch-1-tc_a", Kind: "post", Source: "chat", Action: "decision_recorded", Outcome: "edit",
	})
	var rows []repository.TelemetryEventRow
	select {
	case rows = <-repo.rows:
	case <-time.After(time.Second):
		t.Fatal("missing server event")
	}
	require.Len(t, rows, 1)
	row := rows[0]
	assert.Equal(t, "approval_server", row.EventType)
	assert.Equal(t, "decision_recorded", row.Action)
	assert.Nil(t, row.UserID)
	assert.Nil(t, row.BusinessID)
	assert.NotContains(t, string(row.Metadata), "batch-1")
	assert.JSONEq(t, `{"draft_id":"e505fde9103c0500bf2fe449ca9c6023c15e3edc0341461287fdca4e3215b16d","approval_id":"e505fde9103c0500bf2fe449ca9c6023c15e3edc0341461287fdca4e3215b16d","kind":"post","source":"chat","outcome":"edit"}`, string(row.Metadata))
}

func TestApprovalTelemetryRow_ServerEditSavedHasNoOutcome(t *testing.T) {
	row, ok := approvalTelemetryRow(approvaltelemetry.Event{
		DraftID: "review-reply-review", ApprovalID: "review-reply-review",
		Kind: "review_reply", Source: "reviews", Action: "edit_saved",
	})
	require.True(t, ok)
	require.NotContains(t, string(row.Metadata), "outcome")

	_, ok = approvalTelemetryRow(approvaltelemetry.Event{
		DraftID: "review-reply-review", ApprovalID: "review-reply-review",
		Kind: "review_reply", Source: "reviews", Action: "edit_saved", Outcome: "edit",
	})
	require.False(t, ok)
}

type channelTelemetryRepo struct {
	rows    chan []repository.TelemetryEventRow
	release chan struct{}
}

func (r *channelTelemetryRepo) InsertBatch(ctx context.Context, rows []repository.TelemetryEventRow) error {
	r.rows <- rows
	if r.release == nil {
		return nil
	}
	select {
	case <-r.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestTelemetryService_SlowApprovalStoreDoesNotBlockOrSpawnUnboundedWrites(t *testing.T) {
	repo := &channelTelemetryRepo{rows: make(chan []repository.TelemetryEventRow, 100), release: make(chan struct{})}
	defer close(repo.release)
	svc := NewTelemetryService(repo)
	done := make(chan struct{})
	go func() {
		for range 100 {
			svc.RecordApproval(context.Background(), approvaltelemetry.Event{DraftID: "draft", ApprovalID: "draft", Kind: "post", Source: "chat", Action: "send_result", Outcome: "success"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("telemetry held the caller while its store was blocked")
	}
	require.Eventually(t, func() bool { return len(repo.rows) == 8 }, time.Second, time.Millisecond)
}
