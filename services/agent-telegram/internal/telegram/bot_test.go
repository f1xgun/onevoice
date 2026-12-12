package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/safefetch"
)

// newMockTelegramServer creates a mock Telegram Bot API server.
// handler is called for all non-getMe requests.
func newMockTelegramServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getMe") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"ok": true,
				"result": map[string]interface{}{
					"id":         12345,
					"is_bot":     true,
					"first_name": "TestBot",
					"username":   "test_bot",
				},
			})
			return
		}
		handler(w, r)
	}))
}

// newTestBot creates a Bot connected to a mock Telegram API server.
func newTestBot(t *testing.T, srv *httptest.Server) *Bot {
	t.Helper()
	api, err := tgbotapi.NewBotAPIWithClient(
		"test-token",
		srv.URL+"/bot%s/%s",
		srv.Client(),
	)
	require.NoError(t, err)
	return &Bot{api: api}
}

func TestSendMessage_Success(t *testing.T) {
	var capturedPath string
	var capturedChatID string
	var capturedText string

	srv := newMockTelegramServer(t, func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		_ = r.ParseForm()
		capturedChatID = r.FormValue("chat_id")
		capturedText = r.FormValue("text")

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"ok": true,
			"result": map[string]interface{}{
				"message_id": 42,
				"chat":       map[string]interface{}{"id": -1001234567890},
				"text":       "Hello!",
			},
		})
	})
	defer srv.Close()

	bot := newTestBot(t, srv)
	sent, err := bot.SendMessage("-1001234567890", "Hello!")

	require.NoError(t, err)
	assert.Contains(t, capturedPath, "/sendMessage")
	assert.Equal(t, "-1001234567890", capturedChatID)
	assert.Equal(t, "Hello!", capturedText)
	assert.Equal(t, 42, sent.MessageID, "receipt must carry the Telegram-assigned message id")
	assert.Empty(t, sent.ChatUsername, "a chat without a public username yields an empty receipt username")
}

// TestSendMessage_ReceiptCarriesPublicUsername — when the API response echoes
// the chat's public username, the receipt must surface it so the caller can
// build a t.me permalink even for a channel addressed by numeric id.
func TestSendMessage_ReceiptCarriesPublicUsername(t *testing.T) {
	srv := newMockTelegramServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"ok": true,
			"result": map[string]interface{}{
				"message_id": 77,
				"chat":       map[string]interface{}{"id": -1001234567890, "username": "onevoice_news"},
			},
		})
	})
	defer srv.Close()

	bot := newTestBot(t, srv)
	sent, err := bot.SendMessage("-1001234567890", "Hello!")

	require.NoError(t, err)
	assert.Equal(t, 77, sent.MessageID)
	assert.Equal(t, "onevoice_news", sent.ChatUsername,
		"the response chat username must reach the receipt")
}

func TestSendMessage_PublicChannelUsername(t *testing.T) {
	var capturedChatID string
	var capturedText string

	srv := newMockTelegramServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		capturedChatID = r.FormValue("chat_id")
		capturedText = r.FormValue("text")

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":     true,
			"result": map[string]interface{}{"message_id": 7},
		})
	})
	defer srv.Close()

	bot := newTestBot(t, srv)
	_, err := bot.SendMessage("@onevoice_test", "Hello, public channel!")

	require.NoError(t, err)
	assert.Equal(t, "@onevoice_test", capturedChatID, "public @username must be sent verbatim as chat_id")
	assert.Equal(t, "Hello, public channel!", capturedText)
}

func TestSendMessage_APIError(t *testing.T) {
	srv := newMockTelegramServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":          false,
			"description": "Bad Request: chat not found",
			"error_code":  400,
		})
	})
	defer srv.Close()

	bot := newTestBot(t, srv)
	_, err := bot.SendMessage("999999", "Hello!")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "chat not found")
}

// stubFetcher swaps photoFetcher for the test and restores it on cleanup.
func stubFetcher(t *testing.T, fn fetcherFunc) {
	t.Helper()
	orig := photoFetcher
	photoFetcher = fn
	t.Cleanup(func() { photoFetcher = orig })
}

// fetcherFunc adapts a function to the imageFetcher interface.
type fetcherFunc func(ctx context.Context, rawURL string) ([]byte, string, error)

func (f fetcherFunc) Get(ctx context.Context, rawURL string) (body []byte, contentType string, err error) {
	return f(ctx, rawURL)
}

func TestSendPhoto_Success(t *testing.T) {
	stubFetcher(t, func(_ context.Context, _ string) ([]byte, string, error) {
		return []byte("fake-jpeg-data"), "image/jpeg", nil
	})

	var capturedPath string
	var capturedContentType string

	srv := newMockTelegramServer(t, func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedContentType = r.Header.Get("Content-Type")

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"ok": true,
			"result": map[string]interface{}{
				"message_id": 43,
				"chat":       map[string]interface{}{"id": -1001234567890},
			},
		})
	})
	defer srv.Close()

	bot := newTestBot(t, srv)
	sent, err := bot.SendPhoto("-1001234567890", "https://images.example.test/image.jpg", "Nice pic!")

	require.NoError(t, err)
	assert.Equal(t, 43, sent.MessageID, "photo receipt must carry the created post's message id")
	assert.Contains(t, capturedPath, "/sendPhoto")
	assert.Contains(t, capturedContentType, "multipart/form-data", "photo should be sent as multipart upload")
}

func TestSendPhoto_DownloadFails(t *testing.T) {
	stubFetcher(t, func(_ context.Context, _ string) ([]byte, string, error) {
		return nil, "", fmt.Errorf("status 404")
	})

	srv := newMockTelegramServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("should not call Telegram API when photo download fails")
	})
	defer srv.Close()

	bot := newTestBot(t, srv)
	_, err := bot.SendPhoto("-1001234567890", "https://images.example.test/missing.jpg", "caption")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "download photo")
}

func TestSendPhoto_InvalidURL(t *testing.T) {
	srv := newMockTelegramServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("should not call Telegram API when photo URL is invalid")
	})
	defer srv.Close()

	bot := newTestBot(t, srv)
	_, err := bot.SendPhoto("-1001234567890", "://invalid-url", "caption")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "download photo")
}

func TestSendPhoto_RejectsNonImageContentType(t *testing.T) {
	stubFetcher(t, func(_ context.Context, _ string) ([]byte, string, error) {
		return []byte("<html>not an image</html>"), "text/html", nil
	})

	srv := newMockTelegramServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("should not call Telegram API when fetched content-type is not an image")
	})
	defer srv.Close()

	bot := newTestBot(t, srv)
	_, err := bot.SendPhoto("-1001234567890", "https://images.example.test/page.html", "caption")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "content-type")
}

// TestSendPhoto_RejectsSSRF asserts the real safefetch guard blocks
// LLM-supplied internal/non-https photo URLs before any download or Telegram
// API call happens. The mock Telegram handler fails the test if reached.
func TestSendPhoto_RejectsSSRF(t *testing.T) {
	srv := newMockTelegramServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("should not call Telegram API when photo URL is blocked by SSRF guard")
	})
	defer srv.Close()

	bot := newTestBot(t, srv)
	disallowed := []string{
		"http://example.com/photo.jpg",
		"https://127.0.0.1/photo.jpg",
		"https://169.254.169.254/latest/meta-data",
		"https://10.0.0.1/photo.jpg",
		"https://[::1]/photo.jpg",
	}
	for _, raw := range disallowed {
		_, err := bot.SendPhoto("-1001234567890", raw, "caption")
		require.Error(t, err, "SendPhoto(%q) must be rejected", raw)
		require.ErrorIs(t, err, safefetch.ErrUnsafeURL, "SendPhoto(%q) must fail closed with ErrUnsafeURL", raw)
		assert.Contains(t, err.Error(), "download photo")
	}
}

func TestSendMessage_EmptyText(t *testing.T) {
	srv := newMockTelegramServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":          false,
			"description": "Bad Request: message text is empty",
			"error_code":  400,
		})
	})
	defer srv.Close()

	bot := newTestBot(t, srv)
	_, err := bot.SendMessage("-1001234567890", "")

	require.Error(t, err)
}

// TestSendMessage_StalledServerTimesOut asserts the Bot API client carries its
// own overall deadline. tgbotapi v5 builds requests with http.NewRequest (no
// context), so the only thing that can unblock a send against a server that
// accepts the connection but never writes response headers is the client's own
// timeout. The mock server below answers getMe (so the bot constructs) but then
// blocks every send past the configured timeout. With the timeout in place the
// send returns a timeout error; reverting it makes this hang until the test's
// own deadline trips it.
func TestSendMessage_StalledServerTimesOut(t *testing.T) {
	const clientTimeout = 200 * time.Millisecond

	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	srv := newMockTelegramServer(t, func(http.ResponseWriter, *http.Request) {
		<-release
	})
	defer srv.Close()
	defer unblock()

	client := newAPIClient(clientTimeout)
	api, err := tgbotapi.NewBotAPIWithClient("test-token", srv.URL+"/bot%s/%s", client)
	require.NoError(t, err)
	bot := &Bot{api: api}

	done := make(chan error, 1)
	go func() {
		_, sendErr := bot.SendMessage("-1001234567890", "Hello!")
		done <- sendErr
	}()

	select {
	case sendErr := <-done:
		require.Error(t, sendErr, "stalled server must surface a timeout, not a nil error")
		assert.Contains(t, strings.ToLower(sendErr.Error()), "timeout",
			"send against a stalled server must fail with a timeout error")
	case <-time.After(5 * time.Second):
		t.Fatal("SendMessage blocked far past the client timeout — no overall deadline is set on the Bot API client")
	}
}

// TestAnswerCallback_HitsAnswerCallbackQuery proves AnswerCallback issues the
// answerCallbackQuery Bot API call with the callback_query id, so the tapper's
// button spinner is acknowledged.
func TestAnswerCallback_HitsAnswerCallbackQuery(t *testing.T) {
	var capturedPath, capturedID, capturedText string
	srv := newMockTelegramServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		capturedPath = r.URL.Path
		capturedID = r.FormValue("callback_query_id")
		capturedText = r.FormValue("text")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "result": true})
	})
	defer srv.Close()

	bot := newTestBot(t, srv)
	err := bot.AnswerCallback("cbq-42", "Одобрено", false)

	require.NoError(t, err)
	assert.Contains(t, capturedPath, "/answerCallbackQuery")
	assert.Equal(t, "cbq-42", capturedID)
	assert.Equal(t, "Одобрено", capturedText)
}

// TestParseStartToken covers the strict /start parse: only a well-formed
// "/start <token>" DM with exactly one argument and a non-nil author yields a
// token. The poller checks the chat type separately.
func TestParseStartToken(t *testing.T) {
	from := &tgbotapi.User{ID: 123, UserName: "u"}
	cases := []struct {
		name    string
		msg     *tgbotapi.Message
		wantTok string
		wantOK  bool
	}{
		{"valid", &tgbotapi.Message{From: from, Text: "/start abcDEF-_123"}, "abcDEF-_123", true},
		{"valid_extra_space", &tgbotapi.Message{From: from, Text: "  /start   tok123  "}, "tok123", true},
		{"bare_start", &tgbotapi.Message{From: from, Text: "/start"}, "", false},
		{"two_args", &tgbotapi.Message{From: from, Text: "/start a b"}, "", false},
		{"plain_message", &tgbotapi.Message{From: from, Text: "hello there"}, "", false},
		{"nil_author", &tgbotapi.Message{Text: "/start tok"}, "", false},
		{"nil_message", nil, "", false},
		{"joined", &tgbotapi.Message{From: from, Text: "/starttok"}, "", false},
		{"not_start_command", &tgbotapi.Message{From: from, Text: "/startx tok"}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tok, ok := parseStartToken(tc.msg)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantTok, tok)
		})
	}
}
