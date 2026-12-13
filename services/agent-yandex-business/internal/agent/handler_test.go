package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/agentbase"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/hitldedupe"
	"github.com/f1xgun/onevoice/pkg/tools"
	"github.com/f1xgun/onevoice/services/agent-yandex-business/internal/agent"
)

// fakeTokenFetcher records the last call and returns a preset token.
type fakeTokenFetcher struct {
	token          string
	err            error
	lastBizID      string
	lastPlatform   string
	lastExternalID string
}

func (f *fakeTokenFetcher) GetToken(_ context.Context, businessID, platform, externalID, _ string) (agent.TokenInfo, error) {
	f.lastBizID = businessID
	f.lastPlatform = platform
	f.lastExternalID = externalID
	if f.err != nil {
		return agent.TokenInfo{}, f.err
	}
	return agent.TokenInfo{AccessToken: f.token, ExternalID: "12345"}, nil
}

// stubBrowser records operations performed on it.
type stubBrowser struct {
	updatedHours string
	updatedInfo  map[string]string
	repliedID    string
	repliedText  string

	getReviewsFn func(ctx context.Context, limit int) ([]map[string]interface{}, error)
}

func (s *stubBrowser) GetInfo(_ context.Context) (map[string]interface{}, error) {
	return map[string]interface{}{"name": "Test Business", "phone": "+7 999 123 45 67", "status": "Работает"}, nil
}

func (s *stubBrowser) UpdateHours(_ context.Context, hoursJSON string) error {
	s.updatedHours = hoursJSON
	return nil
}

func (s *stubBrowser) UpdateInfo(_ context.Context, info map[string]string) error {
	s.updatedInfo = info
	return nil
}

func (s *stubBrowser) GetReviews(ctx context.Context, limit int) ([]map[string]interface{}, error) {
	if s.getReviewsFn != nil {
		return s.getReviewsFn(ctx, limit)
	}
	return []map[string]interface{}{{"id": "r1", "text": "Great!", "rating": float64(5)}}, nil
}

func (s *stubBrowser) ReplyReview(_ context.Context, reviewID, text string) error {
	s.repliedID = reviewID
	s.repliedText = text
	return nil
}

func (s *stubBrowser) CreatePost(_ context.Context, _ string) error     { return nil }
func (s *stubBrowser) UploadPhoto(_ context.Context, _, _ string) error { return nil }
func (s *stubBrowser) ListCompanies(_ context.Context) ([]map[string]interface{}, error) {
	return []map[string]interface{}{{"permalink": "114697172504", "name": "Test Business"}}, nil
}
func (s *stubBrowser) VerifyAccess(_ context.Context) (bool, error) { return true, nil }

// stubPool implements agent.BrowserPool for testing. It records which factory
// method was invoked and with what permalink/credential so the delegated-branch
// tests can assert the shared path is taken with the row's permalink.
type stubPool struct {
	browser agent.YandexBrowser

	forBusinessCalled bool
	forSharedCalled   bool
	lastPermalink     string
	lastCredential    string
}

func (p *stubPool) ForBusiness(_, cookiesJSON, permalink string) agent.YandexBrowser {
	p.forBusinessCalled = true
	p.lastPermalink = permalink
	p.lastCredential = cookiesJSON
	return p.browser
}

func (p *stubPool) ForSharedBusiness(_, sharedCookies, permalink string) agent.YandexBrowser {
	p.forSharedCalled = true
	p.lastPermalink = permalink
	p.lastCredential = sharedCookies
	return p.browser
}

func newHandler(fetcher agent.TokenFetcher, browser *stubBrowser) *agent.Handler {
	return agent.NewHandler(fetcher, &stubPool{browser: browser}, nil)
}

// --- Happy path tests ---

func TestHandler_UpdateHours_FetchesTokenPerRequest(t *testing.T) {
	fetcher := &fakeTokenFetcher{token: "cookies-json-abc"}
	browser := &stubBrowser{}
	h := newHandler(fetcher, browser)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t1",
		BusinessID: "biz-10",
		Tool:       tools.YandexBusinessUpdateHours,
		Args:       map[string]interface{}{"hours": `{"mon":"09:00-21:00"}`},
	})

	require.NoError(t, err)
	assert.True(t, resp.Success)
	assert.Equal(t, `{"mon":"09:00-21:00"}`, browser.updatedHours)
	assert.Equal(t, "biz-10", fetcher.lastBizID)
	assert.Equal(t, "yandex_business", fetcher.lastPlatform)
}

func TestHandler_UpdateInfo(t *testing.T) {
	fetcher := &fakeTokenFetcher{token: "cookies-json"}
	browser := &stubBrowser{}
	h := newHandler(fetcher, browser)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t2",
		BusinessID: "biz-11",
		Tool:       tools.YandexBusinessUpdateInfo,
		Args: map[string]interface{}{
			"phone":       "+7 999 123 45 67",
			"website":     "https://example.com",
			"description": "Best coffee",
		},
	})

	require.NoError(t, err)
	assert.True(t, resp.Success)
	assert.Equal(t, "+7 999 123 45 67", browser.updatedInfo["phone"])
	assert.Equal(t, "Best coffee", browser.updatedInfo["description"])
	_, hasWebsite := browser.updatedInfo["website"]
	assert.False(t, hasWebsite, "handler must not collect 'website' — the RPA layer has no selector for it")
}

func TestHandler_GetReviews(t *testing.T) {
	fetcher := &fakeTokenFetcher{token: "cookies-json"}
	browser := &stubBrowser{}
	h := newHandler(fetcher, browser)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t3",
		BusinessID: "biz-12",
		Tool:       tools.YandexBusinessGetReviews,
		Args:       map[string]interface{}{"limit": float64(10)},
	})

	require.NoError(t, err)
	assert.True(t, resp.Success)
	reviews, ok := resp.Result["reviews"].([]map[string]interface{})
	require.True(t, ok)
	assert.Len(t, reviews, 1)
	assert.Equal(t, 1, resp.Result["count"])
}

func TestHandler_GetReviews_DefaultLimit(t *testing.T) {
	var capturedLimit int
	fetcher := &fakeTokenFetcher{token: "cookies-json"}
	browser := &stubBrowser{
		getReviewsFn: func(_ context.Context, limit int) ([]map[string]interface{}, error) {
			capturedLimit = limit
			return nil, nil
		},
	}
	h := newHandler(fetcher, browser)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.YandexBusinessGetReviews,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{},
	})
	require.NoError(t, err)
	assert.Equal(t, 20, capturedLimit, "expected default limit 20")
}

func TestHandler_ReplyReview(t *testing.T) {
	fetcher := &fakeTokenFetcher{token: "cookies-json"}
	browser := &stubBrowser{}
	h := newHandler(fetcher, browser)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t4",
		BusinessID: "biz-13",
		Tool:       tools.YandexBusinessReplyReview,
		Args: map[string]interface{}{
			"review_id": "r1",
			"text":      "Thanks!",
		},
	})

	require.NoError(t, err)
	assert.True(t, resp.Success)
	assert.Equal(t, "r1", browser.repliedID)
	assert.Equal(t, "Thanks!", browser.repliedText)
}

// --- Error tests ---

func TestHandler_TokenFetchError_ReturnsNonRetryable(t *testing.T) {
	fetcher := &fakeTokenFetcher{err: fmt.Errorf("integration not found")}
	browser := &stubBrowser{}
	h := newHandler(fetcher, browser)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t5",
		BusinessID: "biz-14",
		Tool:       tools.YandexBusinessUpdateHours,
		Args:       map[string]interface{}{"hours": "{}"},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetch token")
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}), "token fetch failure should be NonRetryableError")
}

func TestHandler_UnknownTool(t *testing.T) {
	fetcher := &fakeTokenFetcher{token: "tok"}
	browser := &stubBrowser{}
	h := newHandler(fetcher, browser)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{Tool: "yandex_business__unknown"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown tool")
}

// errBrowser is a YandexBrowser that always returns a configured error.
type errBrowser struct {
	err error
}

func (e *errBrowser) GetInfo(_ context.Context) (map[string]interface{}, error) { return nil, e.err }
func (e *errBrowser) UpdateHours(_ context.Context, _ string) error             { return e.err }
func (e *errBrowser) UpdateInfo(_ context.Context, _ map[string]string) error {
	return e.err
}
func (e *errBrowser) GetReviews(_ context.Context, _ int) ([]map[string]interface{}, error) {
	return nil, e.err
}
func (e *errBrowser) ReplyReview(_ context.Context, _, _ string) error { return e.err }
func (e *errBrowser) CreatePost(_ context.Context, _ string) error     { return e.err }
func (e *errBrowser) UploadPhoto(_ context.Context, _, _ string) error { return e.err }
func (e *errBrowser) ListCompanies(_ context.Context) ([]map[string]interface{}, error) {
	return nil, e.err
}
func (e *errBrowser) VerifyAccess(_ context.Context) (bool, error) { return false, e.err }

func newErrHandler(fetcher agent.TokenFetcher, browserErr error) *agent.Handler {
	return agent.NewHandler(fetcher, &stubPool{browser: &errBrowser{err: browserErr}}, nil)
}

func reviewReq() a2a.ToolRequest {
	return a2a.ToolRequest{
		Tool:       tools.YandexBusinessGetReviews,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"limit": float64(10)},
	}
}

// --- Error classification tests ---

func TestClassifyYandexError_SessionExpired(t *testing.T) {
	fetcher := &fakeTokenFetcher{token: "cookies"}
	h := newErrHandler(fetcher, fmt.Errorf("session expired"))

	_, err := h.Handle(context.Background(), reviewReq())
	require.Error(t, err)
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}), "session expired should be NonRetryableError")
}

func TestClassifyYandexError_LoginRedirect(t *testing.T) {
	fetcher := &fakeTokenFetcher{token: "cookies"}
	h := newErrHandler(fetcher, fmt.Errorf("login redirect detected"))

	_, err := h.Handle(context.Background(), reviewReq())
	require.Error(t, err)
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}), "login redirect should be NonRetryableError")
}

func TestClassifyYandexError_Captcha(t *testing.T) {
	fetcher := &fakeTokenFetcher{token: "cookies"}
	h := newErrHandler(fetcher, fmt.Errorf("captcha required"))

	_, err := h.Handle(context.Background(), reviewReq())
	require.Error(t, err)
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}), "captcha should be NonRetryableError")
}

func TestClassifyYandexError_ReviewNotFound(t *testing.T) {
	fetcher := &fakeTokenFetcher{token: "cookies"}
	h := newErrHandler(fetcher, fmt.Errorf("review not found: rev-42"))

	_, err := h.Handle(context.Background(), reviewReq())
	require.Error(t, err)
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}), "review not found should be NonRetryableError")
}

func TestClassifyYandexError_ReplyFormUnavailable(t *testing.T) {
	fetcher := &fakeTokenFetcher{token: "cookies"}
	h := newErrHandler(fetcher, fmt.Errorf("reply form unavailable for review rev-42"))

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.YandexBusinessReplyReview,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"review_id": "rev-42", "text": "Thanks!"},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}), "reply form unavailable should be NonRetryableError")
}

func TestClassifyYandexError_PlaywrightTimeout(t *testing.T) {
	fetcher := &fakeTokenFetcher{token: "cookies"}
	h := newErrHandler(fetcher, fmt.Errorf("timeout 30000ms exceeded"))

	_, err := h.Handle(context.Background(), reviewReq())
	require.Error(t, err)
	assert.False(t, errors.Is(err, &a2a.NonRetryableError{}), "timeout should NOT be NonRetryableError")
}

func TestClassifyYandexError_TransientNetworkError(t *testing.T) {
	fetcher := &fakeTokenFetcher{token: "cookies"}
	h := newErrHandler(fetcher, fmt.Errorf("net::ERR_CONNECTION_REFUSED"))

	_, err := h.Handle(context.Background(), reviewReq())
	require.Error(t, err)
	assert.False(t, errors.Is(err, &a2a.NonRetryableError{}), "network error should NOT be NonRetryableError")
}

// --- Typed code tests (locked-enum contract) ---

func TestClassifyYandexError_SessionExpired_StampsTokenInvalid(t *testing.T) {
	out := agent.ClassifyYandexError(fmt.Errorf("session expired"))
	assert.Equal(t, "integration_token_invalid", a2a.CodeOf(out))
	assert.True(t, errors.Is(out, &a2a.NonRetryableError{}))
}

func TestClassifyYandexError_LoginRedirect_StampsTokenInvalid(t *testing.T) {
	out := agent.ClassifyYandexError(fmt.Errorf("login redirect detected"))
	assert.Equal(t, "integration_token_invalid", a2a.CodeOf(out))
}

func TestClassifyYandexError_PassportRedirect_StampsTokenInvalid(t *testing.T) {
	out := agent.ClassifyYandexError(fmt.Errorf("redirected to passport.yandex.ru"))
	assert.Equal(t, "integration_token_invalid", a2a.CodeOf(out))
}

func TestClassifyYandexError_Captcha_StampsRateLimit(t *testing.T) {
	out := agent.ClassifyYandexError(fmt.Errorf("captcha required"))
	assert.Equal(t, "rate_limit_exceeded", a2a.CodeOf(out))
	assert.True(t, errors.Is(out, &a2a.NonRetryableError{}))
}

func TestClassifyYandexError_Generic_StampsTransient(t *testing.T) {
	out := agent.ClassifyYandexError(fmt.Errorf("timeout 30000ms exceeded"))
	assert.Equal(t, "transient", a2a.CodeOf(out))
	assert.False(t, errors.Is(out, &a2a.NonRetryableError{}))
}

func TestClassifyYandexError_Nil_ReturnsNil(t *testing.T) {
	assert.NoError(t, agent.ClassifyYandexError(nil))
}

// countingBrowser wraps stubBrowser behavior with an atomic call counter.
type countingBrowser struct {
	stubBrowser
	postCalls int64
}

func (c *countingBrowser) CreatePost(ctx context.Context, text string) error {
	atomic.AddInt64(&c.postCalls, 1)
	return c.stubBrowser.CreatePost(ctx, text)
}

func newYandexDedupeTestHandler(t *testing.T, browser agent.YandexBrowser) (*agent.Handler, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	dedupe := hitldedupe.New(rdb)
	dispatcher := agentbase.NewDispatcher(dedupe, agentbase.FuncClassifier(agent.ClassifyYandexError))
	fetcher := &fakeTokenFetcher{token: "cookies"}
	return agent.NewHandler(fetcher, &stubPool{browser: browser}, dispatcher), mr
}

func yandexCreatePostReqWithApproval(approvalID string) a2a.ToolRequest {
	return a2a.ToolRequest{
		TaskID:     "task-y",
		Tool:       tools.YandexBusinessCreatePost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"text": "hi"},
		ApprovalID: approvalID,
	}
}

func TestHandler_Handle_EmptyApprovalID_SkipsDedupe(t *testing.T) {
	browser := &countingBrowser{}
	h, mr := newYandexDedupeTestHandler(t, browser)

	resp, err := h.Handle(context.Background(), yandexCreatePostReqWithApproval(""))
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	assert.Equal(t, int64(1), atomic.LoadInt64(&browser.postCalls))
	assert.Equal(t, 0, len(mr.Keys()),
		"empty ApprovalID must NOT touch Redis (anti-footgun #2)")
}

func TestHandler_Handle_FirstCallWithApprovalID_ExecutesAndCaches(t *testing.T) {
	browser := &countingBrowser{}
	h, mr := newYandexDedupeTestHandler(t, browser)

	resp, err := h.Handle(context.Background(), yandexCreatePostReqWithApproval("appr-y-1"))
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	assert.Equal(t, int64(1), atomic.LoadInt64(&browser.postCalls))

	key := "hitl:approval:biz-1:appr-y-1"
	require.True(t, mr.Exists(key), "dedupe key must be stored after successful execution")
	val, err := mr.Get(key)
	require.NoError(t, err)
	var cached a2a.ToolResponse
	require.NoError(t, json.Unmarshal([]byte(val), &cached))
	assert.True(t, cached.Success)
}

func TestHandler_Handle_SecondCallWithSameApprovalID_ReturnsCached(t *testing.T) {
	browser := &countingBrowser{}
	h, _ := newYandexDedupeTestHandler(t, browser)

	resp1, err := h.Handle(context.Background(), yandexCreatePostReqWithApproval("appr-y-2"))
	require.NoError(t, err)
	require.NotNil(t, resp1)

	resp2, err := h.Handle(context.Background(), yandexCreatePostReqWithApproval("appr-y-2"))
	require.NoError(t, err)
	require.NotNil(t, resp2)

	assert.Equal(t, int64(1), atomic.LoadInt64(&browser.postCalls),
		"tool must be invoked exactly once across two Handle calls with the same ApprovalID")
	assert.Equal(t, resp1.Success, resp2.Success)
	assert.Equal(t, resp1.Result["status"], resp2.Result["status"])
}

func TestHandler_Handle_ApprovalID_InFlight_ReturnsDuplicateError(t *testing.T) {
	browser := &countingBrowser{}
	h, mr := newYandexDedupeTestHandler(t, browser)

	key := "hitl:approval:biz-1:appr-y-3"
	require.NoError(t, mr.Set(key, "executing"))
	mr.SetTTL(key, 24*time.Hour)

	resp, err := h.Handle(context.Background(), yandexCreatePostReqWithApproval("appr-y-3"))
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Contains(t, resp.Error, "duplicate: already in flight")
	assert.Equal(t, int64(0), atomic.LoadInt64(&browser.postCalls),
		"in-flight claim must short-circuit before Playwright page acquisition")
}

// specialDateBrowser implements only the additional date scenario on top of the
// existing browser contract, allowing older test doubles to remain unchanged.
type specialDateBrowser struct {
	stubBrowser
	change *domain.SpecialDateHoursChange
}

func (s *specialDateBrowser) UpdateSpecialDates(_ context.Context, change domain.SpecialDateHoursChange) error {
	s.change = &change
	return nil
}

func TestHandler_UpdateHoursSpecialDates(t *testing.T) {
	browser := &specialDateBrowser{}
	fetcher := &fakeTokenFetcher{token: "cookies"}
	h := agent.NewHandler(fetcher, &stubPool{browser: browser}, nil)
	req := a2a.ToolRequest{TaskID: "dates", BusinessID: "biz", Tool: tools.YandexBusinessUpdateHours, Args: map[string]interface{}{"permalink": "second", "special_dates": `{"previous":[{"date":"2026-11-04","closed":true}],"current":[]}`}}
	_, err := h.Handle(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "second", fetcher.lastExternalID)
	require.NotNil(t, browser.change)
	require.Len(t, browser.change.Previous, 1)
	require.Empty(t, browser.change.Current)
	require.Empty(t, browser.updatedHours)
	req.Args["special_dates"] = `{"previous":[],"current":[{"date":"2026-02-30","closed":true}]}`
	browser.change = nil
	_, err = h.Handle(context.Background(), req)
	require.Error(t, err)
	require.Nil(t, browser.change)
	req.Args["hours"] = `{"monday":"09:00-18:00"}`
	_, err = h.Handle(context.Background(), req)
	require.Error(t, err)
}

func TestBranchToolsResolveRequestedIntegration(t *testing.T) {
	for _, tool := range []string{
		tools.YandexBusinessGetInfo, tools.YandexBusinessVerifyAccess,
		tools.YandexBusinessUpdateHours, tools.YandexBusinessUpdateInfo,
		tools.YandexBusinessGetReviews, tools.YandexBusinessReplyReview,
		tools.YandexBusinessCreatePost, tools.YandexBusinessUploadPhoto,
	} {
		t.Run(tool, func(t *testing.T) {
			fetcher := &fakeTokenFetcher{token: "cookies"}
			pool := &stubPool{browser: &stubBrowser{}}
			h := agent.NewHandler(fetcher, pool, nil)
			_, err := h.Handle(context.Background(), a2a.ToolRequest{
				TaskID: "branch", BusinessID: "biz", Tool: tool,
				Args: map[string]interface{}{"external_id": "second", "permalink": "first"},
			})
			require.NoError(t, err)
			require.Equal(t, "second", fetcher.lastExternalID)
			require.Equal(t, "12345", pool.lastPermalink, "navigation must use the resolved row")
		})
	}
}

func TestReviewToolsRejectReplacementBranch(t *testing.T) {
	for _, tool := range []string{tools.YandexBusinessGetReviews, tools.YandexBusinessReplyReview} {
		t.Run(tool, func(t *testing.T) {
			pool := &stubPool{browser: &stubBrowser{}}
			h := agent.NewHandler(&fakeTokenFetcher{token: "cookies"}, pool, nil)
			_, err := h.Handle(t.Context(), a2a.ToolRequest{Tool: tool, BusinessID: "biz", Args: map[string]any{
				"external_id": "999", "strict_target": true, "review_id": "r1", "text": "reply",
			}})
			require.Equal(t, "channel_not_found", a2a.CodeOf(err))
			require.Empty(t, pool.lastPermalink)
		})
	}
}

func TestListCompanies_UsesSelectedIntegrationAndRejectsFallback(t *testing.T) {
	for _, id := range []string{"12345", "99999"} {
		t.Run(id, func(t *testing.T) {
			tokens := &fakeTokenFetcher{token: "cookies"}
			pool := &stubPool{browser: &stubBrowser{}}
			h := agent.NewHandler(tokens, pool, nil)
			resp, err := h.Handle(t.Context(), a2a.ToolRequest{
				BusinessID: "biz", Tool: tools.YandexBusinessListCompanies,
				Args: map[string]any{"external_id": id, "strict_target": true},
			})
			require.Equal(t, id, tokens.lastExternalID)
			if id == "99999" {
				require.Equal(t, "channel_not_found", a2a.CodeOf(err))
				require.False(t, pool.forBusinessCalled)
				return
			}
			require.NoError(t, err)
			require.True(t, resp.Success)
			require.Equal(t, id, pool.lastPermalink)
		})
	}
}
