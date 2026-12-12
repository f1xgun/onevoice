package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/netdial"
)

// defaultTelegramAPIBase is the public Bot API root. Overridable via
// constructor for tests pointing at a mock server.
const defaultTelegramAPIBase = "https://api.telegram.org"

// defaultHTTPClientTimeout matches the prior Syncer default.
const defaultHTTPClientTimeout = 10 * time.Second

const maxTelegramPhotoBytes = 10 << 20

// TelegramSyncer pushes business updates to Telegram channels via the Bot API.
// Implements TitleSyncer + DescriptionSyncer + PhotoSyncer; Telegram has no
// schedule API so ScheduleSyncer is intentionally not implemented.
type TelegramSyncer struct {
	integrations integrationProvider
	httpClient   *http.Client
	telegramBase string
	publicURL    string
}

// Compile-time interface assertions.
var _ TitleSyncer = (*TelegramSyncer)(nil)
var _ DescriptionSyncer = (*TelegramSyncer)(nil)
var _ PhotoSyncer = (*TelegramSyncer)(nil)
var _ RemoteFetcher = (*TelegramSyncer)(nil)

// NewTelegramSyncer wires a TelegramSyncer. integrations is required;
// httpClient defaults to a 10s client; telegramBase defaults to the public
// Bot API root; publicURL is the API's public base URL used to resolve
// relative logo paths to absolute URLs for setChatPhoto.
func NewTelegramSyncer(integrations integrationProvider, httpClient *http.Client, telegramBase, publicURL string) *TelegramSyncer {
	if integrations == nil {
		panic("platform.NewTelegramSyncer: integrations cannot be nil")
	}
	if httpClient == nil {
		// Pin IPv4: api.telegram.org publishes AAAA records and Yandex Cloud
		// VMs have no IPv6 route, so a dual-stack dial can hang on the dead v6
		// address until timeout.
		httpClient = &http.Client{
			Timeout: defaultHTTPClientTimeout,
			Transport: &http.Transport{
				DialContext:           netdial.TCP4DialContext,
				ResponseHeaderTimeout: defaultHTTPClientTimeout,
				IdleConnTimeout:       defaultHTTPClientTimeout,
			},
		}
	}
	if telegramBase == "" {
		telegramBase = defaultTelegramAPIBase
	}
	return &TelegramSyncer{
		integrations: integrations,
		httpClient:   httpClient,
		telegramBase: telegramBase,
		publicURL:    publicURL,
	}
}

// SyncTitle updates the Telegram channel's title via setChatTitle.
func (t *TelegramSyncer) SyncTitle(ctx context.Context, b *domain.Business, integ domain.Integration) error {
	return t.syncTelegramTitle(ctx, b.ID, integ.ExternalID, b.Name)
}

// SyncDescription updates the Telegram channel's description via
// setChatDescription. The description is built (and truncated to 255 chars) by
// renderBusinessDescription: a per-business template override when set, else the
// default formatter that ships all business contact fields together.
func (t *TelegramSyncer) SyncDescription(ctx context.Context, b *domain.Business, integ domain.Integration) error {
	return t.syncTelegramDescription(ctx, b.ID, integ.ExternalID, renderBusinessDescription(b, maxTelegramDescription))
}

// SyncPhoto updates the Telegram channel's photo via setChatPhoto. Caller
// must guarantee b.LogoURL != "" — the dispatcher already filters that case.
func (t *TelegramSyncer) SyncPhoto(ctx context.Context, b *domain.Business, integ domain.Integration) error {
	return t.syncTelegramPhoto(ctx, b.ID, integ.ExternalID, b.LogoURL)
}

func (t *TelegramSyncer) syncTelegramTitle(ctx context.Context, businessID uuid.UUID, channelID, title string) error {
	botToken, err := t.integrations.GetDecryptedToken(ctx, businessID, a2a.AgentTelegram, channelID, reasonTelegramSyncChats)
	if err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram: get token failed", "channel_id", channelID, "error", err)
		return fmt.Errorf("get token: %w", err)
	}

	apiURL := fmt.Sprintf("%s/bot%s/setChatTitle?chat_id=%s&title=%s",
		t.telegramBase,
		botToken,
		url.QueryEscape(channelID),
		url.QueryEscape(title),
	)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, http.NoBody)
	if err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram setChatTitle build request failed", "channel_id", channelID, "error", err)
		return fmt.Errorf("build request: %w", err)
	}
	resp, err := t.httpClient.Do(httpReq)
	if err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram setChatTitle request failed", "channel_id", channelID, "error", redactURLErr(err))
		return fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var result struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram setChatTitle response parse failed", "channel_id", channelID, "error", err)
		return fmt.Errorf("parse response: %w", err)
	}
	if !result.OK {
		slog.WarnContext(ctx, "platform sync: telegram setChatTitle returned not ok", "channel_id", channelID)
		return fmt.Errorf("setChatTitle returned not ok")
	}
	slog.Info("platform sync: telegram title updated", "channel_id", channelID)
	return nil
}

func (t *TelegramSyncer) syncTelegramDescription(ctx context.Context, businessID uuid.UUID, channelID, description string) error {
	botToken, err := t.integrations.GetDecryptedToken(ctx, businessID, a2a.AgentTelegram, channelID, reasonTelegramSyncChannelMeta)
	if err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram: get token failed", "channel_id", channelID, "error", err)
		return fmt.Errorf("get token: %w", err)
	}

	apiURL := fmt.Sprintf("%s/bot%s/setChatDescription?chat_id=%s&description=%s",
		t.telegramBase,
		botToken,
		url.QueryEscape(channelID),
		url.QueryEscape(description),
	)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, http.NoBody)
	if err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram setChatDescription build request failed", "channel_id", channelID, "error", err)
		return fmt.Errorf("build request: %w", err)
	}
	resp, err := t.httpClient.Do(httpReq)
	if err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram setChatDescription request failed", "channel_id", channelID, "error", redactURLErr(err))
		return fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var result struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram setChatDescription response parse failed", "channel_id", channelID, "error", err)
		return fmt.Errorf("parse response: %w", err)
	}
	if !result.OK {
		slog.WarnContext(ctx, "platform sync: telegram setChatDescription returned not ok", "channel_id", channelID)
		return fmt.Errorf("setChatDescription returned not ok")
	}
	slog.Info("platform sync: telegram description updated", "channel_id", channelID)
	return nil
}

func (t *TelegramSyncer) syncTelegramPhoto(ctx context.Context, businessID uuid.UUID, channelID, logoURL string) error {
	botToken, err := t.integrations.GetDecryptedToken(ctx, businessID, a2a.AgentTelegram, channelID, reasonTelegramSyncUsers)
	if err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram: get token failed", "channel_id", channelID, "error", err)
		return fmt.Errorf("get token: %w", err)
	}

	fullURL := logoURL
	if logoURL != "" && logoURL[0] == '/' {
		fullURL = t.publicURL + logoURL
	}

	imgReq, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, http.NoBody)
	if err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram: build image download request failed", "error", err)
		return fmt.Errorf("build image download request: %w", err)
	}
	imgResp, err := t.httpClient.Do(imgReq)
	if err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram: download image failed", "url", fullURL, "error", err)
		return fmt.Errorf("download image: %w", err)
	}
	defer func() { _ = imgResp.Body.Close() }()

	if imgResp.StatusCode != http.StatusOK {
		return fmt.Errorf("download image: HTTP %d", imgResp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(imgResp.Body, maxTelegramPhotoBytes+1))
	if err != nil {
		return fmt.Errorf("read image: %w", err)
	}
	if len(data) > maxTelegramPhotoBytes {
		return fmt.Errorf("download image: exceeds %d bytes", maxTelegramPhotoBytes)
	}
	if len(data) == 0 {
		return fmt.Errorf("download image: empty response")
	}
	mediaType, _, _ := strings.Cut(imgResp.Header.Get("Content-Type"), ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" || mediaType == "application/octet-stream" {
		mediaType = http.DetectContentType(data)
	}
	if !strings.HasPrefix(mediaType, "image/") {
		return fmt.Errorf("download image: unexpected content type %q", mediaType)
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("chat_id", channelID); err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram: write chat_id field failed", "error", err)
		return fmt.Errorf("write chat_id field: %w", err)
	}
	fw, err := mw.CreateFormFile("photo", path.Base(logoURL))
	if err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram: create form file failed", "error", err)
		return fmt.Errorf("create form file: %w", err)
	}
	if _, err := fw.Write(data); err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram: copy image data failed", "error", err)
		return fmt.Errorf("copy image data: %w", err)
	}
	if err := mw.Close(); err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram: close multipart writer failed", "error", err)
		return fmt.Errorf("close multipart writer: %w", err)
	}

	apiURL := fmt.Sprintf("%s/bot%s/setChatPhoto", t.telegramBase, botToken)
	photoReq, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, &body)
	if err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram: build setChatPhoto request failed", "error", err)
		return fmt.Errorf("build setChatPhoto request: %w", err)
	}
	photoReq.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := t.httpClient.Do(photoReq)
	if err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram setChatPhoto request failed", "channel_id", channelID, "error", redactURLErr(err))
		return fmt.Errorf("setChatPhoto request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var result struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		slog.ErrorContext(ctx, "platform sync: telegram setChatPhoto response parse failed", "channel_id", channelID, "error", err)
		return fmt.Errorf("parse response: %w", err)
	}
	if !result.OK {
		slog.WarnContext(ctx, "platform sync: telegram setChatPhoto returned not ok", "channel_id", channelID)
		return fmt.Errorf("setChatPhoto returned not ok")
	}
	slog.Info("platform sync: telegram photo updated", "channel_id", channelID)
	return nil
}

// FetchRemote reads the channel's current title + description via getChat so the
// reconciler can compare them against the stored profile. A transport failure is
// returned as a Go error (retryable); a Telegram ok:false envelope is returned as
// a non-empty RemoteSnapshot.Err (unknown, never drift). Photo is deliberately
// excluded — getChat returns an opaque file_id, not the LogoURL we push, so
// comparing them would always report drift.
func (t *TelegramSyncer) FetchRemote(ctx context.Context, b *domain.Business, integ domain.Integration) (RemoteSnapshot, error) {
	channelID := integ.ExternalID
	botToken, err := t.integrations.GetDecryptedToken(ctx, b.ID, a2a.AgentTelegram, channelID, reasonTelegramReconcile)
	if err != nil {
		return RemoteSnapshot{}, fmt.Errorf("get token: %w", err)
	}

	apiURL := fmt.Sprintf("%s/bot%s/getChat?chat_id=%s",
		t.telegramBase,
		botToken,
		url.QueryEscape(channelID),
	)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, http.NoBody)
	if err != nil {
		return RemoteSnapshot{}, fmt.Errorf("build request: %w", err)
	}
	resp, err := t.httpClient.Do(httpReq)
	if err != nil {
		slog.ErrorContext(ctx, "platform reconcile: telegram getChat request failed", "channel_id", channelID, "error", redactURLErr(err))
		return RemoteSnapshot{}, fmt.Errorf("request failed: %w", redactURLErr(err))
	}
	defer func() { _ = resp.Body.Close() }()

	var result struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
		Result      struct {
			Title       *string `json:"title"`
			Description *string `json:"description"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return RemoteSnapshot{}, fmt.Errorf("parse response: %w", err)
	}
	if !result.OK {
		desc := result.Description
		if desc == "" {
			desc = "getChat returned not ok"
		}
		return RemoteSnapshot{Err: desc}, nil
	}
	fields := map[string]string{}
	if result.Result.Title != nil {
		fields[FieldTitle] = *result.Result.Title
	}
	if result.Result.Description != nil {
		fields[FieldDescription] = *result.Result.Description
	}
	return RemoteSnapshot{Fields: fields}, nil
}
