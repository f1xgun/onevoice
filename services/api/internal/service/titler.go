package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/text/language"

	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/i18n"
	"github.com/f1xgun/onevoice/pkg/llm"
	"github.com/f1xgun/onevoice/pkg/security"
)

// Tunables for title generation. See docs/services/titler.md.
const (
	titleMaxChars        = 80 // cap in RUNES (Russian runes are multi-byte).
	titleMaxOutputTokens = 300
	titleTemperature     = 0.3 // research-recommended low-but-not-zero.

	titleSystemPromptRu = "Сформулируй короткий заголовок (3–6 слов) для этого диалога. Без кавычек и точек в конце."
	titleSystemPromptEn = "Write a short title (3–6 words) for this conversation. No quotes or trailing punctuation."
)

// titleSystemPrompt returns the cheap-model instruction for the requested locale (EN or RU).
func titleSystemPrompt(tag language.Tag) string {
	if tag == language.English {
		return titleSystemPromptEn
	}
	return titleSystemPromptRu
}

// userTemplate returns the per-locale "User: … / Assistant: …" fmt.Sprintf framing.
func userTemplate(tag language.Tag) string {
	if tag == language.English {
		return "User: %s\n\nAssistant: %s"
	}
	return "Пользователь: %s\n\nАссистент: %s"
}

// chatCaller is the package-private LLM-call mocking seam; *llm.Router satisfies it implicitly.
// See docs/services/titler.md.
type chatCaller interface {
	Chat(ctx context.Context, req llm.ChatRequest) (*llm.ChatResponse, error)
}

// TitlerPlanResolver shares the billing summary's read-only plan lookup.
type TitlerPlanResolver = PlanResolver

// Titler generates and atomically persists short chat titles via the cheap TITLER_MODEL.
// See docs/services/titler.md.
type Titler struct {
	planResolver TitlerPlanResolver
	router       chatCaller
	repo         domain.ConversationRepository
	model        string
}

// NewTitler constructs a Titler; nil router/repo or empty model panics (wiring-bug guard).
// See docs/services/titler.md.
func NewTitler(router chatCaller, repo domain.ConversationRepository, model string) *Titler {
	if router == nil {
		panic("NewTitler: router cannot be nil")
	}
	if repo == nil {
		panic("NewTitler: repo cannot be nil")
	}
	if model == "" {
		panic("NewTitler: model cannot be empty (set TITLER_MODEL or LLM_MODEL)")
	}
	return &Titler{router: router, repo: repo, model: model}
}

// SetPlanResolver configures the business tier lookup before the first title request.
func (t *Titler) SetPlanResolver(r TitlerPlanResolver) {
	t.planResolver = r
}

// GenerateAndSave runs the full best-effort auto-title pipeline (redact → LLM → sanitize → PII gate → atomic write).
// Caller MUST pass a long-lived ctx (see chat_proxy.go persistCtx pattern); logs are metadata-only.
// See docs/services/titler.md.
func (t *Titler) GenerateAndSave(ctx context.Context, businessID, conversationID, userMsg, assistantMsg string) {
	metricStart := time.Now()

	tag := i18n.LocaleFromContext(ctx)

	redactedUser := security.RedactPII(userMsg)
	redactedAssistant := security.RedactPII(assistantMsg)
	promptLen := len(redactedUser) + len(redactedAssistant)

	bizID := uuid.Nil
	if businessID != "" {
		if parsed, perr := uuid.Parse(businessID); perr == nil {
			bizID = parsed
		} else {
			slog.WarnContext(ctx, "auto-title: malformed business_id, billing will be skipped",
				"business_id", businessID, "error", perr)
		}
	}

	tier := "free"
	if t.planResolver != nil && bizID != uuid.Nil {
		if resolved := t.planResolver.Resolve(ctx, bizID).RateLimitTier; resolved != "" {
			tier = resolved
		}
	}

	req := llm.ChatRequest{
		UserID:     uuid.Nil,
		BusinessID: bizID,
		Model:      t.model,
		Messages: []llm.Message{
			{Role: "system", Content: titleSystemPrompt(tag)},
			{Role: "user", Content: fmt.Sprintf(userTemplate(tag), redactedUser, redactedAssistant)},
		},
		MaxTokens:   titleMaxOutputTokens,
		Temperature: titleTemperature,
		Tier:        tier,
	}

	resp, err := t.router.Chat(ctx, req)
	if err == nil && resp != nil && strings.TrimSpace(resp.Content) == "" && resp.FinishReason == "length" {
		req.MaxTokens = titleMaxOutputTokens * 2
		resp, err = t.router.Chat(ctx, req)
	}
	if err != nil {
		slog.WarnContext(ctx, "auto-title: llm error",
			"conversation_id", conversationID,
			"business_id", businessID,
			"prompt_length", promptLen,
			"rejected_by", "llm_error",
			"duration_ms", time.Since(metricStart).Milliseconds(),
			"error", err,
		)
		t.settleFallback(ctx, businessID, conversationID, promptLen, "llm_error")
		return
	}

	respLen := len(resp.Content)
	title := sanitizeTitle(resp.Content)
	if title == "" {
		slog.WarnContext(ctx, "auto-title: empty after sanitize",
			"conversation_id", conversationID,
			"business_id", businessID,
			"prompt_length", promptLen,
			"response_length", respLen,
			"rejected_by", "empty_response",
			"duration_ms", time.Since(metricStart).Milliseconds(),
		)
		t.settleFallback(ctx, businessID, conversationID, promptLen, "empty_response")
		return
	}

	if class, hit := security.ContainsPIIClass(title); hit {
		terminalTitle := ""
		slog.WarnContext(ctx, "auto-title: pii rejected",
			"conversation_id", conversationID,
			"business_id", businessID,
			"prompt_length", promptLen,
			"response_length", respLen,
			"rejected_by", "pii_regex",
			"regex_class", class,
			"duration_ms", time.Since(metricStart).Milliseconds(),
		)
		if writeErr := t.repo.UpdateTitleIfPending(ctx, conversationID, terminalTitle); writeErr != nil {
			if errors.Is(writeErr, domain.ErrConversationNotFound) {
				slog.InfoContext(ctx, "auto-title: terminal write no-op (manual won race)",
					"conversation_id", conversationID,
					"business_id", businessID,
					"prompt_length", promptLen,
					"response_length", respLen,
					"outcome", "manual_won_race",
				)
				recordAttempt("failure", "manual_won_race")
				return
			}
			slog.WarnContext(ctx, "auto-title: terminal write failed",
				"conversation_id", conversationID,
				"business_id", businessID,
				"prompt_length", promptLen,
				"response_length", respLen,
				"rejected_by", "terminal_write_error",
				"error", writeErr,
			)
			recordAttempt("failure", "terminal_write_error")
			return
		}
		recordAttempt("failure", "pii_reject")
		return
	}

	if writeErr := t.repo.UpdateTitleIfPending(ctx, conversationID, title); writeErr != nil {
		if errors.Is(writeErr, domain.ErrConversationNotFound) {
			slog.InfoContext(ctx, "auto-title: no-op (manual rename or deleted)",
				"conversation_id", conversationID,
				"business_id", businessID,
				"prompt_length", promptLen,
				"response_length", respLen,
				"outcome", "manual_won_race",
			)
			recordAttempt("failure", "manual_won_race")
			return
		}
		slog.WarnContext(ctx, "auto-title: persist error",
			"conversation_id", conversationID,
			"business_id", businessID,
			"prompt_length", promptLen,
			"response_length", respLen,
			"rejected_by", "persist_error",
			"error", writeErr,
		)
		recordAttempt("failure", "persist_error")
		return
	}

	slog.InfoContext(ctx, "auto-title: success",
		"conversation_id", conversationID,
		"business_id", businessID,
		"prompt_length", promptLen,
		"response_length", respLen,
		"outcome", "ok",
		"duration_ms", time.Since(metricStart).Milliseconds(),
	)
	recordAttempt("success", "ok")
}

// settleFallback writes an empty title with the generated status as a language-neutral fallback via the same
// atomic UpdateTitleIfPending used by the PII-reject path, flipping the row off
// title_status=auto_pending so the chat-turn fire-gate stops re-spawning (and
// re-billing) the titler on every subsequent turn after a transient failure.
// outcome is the originating failure reason ("llm_error" | "empty_response")
// used for the metric label; on a successful settle the recorded outcome
// becomes that reason, on a no-op/error it records the settle-write result.
func (t *Titler) settleFallback(ctx context.Context, businessID, conversationID string, promptLen int, outcome string) {
	fallbackTitle := ""
	if writeErr := t.repo.UpdateTitleIfPending(ctx, conversationID, fallbackTitle); writeErr != nil {
		if errors.Is(writeErr, domain.ErrConversationNotFound) {
			slog.InfoContext(ctx, "auto-title: fallback no-op (manual rename or deleted)",
				"conversation_id", conversationID,
				"business_id", businessID,
				"prompt_length", promptLen,
				"rejected_by", outcome,
				"outcome", "manual_won_race",
			)
			recordAttempt("failure", "manual_won_race")
			return
		}
		slog.WarnContext(ctx, "auto-title: fallback write failed",
			"conversation_id", conversationID,
			"business_id", businessID,
			"prompt_length", promptLen,
			"rejected_by", outcome,
			"error", writeErr,
		)
		recordAttempt("failure", "terminal_write_error")
		return
	}
	recordAttempt("failure", outcome)
}

// sanitizeTitle strips quotes/trailing punctuation/whitespace and caps at titleMaxChars RUNES.
// See docs/services/titler.md.
func sanitizeTitle(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"'«»“”`)
	s = strings.TrimRight(s, ".!?;:")
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > titleMaxChars {
		runes := []rune(s)
		s = string(runes[:titleMaxChars])
	}
	return s
}
