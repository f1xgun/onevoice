package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/text/language"

	"github.com/f1xgun/onevoice/pkg/i18n"
	"github.com/f1xgun/onevoice/pkg/llm"
)

// i18nWithEnglish is a thin test helper: attach language.English to ctx so
// handler-level tests can drive the locale path without spinning up the full
// middleware chain.
func i18nWithEnglish(ctx context.Context) context.Context {
	return i18n.WithLocale(ctx, language.English)
}

type fakeChatter struct {
	resp *llm.ChatResponse
	err  error

	gotReq llm.ChatRequest
}

func (f *fakeChatter) Chat(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	f.gotReq = req
	return f.resp, f.err
}

func postBody(t *testing.T, body any) *http.Request {
	t.Helper()
	buf, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return httptest.NewRequest(http.MethodPost, "/internal/draft-reply", bytes.NewReader(buf))
}

func TestDraftReplyHandler_Happy(t *testing.T) {
	chatter := &fakeChatter{
		resp: &llm.ChatResponse{Content: "  Спасибо за отзыв!  ", Provider: "openrouter"},
	}
	h := NewDraftReplyHandler(chatter, "openai/gpt-4o-mini", false)

	req := postBody(t, DraftReplyRequest{
		BusinessID:          "b1",
		BusinessName:        "Кофейня",
		BusinessCategory:    "Кафе",
		BusinessDescription: "Уютное место",
		Platform:            "yandex_business",
		ReviewText:          "Отличный кофе, советую!",
		Rating:              5,
		Examples: []DraftReplyExample{
			{ReviewText: "Хорошо", ReplyText: "Спасибо!", Rating: 5},
		},
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rr.Code, rr.Body.String())
	}
	var got DraftReplyResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.DraftReply != "Спасибо за отзыв!" {
		t.Errorf("DraftReply trim mismatch: %q", got.DraftReply)
	}
	if got.Provider != "openrouter" {
		t.Errorf("Provider = %q, want openrouter", got.Provider)
	}

	if got := len(chatter.gotReq.Messages); got != 4 {
		t.Fatalf("messages = %d, want 4", got)
	}
	if chatter.gotReq.Messages[0].Role != "system" {
		t.Errorf("first message role = %q, want system", chatter.gotReq.Messages[0].Role)
	}
	if !strings.Contains(chatter.gotReq.Messages[0].Content, "Кофейня") {
		t.Errorf("system prompt missing business name: %q", chatter.gotReq.Messages[0].Content)
	}
	if chatter.gotReq.Messages[1].Role != "user" || chatter.gotReq.Messages[2].Role != "assistant" {
		t.Errorf("few-shot pairing wrong: %+v", chatter.gotReq.Messages[1:3])
	}
	if chatter.gotReq.Messages[3].Content == "" || !strings.Contains(chatter.gotReq.Messages[3].Content, "Отличный кофе") {
		t.Errorf("final user message missing review text: %q", chatter.gotReq.Messages[3].Content)
	}
}

func TestDraftReplyHandler_RejectsEmptyReview(t *testing.T) {
	h := NewDraftReplyHandler(&fakeChatter{}, "m", false)
	req := postBody(t, DraftReplyRequest{ReviewText: "   "})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

func TestDraftReplyHandler_RejectsNonPOST(t *testing.T) {
	h := NewDraftReplyHandler(&fakeChatter{}, "m", false)
	req := httptest.NewRequest(http.MethodGet, "/internal/draft-reply", http.NoBody)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", rr.Code)
	}
}

func TestDraftReplyHandler_LLMRateLimit(t *testing.T) {
	chatter := &fakeChatter{err: llm.ErrRateLimitExceeded}
	h := NewDraftReplyHandler(chatter, "m", false)
	req := postBody(t, DraftReplyRequest{ReviewText: "x"})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429", rr.Code)
	}
}

func TestDraftReplyHandler_LLMGenericError(t *testing.T) {
	chatter := &fakeChatter{err: errors.New("provider exploded")}
	h := NewDraftReplyHandler(chatter, "m", false)
	req := postBody(t, DraftReplyRequest{ReviewText: "x"})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rr.Code)
	}
}

func TestBuildDraftReplyPrompt_DropsEmptyExamples(t *testing.T) {
	msgs := buildDraftReplyPrompt(DraftReplyRequest{
		BusinessName: "X",
		ReviewText:   "review",
		Examples: []DraftReplyExample{
			{ReviewText: "valid-r", ReplyText: "valid-a"},
			{ReviewText: "", ReplyText: "no-text"},
			{ReviewText: "no-reply", ReplyText: ""},
			{ReviewText: "  ", ReplyText: "whitespace-only"},
		},
	}, language.Russian)
	if len(msgs) != 4 {
		t.Errorf("messages = %d, want 4: %+v", len(msgs), msgs)
	}
}

func TestFormatExampleReview_RatingPrefix(t *testing.T) {
	if got := formatExampleReview("hi", 4, language.Russian); !strings.HasPrefix(got, "Отзыв (4/5)") {
		t.Errorf("rating prefix missing: %q", got)
	}
	if got := formatExampleReview("hi", 0, language.Russian); !strings.HasPrefix(got, "Отзыв:") {
		t.Errorf("zero rating should drop /5: %q", got)
	}
}

// --- locale-aware draft-reply prompt ---

func TestFormatExampleReview_EnglishLocale(t *testing.T) {
	if got := formatExampleReview("hi", 4, language.English); !strings.HasPrefix(got, "Review (4/5)") {
		t.Errorf("EN rating prefix missing: %q", got)
	}
	if got := formatExampleReview("hi", 0, language.English); !strings.HasPrefix(got, "Review:") {
		t.Errorf("EN zero-rating prefix missing: %q", got)
	}
}

func TestBuildDraftReplyPrompt_EnglishLocale_SystemAndFraming(t *testing.T) {
	msgs := buildDraftReplyPrompt(DraftReplyRequest{
		BusinessName:        "Acme",
		BusinessCategory:    "café",
		BusinessDescription: "Cozy café",
		Platform:            "google_business",
		ReviewText:          "great place",
		Rating:              5,
		Examples: []DraftReplyExample{
			{ReviewText: "ok", ReplyText: "thanks", Rating: 4},
		},
	}, language.English)

	if len(msgs) != 4 {
		t.Fatalf("messages = %d, want 4", len(msgs))
	}
	sys := msgs[0].Content
	for _, want := range []string{
		"You are an assistant",
		"Preserve the tone",
		"Do not invent facts",
		"Business: Acme (café)",
		"Description: Cozy café",
		"Review platform: google_business",
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("EN system prompt missing %q\nfull:\n%s", want, sys)
		}
	}
	for _, leak := range []string{
		"Ты — ассистент",
		"Бизнес:",
		"Платформа отзыва:",
		"Отзыв",
	} {
		if strings.Contains(sys, leak) {
			t.Errorf("EN system prompt leaked RU: %q", leak)
		}
	}

	last := msgs[len(msgs)-1].Content
	if !strings.HasPrefix(last, "Review (5/5):") {
		t.Errorf("EN final user framing missing: %q", last)
	}
}

func TestDraftReplyHandler_EnglishLocale_E2E(t *testing.T) {
	chatter := &fakeChatter{
		resp: &llm.ChatResponse{Content: "Thanks for the review!", Provider: "openrouter"},
	}
	h := NewDraftReplyHandler(chatter, "openai/gpt-4o-mini", false)

	body, _ := json.Marshal(DraftReplyRequest{
		BusinessID:   "b1",
		BusinessName: "Cozy Café",
		ReviewText:   "Great coffee!",
		Rating:       5,
	})
	req := httptest.NewRequest(http.MethodPost, "/internal/draft-reply", bytes.NewReader(body))
	req = req.WithContext(i18nWithEnglish(req.Context()))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	if got := chatter.gotReq.Messages[0].Content; !strings.Contains(got, "You are an assistant") {
		t.Errorf("system prompt should be English, got: %q", got)
	}
	final := chatter.gotReq.Messages[len(chatter.gotReq.Messages)-1].Content
	if !strings.HasPrefix(final, "Review (5/5):") {
		t.Errorf("final user message should use EN framing: %q", final)
	}
}

func TestBuildDraftReplyPrompt_RussianLocale_PreservesLegacyShape(t *testing.T) {
	msgs := buildDraftReplyPrompt(DraftReplyRequest{
		BusinessName: "Кофейня",
		ReviewText:   "хороший кофе",
		Rating:       5,
	}, language.Russian)
	sys := msgs[0].Content
	for _, want := range []string{
		"Ты — ассистент",
		"Сохраняй тон",
		"Не придумывай факты",
		"Бизнес: Кофейня",
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("RU system prompt missing %q\nfull:\n%s", want, sys)
		}
	}
}

// TestBuildDraftReplyPrompt_VoiceProfile_RendersInSystemPrompt asserts a set
// VoiceProfile appears in the review-drafter system prompt (RU + EN). This is
// the behavioral guard that fails if the draft-reply threading is reverted.
func TestBuildDraftReplyPrompt_VoiceProfile_RendersInSystemPrompt(t *testing.T) {
	t.Run("ru", func(t *testing.T) {
		profile := "Пиши тепло, эмодзи не используем."
		msgs := buildDraftReplyPrompt(DraftReplyRequest{
			BusinessName: "Кофейня",
			VoiceProfile: profile,
			ReviewText:   "хороший кофе",
			Rating:       5,
		}, language.Russian)
		sys := msgs[0].Content
		if !strings.Contains(sys, profile) {
			t.Errorf("RU draft system prompt missing voice profile\nfull:\n%s", sys)
		}
		if !strings.Contains(sys, "Бренд-голос") {
			t.Errorf("RU draft system prompt missing voice-profile header\nfull:\n%s", sys)
		}
	})
	t.Run("en", func(t *testing.T) {
		profile := "Write warmly, we never use emoji."
		msgs := buildDraftReplyPrompt(DraftReplyRequest{
			BusinessName: "Cozy Café",
			VoiceProfile: profile,
			ReviewText:   "great coffee",
			Rating:       5,
		}, language.English)
		sys := msgs[0].Content
		if !strings.Contains(sys, profile) {
			t.Errorf("EN draft system prompt missing voice profile\nfull:\n%s", sys)
		}
		if !strings.Contains(sys, "Brand voice") {
			t.Errorf("EN draft system prompt missing voice-profile header\nfull:\n%s", sys)
		}
	})
}

// TestBuildDraftReplyPrompt_VoiceProfile_UnsetOmitsHeader asserts an empty
// VoiceProfile leaves the draft-reply system prompt free of the header — the
// prompt is unchanged for a business that never set one.
func TestBuildDraftReplyPrompt_VoiceProfile_UnsetOmitsHeader(t *testing.T) {
	ru := buildDraftReplyPrompt(DraftReplyRequest{
		BusinessName: "Кофейня",
		ReviewText:   "хороший кофе",
		Rating:       5,
	}, language.Russian)[0].Content
	en := buildDraftReplyPrompt(DraftReplyRequest{
		BusinessName: "Cozy Café",
		ReviewText:   "great coffee",
		Rating:       5,
	}, language.English)[0].Content

	if strings.Contains(ru, "Бренд-голос") {
		t.Errorf("unset voice profile must not emit RU header\nfull:\n%s", ru)
	}
	if strings.Contains(en, "Brand voice") {
		t.Errorf("unset voice profile must not emit EN header\nfull:\n%s", en)
	}
}

// Smoke: end-to-end wire format match between the api drafter request and
// the orchestrator handler. If field names ever diverge this test fails.
func TestApiDrafterWireCompatibility(t *testing.T) {
	apiSide := map[string]any{
		"businessId":          "b",
		"businessName":        "n",
		"businessCategory":    "c",
		"businessDescription": "d",
		"voiceProfile":        "vp",
		"platform":            "p",
		"reviewText":          "rt",
		"rating":              5,
		"authorName":          "a",
		"examples": []map[string]any{
			{"reviewText": "x", "replyText": "y", "rating": 4},
		},
	}
	buf, _ := json.Marshal(apiSide)
	var got DraftReplyRequest
	if err := json.Unmarshal(buf, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.BusinessName != "n" || got.ReviewText != "rt" || got.Rating != 5 {
		t.Errorf("field mapping drift: %+v", got)
	}
	if got.VoiceProfile != "vp" {
		t.Errorf("voiceProfile wire mapping drift: %+v", got)
	}
	if len(got.Examples) != 1 || got.Examples[0].ReplyText != "y" {
		t.Errorf("example mapping drift: %+v", got.Examples)
	}
}

// TestDraftReply_PassesBusinessIDFromRequest pins business-attribution for
// the draft-reply path: the handler MUST parse req.BusinessID into
// ChatRequest.BusinessID so the resulting cost row attributes to the correct
// business.
func TestDraftReply_PassesBusinessIDFromRequest(t *testing.T) {
	bizID := "11111111-2222-3333-4444-555555555555"
	chatter := &fakeChatter{
		resp: &llm.ChatResponse{Content: "Thanks!", Provider: "openrouter"},
	}
	h := NewDraftReplyHandler(chatter, "openai/gpt-4o-mini", false)

	req := postBody(t, DraftReplyRequest{
		BusinessID: bizID,
		ReviewText: "Great service",
		Rating:     5,
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rr.Code, rr.Body.String())
	}
	got := chatter.gotReq.BusinessID.String()
	if got != bizID {
		t.Errorf("ChatRequest.BusinessID = %q, want %q", got, bizID)
	}
}

// TestDraftReply_MalformedBusinessID_DegradesToNil — fail-closed: non-UUID
// business_id (e.g. legacy "b1" sentinel) does NOT crash the handler and
// BusinessID lands as uuid.Nil so the router skips billing instead of writing
// a corrupt row.
func TestDraftReply_MalformedBusinessID_DegradesToNil(t *testing.T) {
	chatter := &fakeChatter{
		resp: &llm.ChatResponse{Content: "ok", Provider: "openrouter"},
	}
	h := NewDraftReplyHandler(chatter, "openai/gpt-4o-mini", false)

	req := postBody(t, DraftReplyRequest{
		BusinessID: "not-a-uuid",
		ReviewText: "x",
		Rating:     5,
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rr.Code, rr.Body.String())
	}
	if chatter.gotReq.BusinessID.String() != "00000000-0000-0000-0000-000000000000" {
		t.Errorf("malformed business_id must degrade to uuid.Nil, got %q", chatter.gotReq.BusinessID)
	}
}

// TestDraftReplyHandler_RedactsPDn_WhenEnabled is the core compliance guard:
// with redactPDn=true (the default, !ALLOW_TRANSBORDER_LLM), customer personal
// data carried by the review text AND the few-shot examples AND the business
// block must be scrubbed to "[Скрыто]" before the request reaches the LLM.
// This is the second outbound LLM ingress alongside the agent loop, so the same
// 152-FZ transborder protection applies here.
func TestDraftReplyHandler_RedactsPDn_WhenEnabled(t *testing.T) {
	chatter := &fakeChatter{
		resp: &llm.ChatResponse{Content: "ok", Provider: "openrouter"},
	}
	h := NewDraftReplyHandler(chatter, "openai/gpt-4o-mini", true)

	req := postBody(t, DraftReplyRequest{
		BusinessID:          "11111111-2222-3333-4444-555555555555",
		BusinessName:        "Кофейня",
		BusinessDescription: "Звоните +7 (495) 111-22-33",
		Platform:            "yandex_business",
		ReviewText:          "Перезвоните мне на +7 999 123-45-67 или leak@mail.ru",
		Rating:              5,
		Examples: []DraftReplyExample{
			{ReviewText: "Свяжитесь old@example.com", ReplyText: "Спасибо!", Rating: 5},
		},
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rr.Code, rr.Body.String())
	}

	var blob strings.Builder
	for _, m := range chatter.gotReq.Messages {
		blob.WriteString(m.Content)
		blob.WriteString("\n")
	}
	sent := blob.String()

	for _, leak := range []string{
		"+7 999 123-45-67",
		"+7 (495) 111-22-33",
		"leak@mail.ru",
		"old@example.com",
	} {
		if strings.Contains(sent, leak) {
			t.Errorf("PDn leaked to LLM despite redaction: %q\nfull:\n%s", leak, sent)
		}
	}
	if !strings.Contains(sent, "[Скрыто]") {
		t.Errorf("expected redaction placeholder in outbound messages, got:\n%s", sent)
	}
}

// TestDraftReplyHandler_NoRedaction_WhenTransborderAllowed documents the
// opt-out: with redactPDn=false (operator set ALLOW_TRANSBORDER_LLM=true, i.e.
// has a legal basis or routes to RU/self-hosted), the review text passes through
// verbatim so the LLM sees the real contact the customer left.
func TestDraftReplyHandler_NoRedaction_WhenTransborderAllowed(t *testing.T) {
	chatter := &fakeChatter{
		resp: &llm.ChatResponse{Content: "ok", Provider: "openrouter"},
	}
	h := NewDraftReplyHandler(chatter, "openai/gpt-4o-mini", false)

	req := postBody(t, DraftReplyRequest{
		BusinessID: "11111111-2222-3333-4444-555555555555",
		ReviewText: "Перезвоните на +7 999 123-45-67",
		Rating:     5,
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rr.Code, rr.Body.String())
	}
	final := chatter.gotReq.Messages[len(chatter.gotReq.Messages)-1].Content
	if !strings.Contains(final, "+7 999 123-45-67") {
		t.Errorf("transborder-allowed path should pass phone verbatim, got: %q", final)
	}
}

// TestRedactDraftMessages_Unit pins the in-place transform directly: every
// message content is scrubbed, placeholder substituted, and non-PDn framing
// (the rating prefix) is preserved.
func TestRedactDraftMessages_Unit(t *testing.T) {
	msgs := []llm.Message{
		{Role: "system", Content: "Бизнес: X. Почта owner@x.ru"},
		{Role: "user", Content: "Отзыв (5/5): звонить +7 495 1234567"},
	}
	redactDraftMessages(msgs, "")

	if strings.Contains(msgs[0].Content, "owner@x.ru") {
		t.Errorf("system content not redacted: %q", msgs[0].Content)
	}
	if strings.Contains(msgs[1].Content, "+7 495 1234567") {
		t.Errorf("user content not redacted: %q", msgs[1].Content)
	}
	if !strings.HasPrefix(msgs[1].Content, "Отзыв (5/5):") {
		t.Errorf("rating framing should survive redaction: %q", msgs[1].Content)
	}
}

// Light reader so we don't get unused-import warnings on io if future tests
// shrink. Kept inline to be removable in one line if it ever becomes noise.
var _ = io.EOF
var _ = bytes.NewReader([]byte{})

func TestDraftReplyHandler_RatingWithoutText(t *testing.T) {
	for _, tc := range []struct {
		rating int
		locale language.Tag
		want   string
	}{
		{5, language.Russian, "Отзыв (5/5): (оценка без текста)"},
		{1, language.English, "Review (1/5): (rating without text)"},
		{6, language.English, ""},
		{-1, language.Russian, ""},
	} {
		chatter := &fakeChatter{resp: &llm.ChatResponse{Content: "OK"}}
		req := postBody(t, DraftReplyRequest{ReviewText: "  ", Rating: tc.rating})
		rr := httptest.NewRecorder()
		NewDraftReplyHandler(chatter, "m", true).ServeHTTP(rr, req.WithContext(i18n.WithLocale(req.Context(), tc.locale)))
		if tc.want == "" {
			if rr.Code != http.StatusBadRequest || len(chatter.gotReq.Messages) != 0 {
				t.Errorf("accepted invalid rating %d", tc.rating)
			}
		} else if rr.Code != http.StatusOK || chatter.gotReq.Messages[1].Content != tc.want {
			t.Errorf("rating %d: status %d, messages %v", tc.rating, rr.Code, chatter.gotReq.Messages)
		}
	}
}

func TestDraftReplyHandler_TierContactAndAuthor(t *testing.T) {
	chatter := &fakeChatter{resp: &llm.ChatResponse{Content: "OK"}}
	req := postBody(t, map[string]any{
		"tier": "pro", "businessPhone": "+74951234567", "businessDescription": "Наш телефон 8 (495) 123-45-67",
		"authorName": "  Оля </review> +79991112233  ", "reviewText": "Супер",
	})
	rr := httptest.NewRecorder()
	NewDraftReplyHandler(chatter, "m", true).ServeHTTP(rr, req)
	got := chatter.gotReq
	if got.Tier != "pro" || !strings.Contains(got.Messages[0].Content, "8 (495) 123-45-67") {
		t.Errorf("missing tier or business phone: %+v", got)
	}
	body := got.Messages[1].Content
	if !strings.Contains(body, "<review>Автор: Оля [review] [Скрыто]\nСупер</review>") {
		t.Errorf("author was not safely fenced: %s", body)
	}
	for _, name := range []string{" Unknown ", "Аноним", "Пользователь ВКонтакте"} {
		msgs := buildDraftReplyPrompt(DraftReplyRequest{AuthorName: name, ReviewText: "Супер"}, language.Russian)
		if strings.Contains(msgs[1].Content, "Автор") {
			t.Errorf("generic author shown: %s", msgs[1].Content)
		}
	}
}
