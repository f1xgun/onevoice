package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/f1xgun/onevoice/pkg/netdial"
	"github.com/f1xgun/onevoice/pkg/safefetch"
)

// botAPITimeout bounds an entire Bot API round-trip. netdial only bounds the
// dial (10s); without an overall deadline a server that accepts the connection
// but stalls before sending response headers wedges the call forever, leaking
// the handler goroutine and socket and blocking graceful shutdown. tgbotapi v5
// builds requests with http.NewRequest (no context), so the handler ctx never
// reaches the transport — the client must carry the deadline itself. The long poll stays below this deadline.
const botAPITimeout = 30 * time.Second

// telegramAPIClient is the HTTP client backing the Bot API calls. It pins
// outbound dials to IPv4 — Yandex Cloud VMs have no IPv6 route, and
// api.telegram.org publishes AAAA records, so without this every Bot API
// request can hang on the dead v6 address until timeout.
var telegramAPIClient = newAPIClient(botAPITimeout)

// newAPIClient builds a Bot API HTTP client that forces IPv4 dials and bounds
// the whole round-trip by timeout, including the post-handshake wait for
// response headers and idle connection reuse.
func newAPIClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:           netdial.TCP4DialContext,
			ResponseHeaderTimeout: timeout,
			IdleConnTimeout:       timeout,
		},
	}
}

// photoFetcher downloads images from user-provided (LLM-supplied) URLs with
// SSRF protection: the URL is validated (https-only, no internal addresses) and
// dialed through a screened client before any bytes are read, so a
// prompt-injected internal address cannot be reached. Full TLS verification
// applies. IPv4 is forced for the same no-IPv6 reason as telegramAPIClient.
var photoFetcher imageFetcher = safefetch.New(safefetch.Options{
	ForceIPv4: true,
})

// imageFetcher downloads a validated image URL and returns the bytes plus the
// response Content-Type. *safefetch.Fetcher satisfies it; tests substitute a
// stub so the SSRF guard does not block loopback test servers.
type imageFetcher interface {
	Get(ctx context.Context, rawURL string) (body []byte, contentType string, err error)
}

// Bot wraps the Telegram Bot API client.
type Bot struct {
	api   *tgbotapi.BotAPI
	token string
}

// New creates a Bot with the given token. Retries transient network errors
// (api.telegram.org drops ~20% of TLS handshakes on some networks).
func New(token string) (*Bot, error) {
	var api *tgbotapi.BotAPI
	err := retryTransient(func() error {
		var e error
		api, e = tgbotapi.NewBotAPIWithClient(token, tgbotapi.APIEndpoint, telegramAPIClient)
		return e
	})
	if err != nil {
		return nil, sanitizeTokenError(err, token)
	}
	return &Bot{api: api, token: token}, nil
}

// retryTransient invokes fn up to defaultBotRetryAttempts times, backing off
// exponentially from defaultBotRetryDelay. Only network/TLS errors that are known
// to be safe to retry are considered transient; anything else is returned
// immediately.
func retryTransient(fn func() error) error {
	var err error
	for i := 0; i < defaultBotRetryAttempts; i++ {
		err = fn()
		if err == nil || !isTransientBotError(err) {
			return err
		}
		if i < defaultBotRetryAttempts-1 {
			time.Sleep(defaultBotRetryDelay << i)
		}
	}
	return err
}

// isTransientBotError reports whether the error is a known-safe-to-retry
// failure: TLS handshake reset, connection reset, EOF before response, or
// timeout. These are pre-response failures — the server has not processed
// the request, so retry will not duplicate side effects.
func isTransientBotError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "EOF"),
		strings.Contains(msg, "unexpected eof"),
		strings.Contains(msg, "connection reset"),
		strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "i/o timeout"),
		strings.Contains(msg, "TLS handshake"),
		strings.Contains(msg, "no such host"):
		return true
	}
	return false
}

// sanitizeTokenError replaces the bot token in an error's message with a
// redaction marker, preventing the full credential from leaking into logs
// via Go's net/url default Error() implementation.
func sanitizeTokenError(err error, token string) error {
	if err == nil || token == "" {
		return err
	}
	msg := err.Error()
	redacted := strings.ReplaceAll(msg, token, tokenRedactionMarker)
	if redacted == msg {
		return err
	}
	return errors.New(redacted)
}

// SentMessage is the delivery receipt of a channel send: the Telegram-assigned
// message id plus the chat's public @username (without the "@", empty for
// private channels). Together they are what a t.me permalink is built from —
// the Bot API reports the username on the response even when the send was
// addressed by numeric id, so public channels connected by id still yield one.
type SentMessage struct {
	MessageID    int
	ChatUsername string
}

// sentMessageOf extracts the permalink-relevant fields from a Bot API send
// response. Chat is nil-guarded: some sends echo no chat object back.
func sentMessageOf(m tgbotapi.Message) SentMessage {
	sent := SentMessage{MessageID: m.MessageID}
	if m.Chat != nil {
		sent.ChatUsername = m.Chat.UserName
	}
	return sent
}

// SendMessage sends a text message to the given chat and returns its delivery
// receipt. chat is a numeric ID (private chats/channels) or a public
// @channelusername — Telegram accepts either as chat_id.
func (b *Bot) SendMessage(chat, text string) (SentMessage, error) {
	msg := newTextMessage(chat, text)
	sent, err := b.api.Send(msg)
	if err != nil {
		return SentMessage{}, sanitizeTokenError(err, b.token)
	}
	return sentMessageOf(sent), nil
}

// SendMessageWithMarkup sends a text message with an optional inline keyboard.
// A nil markup makes it behave exactly like SendMessage — the additive path so
// callers that want [Approve][Reject] buttons opt in without changing the plain
// send. A non-nil pointer attaches the keyboard; nil leaves it off.
func (b *Bot) SendMessageWithMarkup(chat, text string, markup *tgbotapi.InlineKeyboardMarkup) error {
	msg := newTextMessage(chat, text)
	if markup != nil {
		msg.ReplyMarkup = *markup
	}
	_, err := b.api.Send(msg)
	return sanitizeTokenError(err, b.token)
}

// ApprovalKeyboard builds a two-button inline keyboard whose buttons carry the
// pre-signed opaque callback_data for the approve and reject actions. The
// caller (the send path) computes the callback_data via pkg/telegramcallback so
// bot.go stays free of the HMAC secret. Labels are the localized owner-facing
// button captions.
func ApprovalKeyboard(approveLabel, approveData, rejectLabel, rejectData string) tgbotapi.InlineKeyboardMarkup {
	return tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(approveLabel, approveData),
			tgbotapi.NewInlineKeyboardButtonData(rejectLabel, rejectData),
		),
	)
}

// newTextMessage builds a MessageConfig addressed to a numeric chat ID or a
// public @channelusername, matching Telegram's dual chat_id form.
func newTextMessage(chat, text string) tgbotapi.MessageConfig {
	if id, err := strconv.ParseInt(chat, 10, 64); err == nil {
		return tgbotapi.NewMessage(id, text)
	}
	return tgbotapi.NewMessageToChannel(chat, text)
}

// SendPhoto downloads the image from photoURL and sends it to Telegram as file
// bytes, avoiding Telegram-server-side URL fetching failures. Returns the
// delivery receipt of the created channel post.
func (b *Bot) SendPhoto(chat, photoURL, caption string) (SentMessage, error) {
	data, ct, err := photoFetcher.Get(context.Background(), photoURL)
	if err != nil {
		return SentMessage{}, fmt.Errorf("download photo: %w", err)
	}
	if !strings.HasPrefix(ct, "image/") {
		return SentMessage{}, fmt.Errorf("telegram: unexpected content-type %q, expected image/*", ct)
	}

	name := path.Base(photoURL)
	if name == "" || name == "." {
		name = "photo.jpg"
	}

	file := tgbotapi.FileBytes{Name: name, Bytes: data}
	var photo tgbotapi.PhotoConfig
	if id, perr := strconv.ParseInt(chat, 10, 64); perr == nil {
		photo = tgbotapi.NewPhoto(id, file)
	} else {
		photo = tgbotapi.NewPhotoToChannel(chat, file)
	}
	photo.Caption = caption
	sent, err := b.api.Send(photo)
	if err != nil {
		return SentMessage{}, sanitizeTokenError(err, b.token)
	}
	return sentMessageOf(sent), nil
}

// SendReply sends a text message as a reply to a specific message in a chat.
// chat is a numeric ID or a public @channelusername.
func (b *Bot) SendReply(chat string, messageID int, text string) error {
	msg := newTextMessage(chat, text)
	msg.ReplyToMessageID = messageID
	_, err := b.api.Send(msg)
	return sanitizeTokenError(err, b.token)
}

func commentReview(msg *tgbotapi.Message) map[string]any {
	if msg == nil || msg.Chat == nil || msg.Chat.Type == "private" || msg.Chat.Type == "channel" || msg.IsAutomaticForward ||
		(msg.SenderChat != nil && msg.SenderChat.ID == msg.Chat.ID) {
		return nil
	}
	if fields := strings.Fields(msg.Text); len(fields) > 0 && (fields[0] == startCommandPrefix || strings.HasPrefix(fields[0], startCommandPrefix+"@")) {
		return nil
	}
	text := msg.Text
	if text == "" {
		text = msg.Caption
	}
	if text == "" {
		text = mediaSummary(msg)
	}
	if text == "" {
		return nil
	}

	author := ""
	if msg.From != nil {
		author = msg.From.FirstName
		if msg.From.LastName != "" {
			author += " " + msg.From.LastName
		}
		if author == "" {
			author = msg.From.UserName
		}
	}
	if author == "" && msg.SenderChat != nil {
		author = msg.SenderChat.Title
	}
	if author == "" {
		author = msg.Chat.Title
	}

	review := map[string]interface{}{
		"id":         fmt.Sprintf("%d_%d", msg.Chat.ID, msg.MessageID),
		"message_id": msg.MessageID,
		"chat_id":    msg.Chat.ID,
		"author":     author,
		"rating":     0,
		"text":       text,
		"reply":      "",
		"created_at": time.Unix(int64(msg.Date), 0).UTC().Format(time.RFC3339),
	}

	if r := msg.ReplyToMessage; r != nil && r.IsAutomaticForward {
		if r.SenderChat != nil {
			review["channel_id"] = r.SenderChat.ID
		}
		review["channel_post_id"] = r.ForwardFromMessageID
	}

	return review
}

// CallbackEvent is the subset of a Telegram callback_query the approval plane
// needs. FromID is callback_query.from.id — the tapper's user id, which Telegram
// guarantees is authentic (the api-side consumer binds it to the batch business's
// verified owner id). Data is the opaque callback_data set on the button.
// QueryID and ChatID scope the answerCallbackQuery ack + the follow-up toast.
type CallbackEvent struct {
	QueryID string
	FromID  int64
	Data    string
	ChatID  int64
}

// callbackChatID returns the chat id the callback originated from, or 0 when the
// originating message is absent (inline-mode callbacks). It is used only to scope
// the answerCallbackQuery toast, never for authorization.
func callbackChatID(cq *tgbotapi.CallbackQuery) int64 {
	if cq.Message != nil && cq.Message.Chat != nil {
		return cq.Message.Chat.ID
	}
	return 0
}

// StartEvent is the subset of a "/start <token>" message the owner-link
// handshake needs. FromID is message.from.id — the tapper's user id, which
// Telegram guarantees is authentic; the api-side consumer binds it as the
// verified owner ONLY after the token validates. Token is the opaque deep-link
// token; Username is the @handle for logging only (never used for auth).
type StartEvent struct {
	Token    string
	FromID   int64
	Username string
}

// PollUpdates owns the sole getUpdates cursor. Dispatch the interactive events
// first, then persist comments. Any failure replays the batch at the old offset.
func (b *Bot) PollUpdates(ctx context.Context, inbox CommentInbox, onCallback func(CallbackEvent) error, onStart func(StartEvent) error) error {
	for ctx.Err() == nil {
		offset, err := inbox.Offset(ctx)
		if err == nil {
			var batch []tgbotapi.Update
			batch, err = b.api.GetUpdates(tgbotapi.UpdateConfig{
				Offset:         offset,
				Timeout:        updatePollTimeout,
				AllowedUpdates: []string{"message", "callback_query"},
			})
			if err == nil && len(batch) > 0 {
				err = dispatchBatch(ctx, batch, inbox, onCallback, onStart)
			}
		}
		if err != nil && ctx.Err() == nil {
			slog.Warn("telegram agent: update poll failed, retrying", "error", sanitizeTokenError(err, b.token))
			select {
			case <-ctx.Done():
			case <-time.After(defaultBotRetryDelay):
			}
		}
	}
	return ctx.Err()
}

func dispatchBatch(ctx context.Context, batch []tgbotapi.Update, inbox CommentInbox, onCallback func(CallbackEvent) error, onStart func(StartEvent) error) error {
	for i := range batch {
		if err := ctx.Err(); err != nil {
			return err
		}
		u := &batch[i]
		if cq := u.CallbackQuery; cq != nil && cq.From != nil {
			if onCallback != nil {
				if err := onCallback(CallbackEvent{QueryID: cq.ID, FromID: cq.From.ID, Data: cq.Data, ChatID: callbackChatID(cq)}); err != nil {
					return fmt.Errorf("dispatch callback: %w", err)
				}
			}
		} else if msg := u.Message; msg != nil && msg.Chat != nil && msg.Chat.Type == "private" {
			if token, ok := parseStartToken(msg); ok && onStart != nil {
				if err := onStart(StartEvent{Token: token, FromID: msg.From.ID, Username: msg.From.UserName}); err != nil {
					return fmt.Errorf("dispatch owner link: %w", err)
				}
			}
		}
	}
	for i := range batch {
		// Channel posts are admin broadcasts, never customer comments; comments
		// arrive as plain message updates in linked discussion supergroups.
		msg := batch[i].Message
		if review := commentReview(msg); review != nil {
			if err := inbox.Store(ctx, msg.Chat.ID, review); err != nil {
				return fmt.Errorf("store comment: %w", err)
			}
		}
	}
	return inbox.SaveOffset(ctx, batch[len(batch)-1].UpdateID+1)
}

// The caller checks that the command came from a private chat.
func parseStartToken(msg *tgbotapi.Message) (string, bool) {
	if msg == nil || msg.From == nil {
		return "", false
	}
	fields := strings.Fields(msg.Text)
	if len(fields) != 2 || fields[0] != startCommandPrefix {
		return "", false
	}
	return fields[1], true
}

// AnswerCallback acknowledges a callback_query so Telegram stops the button
// spinner. text is the optional toast shown to the tapper; alert=true renders it
// as a modal alert instead of a transient toast. An empty text sends a bare ack.
func (b *Bot) AnswerCallback(callbackQueryID, text string, alert bool) error {
	cb := tgbotapi.NewCallback(callbackQueryID, text)
	cb.ShowAlert = alert
	_, err := b.api.Request(cb)
	return sanitizeTokenError(err, b.token)
}

// mediaSummary returns a short placeholder describing a non-text message so
// that media comments (photo, sticker, voice, etc.) can still be stored as
// a review entry instead of being silently dropped.
func mediaSummary(msg *tgbotapi.Message) string {
	switch {
	case len(msg.Photo) > 0:
		return "[photo]"
	case msg.Video != nil:
		return "[video]"
	case msg.VideoNote != nil:
		return "[video note]"
	case msg.Voice != nil:
		return fmt.Sprintf("[voice %ds]", msg.Voice.Duration)
	case msg.Audio != nil:
		return "[audio]"
	case msg.Animation != nil:
		return "[gif]"
	case msg.Sticker != nil:
		if msg.Sticker.Emoji != "" {
			return "[sticker " + msg.Sticker.Emoji + "]"
		}
		return "[sticker]"
	case msg.Document != nil:
		return "[document]"
	case msg.Contact != nil:
		return "[contact]"
	case msg.Location != nil:
		return "[location]"
	case msg.Poll != nil:
		return "[poll]"
	}
	return ""
}
