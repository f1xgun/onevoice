package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/authz"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/orchestratorclient"
	"github.com/f1xgun/onevoice/pkg/tools"
	"github.com/f1xgun/onevoice/services/api/internal/handler"
	"github.com/f1xgun/onevoice/services/api/internal/service"
	"github.com/f1xgun/onevoice/services/api/internal/service/chatturn"
	"github.com/f1xgun/onevoice/services/api/internal/service/planresolver"
)

// -- chatturn.Turn stubs for HITLHandler.Resume delegation -------------------
// Resume now delegates to a chatResumer (satisfied by *chatturn.Turn). The
// Turn's enrich-path deps (business/integration/project readers) are never
// touched on the resume path, so they embed the interface and nil-panic if
// called. Messages is real enough to satisfy FindByConversationActive + Update.

type stubBusinessReader struct{ chatturn.BusinessReader }
type stubIntegrationLister struct{ chatturn.IntegrationLister }
type stubProjectReader struct{ chatturn.ProjectReader }

type hitlMsgRepoStub struct{ domain.MessageRepository }

func (hitlMsgRepoStub) FindByConversationActive(_ context.Context, convID string) (*domain.Message, error) {
	return &domain.Message{
		ID:             "active-" + convID,
		ConversationID: convID,
		Role:           domain.MessageRoleAssistant,
		Status:         domain.MessageStatusPendingApproval,
		ToolCalls: []domain.ToolCall{
			{ID: "tc_a", Name: tools.TelegramSendChannelPost, Status: domain.ToolCallStatusPending},
		},
	}, nil
}

func (hitlMsgRepoStub) Update(_ context.Context, _ *domain.Message) error { return nil }

// noopResumer is for HITL tests that never hit the resume path (GetTools).
type noopResumer struct{}

func (noopResumer) ResumeApproved(_ context.Context, _ http.ResponseWriter, _, _ string, _ []byte) (chatturn.TurnOutcome, error) {
	return chatturn.OutcomeRejoinedResume, nil
}

// -- fakes -------------------------------------------------------------------

type fakeHITLPendingRepo struct {
	mu               sync.Mutex
	batches          map[string]*domain.PendingToolCallBatch
	resolvingWinners int32
	resumingWinners  int32
}

func newFakeHITLPendingRepo() *fakeHITLPendingRepo {
	return &fakeHITLPendingRepo{batches: map[string]*domain.PendingToolCallBatch{}}
}

func (f *fakeHITLPendingRepo) Persist(_ context.Context, _ *domain.PendingToolCallBatch) error {
	return nil
}
func (f *fakeHITLPendingRepo) GetByBatchID(_ context.Context, batchID string) (*domain.PendingToolCallBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.batches[batchID]
	if !ok {
		return nil, domain.ErrBatchNotFound
	}
	cpy := *b
	return &cpy, nil
}
func (f *fakeHITLPendingRepo) ListPendingByConversation(_ context.Context, _ string) ([]*domain.PendingToolCallBatch, error) {
	return nil, nil
}
func (f *fakeHITLPendingRepo) AtomicResolve(_ context.Context, batchID string, calls []domain.PendingCall) (*domain.PendingToolCallBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.batches[batchID]
	if !ok {
		return nil, domain.ErrBatchNotFound
	}
	if b.Status != "pending" {
		return nil, domain.ErrBatchNotPending
	}
	b.Status = "resolving"
	b.Calls = append([]domain.PendingCall(nil), calls...)
	b.ResolvedAt = time.Now().UTC()
	atomic.AddInt32(&f.resolvingWinners, 1)
	snapshot := *b
	return &snapshot, nil
}
func (f *fakeHITLPendingRepo) AtomicTransitionResolvingToResuming(_ context.Context, batchID string) (*domain.PendingToolCallBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.batches[batchID]
	if !ok {
		return nil, domain.ErrBatchNotFound
	}
	if b.Status != "resolving" {
		return nil, domain.ErrBatchNotResolving
	}
	b.Status = "resuming"
	atomic.AddInt32(&f.resumingWinners, 1)
	return b, nil
}
func (f *fakeHITLPendingRepo) AtomicTransitionResumingToResolving(_ context.Context, batchID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.batches[batchID]
	if !ok {
		return domain.ErrBatchNotFound
	}
	if b.Status == "resuming" {
		b.Status = "resolving"
	}
	return nil
}
func (f *fakeHITLPendingRepo) MarkDispatched(_ context.Context, _, _ string) error { return nil }
func (f *fakeHITLPendingRepo) MarkResolved(_ context.Context, _ string) error      { return nil }
func (f *fakeHITLPendingRepo) MarkExpired(_ context.Context, _ string) error       { return nil }
func (f *fakeHITLPendingRepo) ReconcileOrphanPreparing(_ context.Context, _ time.Duration) (int64, error) {
	return 0, nil
}
func (f *fakeHITLPendingRepo) ReconcileOrphanResolving(_ context.Context, _ time.Duration) (int64, error) {
	return 0, nil
}
func (f *fakeHITLPendingRepo) DeleteByConversationIDs(_ context.Context, _ []string) (int64, error) {
	return 0, nil
}
func (f *fakeHITLPendingRepo) DeleteByConversationID(_ context.Context, _ string) (int64, error) {
	return 0, nil
}
func (f *fakeHITLPendingRepo) DeleteByBusinessID(_ context.Context, _ string) (int64, error) {
	return 0, nil
}

type fakeBusinessRepoHITL struct {
	biz *domain.Business
}

func (f *fakeBusinessRepoHITL) Create(_ context.Context, _ *domain.Business) error { return nil }
func (f *fakeBusinessRepoHITL) CreateInTx(_ context.Context, _ pgx.Tx, _ *domain.Business) error {
	return nil
}
func (f *fakeBusinessRepoHITL) GetByID(_ context.Context, _ uuid.UUID) (*domain.Business, error) {
	if f.biz == nil {
		return nil, domain.ErrBusinessNotFound
	}
	b := *f.biz
	return &b, nil
}
func (f *fakeBusinessRepoHITL) Update(_ context.Context, _ *domain.Business) error { return nil }
func (f *fakeBusinessRepoHITL) UpdateLogoURL(_ context.Context, _ uuid.UUID, _ string) (*domain.Business, string, error) {
	return nil, "", nil
}
func (f *fakeBusinessRepoHITL) UpdateSettingsKeys(_ context.Context, _ uuid.UUID, _ map[string]interface{}) error {
	return nil
}
func (f *fakeBusinessRepoHITL) UpdateToolApprovals(_ context.Context, _ uuid.UUID, _ map[string]domain.ToolFloor) error {
	return nil
}

type fakeProjectRepoHITL struct {
	lookupErr error
	proj      *domain.Project
}

func (f *fakeProjectRepoHITL) Create(_ context.Context, _ *domain.Project) error { return nil }
func (f *fakeProjectRepoHITL) GetByID(_ context.Context, _ uuid.UUID) (*domain.Project, error) {
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	if f.proj == nil {
		return nil, domain.ErrProjectNotFound
	}
	p := *f.proj
	return &p, nil
}
func (f *fakeProjectRepoHITL) ListByBusinessID(_ context.Context, _ uuid.UUID) ([]domain.Project, error) {
	return nil, nil
}
func (f *fakeProjectRepoHITL) Update(_ context.Context, _ *domain.Project) error { return nil }
func (f *fakeProjectRepoHITL) Delete(_ context.Context, _ uuid.UUID) error       { return nil }
func (f *fakeProjectRepoHITL) CountConversationsByID(_ context.Context, _ uuid.UUID) (int, error) {
	return 0, nil
}
func (f *fakeProjectRepoHITL) HardDeleteCascade(_ context.Context, _ uuid.UUID) (convs, msgs int, err error) {
	return 0, 0, nil
}

// fakeIntegrationRepoHITL stubs the integration lookup the resume body builder
// uses to derive the business's active platforms.
type fakeIntegrationRepoHITL struct {
	integrations []domain.Integration
}

func (f *fakeIntegrationRepoHITL) ListByBusinessID(_ context.Context, _ uuid.UUID) ([]domain.Integration, error) {
	return f.integrations, nil
}

// hitlBusinessService stubs BusinessService for the handler-level tests.
type hitlBusinessService struct {
	biz *domain.Business
}

func (s *hitlBusinessService) Create(_ context.Context, _ *domain.Business, _ uuid.UUID) (*domain.Business, error) {
	return nil, nil
}
func (s *hitlBusinessService) GetByID(_ context.Context, _ uuid.UUID) (*domain.Business, error) {
	if s.biz == nil {
		return nil, domain.ErrBusinessNotFound
	}
	return s.biz, nil
}
func (s *hitlBusinessService) Update(_ context.Context, _ *domain.Business, _ uuid.UUID) (*domain.Business, error) {
	return nil, nil
}
func (s *hitlBusinessService) UpdateLogoURL(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID) (*domain.Business, string, error) {
	return nil, "", nil
}
func (s *hitlBusinessService) UpdateSettingsKeys(_ context.Context, _ uuid.UUID, _ map[string]interface{}, _ uuid.UUID) (*domain.Business, error) {
	return nil, nil
}
func (s *hitlBusinessService) GetToolApprovals(_ context.Context, _ uuid.UUID) (map[string]domain.ToolFloor, error) {
	if s.biz == nil {
		return map[string]domain.ToolFloor{}, nil
	}
	return s.biz.ToolApprovals(), nil
}
func (s *hitlBusinessService) UpdateToolApprovals(_ context.Context, _ uuid.UUID, _ map[string]domain.ToolFloor) error {
	return nil
}
func (s *hitlBusinessService) ListMembershipsByUser(_ context.Context, _ uuid.UUID) ([]service.MembershipSummary, error) {
	return []service.MembershipSummary{}, nil
}

type hitlConvRepo struct {
	convs map[string]*domain.Conversation
}

func (c *hitlConvRepo) Create(_ context.Context, _ *domain.Conversation) error { return nil }
func (c *hitlConvRepo) GetByID(_ context.Context, id string) (*domain.Conversation, error) {
	if c.convs == nil {
		return nil, domain.ErrConversationNotFound
	}
	conv, ok := c.convs[id]
	if !ok {
		return nil, domain.ErrConversationNotFound
	}
	return conv, nil
}
func (c *hitlConvRepo) ListByUserID(_ context.Context, _, _ string, _, _ int) ([]domain.Conversation, error) {
	return nil, nil
}
func (c *hitlConvRepo) Update(_ context.Context, _ *domain.Conversation) error { return nil }
func (c *hitlConvRepo) Delete(_ context.Context, _ string) error               { return nil }
func (c *hitlConvRepo) UpdateProjectAssignment(_ context.Context, _ string, _ *string) error {
	return nil
}
func (c *hitlConvRepo) UpdateTitleIfPending(_ context.Context, _, _ string) error { return nil }
func (c *hitlConvRepo) TransitionToAutoPending(_ context.Context, _ string) error { return nil }

// Pin / Unpin atomic conditional updates.
// HITL tests don't exercise pin lifecycle; stubs return nil.
func (c *hitlConvRepo) Pin(_ context.Context, _, _, _ string) error   { return nil }
func (c *hitlConvRepo) Unpin(_ context.Context, _, _, _ string) error { return nil }
func (c *hitlConvRepo) BumpLastMessageAt(_ context.Context, _ string, _ time.Time) error {
	return nil
}

// SearchTitles / ScopedConversationIDs stubs.
// HITL tests don't exercise the search path.
func (c *hitlConvRepo) SearchTitles(_ context.Context, _, _, _ string, _ *string, _ int) ([]domain.ConversationTitleHit, []string, error) {
	return nil, nil, nil
}
func (c *hitlConvRepo) ScopedConversationIDs(_ context.Context, _, _ string, _ *string) ([]string, error) {
	return nil, nil
}

// MongoConversationsCleanup stub —.
func (c *hitlConvRepo) MongoConversationsCleanup(_ context.Context, _ string) (int64, error) {
	return 0, nil
}

func (c *hitlConvRepo) MongoBusinessCleanup(_ context.Context, _, _ string) (int64, error) {
	return 0, nil
}

// -- helpers -----------------------------------------------------------------

func seededToolsCache() *service.ToolsRegistryCache {
	cache := service.NewToolsRegistryCache("", nil, time.Minute)
	cache.Seed([]service.ToolsRegistryEntry{
		{
			Name:           tools.TelegramSendChannelPost,
			Platform:       "telegram",
			Floor:          domain.ToolFloorManual,
			EditableFields: []string{"text", "parse_mode"},
			Description:    "telegram post",
		},
		{
			Name:           tools.VKPublishPost,
			Platform:       "vk",
			Floor:          domain.ToolFloorManual,
			EditableFields: []string{"text"},
			Description:    "vk post",
		},
	})
	return cache
}

func buildHITLHandler(t *testing.T, pr *fakeHITLPendingRepo, biz *domain.Business, proj *domain.Project, orchURL string) *handler.HITLHandler {
	t.Helper()
	return buildHITLHandlerWithIntegrations(t, pr, biz, proj, orchURL, nil)
}

func buildHITLHandlerWithIntegrations(t *testing.T, pr *fakeHITLPendingRepo, biz *domain.Business, proj *domain.Project, orchURL string, integrations []domain.Integration) *handler.HITLHandler {
	t.Helper()
	svc := service.NewHITLService(
		pr,
		&fakeBusinessRepoHITL{biz: biz},
		&fakeProjectRepoHITL{proj: proj},
		seededToolsCache(),
		orchestratorclient.New(orchURL, http.DefaultClient),
	)
	turn := chatturn.New(chatturn.Deps{
		Business:      stubBusinessReader{},
		Integrations:  stubIntegrationLister{},
		Projects:      stubProjectReader{},
		Conversations: &hitlConvRepo{},
		Messages:      hitlMsgRepoStub{},
		Pending:       pr,
		Orch:          orchestratorclient.New(orchURL, http.DefaultClient),
	})
	h, err := handler.NewHITLHandler(svc, &hitlBusinessService{biz: biz}, &hitlConvRepo{}, &fakeIntegrationRepoHITL{integrations: integrations}, turn)
	if err != nil {
		t.Fatalf("NewHITLHandler: %v", err)
	}
	return h
}

func seedHandlerBatch(pr *fakeHITLPendingRepo, batchID, convID, bizID string, calls []domain.PendingCall) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	pr.batches[batchID] = &domain.PendingToolCallBatch{
		ID:             batchID,
		ConversationID: convID,
		BusinessID:     bizID,
		Status:         "pending",
		Calls:          calls,
		ExpiresAt:      time.Now().Add(24 * time.Hour),
	}
}

// seedHandlerResolvingBatch seeds a batch already in status "resolving" — the
// realistic state at /resume time, since the Resolve decision flips
// pending→resolving before the user resumes. The resume claim transitions
// resolving→resuming, so resume-path tests must start here, not at "pending".
func seedHandlerResolvingBatch(pr *fakeHITLPendingRepo, batchID, convID, bizID string, calls []domain.PendingCall) {
	seedHandlerBatch(pr, batchID, convID, bizID, calls)
	pr.mu.Lock()
	defer pr.mu.Unlock()
	pr.batches[batchID].Status = "resolving"
}

// hitlBizCtx seeds a BusinessContext with PermContentUpdate (the permission
// required by ResolvePendingToolCalls). businessID must match the batch owner.
func hitlBizCtx(businessID, userID uuid.UUID) context.Context {
	return authz.WithBusinessContext(context.Background(), authz.BusinessContext{
		BusinessID:  businessID,
		UserID:      userID,
		RoleID:      uuid.New(),
		Permissions: []authz.Permission{authz.PermContentUpdate, authz.PermContentCreate},
	})
}

// hitlRouteRequest wires chi route params and the auth context then invokes
// ResolvePendingToolCalls. Returns the recorder for assertions.
// bizID must match the batch.BusinessID so the service-layer ownership check passes.
func hitlRouteRequest(t *testing.T, h *handler.HITLHandler, bizID uuid.UUID, convID, batchID string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/api/v1/conversations/%s/pending-tool-calls/%s/resolve", convID, batchID),
		bytes.NewReader(body))
	req = req.WithContext(hitlBizCtx(bizID, uuid.New()))

	r := chi.NewRouter()
	r.Post("/api/v1/conversations/{id}/pending-tool-calls/{batch_id}/resolve", h.ResolvePendingToolCalls)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// -- resolve tests -----------------------------------------------------------

func TestResolve_Happy_Returns200WithDecisions(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost, Arguments: map[string]interface{}{"text": "hi"}},
		{CallID: "tc_b", ToolName: tools.VKPublishPost, Arguments: map[string]interface{}{"text": "yo"}},
	})
	h := buildHITLHandler(t, pr, biz, nil, "")

	body, _ := json.Marshal(map[string]interface{}{
		"decisions": []map[string]interface{}{
			{"id": "tc_a", "action": "approve"},
			{"id": "tc_b", "action": "approve"},
		},
	})
	rec := hitlRouteRequest(t, h, biz.ID, "c1", "b1", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["batch_id"] != "b1" {
		t.Errorf("batch_id = %v", resp["batch_id"])
	}
	decisions, _ := resp["decisions"].([]interface{})
	if len(decisions) != 2 {
		t.Errorf("decisions len = %d, want 2", len(decisions))
	}
}

func TestResolve_Missing_Returns404(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	h := buildHITLHandler(t, pr, biz, nil, "")

	body, _ := json.Marshal(map[string]interface{}{"decisions": []interface{}{}})
	rec := hitlRouteRequest(t, h, biz.ID, "c1", "ghost", body)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

// TestResolve_SoftDeletedBusiness_Returns404 pins the 152-ФЗ data-lifecycle
// gate on the resolve endpoint: while the organization is soft-deleted
// (pending-erasure), authz.RequireBusinessAccess still admits a surviving member
// during the grace window, so the handler must itself surface the org as 404 via
// the soft-delete-aware businessService.GetByID (deleted_at IS NULL) before
// resolving any pending tool call. A nil business makes hitlBusinessService.GetByID
// return domain.ErrBusinessNotFound; even with a live batch owned by the acting
// org, the resolve must 404 with "business not found". Reverting the existence
// gate reaches the service and resolves the batch, failing this test.
func TestResolve_SoftDeletedBusiness_Returns404(t *testing.T) {
	bizID := uuid.New()
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", bizID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost, Arguments: map[string]interface{}{"text": "hi"}},
	})
	h := buildHITLHandler(t, pr, nil, nil, "")

	body, _ := json.Marshal(map[string]interface{}{
		"decisions": []map[string]interface{}{{"id": "tc_a", "action": "approve"}},
	})
	rec := hitlRouteRequest(t, h, bizID, "c1", "b1", body)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["error"] != "business not found" {
		t.Errorf("error = %v, want %q", resp["error"], "business not found")
	}
}

func TestResolve_CrossTenant_Returns403(t *testing.T) {
	attacker := &domain.Business{ID: uuid.New()}
	ownerID := uuid.New().String()
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", ownerID, []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost},
	})
	h := buildHITLHandler(t, pr, attacker, nil, "")

	body, _ := json.Marshal(map[string]interface{}{
		"decisions": []map[string]interface{}{{"id": "tc_a", "action": "approve"}},
	})
	rec := hitlRouteRequest(t, h, attacker.ID, "c1", "b1", body)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

func TestResolve_PartialDecisions_Returns400WithMissing(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost},
		{CallID: "tc_b", ToolName: tools.VKPublishPost},
		{CallID: "tc_c", ToolName: tools.TelegramSendChannelPost},
	})
	h := buildHITLHandler(t, pr, biz, nil, "")

	body, _ := json.Marshal(map[string]interface{}{
		"decisions": []map[string]interface{}{
			{"id": "tc_a", "action": "approve"},
			{"id": "tc_b", "action": "approve"},
		},
	})
	rec := hitlRouteRequest(t, h, biz.ID, "c1", "b1", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	var resp map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	missing, _ := resp["missing"].([]interface{})
	if len(missing) != 1 || missing[0] != "tc_c" {
		t.Errorf("missing = %v, want [tc_c]", missing)
	}
}

// TestResolve_EditInvalidField_Returns400WithEditable — anti-footgun #6
// MANDATORY test. Asserts exact body shape {error, editable}.
func TestResolve_EditInvalidField_Returns400WithEditable(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost, Arguments: map[string]interface{}{"text": "hi"}},
	})
	h := buildHITLHandler(t, pr, biz, nil, "")

	body, _ := json.Marshal(map[string]interface{}{
		"decisions": []map[string]interface{}{
			{"id": "tc_a", "action": "edit", "edited_args": map[string]interface{}{"channel_id": "-100"}},
		},
	})
	rec := hitlRouteRequest(t, h, biz.ID, "c1", "b1", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if _, ok := resp["error"].(string); !ok {
		t.Errorf("missing error key: %v", resp)
	}
	editable, ok := resp["editable"].([]interface{})
	if !ok {
		t.Fatalf("editable key missing or not array: %v", resp)
	}
	if len(editable) != 2 {
		t.Fatalf("editable len = %d, want 2: %v", len(editable), editable)
	}
	if editable[0].(string) != "text" || editable[1].(string) != "parse_mode" {
		t.Errorf("editable = %v, want [text parse_mode]", editable)
	}
}

func TestResolve_EditCaseMismatch_Returns400(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost, Arguments: map[string]interface{}{"text": "hi"}},
	})
	h := buildHITLHandler(t, pr, biz, nil, "")

	body, _ := json.Marshal(map[string]interface{}{
		"decisions": []map[string]interface{}{
			{"id": "tc_a", "action": "edit", "edited_args": map[string]interface{}{"Text": "x"}},
		},
	})
	rec := hitlRouteRequest(t, h, biz.ID, "c1", "b1", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestResolve_EditNestedObject_Returns400(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost, Arguments: map[string]interface{}{"text": "hi"}},
	})
	h := buildHITLHandler(t, pr, biz, nil, "")

	body, _ := json.Marshal(map[string]interface{}{
		"decisions": []map[string]interface{}{
			{"id": "tc_a", "action": "edit", "edited_args": map[string]interface{}{"text": map[string]interface{}{"nested": 1}}},
		},
	})
	rec := hitlRouteRequest(t, h, biz.ID, "c1", "b1", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestResolve_RejectReasonTooLong_Returns400(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost},
	})
	h := buildHITLHandler(t, pr, biz, nil, "")

	body, _ := json.Marshal(map[string]interface{}{
		"decisions": []map[string]interface{}{
			{"id": "tc_a", "action": "reject", "reject_reason": strings.Repeat("x", 501)},
		},
	})
	rec := hitlRouteRequest(t, h, biz.ID, "c1", "b1", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

// TestResolve_InvalidAction_Returns400 exercises the full handler path: the
// resolve body is decoded with a bare json.Decoder (the oneof binding tag never
// runs), so an unknown action must be rejected by the service and mapped to 400
// with the offending value echoed back.
func TestResolve_InvalidAction_Returns400(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost},
	})
	h := buildHITLHandler(t, pr, biz, nil, "")

	body, _ := json.Marshal(map[string]interface{}{
		"decisions": []map[string]interface{}{
			{"id": "tc_a", "action": "yolo"},
		},
	})
	rec := hitlRouteRequest(t, h, biz.ID, "c1", "b1", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if resp["error"] != "invalid_action" {
		t.Errorf("error = %v, want invalid_action: %v", resp["error"], resp)
	}
	if resp["action"] != "yolo" {
		t.Errorf("action = %v, want yolo: %v", resp["action"], resp)
	}
}

// TestResolve_ConcurrentResolve_ExactlyOneWins_OtherGets409 — MANDATORY
// anti-footgun #5 test. sync.WaitGroup + two concurrent requests; asserts
// exactly one 200 and one 409 with the correct body shape.
func TestResolve_ConcurrentResolve_ExactlyOneWins_OtherGets409(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost},
	})
	h := buildHITLHandler(t, pr, biz, nil, "")

	bodyBytes, _ := json.Marshal(map[string]interface{}{
		"decisions": []map[string]interface{}{{"id": "tc_a", "action": "approve"}},
	})

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	codes := make(chan int, 2)
	bodies := make(chan string, 2)

	worker := func() {
		defer wg.Done()
		<-start
		rec := hitlRouteRequest(t, h, biz.ID, "c1", "b1", bodyBytes)
		codes <- rec.Code
		bodies <- rec.Body.String()
	}
	go worker()
	go worker()
	close(start)
	wg.Wait()
	close(codes)
	close(bodies)

	var wins, conflicts int
	var conflictBody string
	for code := range codes {
		switch code {
		case http.StatusOK:
			wins++
		case http.StatusConflict:
			conflicts++
		}
	}
	for body := range bodies {
		if strings.Contains(body, "batch resolving") {
			conflictBody = body
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("concurrent resolve: wins=%d conflicts=%d, want 1/1", wins, conflicts)
	}
	if !strings.Contains(conflictBody, `"retry_after_ms":500`) {
		t.Errorf("409 body missing retry_after_ms: %s", conflictBody)
	}
	if !strings.Contains(conflictBody, "concurrent resolve in progress") {
		t.Errorf("409 body missing reason: %s", conflictBody)
	}
}

// TestResolve_TOCTOU_PolicyFlipsToForbidden_RewritesToReject covers the TOCTOU invariant.
func TestResolve_TOCTOU_PolicyFlipsToForbidden_RewritesToReject(t *testing.T) {
	bizUUID := uuid.New()
	biz := &domain.Business{
		ID: bizUUID,
		Settings: map[string]interface{}{
			"tool_approvals": map[string]interface{}{
				tools.TelegramSendChannelPost: "forbidden",
			},
		},
	}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", bizUUID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost, Arguments: map[string]interface{}{"text": "hi"}},
	})
	h := buildHITLHandler(t, pr, biz, nil, "")

	body, _ := json.Marshal(map[string]interface{}{
		"decisions": []map[string]interface{}{{"id": "tc_a", "action": "approve"}},
	})
	rec := hitlRouteRequest(t, h, bizUUID, "c1", "b1", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	decisions := resp["decisions"].([]interface{})
	first := decisions[0].(map[string]interface{})
	if first["action"] != "reject" {
		t.Errorf("action = %v, want reject", first["action"])
	}
	if first["reason"] != "policy_revoked" {
		t.Errorf("reason = %v, want policy_revoked", first["reason"])
	}
	b, _ := pr.GetByBatchID(context.Background(), "b1")
	if b.Calls[0].Verdict != "reject" {
		t.Errorf("persisted Verdict = %q, want reject", b.Calls[0].Verdict)
	}
	if b.Calls[0].RejectReason != "policy_revoked" {
		t.Errorf("persisted RejectReason = %q", b.Calls[0].RejectReason)
	}
}

// TestResolve_ClientTamperedToolName_IgnoredAndPinned covers tool-name pinning.
func TestResolve_ClientTamperedToolName_IgnoredAndPinned(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost, Arguments: map[string]interface{}{"text": "hi"}},
	})
	h := buildHITLHandler(t, pr, biz, nil, "")

	body, _ := json.Marshal(map[string]interface{}{
		"decisions": []map[string]interface{}{
			{"id": "tc_a", "action": "edit", "edited_args": map[string]interface{}{
				"tool_name": tools.TelegramSendChannelPhoto,
			}},
		},
	})
	rec := hitlRouteRequest(t, h, biz.ID, "c1", "b1", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	b, _ := pr.GetByBatchID(context.Background(), "b1")
	if b.Calls[0].ToolName != tools.TelegramSendChannelPost {
		t.Fatalf("tool_name mutated: got %q", b.Calls[0].ToolName)
	}
}

// -- resume tests ------------------------------------------------------------

// TestResume_BatchResolving_Allowed regression.
// `status=resolving` is the legitimate post-resolve state (Resolve atomically
// transitions pending→resolving and the orchestrator's resume goroutine is the
// only writer that transitions resolving→resolved). The api Resume handler
// MUST proxy the request to the orchestrator instead of rejecting with 409.
// Pre-fix: this returned 409 unconditionally and bricked every approval flow
// once the 403 short-circuit was lifted.
func TestResume_BatchResolving_Allowed(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost},
	})
	pr.mu.Lock()
	pr.batches["b1"].Status = "resolving"
	pr.mu.Unlock()

	orchHits := 0
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		orchHits++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n\n"))
	}))
	defer orch.Close()

	h := buildHITLHandler(t, pr, biz, nil, orch.URL)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/c1/resume?batch_id=b1", http.NoBody)
	req = req.WithContext(hitlBizCtx(biz.ID, uuid.New()))
	r := chi.NewRouter()
	r.Post("/api/v1/chat/{id}/resume", h.Resume)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (forwarded to orchestrator); body=%q", rec.Code, rec.Body.String())
	}
	if orchHits != 1 {
		t.Fatalf("orchestrator hits = %d, want 1 (api must forward, not reject)", orchHits)
	}
}

// TestResume_BatchResolved_Returns409 — `resolved` is the terminal state
// (orchestrator has dispatched all calls). A second resume against a resolved
// batch is a true conflict.
func TestResume_BatchResolved_Returns409(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost},
	})
	pr.mu.Lock()
	pr.batches["b1"].Status = "resolved"
	pr.mu.Unlock()
	h := buildHITLHandler(t, pr, biz, nil, "")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/c1/resume?batch_id=b1", http.NoBody)
	req = req.WithContext(hitlBizCtx(biz.ID, uuid.New()))
	r := chi.NewRouter()
	r.Post("/api/v1/chat/{id}/resume", h.Resume)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "already_resolved") {
		t.Errorf("body missing already_resolved reason: %s", rec.Body.String())
	}
}

func TestResume_Expired_Returns410(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost},
	})
	pr.mu.Lock()
	pr.batches["b1"].Status = "expired"
	pr.mu.Unlock()
	h := buildHITLHandler(t, pr, biz, nil, "")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/c1/resume?batch_id=b1", http.NoBody)
	req = req.WithContext(hitlBizCtx(biz.ID, uuid.New()))
	r := chi.NewRouter()
	r.Post("/api/v1/chat/{id}/resume", h.Resume)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusGone {
		t.Fatalf("status = %d, want 410", rec.Code)
	}
}

func TestResume_Happy_OpensSSEStream_ForwardingOrchestratorEvents(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerResolvingBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost},
	})

	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/chat/c1/resume") {
			t.Errorf("orchestrator path = %q", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), "business_approvals") {
			t.Errorf("body missing business_approvals: %s", string(raw))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = fmt.Fprint(w, `data: {"type":"tool_result","tool_call_id":"tc_a","result":{"ok":true}}`+"\n\n")
		flusher.Flush()
		_, _ = fmt.Fprint(w, `data: {"type":"done"}`+"\n\n")
		flusher.Flush()
	}))
	defer orch.Close()

	h := buildHITLHandler(t, pr, biz, nil, orch.URL)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/c1/resume?batch_id=b1", http.NoBody)
	req = req.WithContext(hitlBizCtx(biz.ID, uuid.New()))
	r := chi.NewRouter()
	r.Post("/api/v1/chat/{id}/resume", h.Resume)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"type":"tool_result"`) {
		t.Errorf("missing tool_result event: %s", body)
	}
	if !strings.Contains(body, `"type":"done"`) {
		t.Errorf("missing done event: %s", body)
	}
}

// TestResume_Body_CarriesActiveIntegrations asserts the approve-path Resume
// forwards the business's active platforms to the orchestrator. Without these
// the orchestrator rebuilds AvailableTools from an empty active set and drops
// every {platform}__action tool, so the post-approval LLM continuation can no
// longer emit a second platform post (e.g. "post to Telegram AND VK" breaks
// after the first approval).
func TestResume_Body_CarriesActiveIntegrations(t *testing.T) {
	biz := &domain.Business{ID: uuid.New(), Settings: map[string]any{"tool_approvals": map[string]any{tools.VKPublishPost: "forbidden"}}}
	project := &domain.Project{ID: uuid.New(), BusinessID: biz.ID, ApprovalOverrides: map[string]domain.ToolFloor{tools.TelegramSendChannelPost: domain.ToolFloorManual}}
	pr := newFakeHITLPendingRepo()
	seedHandlerResolvingBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost},
	})

	var gotBody string
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = fmt.Fprint(w, `data: {"type":"done"}`+"\n\n")
		flusher.Flush()
	}))
	defer orch.Close()

	integrations := []domain.Integration{
		{Platform: "telegram", Status: domain.IntegrationStatusActive},
		{Platform: "vk", Status: domain.IntegrationStatusActive},
		{Platform: "yandex_business", Status: domain.IntegrationStatusTokenExpired},
	}
	pr.batches["b1"].ProjectID = project.ID.String()
	h := buildHITLHandlerWithIntegrations(t, pr, biz, project, orch.URL, integrations)
	h.SetPlanResolver(resumePlan{})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/c1/resume?batch_id=b1", http.NoBody)
	req = req.WithContext(authz.WithBusinessContext(context.Background(), authz.BusinessContext{BusinessID: biz.ID, UserID: uuid.New(), Permissions: []authz.Permission{authz.PermContentUpdate}}))
	r := chi.NewRouter()
	r.Post("/api/v1/chat/{id}/resume", h.Resume)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	var parsed map[string]json.RawMessage
	if err := json.Unmarshal([]byte(gotBody), &parsed); err != nil {
		t.Fatalf("orchestrator body is not JSON: %v (%q)", err, gotBody)
	}
	require.JSONEq(t, `"pro"`, string(parsed["tier"]))
	require.JSONEq(t, `{"vk__publish_post":"forbidden"}`, string(parsed["business_approvals"]))
	require.JSONEq(t, `{"telegram__send_channel_post":"manual"}`, string(parsed["project_approval_overrides"]))
	rawActive, ok := parsed["active_integrations"]
	if !ok {
		t.Fatalf("resume body missing active_integrations: %q", gotBody)
	}
	var active []string
	if err := json.Unmarshal(rawActive, &active); err != nil {
		t.Fatalf("active_integrations not a string array: %v (%q)", err, gotBody)
	}
	if len(active) == 0 {
		t.Fatalf("active_integrations is empty for a business with active integrations: %q", gotBody)
	}
	hasTelegram, hasVK := false, false
	for _, p := range active {
		switch p {
		case "telegram":
			hasTelegram = true
		case "vk":
			hasVK = true
		case "yandex_business":
			t.Errorf("inactive integration leaked into active_integrations: %q", gotBody)
		}
	}
	if !hasTelegram || !hasVK {
		t.Errorf("active_integrations = %v, want both telegram and vk", active)
	}
}

// -- GET /tools tests --------------------------------------------------------

func TestGetTools_ReturnsRegistryProjection(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()

	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/internal/tools") {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"name":"telegram__send_channel_post","platform":"telegram","floor":"manual","editableFields":["text"],"description":"t"},
			{"name":"vk__publish_post","platform":"vk","floor":"manual","editableFields":["text"],"description":"v"}
		]`))
	}))
	defer orch.Close()

	cache := service.NewToolsRegistryCache(orch.URL, orch.Client(), 1*time.Second)
	svc := service.NewHITLService(
		pr,
		&fakeBusinessRepoHITL{biz: biz},
		&fakeProjectRepoHITL{},
		cache,
		orchestratorclient.New(orch.URL, orch.Client()),
	)
	h, err := handler.NewHITLHandler(svc, &hitlBusinessService{biz: biz}, &hitlConvRepo{}, &fakeIntegrationRepoHITL{}, noopResumer{})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/tools", http.NoBody)
	req = req.WithContext(hitlBizCtx(biz.ID, uuid.New()))
	rec := httptest.NewRecorder()
	h.GetTools(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var entries []map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &entries); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if len(entries) != 2 {
		t.Fatalf("entries len = %d, want 2: %v", len(entries), entries)
	}
	for i, e := range entries {
		for _, k := range []string{"name", "platform", "floor", "editableFields", "description"} {
			if _, ok := e[k]; !ok {
				t.Fatalf("entry[%d] missing %q: %v", i, k, e)
			}
		}
	}
}

// TestResolve_OversizedBody_Returns400_ServiceNotInvoked pins the request-body
// cap on ResolvePendingToolCalls: a body over 256 KiB must be rejected at decode
// time (4xx) without ever reaching HITLService.Resolve — resolvingWinners stays
// 0 because AtomicResolve is never called. The huge padding lives
// in an unknown field AFTER a valid one so MaxBytesReader fires during the scan.
// Reverting the MaxBytesReader line lets the decoder buffer the whole body,
// resolving the batch and flipping resolvingWinners to 1.
func TestResolve_OversizedBody_Returns400_ServiceNotInvoked(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost, Arguments: map[string]interface{}{"text": "hi"}},
	})
	h := buildHITLHandler(t, pr, biz, nil, "")

	padding := strings.Repeat("A", 512*1024)
	body := []byte(`{"decisions":[{"id":"tc_a","action":"approve"}],"_pad":"` + padding + `"}`)

	rec := hitlRouteRequest(t, h, biz.ID, "c1", "b1", body)
	if rec.Code < 400 || rec.Code >= 500 {
		t.Fatalf("status = %d, want 4xx: %s", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(&pr.resolvingWinners); got != 0 {
		t.Fatalf("resolvingWinners = %d, want 0 (Resolve must not run on an over-cap body)", got)
	}
}

// TestResolve_NormalBody_Succeeds is the control for the body-cap test: a small
// valid body resolves the batch (200) and drives the service (resolvingWinners
// == 1), proving the cap does not reject legitimate payloads.
func TestResolve_NormalBody_Succeeds(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pr := newFakeHITLPendingRepo()
	seedHandlerBatch(pr, "b1", "c1", biz.ID.String(), []domain.PendingCall{
		{CallID: "tc_a", ToolName: tools.TelegramSendChannelPost, Arguments: map[string]interface{}{"text": "hi"}},
	})
	h := buildHITLHandler(t, pr, biz, nil, "")

	body, _ := json.Marshal(map[string]interface{}{
		"decisions": []map[string]interface{}{{"id": "tc_a", "action": "approve"}},
	})
	rec := hitlRouteRequest(t, h, biz.ID, "c1", "b1", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(&pr.resolvingWinners); got != 1 {
		t.Fatalf("resolvingWinners = %d, want 1", got)
	}
}

func (s *fakeBusinessRepoHITL) GetByIDIncludingDeleted(ctx context.Context, id uuid.UUID) (*domain.Business, error) {
	return s.GetByID(ctx, id)
}

type resumePlan struct{}

func (resumePlan) Resolve(context.Context, uuid.UUID) planresolver.Plan {
	return planresolver.Plan{RateLimitTier: "pro"}
}

func TestResumeProjectLookupFailureDoesNotClaim(t *testing.T) {
	biz := &domain.Business{ID: uuid.New()}
	pending := newFakeHITLPendingRepo()
	seedHandlerResolvingBatch(pending, "b", "conv", biz.ID.String(), nil)
	pending.batches["b"].ProjectID = uuid.NewString()
	svc := service.NewHITLService(pending, &fakeBusinessRepoHITL{biz: biz}, &fakeProjectRepoHITL{lookupErr: context.DeadlineExceeded}, seededToolsCache(), orchestratorclient.New("", http.DefaultClient))
	h, err := handler.NewHITLHandler(svc, &hitlBusinessService{biz: biz}, &hitlConvRepo{}, &fakeIntegrationRepoHITL{}, noopResumer{})
	require.NoError(t, err)
	r := chi.NewRouter()
	r.Post("/chat/{id}/resume", h.Resume)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/chat/conv/resume?batch_id=b", http.NoBody).WithContext(hitlBizCtx(biz.ID, uuid.New())))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Equal(t, "resolving", pending.batches["b"].Status)
}
