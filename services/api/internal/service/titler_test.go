package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/language"

	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/i18n"
	"github.com/f1xgun/onevoice/pkg/llm"
	"github.com/f1xgun/onevoice/services/api/internal/service/planresolver"
)

// fakeRouter implements the package-private chatCaller interface so we can
// drive the titler without spinning up a real *llm.Router. It records the
// last ChatRequest so tests can assert on the prompt body (pre-redact
// proof) and returns either the canned content or the canned error.
type fakeRouter struct {
	mu            sync.Mutex
	returnContent string
	returnErr     error
	lastReq       *llm.ChatRequest
}

func (f *fakeRouter) Chat(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reqCopy := req
	f.lastReq = &reqCopy
	if f.returnErr != nil {
		return nil, f.returnErr
	}
	return &llm.ChatResponse{Content: f.returnContent}, nil
}

// fakeConvRepo embeds domain.ConversationRepository as a NIL interface
// (nil-embedded-interface is the chosen strategy over implementing every
// method as a stub — fewer LOC, louder failure mode).
//
// Calling any method other than UpdateTitleIfPending nil-panics, which is
// intentional: the Titler is not permitted to call any other repo method,
// and a panic surfaces such misuse loudly. Only UpdateTitleIfPending is
// overridden with real behavior.
type fakeConvRepo struct {
	domain.ConversationRepository // nil — sentinel for "must not be called"
	mu                            sync.Mutex
	updateCalls                   []struct{ ID, Title string }
	updateRetErr                  error
}

func (r *fakeConvRepo) UpdateTitleIfPending(_ context.Context, id, title string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updateCalls = append(r.updateCalls, struct{ ID, Title string }{id, title})
	return r.updateRetErr
}

// captureLogs swaps slog.Default for a TextHandler-backed *bytes.Buffer
// during the test, then restores the original logger via t.Cleanup. Returns
// the buffer so tests can negative-assert on its bytes (log-shape
// regression test).
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })
	return buf
}

// TestNewTitler_NilGuards: all three constructor inputs must panic
// when nil/empty. Table-driven with recover() so a missing panic fails the
// case loudly.
func TestNewTitler_NilGuards(t *testing.T) {
	cases := []struct {
		name   string
		router chatCaller
		repo   domain.ConversationRepository
		model  string
	}{
		{"nil router", nil, &fakeConvRepo{}, "test-model"},
		{"nil repo", &fakeRouter{}, nil, "test-model"},
		{"empty model", &fakeRouter{}, &fakeConvRepo{}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("expected panic for %q, got nil", c.name)
				}
				msg, ok := r.(string)
				if !ok || msg == "" {
					t.Fatalf("expected non-empty panic message for %q, got %v", c.name, r)
				}
				if !strings.Contains(msg, "NewTitler:") {
					t.Fatalf("expected panic message to start with NewTitler:, got %q", msg)
				}
			}()
			_ = NewTitler(c.router, c.repo, c.model)
		})
	}
}

func TestGenerateAndSave_Success(t *testing.T) {
	captureLogs(t)

	router := &fakeRouter{returnContent: "Запланировать пост"}
	repo := &fakeConvRepo{}
	tt := NewTitler(router, repo, "test-model")

	tt.GenerateAndSave(context.Background(), "biz-1", "conv-1", "помоги", "конечно")

	if len(repo.updateCalls) != 1 {
		t.Fatalf("UpdateTitleIfPending calls: got %d, want 1", len(repo.updateCalls))
	}
	if repo.updateCalls[0].ID != "conv-1" {
		t.Fatalf("Update id got=%q want=%q", repo.updateCalls[0].ID, "conv-1")
	}
	if repo.updateCalls[0].Title != "Запланировать пост" {
		t.Fatalf("title got=%q want=%q", repo.updateCalls[0].Title, "Запланировать пост")
	}
}

// TestGenerateAndSave_LLMError pins the no-re-fire invariant: a transient LLM
// failure MUST still settle the row off title_status=auto_pending by writing
// the language-neutral empty-title fallback via UpdateTitleIfPending, so the
// chat-turn fire-gate stops re-spawning (re-billing) the titler every turn.
func TestGenerateAndSave_LLMError(t *testing.T) {
	captureLogs(t)

	router := &fakeRouter{returnErr: errors.New("provider down")}
	repo := &fakeConvRepo{}
	tt := NewTitler(router, repo, "test-model")

	tt.GenerateAndSave(context.Background(), "biz-1", "conv-1", "u", "a")

	if len(repo.updateCalls) != 1 {
		t.Fatalf("UpdateTitleIfPending must settle row off auto_pending on llm error; got %d calls, want 1", len(repo.updateCalls))
	}
	if repo.updateCalls[0].Title != "" {
		t.Fatalf("fallback title got=%q want %q", repo.updateCalls[0].Title, "")
	}
}

// TestGenerateAndSave_EmptyResponse pins the same no-re-fire invariant for the
// empty-after-sanitize path: the row is settled with the fallback title so the
// fire-gate does not keep re-spawning the titler.
func TestGenerateAndSave_EmptyResponse(t *testing.T) {
	captureLogs(t)

	router := &fakeRouter{returnContent: ""}
	repo := &fakeConvRepo{}
	tt := NewTitler(router, repo, "test-model")

	tt.GenerateAndSave(context.Background(), "biz-1", "conv-1", "u", "a")

	if len(repo.updateCalls) != 1 {
		t.Fatalf("UpdateTitleIfPending must settle row off auto_pending on empty response; got %d calls, want 1", len(repo.updateCalls))
	}
	if repo.updateCalls[0].Title != "" {
		t.Fatalf("fallback title got=%q want %q", repo.updateCalls[0].Title, "")
	}
}

func TestGenerateAndSave_PIIReject_Terminal(t *testing.T) {
	buf := captureLogs(t)

	router := &fakeRouter{returnContent: "Связь user@example.com и +7 495 1234567"}
	repo := &fakeConvRepo{}
	tt := NewTitler(router, repo, "test-model")

	tt.GenerateAndSave(context.Background(), "biz-1", "conv-1", "u", "a")

	if len(repo.updateCalls) != 1 {
		t.Fatalf("expected exactly one Update call (terminal write); got %d", len(repo.updateCalls))
	}
	if repo.updateCalls[0].Title != "" {
		t.Fatalf("terminal title got=%q want %q", repo.updateCalls[0].Title, "")
	}
	captured := buf.String()
	if !strings.Contains(captured, "regex_class") {
		t.Fatalf("expected regex_class field in log output, got: %s", captured)
	}
	if strings.Contains(captured, "user@example.com") {
		t.Fatalf("PII leak in logs: matched substring appeared in log output: %s", captured)
	}
}

func TestGenerateAndSave_ManualWonRace(t *testing.T) {
	buf := captureLogs(t)

	router := &fakeRouter{returnContent: "Заголовок"}
	repo := &fakeConvRepo{updateRetErr: domain.ErrConversationNotFound}
	tt := NewTitler(router, repo, "test-model")

	tt.GenerateAndSave(context.Background(), "biz-1", "conv-1", "u", "a")

	if len(repo.updateCalls) != 1 {
		t.Fatalf("expected one UpdateTitleIfPending call (no-op surfaced via err); got %d", len(repo.updateCalls))
	}
	captured := buf.String()
	if !strings.Contains(captured, "manual_won_race") {
		t.Fatalf("expected manual_won_race outcome in log output, got: %q", captured)
	}
	if !strings.Contains(captured, "level=INFO") {
		t.Fatalf("expected INFO level for manual_won_race, got: %q", captured)
	}
}

func TestGenerateAndSave_PersistError(t *testing.T) {
	captureLogs(t)

	router := &fakeRouter{returnContent: "Заголовок"}
	repo := &fakeConvRepo{updateRetErr: errors.New("mongo unreachable")}
	tt := NewTitler(router, repo, "test-model")

	tt.GenerateAndSave(context.Background(), "biz-1", "conv-1", "u", "a")

	if len(repo.updateCalls) != 1 {
		t.Fatalf("expected one UpdateTitleIfPending call; got %d", len(repo.updateCalls))
	}
}

// TestGenerateAndSave_LogShape: negative regression test — capture log
// output and assert that NONE of the banned PII substrings AND the
// original chat content AND the generated title appear in any log line.
func TestGenerateAndSave_LogShape(t *testing.T) {
	buf := captureLogs(t)

	const piiUserMsg = "моя почта user@x.ru а карта 4111111111111111"
	const piiAssistant = "перезвоню по +7 (495) 123-45-67"
	const generatedTitle = "Контакты клиента"

	router := &fakeRouter{returnContent: generatedTitle}
	repo := &fakeConvRepo{}
	tt := NewTitler(router, repo, "test-model")

	tt.GenerateAndSave(context.Background(), "biz-1", "conv-1", piiUserMsg, piiAssistant)

	captured := buf.String()
	bannedSubstrings := []string{
		"user@x.ru",
		"4111111111111111",
		"+7 (495) 123-45-67",
		piiUserMsg,
		piiAssistant,
		generatedTitle,
	}
	for _, s := range bannedSubstrings {
		if strings.Contains(captured, s) {
			t.Fatalf("Log shape violation: captured logs contain banned substring %q. Logs: %s", s, captured)
		}
	}
	for _, s := range []string{"conversation_id", "business_id", "prompt_length", "response_length"} {
		if !strings.Contains(captured, s) {
			t.Fatalf("Expected structured metadata field %q in log output, got: %s", s, captured)
		}
	}
}

// TestGenerateAndSave_PreRedact: the user message reaching the cheap
// LLM must be redacted; the raw email substring must not appear, and the
// "[Скрыто]" placeholder must be present.
func TestGenerateAndSave_PreRedact(t *testing.T) {
	captureLogs(t)

	router := &fakeRouter{returnContent: "ok"}
	repo := &fakeConvRepo{}
	tt := NewTitler(router, repo, "test-model")

	tt.GenerateAndSave(context.Background(), "biz-1", "conv-1", "пиши на user@x.ru", "ok")

	if router.lastReq == nil {
		t.Fatalf("router.Chat was not invoked")
	}
	var userPromptContent string
	for _, m := range router.lastReq.Messages {
		if m.Role == "user" {
			userPromptContent = m.Content
			break
		}
	}
	if userPromptContent == "" {
		t.Fatalf("no user-role message found in lastReq.Messages: %+v", router.lastReq.Messages)
	}
	if strings.Contains(userPromptContent, "user@x.ru") {
		t.Fatalf("Pre-redact failed: user message in LLM prompt still contains raw email: %q", userPromptContent)
	}
	if !strings.Contains(userPromptContent, "[Скрыто]") {
		t.Fatalf("Pre-redact failed: expected [Скрыто] placeholder in prompt, got: %q", userPromptContent)
	}
}

// --- locale-aware title prompt ---

// TestGenerateAndSave_EnglishLocale_UsesEnglishPrompt: when the ctx carries
// language.English, both the system instruction and the user-template
// framing switch to English.
func TestGenerateAndSave_EnglishLocale_UsesEnglishPrompt(t *testing.T) {
	captureLogs(t)

	router := &fakeRouter{returnContent: "Plan a post"}
	repo := &fakeConvRepo{}
	tt := NewTitler(router, repo, "test-model")

	ctx := i18n.WithLocale(context.Background(), language.English)
	tt.GenerateAndSave(ctx, "biz-1", "conv-1", "help me", "of course")

	if router.lastReq == nil {
		t.Fatal("router.Chat was not invoked")
	}
	var sys, user string
	for _, m := range router.lastReq.Messages {
		switch m.Role {
		case "system":
			sys = m.Content
		case "user":
			user = m.Content
		}
	}
	if !strings.HasPrefix(sys, "Write a short title") {
		t.Errorf("system prompt should be English, got: %q", sys)
	}
	if strings.Contains(sys, "Сформулируй") {
		t.Errorf("system prompt leaked RU: %q", sys)
	}
	if !strings.HasPrefix(user, "User:") {
		t.Errorf("user message should use EN framing, got: %q", user)
	}
	if strings.Contains(user, "Пользователь:") {
		t.Errorf("user message leaked RU framing: %q", user)
	}
}

func TestGenerateAndSave_RussianLocale_KeepsRussianPrompt(t *testing.T) {
	captureLogs(t)

	router := &fakeRouter{returnContent: "Заголовок"}
	repo := &fakeConvRepo{}
	tt := NewTitler(router, repo, "test-model")

	ctx := i18n.WithLocale(context.Background(), language.Russian)
	tt.GenerateAndSave(ctx, "biz-1", "conv-1", "помоги", "конечно")

	if router.lastReq == nil {
		t.Fatal("router.Chat was not invoked")
	}
	var sys, user string
	for _, m := range router.lastReq.Messages {
		switch m.Role {
		case "system":
			sys = m.Content
		case "user":
			user = m.Content
		}
	}
	if !strings.HasPrefix(sys, "Сформулируй") {
		t.Errorf("system prompt should be RU, got: %q", sys)
	}
	if !strings.HasPrefix(user, "Пользователь:") {
		t.Errorf("user message should use RU framing, got: %q", user)
	}
}

// TestTitler_PassesBusinessIDToLLM pins business-attribution for the titler
// path: the businessID parameter MUST be parsed into ChatRequest.BusinessID
// so the resulting cost row attributes to the conversation's business.
func TestTitler_PassesBusinessIDToLLM(t *testing.T) {
	captureLogs(t)

	const bizID = "11111111-2222-3333-4444-555555555555"
	router := &fakeRouter{returnContent: "Заголовок"}
	repo := &fakeConvRepo{}
	tt := NewTitler(router, repo, "test-model")

	tt.GenerateAndSave(context.Background(), bizID, "conv-1", "u", "a")

	if router.lastReq == nil {
		t.Fatal("router.Chat was not invoked")
	}
	if got := router.lastReq.BusinessID.String(); got != bizID {
		t.Fatalf("ChatRequest.BusinessID = %q, want %q", got, bizID)
	}
}

func TestTitler_SystemCallUsesBusinessTier(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		name     string
		resolver TitlerPlanResolver
		want     string
	}{
		{"default", nil, "free"},
		{"empty tier", fakeSummaryResolver{}, "free"},
		{"paid", fakeSummaryResolver{plan: planresolver.Plan{RateLimitTier: "pro"}}, "pro"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bizID := uuid.New()
			router := &fakeRouter{returnContent: "Title"}
			titler := NewTitler(router, &fakeConvRepo{}, "test-model")
			titler.SetPlanResolver(tc.resolver)
			titler.GenerateAndSave(t.Context(), bizID.String(), "conv-1", "u", "a")
			require.NotNil(t, router.lastReq)
			require.Equal(t, bizID, router.lastReq.BusinessID)
			require.Equal(t, uuid.Nil, router.lastReq.UserID)
			require.Equal(t, tc.want, router.lastReq.Tier)
		})
	}
}

// TestTitler_MalformedBusinessID_DegradesToNil — fail-closed: a non-UUID
// businessID (e.g. legacy "b1" sentinel from chat_proxy tests) MUST land as
// uuid.Nil so the router skips billing rather than write a corrupt row. The
// titler still runs the full pipeline (no early return).
func TestTitler_MalformedBusinessID_DegradesToNil(t *testing.T) {
	captureLogs(t)

	router := &fakeRouter{returnContent: "Заголовок"}
	repo := &fakeConvRepo{}
	tt := NewTitler(router, repo, "test-model")

	tt.GenerateAndSave(context.Background(), "not-a-uuid", "conv-1", "u", "a")

	if router.lastReq == nil {
		t.Fatal("router.Chat was not invoked")
	}
	if got := router.lastReq.BusinessID.String(); got != "00000000-0000-0000-0000-000000000000" {
		t.Fatalf("malformed businessID must degrade to uuid.Nil, got %q", got)
	}
	if len(repo.updateCalls) != 1 {
		t.Fatalf("expected 1 UpdateTitleIfPending call even with malformed bizID, got %d", len(repo.updateCalls))
	}
}

func TestTitler_PersistedTitleAcrossLocales(t *testing.T) {
	for _, tag := range []language.Tag{language.Russian, language.English} {
		for _, tc := range []struct {
			name    string
			content string
			err     error
			want    string
		}{
			{name: "provider failure", err: errors.New("unavailable")},
			{name: "empty response"},
			{name: "PII rejection", content: "user@example.com"},
			{name: "model title", content: "Plan a post", want: "Plan a post"},
		} {
			t.Run(tag.String()+"/"+tc.name, func(t *testing.T) {
				repo := &fakeConvRepo{}
				titler := NewTitler(&fakeRouter{returnContent: tc.content, returnErr: tc.err}, repo, "test-model")
				titler.GenerateAndSave(i18n.WithLocale(context.Background(), tag), "", "conversation", "help", "sure")
				if len(repo.updateCalls) != 1 || repo.updateCalls[0].Title != tc.want {
					t.Fatalf("persisted writes = %v, want title %q", repo.updateCalls, tc.want)
				}
			})
		}
	}
}

type reasoningTitleCaller struct {
	budgets         []int
	alwaysTruncated bool
}

func (f *reasoningTitleCaller) Chat(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	f.budgets = append(f.budgets, req.MaxTokens)
	if req.MaxTokens < 500 || f.alwaysTruncated {
		return &llm.ChatResponse{FinishReason: "length"}, nil
	}
	return &llm.ChatResponse{Content: "Кофейный цифровой помощник", FinishReason: "stop"}, nil
}

func TestTitler_ReasoningBudgetRetry(t *testing.T) {
	for _, truncated := range []bool{false, true} {
		t.Run(fmt.Sprint(truncated), func(t *testing.T) {
			caller := &reasoningTitleCaller{alwaysTruncated: truncated}
			repo := &fakeConvRepo{}
			titler := NewTitler(caller, repo, "reasoning-model")
			titler.GenerateAndSave(context.Background(), "", "conversation", "Кофейня", "Помогу")
			if len(caller.budgets) != 2 || caller.budgets[0] < 300 || caller.budgets[1] <= caller.budgets[0] {
				t.Fatalf("unexpected budgets: %v", caller.budgets)
			}
			if len(repo.updateCalls) != 1 {
				t.Fatalf("writes: %v", repo.updateCalls)
			}
			title := repo.updateCalls[0].Title
			if truncated {
				if title != "" {
					t.Fatalf("fallback: %q", title)
				}
			} else if title != "Кофейный цифровой помощник" {
				t.Fatalf("title: %q", title)
			}
		})
	}
}
