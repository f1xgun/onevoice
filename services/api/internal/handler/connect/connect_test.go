package connect

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/authz"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/services/api/internal/service"
)

func TestConnectTelegram_ForensicMetadata(t *testing.T) {
	tgServer := newTelegramAPIMockWithLinkedGroup(t, "My Channel", 0, true)
	defer tgServer.Close()

	userID := uuid.New()
	businessID := uuid.New()

	var captured service.ConnectParams
	mockIntegration := new(MockConnectIntegrationService)
	mockBusiness := new(MockBusinessService)
	mockIntegration.On("Connect", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			captured = args.Get(1).(service.ConnectParams)
		}).
		Return(&domain.Integration{ID: uuid.New(), Platform: "telegram"}, nil)

	cfg := ConnectConfig{TelegramBotToken: "bot_token_123", telegramAPIBaseURL: tgServer.URL}
	h := NewConnectHandler(mockIntegration, mockBusiness, nil, cfg, tgServer.Client())

	req := httptest.NewRequest(http.MethodPost, "/oauth/telegram/connect",
		strings.NewReader(`{"channel_id":"@mychannel"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ForensicUA/2.0")
	req.RemoteAddr = "203.0.113.7:54321"
	req = req.WithContext(connectBizCtx(businessID, userID, authz.PermIntegrationsConnect))
	rr := httptest.NewRecorder()

	h.ConnectTelegram(rr, req)

	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	require.Equal(t, "203.0.113.7", captured.ActorIP)
	require.Equal(t, "ForensicUA/2.0", captured.UserAgent)
	require.Equal(t, "bot_token", captured.ParsedFormat)
}

func TestConnectVKCommunity_ForensicMetadata(t *testing.T) {
	vkServer := newVKAPIMock(t, vkMockOpts{
		communityID:         236912172,
		communityName:       "OneVoice",
		communityScreenName: "club236912172",
		scopes:              []string{"wall", "manage", "messages"},
	})
	defer vkServer.Close()

	userID := uuid.New()
	businessID := uuid.New()

	var captured service.ConnectParams
	mockIntegration := new(MockConnectIntegrationService)
	mockBusiness := new(MockBusinessService)
	mockIntegration.On("Connect", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			captured = args.Get(1).(service.ConnectParams)
		}).
		Return(&domain.Integration{ID: uuid.New(), Platform: "vk", ExternalID: "236912172"}, nil)

	cfg := ConnectConfig{vkAPIBaseURL: vkServer.URL}
	h := NewConnectHandler(mockIntegration, mockBusiness, nil, cfg, vkServer.Client())

	req := httptest.NewRequest(http.MethodPost, "/integrations/vk/connect",
		strings.NewReader(`{"access_token": "vk1.a.PASTED_COMMUNITY_TOKEN"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ForensicUA/3.0")
	req.RemoteAddr = "198.51.100.9:40000"
	req = req.WithContext(connectBizCtx(businessID, userID, authz.PermIntegrationsConnect))
	rr := httptest.NewRecorder()

	h.ConnectVK(rr, req)

	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	require.Equal(t, "198.51.100.9", captured.ActorIP)
	require.Equal(t, "ForensicUA/3.0", captured.UserAgent)
	require.Equal(t, "access_token", captured.ParsedFormat)
}

func TestTelegramCanonicalClaimsAndPrivateChat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("chat_id")
		if strings.Contains(r.URL.Path, "/getChatMember") && id != "-100123" {
			t.Errorf("health probed %q", id)
		}
		if serveTelegramHealthProbe(w, r, true, true) {
			return
		}
		if id == "123" {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":123,"type":"private"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":-100123,"username":"Channel","type":"channel"}}`))
	}))
	defer srv.Close()
	svc := new(MockConnectIntegrationService)
	svc.On("Connect", mock.Anything, mock.MatchedBy(func(p service.ConnectParams) bool {
		return p.ExternalID == "-100123" && p.Metadata["channel_username"] == "channel"
	})).Return(nil, domain.ErrIntegrationClaimedByOtherTenant).Times(3)
	h := NewConnectHandler(svc, new(MockBusinessService), nil, ConnectConfig{telegramAPIBaseURL: srv.URL}, srv.Client())
	for _, input := range []string{"@Channel", " @channel ", "-100123", "123"} {
		req := httptest.NewRequest(http.MethodPost, "/oauth/telegram/connect", strings.NewReader(`{"channel_id":"`+input+`"}`))
		rr := httptest.NewRecorder()
		h.ConnectTelegram(rr, req.WithContext(connectBizCtx(uuid.New(), uuid.New(), authz.PermIntegrationsConnect)))
		if input == "123" {
			require.Equal(t, http.StatusBadRequest, rr.Code)
			require.Contains(t, rr.Body.String(), "api_rejected")
		} else {
			require.Equal(t, http.StatusConflict, rr.Code)
		}
	}
	svc.AssertExpectations(t)
}

func TestRefreshTelegramCanonicalLookup(t *testing.T) {
	for _, input := range []string{"-100123", "@Channel", "CHANNEL"} {
		t.Run(input, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if id := r.URL.Query().Get("chat_id"); id != "-100123" {
					t.Errorf("unexpected lookup %s", id)
				}
				_, _ = w.Write([]byte(`{"ok":true,"result":{"id":-100123,"username":"NewName","title":"New","type":"channel"}}`))
			}))
			defer srv.Close()
			svc := new(MockConnectIntegrationService)
			business, id := uuid.New(), uuid.New()
			svc.On("ListByBusinessAndPlatform", mock.Anything, business, "telegram").Return([]domain.Integration{{ID: id, ExternalID: "-100123", Metadata: map[string]any{"channel_username": "channel", "linked_chat_id": -2}}}, nil)
			svc.On("UpdateMetadata", mock.Anything, id, map[string]any{"channel_title": "New", "channel_username": "newname", "linked_group_status": "no_linked_group"}).Return(nil)
			h := NewConnectHandler(svc, new(MockBusinessService), nil, ConnectConfig{telegramAPIBaseURL: srv.URL}, srv.Client())
			req := httptest.NewRequest(http.MethodPost, "/integrations/telegram/refresh", strings.NewReader(`{"channel_id":"`+input+`"}`))
			rr := httptest.NewRecorder()
			h.RefreshTelegramLinkedGroup(rr, req.WithContext(connectBizCtx(business, uuid.New(), authz.PermIntegrationsConnect)))
			require.Equal(t, http.StatusOK, rr.Code)
			svc.AssertExpectations(t)
		})
	}
}
