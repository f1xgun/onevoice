package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/authz"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/orchestratorclient"
	"github.com/f1xgun/onevoice/pkg/tools"
	"github.com/f1xgun/onevoice/services/api/internal/service"
)

// chatProxyBizCtx seeds a BusinessContext with PermContentCreate (the
// permission required by the Chat handler). businessID and userID must match
// what the test's mock business service expects.
func chatProxyBizCtx(businessID, userID uuid.UUID) context.Context {
	return authz.WithBusinessContext(context.Background(), authz.BusinessContext{
		BusinessID:  businessID,
		UserID:      userID,
		RoleID:      uuid.New(),
		Permissions: []authz.Permission{authz.PermContentCreate},
	})
}

// newChatProxyNoProject returns a ChatProxyHandler wired with a stub
// projectService that returns ErrProjectNotFound and a stub conversation repo
// that reports the conversation as not-yet-created. Used by legacy tests that
// do not exercise project enrichment. A not-found conversation is the
// first-turn create path: the ownership gate proceeds (it only rejects when the
// conversation EXISTS and the owner mismatches). The conversationID URL param is
// bound via chi.RouteCtxKey in each test. Also injects an empty pendingRepo (no
// active batches) so the gate is a pass-through.
func newChatProxyNoProject(
	biz BusinessService,
	integ IntegrationService,
	msgRepo domain.MessageRepository,
	orchURL string,
) *ChatProxyHandler {
	convRepo := &MockConversationRepository{
		GetByIDFunc: func(_ context.Context, _ string) (*domain.Conversation, error) {
			return nil, domain.ErrConversationNotFound
		},
	}
	proj := &noopProjectService{}
	return NewChatProxyHandler(biz, integ, proj, convRepo, msgRepo, &MockPendingToolCallRepository{}, nil, nil, nil, nil, orchestratorclient.New(orchURL, nil), nil, nil, 0)
}

func TestChatProxy_RejectsExplicitEmptyOrInvalidPlatformScope(t *testing.T) {
	for _, body := range []string{
		`{"message":"hello","selected_platforms":null}`,
		`{"message":"hello","selected_platforms":[]}`,
		`{"message":"hello","selected_platforms":["google_business"]}`,
	} {
		businessID := uuid.New()
		userID := uuid.New()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conv", strings.NewReader(body))
		ctx := chatProxyBizCtx(businessID, userID)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("conversationID", "conv")
		req = req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, rctx))
		rr := httptest.NewRecorder()

		(&ChatProxyHandler{}).Chat(rr, req)

		assert.Equal(t, http.StatusBadRequest, rr.Code)
	}
}

// TestChatProxy_EnrichesContext verifies that business and integration context
// is properly enriched and forwarded to the orchestrator.
func TestChatProxy_EnrichesContext(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()

	business := &domain.Business{
		ID:          businessID,
		Name:        "Кофейня",
		Category:    "Кафе",
		Address:     "ул. Ленина, 1",
		Phone:       "+7-900-000-0000",
		Description: "Уютная кофейня",
	}

	integrations := []domain.Integration{
		{ID: uuid.New(), BusinessID: businessID, Platform: "telegram", Status: "active"},
		{ID: uuid.New(), BusinessID: businessID, Platform: "vk", Status: "active"},
		{ID: uuid.New(), BusinessID: businessID, Platform: "yandex", Status: "inactive"},
	}

	var capturedBody map[string]interface{}
	orchServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		err = json.Unmarshal(body, &capturedBody)
		require.NoError(t, err)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n\n"))
	}))
	defer orchServer.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)

	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return(integrations, nil)

	h := newChatProxyNoProject(mockBiz, mockInteg, &MockMessageRepository{}, orchServer.URL)

	body := `{"message":"hello","model":"gpt-4"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conv-123", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	ctx := chatProxyBizCtx(businessID, userID)

	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", "conv-123")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	require.NotNil(t, capturedBody)

	assert.Equal(t, businessID.String(), capturedBody["business_id"])
	assert.Equal(t, "Кофейня", capturedBody["business_name"])
	assert.Equal(t, "Кафе", capturedBody["business_category"])

	activeIntegrations, ok := capturedBody["active_integrations"].([]interface{})
	require.True(t, ok, "active_integrations should be a list")
	assert.Len(t, activeIntegrations, 2)
	assert.Contains(t, activeIntegrations, "telegram")
	assert.Contains(t, activeIntegrations, "vk")
}

// TestChatProxy_OversizedBody_Rejected asserts the fresh-turn body cap. The
// message is valid and the bulk lives in an unknown padding field, so the
// decoder must scan past the cap to finish the object. The orchestrator is
// stubbed to succeed, so removing the MaxBytesReader line flips the response to
// 200 and contacts the orchestrator.
func TestChatProxy_OversizedBody_Rejected(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()

	orchContacted := false
	orchServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		orchContacted = true
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n\n"))
	}))
	defer orchServer.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(&domain.Business{ID: businessID, Name: "Кофейня"}, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	h := newChatProxyNoProject(mockBiz, mockInteg, &MockMessageRepository{}, orchServer.URL)

	filler := strings.Repeat("z", maxChatBodyBytes+1)
	body := `{"message":"hello","_pad":"` + filler + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conv-oversize", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", "conv-oversize")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.False(t, orchContacted, "orchestrator must not be contacted when the body exceeds the cap")
}

// TestChatProxy_LongMessageUnderCap_Accepted asserts a long-but-under-cap
// message still streams through, so the generous cap does not reject
// legitimate long chat messages.
func TestChatProxy_LongMessageUnderCap_Accepted(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()

	orchContacted := false
	orchServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		orchContacted = true
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n\n"))
	}))
	defer orchServer.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(&domain.Business{ID: businessID, Name: "Кофейня"}, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	h := newChatProxyNoProject(mockBiz, mockInteg, &MockMessageRepository{}, orchServer.URL)

	longMessage := strings.Repeat("a", 100*1024)
	body := `{"message":"` + longMessage + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conv-long", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", "conv-long")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.True(t, orchContacted, "under-cap long message must reach the orchestrator")
}

// TestChatProxy_StreamsSSE verifies that SSE events from the orchestrator
// are streamed back to the client unchanged.
func TestChatProxy_StreamsSSE(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()

	business := &domain.Business{
		ID:   businessID,
		Name: "Test",
	}

	orchServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"type\":\"text\",\"content\":\"hello\"}\n\ndata: {\"type\":\"done\"}\n\n"))
	}))
	defer orchServer.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)

	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	h := newChatProxyNoProject(mockBiz, mockInteg, &MockMessageRepository{}, orchServer.URL)

	reqBody := `{"message":"hi"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conv-456", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")

	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", "conv-456")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "text/event-stream", rr.Header().Get("Content-Type"))

	responseBody := rr.Body.String()
	assert.Contains(t, responseBody, `data: {"type":"text","content":"hello"}`)
	assert.Contains(t, responseBody, `data: {"type":"done"}`)
}

// TestChatProxy_FreshTurn_ErrorEvent_PersistsAssistantWithError covers the
// fresh-turn analog of TestChatProxy_Resume_ErrorEvent_TransitionsOff…:
// when the orchestrator emits only an SSE `error` event (e.g. upstream LLM
// 400), pre-fix nothing was persisted — neither text nor tool_calls — so the
// user message was orphaned and the next turn's loadHistory fed an OpenAI-
// format violation (consecutive user messages OR empty assistant content)
// causing the LLM to 400 every subsequent turn until manual DB cleanup.
//
// Post-fix: streamErrContent triggers the persist branch, the assistant
// Message lands with a non-empty content marker, and the chat keeps working.
func TestChatProxy_FreshTurn_ErrorEvent_PersistsAssistantWithError(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()
	business := &domain.Business{ID: businessID, Name: "Biz"}

	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"error","content":"openrouter chat: 400 Bad Request"}` + "\n\n"))
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	var created, updated []*domain.Message
	msgRepo := &MockMessageRepository{
		CreateFunc: func(_ context.Context, m *domain.Message) error {
			cp := *m
			created = append(created, &cp)
			return nil
		},
		UpdateFunc: func(_ context.Context, m *domain.Message) error {
			cp := *m
			updated = append(updated, &cp)
			return nil
		},
		ListByConversationIDFunc: func(_ context.Context, _ string, _, _ int) ([]domain.Message, error) {
			return nil, nil
		},
	}
	h := newChatProxyNoProject(mockBiz, mockInteg, msgRepo, orch.URL)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conv-err", strings.NewReader(`{"message":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", "conv-err")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), `"type":"error"`, "error event must be forwarded to the client")

	require.GreaterOrEqual(t, len(created), 2, "user + in_progress assistant placeholder must both be persisted")
	require.NotEmpty(t, updated, "the assistant placeholder must be finalized on error")
	var assistant *domain.Message
	for _, m := range updated {
		if m.Role == "assistant" {
			assistant = m
		}
	}
	require.NotNil(t, assistant, "assistant message must be finalized on error")
	assert.NotEmpty(t, assistant.Content, "assistant content must NOT be empty on error (poisons OpenAI history)")
	assert.Contains(t, assistant.Content, "openrouter chat", "error reason must be carried in content")
	assert.Equal(t, domain.MessageStatusError, assistant.Status)
	assert.Equal(t, "STREAM_ERROR", assistant.ErrorCode)
}

// TestChatProxy_NoBusiness verifies that a 404 is returned when the user
// has no business profile.
func TestChatProxy_NoBusiness(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(nil, domain.ErrBusinessNotFound)

	mockInteg := new(MockIntegrationService)

	h := newChatProxyNoProject(mockBiz, mockInteg, &MockMessageRepository{}, "http://unused")

	reqBody := `{"message":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conv-789", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")

	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", "conv-789")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusNotFound, rr.Code)

	var errResp map[string]string
	err := json.NewDecoder(rr.Body).Decode(&errResp)
	require.NoError(t, err)
	assert.Contains(t, errResp["error"], "business not found")
}

// TestChatProxy_CrossTenantConversation_Returns404 is the IDOR regression at the
// HTTP boundary: RequireBusinessAccess only authorized the caller against the
// {bizID} URL segment, so a member of organization A could POST a chat turn at a
// conversation ID owned by user/org B. The handler must map the ownership-gate
// outcome to a uniform 404 — and crucially the attacker's message must NOT be
// persisted into the victim conversation, nor the victim's history loaded.
//
// Reverting the gate in Turn.Run makes this fail: the status flips to 200 (the
// stream proceeds) and a user message is created against the victim conversation.
func TestChatProxy_CrossTenantConversation_Returns404(t *testing.T) {
	attackerUser := uuid.New()
	attackerBiz := uuid.New()
	victimUser := uuid.New()
	victimBiz := uuid.New()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, attackerBiz).
		Return(&domain.Business{ID: attackerBiz, Name: "Attacker Org"}, nil).Maybe()
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, attackerBiz).
		Return([]domain.Integration{}, nil).Maybe()

	convRepo := &MockConversationRepository{
		GetByIDFunc: func(_ context.Context, id string) (*domain.Conversation, error) {
			return &domain.Conversation{
				ID:         id,
				UserID:     victimUser.String(),
				BusinessID: victimBiz.String(),
			}, nil
		},
	}

	var createCalls, listCalls int
	msgRepo := &MockMessageRepository{
		CreateFunc:               func(_ context.Context, _ *domain.Message) error { createCalls++; return nil },
		ListByConversationIDFunc: func(_ context.Context, _ string, _, _ int) ([]domain.Message, error) { listCalls++; return nil, nil },
	}

	h := NewChatProxyHandler(mockBiz, mockInteg, &noopProjectService{}, convRepo, msgRepo,
		&MockPendingToolCallRepository{}, nil, nil, nil, nil,
		orchestratorclient.New("http://unused", nil), nil, nil, 0)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/victim-conv", strings.NewReader(`{"message":"leak it"}`))
	req.Header.Set("Content-Type", "application/json")
	ctx := chatProxyBizCtx(attackerBiz, attackerUser)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", "victim-conv")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusNotFound, rr.Code, "cross-tenant chat must be a uniform 404")
	var errResp map[string]string
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&errResp))
	assert.Contains(t, errResp["error"], "conversation not found")
	assert.Zero(t, createCalls, "attacker message must not be persisted into the victim conversation")
	assert.Zero(t, listCalls, "victim history must not be loaded")
}

// TestChatProxy_OrchestratorDown verifies that a 502 is returned when the
// orchestrator is unreachable.
func TestChatProxy_OrchestratorDown(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()

	business := &domain.Business{
		ID:   businessID,
		Name: "Test",
	}

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)

	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	h := newChatProxyNoProject(mockBiz, mockInteg, &MockMessageRepository{}, "http://127.0.0.1:1")

	reqBody := `{"message":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conv-000", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")

	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", "conv-000")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusBadGateway, rr.Code)

	var errResp map[string]string
	err := json.NewDecoder(rr.Body).Decode(&errResp)
	require.NoError(t, err)
	assert.Contains(t, errResp["error"], "orchestrator unavailable")
}

// TestChatProxy_ProjectEnrichment_WithoutProject — Behavior 1: when
// conversation.project_id is null, orchestrator request
// contains empty project_* fields and an empty allowed_tools slice.
func TestChatProxy_ProjectEnrichment_WithoutProject(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()
	conversationID := "conv-np-1"

	business := &domain.Business{ID: businessID, Name: "Biz"}

	var captured map[string]interface{}
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(body, &captured))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n\n"))
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	convRepo := &MockConversationRepository{
		GetByIDFunc: func(_ context.Context, id string) (*domain.Conversation, error) {
			assert.Equal(t, conversationID, id)
			return &domain.Conversation{ID: id, UserID: userID.String(), BusinessID: businessID.String(), ProjectID: nil}, nil
		},
	}
	proj := &noopProjectService{
		GetByIDFunc: func(_ context.Context, _, _ uuid.UUID) (*domain.Project, error) {
			t.Fatal("projectService.GetByID should not be called when conversation.ProjectID is nil")
			return nil, nil
		},
	}
	h := NewChatProxyHandler(mockBiz, mockInteg, proj, convRepo, &MockMessageRepository{}, &MockPendingToolCallRepository{}, nil, nil, nil, nil, orchestratorclient.New(orch.URL, nil), nil, nil, 0)

	body := `{"message":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/"+conversationID, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", conversationID)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	require.NotNil(t, captured, "orchestrator request body should be captured")

	assert.Equal(t, "", captured["project_id"])
	assert.Equal(t, "", captured["project_name"])
	assert.Equal(t, "", captured["project_system_prompt"])
	assert.Equal(t, "", captured["project_whitelist_mode"])
	allowedTools, ok := captured["project_allowed_tools"].([]interface{})
	require.True(t, ok, "project_allowed_tools must be a JSON array; got: %T", captured["project_allowed_tools"])
	assert.Empty(t, allowedTools)
}

// TestChatProxy_ProjectEnrichment_WithProjectExplicitWhitelist covers Behavior 2:
// the project's name, system prompt, whitelist_mode and allowed_tools are
// forwarded to the orchestrator verbatim.
func TestChatProxy_ProjectEnrichment_WithProjectExplicitWhitelist(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()
	projectID := uuid.New()
	conversationID := "conv-p-1"

	business := &domain.Business{ID: businessID, Name: "Biz"}

	var captured map[string]interface{}
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(body, &captured))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n\n"))
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	projIDStr := projectID.String()
	convRepo := &MockConversationRepository{
		GetByIDFunc: func(_ context.Context, _ string) (*domain.Conversation, error) {
			return &domain.Conversation{ID: conversationID, UserID: userID.String(), BusinessID: businessID.String(), ProjectID: &projIDStr}, nil
		},
	}
	proj := &noopProjectService{
		GetByIDFunc: func(_ context.Context, bizID, pid uuid.UUID) (*domain.Project, error) {
			assert.Equal(t, businessID, bizID)
			assert.Equal(t, projectID, pid)
			return &domain.Project{
				ID:            projectID,
				BusinessID:    businessID,
				Name:          "Отзывы",
				SystemPrompt:  "Отвечай вежливо",
				WhitelistMode: domain.WhitelistModeExplicit,
				AllowedTools:  []string{tools.TelegramSendChannelPost},
			}, nil
		},
	}
	h := NewChatProxyHandler(mockBiz, mockInteg, proj, convRepo, &MockMessageRepository{}, &MockPendingToolCallRepository{}, nil, nil, nil, nil, orchestratorclient.New(orch.URL, nil), nil, nil, 0)

	body := `{"message":"hi"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/"+conversationID, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", conversationID)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	require.NotNil(t, captured)

	assert.Equal(t, projectID.String(), captured["project_id"])
	assert.Equal(t, "Отзывы", captured["project_name"])
	assert.Equal(t, "Отвечай вежливо", captured["project_system_prompt"])
	assert.Equal(t, "explicit", captured["project_whitelist_mode"])
	allowedTools, ok := captured["project_allowed_tools"].([]interface{})
	require.True(t, ok)
	require.Len(t, allowedTools, 1)
	assert.Equal(t, tools.TelegramSendChannelPost, allowedTools[0])
}

// TestChatProxy_ScannerBuffer_HandlesLargeToolResult: the
// SSE scanner buffer was bumped from 64KB to 1MB so large tool_result / pending
// batch payloads do not trigger a bufio.ErrTooLong during streaming.
// We stream a ~512KB tool_result event and assert the handler consumes it
// without a scanner error and persists the assistant Message with a single
// ToolResult whose payload matches.
func TestChatProxy_ScannerBuffer_HandlesLargeToolResult(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()

	business := &domain.Business{ID: businessID, Name: "Biz"}

	bigText := strings.Repeat("a", 500_000)
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`data: {"type":"tool_call","tool_call_id":"toolu_big","tool_name":"telegram__send_channel_post","tool_args":{"text":"x"}}` + "\n\n"))
		payload := map[string]interface{}{"type": "tool_result", "tool_call_id": "toolu_big", "tool_name": tools.TelegramSendChannelPost, "result": map[string]interface{}{"echo": bigText}}
		b, _ := json.Marshal(payload)
		_, _ = w.Write([]byte("data: "))
		_, _ = w.Write(b)
		_, _ = w.Write([]byte("\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n\n"))
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	var persistedMsg *domain.Message
	msgRepo := &MockMessageRepository{
		UpdateFunc: func(_ context.Context, m *domain.Message) error {
			if m.Role == "assistant" {
				persistedMsg = m
			}
			return nil
		},
	}
	h := newChatProxyNoProject(mockBiz, mockInteg, msgRepo, orch.URL)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conv-big", strings.NewReader(`{"message":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", "conv-big")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	require.NotNil(t, persistedMsg, "assistant message should be finalized")
	require.Len(t, persistedMsg.ToolResults, 1, "the large tool_result should be captured without truncation")
	inner, ok := persistedMsg.ToolResults[0].Content["echo"].(string)
	require.True(t, ok)
	assert.Equal(t, 500_000, len(inner), "payload must round-trip the full 500K chars")
}

// TestChatProxy_NoSyntheticToolCallID — anti-footgun #4: the
// synthetic "tc-N" ID generator was removed; chat_proxy propagates the LLM's
// real tool_call.id verbatim from the orchestrator's SSE event.
func TestChatProxy_NoSyntheticToolCallID(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()

	business := &domain.Business{ID: businessID, Name: "Biz"}

	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"tool_call","tool_call_id":"toolu_abc123","tool_name":"telegram__send_channel_post","tool_args":{"text":"x"}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"type":"tool_result","tool_call_id":"toolu_abc123","tool_name":"telegram__send_channel_post","result":{"ok":true}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"type":"done"}` + "\n\n"))
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	var persistedMsg *domain.Message
	msgRepo := &MockMessageRepository{
		UpdateFunc: func(_ context.Context, m *domain.Message) error {
			if m.Role == "assistant" {
				persistedMsg = m
			}
			return nil
		},
	}
	h := newChatProxyNoProject(mockBiz, mockInteg, msgRepo, orch.URL)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conv-tcn", strings.NewReader(`{"message":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", "conv-tcn")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	require.NotNil(t, persistedMsg)
	require.Len(t, persistedMsg.ToolCalls, 1)
	assert.Equal(t, "toolu_abc123", persistedMsg.ToolCalls[0].ID, "ToolCall.ID must be the LLM's real id, not a synthetic tc-N")
	require.Len(t, persistedMsg.ToolResults, 1)
	assert.Equal(t, "toolu_abc123", persistedMsg.ToolResults[0].ToolCallID, "ToolResult must correlate by the real call_id, not by name")
}

// TestChatProxy_ToolApprovalRequired_PersistsPendingApprovalMessage covers the
// pause-time persistence branch: on tool_approval_required, chat_proxy
// persists an assistant Message with Status=pending_approval, ToolCalls marked
// Status=pending_approval and ApprovalID=<batchID>-<callID>, and forwards the
// SSE event to the client before closing the stream.
func TestChatProxy_ToolApprovalRequired_PersistsPendingApprovalMessage(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()

	business := &domain.Business{ID: businessID, Name: "Biz"}

	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"text","content":"Here I'll post:"}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"type":"tool_call","tool_call_id":"toolu_abc","tool_name":"telegram__send_channel_post","tool_args":{"text":"привет"}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"type":"tool_approval_required","batch_id":"batch-1","calls":[{"call_id":"toolu_abc","tool_name":"telegram__send_channel_post","args":{"text":"привет"},"editable_fields":["text"],"floor":"manual"}]}` + "\n\n"))
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	var placeholderMsg, persistedMsg *domain.Message
	msgRepo := &MockMessageRepository{
		CreateFunc: func(_ context.Context, m *domain.Message) error {
			if m.Role == "assistant" {
				placeholderMsg = m
			}
			return nil
		},
		UpdateFunc: func(_ context.Context, m *domain.Message) error {
			persistedMsg = m
			return nil
		},
	}
	h := newChatProxyNoProject(mockBiz, mockInteg, msgRepo, orch.URL)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conv-pause", strings.NewReader(`{"message":"post something"}`))
	req.Header.Set("Content-Type", "application/json")
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", "conv-pause")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), `"type":"tool_approval_required"`)
	assert.Contains(t, rr.Body.String(), `"batch_id":"batch-1"`)

	require.NotNil(t, placeholderMsg, "an in_progress assistant placeholder must be reserved before the stream opens")
	assert.Equal(t, domain.MessageStatusInProgress, placeholderMsg.Status)

	require.NotNil(t, persistedMsg, "assistant message must be finalized at pause time")
	assert.Equal(t, placeholderMsg.ID, persistedMsg.ID, "the pause finalize must reuse the reserved placeholder _id")
	assert.Equal(t, domain.MessageStatusPendingApproval, persistedMsg.Status)
	assert.Equal(t, "Here I'll post:", persistedMsg.Content)
	require.Len(t, persistedMsg.ToolCalls, 1)
	assert.Equal(t, "toolu_abc", persistedMsg.ToolCalls[0].ID)
	assert.Equal(t, "batch-1-toolu_abc", persistedMsg.ToolCalls[0].ApprovalID, "ApprovalID format is <batchID>-<callID>")
	assert.Equal(t, domain.ToolCallStatusPending, persistedMsg.ToolCalls[0].Status)
	assert.Empty(t, persistedMsg.ToolResults, "no tool results yet at pause time")
}

// --- implicit-resume + explicit-resume tests ---

// TestChatProxy_Resume_AppendsToExistingMessage covers the happy path for
// explicit resume: client POSTs /chat/{id} with X-Onevoice-Resume-Batch-Id;
// the proxy forwards to /chat/{id}/resume?batch_id=..., the orchestrator
// emits tool_result events and done, the SAME assistant Message is updated
// (not a new one), and Status transitions to complete.
func TestChatProxy_Resume_AppendsToExistingMessage(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()
	convID := "conv-resume"

	business := &domain.Business{ID: businessID, Name: "Biz"}

	activeMsg := &domain.Message{
		ID:             "msg-1",
		ConversationID: convID,
		Role:           "assistant",
		Content:        "Here I'll post:",
		ToolCalls: []domain.ToolCall{
			{ID: "call-a", Name: tools.TelegramSendChannelPost, Arguments: map[string]interface{}{"text": "x"}, Status: domain.ToolCallStatusPending},
			{ID: "call-b", Name: tools.VKPublishPost, Arguments: map[string]interface{}{"text": "x"}, Status: domain.ToolCallStatusPending},
		},
		Status: domain.MessageStatusPendingApproval,
	}

	orchHits := 0
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		orchHits++
		assert.Contains(t, r.URL.Path, "/chat/"+convID+"/resume")
		assert.Equal(t, "batch-1", r.URL.Query().Get("batch_id"))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"tool_result","tool_call_id":"call-a","tool_name":"telegram__send_channel_post","result":{"ok":true}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"type":"tool_result","tool_call_id":"call-b","tool_name":"vk__publish_post","result":{"ok":true}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"type":"text","content":"Done!"}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"type":"done"}` + "\n\n"))
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	var persistedUpdates []*domain.Message
	msgRepo := &MockMessageRepository{
		FindByConversationActiveFunc: func(_ context.Context, id string) (*domain.Message, error) {
			assert.Equal(t, convID, id)
			cp := *activeMsg
			return &cp, nil
		},
		UpdateFunc: func(_ context.Context, m *domain.Message) error {
			cp := *m
			cp.ToolCalls = append([]domain.ToolCall{}, m.ToolCalls...)
			cp.ToolResults = append([]domain.ToolResult{}, m.ToolResults...)
			persistedUpdates = append(persistedUpdates, &cp)
			return nil
		},
	}
	pendingRepo := &MockPendingToolCallRepository{
		GetByBatchIDFunc: func(_ context.Context, id string) (*domain.PendingToolCallBatch, error) {
			assert.Equal(t, "batch-1", id)
			return &domain.PendingToolCallBatch{ID: "batch-1", ConversationID: convID, BusinessID: businessID.String(), UserID: userID.String(), Status: "resolving"}, nil
		},
	}

	convRepo := &MockConversationRepository{
		GetByIDFunc: func(_ context.Context, id string) (*domain.Conversation, error) {
			return &domain.Conversation{ID: id, UserID: userID.String(), BusinessID: businessID.String(), ProjectID: nil}, nil
		},
	}
	h := NewChatProxyHandler(mockBiz, mockInteg, &noopProjectService{}, convRepo, msgRepo, pendingRepo, nil, nil, nil, nil, orchestratorclient.New(orch.URL, nil), nil, nil, 0)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/"+convID, strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ResumeBatchHeader, "batch-1")
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", convID)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 1, orchHits, "orchestrator's resume endpoint must be invoked")

	require.NotEmpty(t, persistedUpdates)
	final := persistedUpdates[len(persistedUpdates)-1]
	assert.Equal(t, "msg-1", final.ID, "same message ID preserved")
	assert.Equal(t, domain.MessageStatusComplete, final.Status)
	require.Len(t, final.ToolResults, 2)
	require.Len(t, final.ToolCalls, 2)
	assert.Equal(t, domain.ToolCallStatusApproved, final.ToolCalls[0].Status)
	assert.Equal(t, domain.ToolCallStatusApproved, final.ToolCalls[1].Status)
	assert.Contains(t, final.Content, "Done!", "post-tool text appended to Content")
}

// TestChatProxy_Resume_NoActiveApproval_EmitsInlineError covers the guard in
// streamResume: if the header points at a batch that does not exist (or has
// the wrong conversation_id), we emit an inline SSE error and close — we
// never call the orchestrator.
func TestChatProxy_Resume_NoActiveApproval_EmitsInlineError(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()
	convID := "conv-resume-missing"

	business := &domain.Business{ID: businessID, Name: "Biz"}

	activeMsg := &domain.Message{
		ID: "msg-1", ConversationID: convID, Role: "assistant",
		Status: domain.MessageStatusPendingApproval,
	}

	orchHits := 0
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		orchHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	msgRepo := &MockMessageRepository{
		FindByConversationActiveFunc: func(_ context.Context, _ string) (*domain.Message, error) {
			return activeMsg, nil
		},
	}
	pendingRepo := &MockPendingToolCallRepository{
		GetByBatchIDFunc: func(_ context.Context, _ string) (*domain.PendingToolCallBatch, error) {
			return nil, domain.ErrBatchNotFound
		},
	}
	convRepo := &MockConversationRepository{
		GetByIDFunc: func(_ context.Context, id string) (*domain.Conversation, error) {
			return &domain.Conversation{ID: id, UserID: userID.String(), BusinessID: businessID.String()}, nil
		},
	}
	h := NewChatProxyHandler(mockBiz, mockInteg, &noopProjectService{}, convRepo, msgRepo, pendingRepo, nil, nil, nil, nil, orchestratorclient.New(orch.URL, nil), nil, nil, 0)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/"+convID, strings.NewReader(`{}`))
	req.Header.Set(ResumeBatchHeader, "batch-missing")
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", convID)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 0, orchHits, "orchestrator must NOT be invoked when the batch is missing")
	assert.Contains(t, rr.Body.String(), "no_active_approval_for_conversation")
}

// TestChatProxy_Resume_ErrorEvent_TransitionsOffPendingApproval covers the
// resume-path bug where an LLM error / ctx cancellation / max-iterations cap
// during the post-resolve agent loop emitted SSE `error` and closed the stream
// without ever sending `done`. Pre-fix the assistant Message stayed in
// pending_approval forever, so the next POST /chat hit the gate's
// "turn_already_in_progress" branch and the conversation was permanently stuck
// behind a hanging loader. After the fix: the error event flips Status to
// error (Content / ToolCall statuses preserved) so the chat unblocks.
func TestChatProxy_Resume_ErrorEvent_TransitionsOffPendingApproval(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()
	convID := "conv-resume-error"

	business := &domain.Business{ID: businessID, Name: "Biz"}

	activeMsg := &domain.Message{
		ID:             "msg-stuck",
		ConversationID: convID,
		Role:           "assistant",
		Content:        "",
		ToolCalls: []domain.ToolCall{
			{ID: "call-a", Name: tools.TelegramSendChannelPost, Arguments: map[string]interface{}{"text": "x"}, Status: domain.ToolCallStatusPending},
		},
		Status: domain.MessageStatusPendingApproval,
	}

	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"tool_rejected","tool_call_id":"call-a","tool_name":"telegram__send_channel_post","content":"user_rejected"}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"type":"error","content":"context canceled"}` + "\n\n"))
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	var persistedUpdates []*domain.Message
	msgRepo := &MockMessageRepository{
		FindByConversationActiveFunc: func(_ context.Context, _ string) (*domain.Message, error) {
			cp := *activeMsg
			cp.ToolCalls = append([]domain.ToolCall{}, activeMsg.ToolCalls...)
			return &cp, nil
		},
		UpdateFunc: func(_ context.Context, m *domain.Message) error {
			cp := *m
			cp.ToolCalls = append([]domain.ToolCall{}, m.ToolCalls...)
			cp.ToolResults = append([]domain.ToolResult{}, m.ToolResults...)
			persistedUpdates = append(persistedUpdates, &cp)
			return nil
		},
	}
	pendingRepo := &MockPendingToolCallRepository{
		GetByBatchIDFunc: func(_ context.Context, _ string) (*domain.PendingToolCallBatch, error) {
			return &domain.PendingToolCallBatch{ID: "batch-1", ConversationID: convID, BusinessID: businessID.String(), UserID: userID.String(), Status: "resolving"}, nil
		},
	}
	convRepo := &MockConversationRepository{
		GetByIDFunc: func(_ context.Context, id string) (*domain.Conversation, error) {
			return &domain.Conversation{ID: id, UserID: userID.String(), BusinessID: businessID.String(), ProjectID: nil}, nil
		},
	}
	h := NewChatProxyHandler(mockBiz, mockInteg, &noopProjectService{}, convRepo, msgRepo, pendingRepo, nil, nil, nil, nil, orchestratorclient.New(orch.URL, nil), nil, nil, 0)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/"+convID, strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ResumeBatchHeader, "batch-1")
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", convID)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), `"type":"error"`)

	require.NotEmpty(t, persistedUpdates, "Update must be called when error event fires")
	final := persistedUpdates[len(persistedUpdates)-1]
	assert.Equal(t, "msg-stuck", final.ID, "same message ID preserved")
	assert.Equal(t, domain.MessageStatusError, final.Status, "error must clear pending_approval")
	assert.Equal(t, "STREAM_ERROR", final.ErrorCode)
	require.Len(t, final.ToolCalls, 1)
	assert.Equal(t, domain.ToolCallStatusRejected, final.ToolCalls[0].Status, "tool_rejected status preserved")
}

// TestChatProxy_Resume_StreamEndedWithoutDone_TransitionsOffPendingApproval
// covers the fall-through path: the orchestrator closes the connection after
// streaming non-terminal events (e.g. tool_rejected) but never emits an error
// or done event. Pre-fix the partial-state Update kept Status=pending_approval
// → conversation stuck. Post-fix: status flips to complete on stream-end too.
func TestChatProxy_Resume_StreamEndedWithoutDone_TransitionsOffPendingApproval(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()
	convID := "conv-resume-no-done"

	business := &domain.Business{ID: businessID, Name: "Biz"}

	activeMsg := &domain.Message{
		ID:             "msg-stuck-2",
		ConversationID: convID,
		Role:           "assistant",
		ToolCalls: []domain.ToolCall{
			{ID: "call-a", Name: tools.TelegramSendChannelPost, Arguments: map[string]interface{}{}, Status: domain.ToolCallStatusPending},
		},
		Status: domain.MessageStatusPendingApproval,
	}

	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"tool_rejected","tool_call_id":"call-a","tool_name":"telegram__send_channel_post","content":"user_rejected"}` + "\n\n"))
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	var persistedUpdates []*domain.Message
	msgRepo := &MockMessageRepository{
		FindByConversationActiveFunc: func(_ context.Context, _ string) (*domain.Message, error) {
			cp := *activeMsg
			cp.ToolCalls = append([]domain.ToolCall{}, activeMsg.ToolCalls...)
			return &cp, nil
		},
		UpdateFunc: func(_ context.Context, m *domain.Message) error {
			cp := *m
			cp.ToolCalls = append([]domain.ToolCall{}, m.ToolCalls...)
			persistedUpdates = append(persistedUpdates, &cp)
			return nil
		},
	}
	pendingRepo := &MockPendingToolCallRepository{
		GetByBatchIDFunc: func(_ context.Context, _ string) (*domain.PendingToolCallBatch, error) {
			return &domain.PendingToolCallBatch{ID: "batch-1", ConversationID: convID, BusinessID: businessID.String(), UserID: userID.String(), Status: "resolving"}, nil
		},
	}
	convRepo := &MockConversationRepository{
		GetByIDFunc: func(_ context.Context, id string) (*domain.Conversation, error) {
			return &domain.Conversation{ID: id, UserID: userID.String(), BusinessID: businessID.String(), ProjectID: nil}, nil
		},
	}
	h := NewChatProxyHandler(mockBiz, mockInteg, &noopProjectService{}, convRepo, msgRepo, pendingRepo, nil, nil, nil, nil, orchestratorclient.New(orch.URL, nil), nil, nil, 0)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/"+convID, strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ResumeBatchHeader, "batch-1")
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", convID)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	require.NotEmpty(t, persistedUpdates, "Update must run on stream-end-without-done")
	final := persistedUpdates[len(persistedUpdates)-1]
	assert.Equal(t, domain.MessageStatusError, final.Status, "premature EOF must fail and clear pending_approval")
	assert.Equal(t, "STREAM_INTERRUPTED", final.ErrorCode)
	assert.Contains(t, rr.Body.String(), "STREAM_INTERRUPTED")
	require.Len(t, final.ToolCalls, 1)
	assert.Equal(t, domain.ToolCallStatusRejected, final.ToolCalls[0].Status, "tool_rejected status preserved on fall-through")
}

// TestChatProxy_ImplicitResume_InProgressMessage_Rejoins case (b):
// no resume header, but the conversation has an in_progress message AND a
// resolving batch → implicit rejoin via the orchestrator's resume endpoint.
func TestChatProxy_ImplicitResume_InProgressMessage_Rejoins(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()
	convID := "conv-implicit"

	business := &domain.Business{ID: businessID, Name: "Biz"}

	activeMsg := &domain.Message{
		ID: "msg-2", ConversationID: convID, Role: "assistant",
		Status: domain.MessageStatusInProgress,
		ToolCalls: []domain.ToolCall{
			{ID: "call-x", Name: tools.TelegramSendChannelPost, Status: domain.ToolCallStatusPending},
		},
	}

	orchHits := 0
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		orchHits++
		assert.Equal(t, "batch-resolving", r.URL.Query().Get("batch_id"))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"done"}` + "\n\n"))
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	createCalls := 0
	updateCalls := 0
	msgRepo := &MockMessageRepository{
		FindByConversationActiveFunc: func(_ context.Context, _ string) (*domain.Message, error) {
			cp := *activeMsg
			return &cp, nil
		},
		CreateFunc: func(_ context.Context, _ *domain.Message) error { createCalls++; return nil },
		UpdateFunc: func(_ context.Context, m *domain.Message) error {
			updateCalls++
			assert.Equal(t, "msg-2", m.ID)
			return nil
		},
	}
	pendingRepo := &MockPendingToolCallRepository{
		ListPendingByConversationFunc: func(_ context.Context, _ string) ([]*domain.PendingToolCallBatch, error) {
			return []*domain.PendingToolCallBatch{
				{ID: "batch-resolving", ConversationID: convID, BusinessID: businessID.String(), UserID: userID.String(), Status: "resolving"},
			}, nil
		},
		GetByBatchIDFunc: func(_ context.Context, id string) (*domain.PendingToolCallBatch, error) {
			assert.Equal(t, "batch-resolving", id)
			return &domain.PendingToolCallBatch{ID: "batch-resolving", ConversationID: convID, BusinessID: businessID.String(), UserID: userID.String(), Status: "resolving"}, nil
		},
	}
	convRepo := &MockConversationRepository{
		GetByIDFunc: func(_ context.Context, id string) (*domain.Conversation, error) {
			return &domain.Conversation{ID: id, UserID: userID.String(), BusinessID: businessID.String()}, nil
		},
	}
	h := NewChatProxyHandler(mockBiz, mockInteg, &noopProjectService{}, convRepo, msgRepo, pendingRepo, nil, nil, nil, nil, orchestratorclient.New(orch.URL, nil), nil, nil, 0)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/"+convID, strings.NewReader(`{"message":"(empty resume body)"}`))
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", convID)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 1, orchHits, "orchestrator resume must be invoked")
	assert.Equal(t, 0, createCalls, "no new Message should be created on implicit resume")
	assert.GreaterOrEqual(t, updateCalls, 1, "Update should be called at least once on done")
}

// TestChatProxy_Reconnect_PendingBatch_ReEmitsApprovalEvent case (c):
// no resume header, an active pending_approval message, and a batch still in
// status="pending" → re-emit the stored tool_approval_required event from the
// batch document so the UI re-hydrates. Orchestrator is NOT invoked.
func TestChatProxy_Reconnect_PendingBatch_ReEmitsApprovalEvent(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()
	convID := "conv-pending-reconnect"

	business := &domain.Business{ID: businessID, Name: "Biz"}

	activeMsg := &domain.Message{
		ID: "msg-3", ConversationID: convID, Role: "assistant",
		Status: domain.MessageStatusPendingApproval,
	}

	orchHits := 0
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		orchHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	msgRepo := &MockMessageRepository{
		FindByConversationActiveFunc: func(_ context.Context, _ string) (*domain.Message, error) {
			return activeMsg, nil
		},
	}
	pendingRepo := &MockPendingToolCallRepository{
		ListPendingByConversationFunc: func(_ context.Context, _ string) ([]*domain.PendingToolCallBatch, error) {
			return []*domain.PendingToolCallBatch{
				{
					ID: "batch-pending", ConversationID: convID, MessageID: "msg-3", Status: "pending",
					Calls: []domain.PendingCall{
						{CallID: "call-p", ToolName: tools.TelegramSendChannelPost, Arguments: map[string]interface{}{"text": "hi"}},
					},
				},
			}, nil
		},
	}
	convRepo := &MockConversationRepository{
		GetByIDFunc: func(_ context.Context, id string) (*domain.Conversation, error) {
			return &domain.Conversation{ID: id, UserID: userID.String(), BusinessID: businessID.String()}, nil
		},
	}
	h := NewChatProxyHandler(mockBiz, mockInteg, &noopProjectService{}, convRepo, msgRepo, pendingRepo, nil, nil, nil, nil, orchestratorclient.New(orch.URL, nil), nil, nil, 0)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/"+convID, strings.NewReader(`{}`))
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", convID)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 0, orchHits, "orchestrator must NOT be invoked; the event is re-emitted from the stored batch")
	assert.Contains(t, rr.Body.String(), `"type":"tool_approval_required"`)
	assert.Contains(t, rr.Body.String(), `"batch_id":"batch-pending"`)
	assert.Contains(t, rr.Body.String(), `"call_id":"call-p"`)
}

// TestChatProxy_OrphanActive_NoBatch_SelfHealsInsteadOfDeadEnd
// case (d): an active message whose approval batch already resolved (or
// vanished) but whose resume never wrote back. The gate must self-heal —
// finalize the stranded message and proceed as a fresh turn — instead of
// dead-ending every later request with turn_already_in_progress. (Empty body
// here means the fresh turn then short-circuits on missing message; the point
// is the dead-end is gone and the orphan was finalized.)
func TestChatProxy_OrphanActive_NoBatch_SelfHealsInsteadOfDeadEnd(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()
	convID := "conv-orphan"

	business := &domain.Business{ID: businessID, Name: "Biz"}

	activeMsg := &domain.Message{
		ID: "msg-orphan", ConversationID: convID, Role: "assistant",
		Status: domain.MessageStatusPendingApproval,
		ToolCalls: []domain.ToolCall{
			{ID: "tc_a", Name: "yandex_business__update_hours", Status: domain.ToolCallStatusPending},
		},
	}

	orchHits := 0
	orch := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		orchHits++
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	var healed *domain.Message
	msgRepo := &MockMessageRepository{
		FindByConversationActiveFunc: func(_ context.Context, _ string) (*domain.Message, error) {
			return activeMsg, nil
		},
		UpdateFunc: func(_ context.Context, m *domain.Message) error {
			healed = m
			return nil
		},
	}
	pendingRepo := &MockPendingToolCallRepository{
		ListPendingByConversationFunc: func(_ context.Context, _ string) ([]*domain.PendingToolCallBatch, error) {
			return nil, nil
		},
	}
	convRepo := &MockConversationRepository{
		GetByIDFunc: func(_ context.Context, id string) (*domain.Conversation, error) {
			return &domain.Conversation{ID: id, UserID: userID.String(), BusinessID: businessID.String()}, nil
		},
	}
	h := NewChatProxyHandler(mockBiz, mockInteg, &noopProjectService{}, convRepo, msgRepo, pendingRepo, nil, nil, nil, nil, orchestratorclient.New(orch.URL, nil), nil, nil, 0)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/"+convID, strings.NewReader(`{}`))
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", convID)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	// Dead-end is gone: no turn_already_in_progress. Empty body → fresh turn
	// short-circuits with 400 "message is required".
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.NotContains(t, rr.Body.String(), "turn_already_in_progress")
	assert.Equal(t, 0, orchHits)

	// The stranded message was finalized so the conversation is usable again.
	require.NotNil(t, healed, "stranded message must be finalized")
	assert.Equal(t, domain.MessageStatusComplete, healed.Status)
	assert.Equal(t, domain.ToolCallStatusPending, healed.ToolCalls[0].Status, "a missing batch cannot prove approval")
	assert.Empty(t, healed.ToolResults, "recovery cannot invent an execution result")
}

// TestChatProxy_ToolApprovalRequired_NoErrorIfPersistFails covers the
// best-effort fallback: even if the Message insert fails (e.g. duplicate _id
// from a prior crash), the client still receives the tool_approval_required
// event so the approval card hydrates via GET /messages later.
func TestChatProxy_ToolApprovalRequired_NoErrorIfPersistFails(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()

	business := &domain.Business{ID: businessID, Name: "Biz"}

	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"tool_approval_required","batch_id":"batch-2","calls":[{"call_id":"toolu_fail","tool_name":"vk__publish_post","args":{"text":"x"},"floor":"manual"}]}` + "\n\n"))
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	msgRepo := &MockMessageRepository{
		CreateFunc: func(_ context.Context, m *domain.Message) error {
			if m.Role == "assistant" {
				return fmt.Errorf("simulated persist failure")
			}
			return nil
		},
	}
	h := newChatProxyNoProject(mockBiz, mockInteg, msgRepo, orch.URL)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conv-fail", strings.NewReader(`{"message":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", "conv-fail")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), `"type":"tool_approval_required"`)
	assert.NotContains(t, rr.Body.String(), `"type":"error"`)
}

// TestChatProxy_ProjectEnrichment_StaleProjectID covers Behavior 3: when the
// project_id on the conversation points to a deleted / missing project, the
// proxy logs a warning and falls back to the no-project path — the chat still
// succeeds and the orchestrator sees empty project_* fields.
func TestChatProxy_ProjectEnrichment_StaleProjectID(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()
	projectID := uuid.New()
	conversationID := "conv-stale-1"

	business := &domain.Business{ID: businessID, Name: "Biz"}

	var captured map[string]interface{}
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(body, &captured))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n\n"))
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	projIDStr := projectID.String()
	convRepo := &MockConversationRepository{
		GetByIDFunc: func(_ context.Context, _ string) (*domain.Conversation, error) {
			return &domain.Conversation{ID: conversationID, UserID: userID.String(), BusinessID: businessID.String(), ProjectID: &projIDStr}, nil
		},
	}
	proj := &noopProjectService{
		GetByIDFunc: func(_ context.Context, _, _ uuid.UUID) (*domain.Project, error) {
			return nil, domain.ErrProjectNotFound
		},
	}
	h := NewChatProxyHandler(mockBiz, mockInteg, proj, convRepo, &MockMessageRepository{}, &MockPendingToolCallRepository{}, nil, nil, nil, nil, orchestratorclient.New(orch.URL, nil), nil, nil, 0)

	body := `{"message":"hi"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/"+conversationID, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", conversationID)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	require.NotNil(t, captured)
	assert.Equal(t, "", captured["project_id"])
	assert.Equal(t, "", captured["project_name"])
	assert.Equal(t, "", captured["project_whitelist_mode"])
}

// TestChatProxy_ForwardsPhase16Fields — the proxy MUST forward five keys
// to the orchestrator on every fresh-turn request — user_id (JWT subject),
// message_id (the reserved assistant ID), tier, business_approvals (from
// Business.ToolApprovals()), project_approval_overrides (from
// project.ApprovalOverrides). Without these, the orchestrator persists
// PendingToolCallBatch with empty IDs and approval-card hydration is impossible.
func TestChatProxy_ForwardsPhase16Fields(t *testing.T) {
	t.Run("with project — all five keys present and populated", func(t *testing.T) {
		userID := uuid.New()
		businessID := uuid.New()
		projectID := uuid.New()
		conversationID := "conv-p16-1"

		business := &domain.Business{
			ID:   businessID,
			Name: "Biz",
			Settings: map[string]interface{}{
				"tool_approvals": map[string]interface{}{
					tools.TelegramSendChannelPost: "manual",
				},
			},
		}

		var captured map[string]interface{}
		orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(body, &captured))
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n\n"))
		}))
		defer orch.Close()

		mockBiz := new(MockBusinessService)
		mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
		mockInteg := new(MockIntegrationService)
		mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

		var capturedAssistantID string
		msgRepo := &MockMessageRepository{
			CreateFunc: func(_ context.Context, m *domain.Message) error {
				if m.Role == domain.MessageRoleAssistant && m.Status == domain.MessageStatusInProgress {
					capturedAssistantID = m.ID
				}
				return nil
			},
		}

		projIDStr := projectID.String()
		convRepo := &MockConversationRepository{
			GetByIDFunc: func(_ context.Context, _ string) (*domain.Conversation, error) {
				return &domain.Conversation{ID: conversationID, UserID: userID.String(), BusinessID: businessID.String(), ProjectID: &projIDStr}, nil
			},
		}
		proj := &noopProjectService{
			GetByIDFunc: func(_ context.Context, bizID, pid uuid.UUID) (*domain.Project, error) {
				assert.Equal(t, businessID, bizID)
				assert.Equal(t, projectID, pid)
				return &domain.Project{
					ID:         projectID,
					BusinessID: businessID,
					Name:       "Отзывы",
					ApprovalOverrides: map[string]domain.ToolFloor{
						tools.VKPublishPost: "auto",
					},
				}, nil
			},
		}
		h := NewChatProxyHandler(mockBiz, mockInteg, proj, convRepo, msgRepo, &MockPendingToolCallRepository{}, nil, nil, nil, nil, orchestratorclient.New(orch.URL, nil), nil, nil, 0)

		body := `{"message":"hi"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/"+conversationID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		ctx := chatProxyBizCtx(businessID, userID)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("conversationID", conversationID)
		ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
		req = req.WithContext(ctx)

		rr := httptest.NewRecorder()
		h.Chat(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		require.NotNil(t, captured, "orchestrator request body should be captured")

		assert.Contains(t, captured, "user_id")
		assert.Contains(t, captured, "message_id")
		assert.Contains(t, captured, "tier")
		assert.Contains(t, captured, "business_approvals")
		assert.Contains(t, captured, "project_approval_overrides")

		assert.Equal(t, userID.String(), captured["user_id"])

		mid, ok := captured["message_id"].(string)
		require.True(t, ok, "message_id must be a string, got %T", captured["message_id"])
		assert.NotEmpty(t, mid, "message_id must be non-empty")
		assert.Equal(t, capturedAssistantID, mid, "message_id must identify the reserved assistant message")

		_, ok = captured["tier"].(string)
		assert.True(t, ok, "tier must be a string, got %T", captured["tier"])

		ba, ok := captured["business_approvals"].(map[string]interface{})
		require.True(t, ok, "business_approvals must be a JSON object, got %T", captured["business_approvals"])
		assert.Equal(t, "manual", ba[tools.TelegramSendChannelPost])

		po, ok := captured["project_approval_overrides"].(map[string]interface{})
		require.True(t, ok, "project_approval_overrides must be a JSON object, got %T", captured["project_approval_overrides"])
		assert.Equal(t, "auto", po[tools.VKPublishPost])
	})

	t.Run("without project — project_approval_overrides marshals as {} not null", func(t *testing.T) {
		userID := uuid.New()
		businessID := uuid.New()
		conversationID := "conv-p16-noproj"

		business := &domain.Business{ID: businessID, Name: "Biz"}

		var captured map[string]interface{}
		orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(body, &captured))
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n\n"))
		}))
		defer orch.Close()

		mockBiz := new(MockBusinessService)
		mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
		mockInteg := new(MockIntegrationService)
		mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

		convRepo := &MockConversationRepository{
			GetByIDFunc: func(_ context.Context, id string) (*domain.Conversation, error) {
				return &domain.Conversation{ID: id, UserID: userID.String(), BusinessID: businessID.String(), ProjectID: nil}, nil
			},
		}
		proj := &noopProjectService{}
		h := NewChatProxyHandler(mockBiz, mockInteg, proj, convRepo, &MockMessageRepository{}, &MockPendingToolCallRepository{}, nil, nil, nil, nil, orchestratorclient.New(orch.URL, nil), nil, nil, 0)

		body := `{"message":"hi"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/"+conversationID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		ctx := chatProxyBizCtx(businessID, userID)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("conversationID", conversationID)
		ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
		req = req.WithContext(ctx)

		rr := httptest.NewRecorder()
		h.Chat(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		require.NotNil(t, captured)

		require.Contains(t, captured, "project_approval_overrides")
		po, ok := captured["project_approval_overrides"].(map[string]interface{})
		require.True(t, ok, "project_approval_overrides must be a JSON object {}, not null. got %T", captured["project_approval_overrides"])
		assert.Empty(t, po, "without project, project_approval_overrides must be an empty object")

		require.Contains(t, captured, "business_approvals")
		ba, ok := captured["business_approvals"].(map[string]interface{})
		require.True(t, ok, "business_approvals must be a JSON object {}, not null. got %T", captured["business_approvals"])
		assert.Empty(t, ba)

		assert.Equal(t, userID.String(), captured["user_id"])
	})
}

// TestFireAutoTitleIfPending exercises the gate predicate of
// fireAutoTitleIfPending directly — bypasses the SSE machinery so the test
// is fast and deterministic. Covers the full branch matrix that drives
// the trust contract:
//
//   - status=auto_pending → fires (FakeChatCaller.Calls() ≥ 1)
//   - status=manual       → no-op (manual is sovereign)
//   - status=auto         → no-op (only auto_pending fires)
//   - GetByID error       → no-op + warn log (graceful degradation)
//   - h.titler == nil     → no-op (graceful disable, Pitfall 1)
//
// Each subcase constructs its own ChatProxyHandler so the test stays
// isolated from the others' fakes. The persistCtx closure mirrors the
// production helper at chat_proxy.go:166-172 (5s detached ctx).
func TestFireAutoTitleIfPending(t *testing.T) {
	persistCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 5*time.Second)
	}
	convID := "507f1f77bcf86cd799439200"
	bizID := "biz-1"
	userText := "помоги опубликовать пост"
	assistantText := "конечно, какая платформа?"

	build := func(t *testing.T, conv *domain.Conversation, getByIDErr error, withTitler bool) (*ChatProxyHandler, *service.FakeChatCaller) {
		t.Helper()
		repo := &MockConversationRepository{
			GetByIDFunc: func(_ context.Context, _ string) (*domain.Conversation, error) {
				if getByIDErr != nil {
					return nil, getByIDErr
				}
				cp := *conv
				return &cp, nil
			},
		}
		fc := &service.FakeChatCaller{ReturnContent: "Опубликование поста"}
		var titler *service.Titler
		if withTitler {
			titler = service.NewTitler(fc, repo, "test-model")
		}
		mockBiz := new(MockBusinessService)
		mockInteg := new(MockIntegrationService)
		h := NewChatProxyHandler(
			mockBiz, mockInteg, &noopProjectService{}, repo,
			&MockMessageRepository{}, &MockPendingToolCallRepository{},
			nil, nil, nil, nil, nil, titler, nil, 0,
		)
		return h, fc
	}

	waitForFire := func(fc *service.FakeChatCaller, want bool) bool {
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if (fc.Calls() > 0) == want {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return (fc.Calls() > 0) == want
	}

	t.Run("fires_on_auto_pending", func(t *testing.T) {
		conv := &domain.Conversation{
			ID: convID, BusinessID: bizID,
			TitleStatus: domain.TitleStatusAutoPending,
		}
		h, fc := build(t, conv, nil, true)

		h.fireAutoTitleIfPending(persistCtx, convID, bizID, userText, assistantText)

		require.True(t, waitForFire(fc, true), "expected FakeChatCaller to fire on auto_pending; calls=%d", fc.Calls())
		assert.GreaterOrEqual(t, fc.Calls(), 1)
	})

	t.Run("noop_on_manual", func(t *testing.T) {
		conv := &domain.Conversation{
			ID: convID, BusinessID: bizID,
			TitleStatus: domain.TitleStatusManual,
		}
		h, fc := build(t, conv, nil, true)

		h.fireAutoTitleIfPending(persistCtx, convID, bizID, userText, assistantText)

		require.True(t, waitForFire(fc, false), "manual must not fire titler; calls=%d", fc.Calls())
		assert.Equal(t, 0, fc.Calls())
	})

	t.Run("noop_on_auto", func(t *testing.T) {
		conv := &domain.Conversation{
			ID: convID, BusinessID: bizID,
			TitleStatus: domain.TitleStatusAuto,
		}
		h, fc := build(t, conv, nil, true)

		h.fireAutoTitleIfPending(persistCtx, convID, bizID, userText, assistantText)

		require.True(t, waitForFire(fc, false), "auto (terminal) must not fire titler; calls=%d", fc.Calls())
		assert.Equal(t, 0, fc.Calls())
	})

	t.Run("noop_when_titler_nil", func(t *testing.T) {
		conv := &domain.Conversation{
			ID: convID, BusinessID: bizID,
			TitleStatus: domain.TitleStatusAutoPending,
		}
		h, fc := build(t, conv, nil, false)
		assert.NotPanics(t, func() {
			h.fireAutoTitleIfPending(persistCtx, convID, bizID, userText, assistantText)
		})
		assert.Equal(t, 0, fc.Calls())
	})

	t.Run("noop_on_getbyid_error", func(t *testing.T) {
		h, fc := build(t, nil, errors.New("mongo: connection refused"), true)

		h.fireAutoTitleIfPending(persistCtx, convID, bizID, userText, assistantText)

		require.True(t, waitForFire(fc, false), "lookup error must not fire titler; calls=%d", fc.Calls())
		assert.Equal(t, 0, fc.Calls())
	})
}

// TestFireAutoTitleIfPendingResume exercises the resume-path counterpart.
// It uses the assistant message provided directly (resume path doesn't have
// req.Message in scope and walks history backward).
func TestFireAutoTitleIfPendingResume(t *testing.T) {
	persistCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 5*time.Second)
	}
	convID := "507f1f77bcf86cd799439210"
	bizID := "biz-resume"

	build := func(t *testing.T, conv *domain.Conversation, msgs []domain.Message, withTitler bool) (*ChatProxyHandler, *service.FakeChatCaller) {
		t.Helper()
		repo := &MockConversationRepository{
			GetByIDFunc: func(_ context.Context, _ string) (*domain.Conversation, error) {
				if conv == nil {
					return nil, domain.ErrConversationNotFound
				}
				cp := *conv
				return &cp, nil
			},
		}
		msgRepo := &MockMessageRepository{
			ListByConversationIDFunc: func(_ context.Context, _ string, _, _ int) ([]domain.Message, error) {
				return msgs, nil
			},
		}
		fc := &service.FakeChatCaller{ReturnContent: "Возобновлённая беседа"}
		var titler *service.Titler
		if withTitler {
			titler = service.NewTitler(fc, repo, "test-model")
		}
		mockBiz := new(MockBusinessService)
		mockInteg := new(MockIntegrationService)
		h := NewChatProxyHandler(
			mockBiz, mockInteg, &noopProjectService{}, repo,
			msgRepo, &MockPendingToolCallRepository{},
			nil, nil, nil, nil, nil, titler, nil, 0,
		)
		return h, fc
	}

	waitForFire := func(fc *service.FakeChatCaller, want bool) bool {
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if (fc.Calls() > 0) == want {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return (fc.Calls() > 0) == want
	}

	t.Run("fires_on_auto_pending_with_user_history", func(t *testing.T) {
		conv := &domain.Conversation{
			ID: convID, BusinessID: bizID,
			TitleStatus: domain.TitleStatusAutoPending,
		}
		msgs := []domain.Message{
			{ID: "m1", ConversationID: convID, Role: "user", Content: "проверка статуса"},
			{ID: "m2", ConversationID: convID, Role: "assistant", Content: "выполнено", Status: domain.MessageStatusComplete},
		}
		h, fc := build(t, conv, msgs, true)

		assistantMsg := &domain.Message{ID: "m2", ConversationID: convID, Role: "assistant", Content: "выполнено"}
		h.fireAutoTitleIfPendingResume(persistCtx, convID, assistantMsg)

		require.True(t, waitForFire(fc, true), "resume path must fire on auto_pending; calls=%d", fc.Calls())
		assert.GreaterOrEqual(t, fc.Calls(), 1)
	})

	t.Run("noop_on_manual_resume", func(t *testing.T) {
		conv := &domain.Conversation{
			ID: convID, BusinessID: bizID,
			TitleStatus: domain.TitleStatusManual,
		}
		h, fc := build(t, conv, nil, true)

		assistantMsg := &domain.Message{ID: "m1", Role: "assistant", Content: "ok"}
		h.fireAutoTitleIfPendingResume(persistCtx, convID, assistantMsg)

		require.True(t, waitForFire(fc, false), "resume manual must not fire; calls=%d", fc.Calls())
	})

	t.Run("noop_when_titler_nil_resume", func(t *testing.T) {
		conv := &domain.Conversation{
			ID: convID, BusinessID: bizID,
			TitleStatus: domain.TitleStatusAutoPending,
		}
		h, _ := build(t, conv, nil, false)

		assistantMsg := &domain.Message{ID: "m1", Role: "assistant", Content: "ok"}
		assert.NotPanics(t, func() {
			h.fireAutoTitleIfPendingResume(persistCtx, convID, assistantMsg)
		})
	})
}

// TestChatProxy_FreshTurn_ConcurrentInFlight_Returns409 is the HTTP-contract arm
// of the fresh-turn serialization guard. A fresh POST /chat/{id} (no resume
// header) lands on a conversation that already has a RECENT in_progress assistant
// placeholder — i.e. a first fresh turn is still streaming. The handler must
// reject with 409 turn_already_in_progress and must NOT invoke the orchestrator
// (no second parallel turn).
//
// Reverting the gateRejectInProgress action makes the second turn stream against
// the orchestrator and force-complete the in-flight placeholder; this test fails
// (orchHits > 0 and status != 409).
func TestChatProxy_FreshTurn_ConcurrentInFlight_Returns409(t *testing.T) {
	userID := uuid.New()
	businessID := uuid.New()
	convID := "conv-in-flight"

	business := &domain.Business{ID: businessID, Name: "Biz"}

	inFlight := &domain.Message{
		ID:             "placeholder-1",
		ConversationID: convID,
		Role:           domain.MessageRoleAssistant,
		Status:         domain.MessageStatusInProgress,
		CreatedAt:      time.Now(),
	}

	orchHits := 0
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		orchHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer orch.Close()

	mockBiz := new(MockBusinessService)
	mockBiz.On("GetByID", mock.Anything, businessID).Return(business, nil)
	mockInteg := new(MockIntegrationService)
	mockInteg.On("ListByBusinessID", mock.Anything, businessID).Return([]domain.Integration{}, nil)

	var created, updated []*domain.Message
	msgRepo := &MockMessageRepository{
		FindByConversationActiveFunc: func(_ context.Context, _ string) (*domain.Message, error) {
			cp := *inFlight
			return &cp, nil
		},
		CreateFunc: func(_ context.Context, m *domain.Message) error {
			cp := *m
			created = append(created, &cp)
			return nil
		},
		UpdateFunc: func(_ context.Context, m *domain.Message) error {
			cp := *m
			updated = append(updated, &cp)
			return nil
		},
	}
	convRepo := &MockConversationRepository{
		GetByIDFunc: func(_ context.Context, id string) (*domain.Conversation, error) {
			return &domain.Conversation{ID: id, UserID: userID.String(), BusinessID: businessID.String()}, nil
		},
	}
	h := NewChatProxyHandler(mockBiz, mockInteg, &noopProjectService{}, convRepo, msgRepo, &MockPendingToolCallRepository{}, nil, nil, nil, nil, orchestratorclient.New(orch.URL, nil), nil, nil, 0)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/"+convID, strings.NewReader(`{"message":"second concurrent message"}`))
	req.Header.Set("Content-Type", "application/json")
	ctx := chatProxyBizCtx(businessID, userID)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("conversationID", convID)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.Chat(rr, req)

	assert.Equal(t, http.StatusConflict, rr.Code,
		"a concurrent fresh turn landing on a RECENT in_progress placeholder must be rejected with 409")
	assert.Contains(t, rr.Body.String(), "turn_already_in_progress")
	assert.Zero(t, orchHits, "the rejected turn must NOT invoke the orchestrator (no second parallel stream)")
	assert.Empty(t, created, "the rejected turn must not persist a user message or a second placeholder")
	assert.Empty(t, updated, "the rejected turn must not force-complete the in-flight placeholder")
}

func TestChatProxyPreStreamFailuresReturn503(t *testing.T) {
	for _, stage := range []string{"active", "pending", "enrich"} {
		t.Run(stage, func(t *testing.T) {
			user, biz := uuid.New(), uuid.New()
			business := new(MockBusinessService)
			if stage == "enrich" {
				business.On("GetByID", mock.Anything, biz).Return(nil, errors.New("postgres unavailable"))
			}
			conv := &MockConversationRepository{GetByIDFunc: func(_ context.Context, id string) (*domain.Conversation, error) {
				return &domain.Conversation{ID: id, BusinessID: biz.String(), UserID: user.String()}, nil
			}}
			messages := &MockMessageRepository{FindByConversationActiveFunc: func(context.Context, string) (*domain.Message, error) {
				switch stage {
				case "active":
					return nil, errors.New("mongo unavailable")
				case "pending":
					return &domain.Message{ID: "pending", Status: domain.MessageStatusPendingApproval}, nil
				default:
					return nil, domain.ErrMessageNotFound
				}
			}, UpdateFunc: func(context.Context, *domain.Message) error { t.Fatal("active message was finalized"); return nil }}
			pending := &MockPendingToolCallRepository{ListPendingByConversationFunc: func(context.Context, string) ([]*domain.PendingToolCallBatch, error) {
				return nil, errors.New("mongo unavailable")
			}}
			h := NewChatProxyHandler(business, new(MockIntegrationService), &noopProjectService{}, conv, messages, pending, nil, nil, nil, nil, orchestratorclient.New("http://unused", nil), nil, nil, 0)
			route := chi.NewRouteContext()
			route.URLParams.Add("conversationID", "conv")
			req := httptest.NewRequest(http.MethodPost, "/chat/conv", strings.NewReader(`{"message":"hello"}`))
			req = req.WithContext(context.WithValue(chatProxyBizCtx(biz, user), chi.RouteCtxKey, route))
			rr := httptest.NewRecorder()
			h.Chat(rr, req)
			require.Equal(t, http.StatusServiceUnavailable, rr.Code)
			require.Contains(t, rr.Body.String(), "service temporarily unavailable")
		})
	}
}
