package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	vkapi "github.com/SevereCloud/vksdk/v3/api"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/agentbase"
	"github.com/f1xgun/onevoice/pkg/hitldedupe"
	"github.com/f1xgun/onevoice/pkg/tokenclient"
	"github.com/f1xgun/onevoice/pkg/tools"
	"github.com/f1xgun/onevoice/services/agent-vk/internal/agent"
)

// mockTokenFetcher is a test double for TokenFetcher.
type mockTokenFetcher struct {
	lookupID  string
	token     string
	userToken string
	extID     string
	err       error
}

func (m *mockTokenFetcher) GetToken(_ context.Context, _, _, externalID, _ string) (agent.TokenInfo, error) {
	m.lookupID = externalID
	if m.err != nil {
		return agent.TokenInfo{}, m.err
	}
	return agent.TokenInfo{
		AccessToken: m.token,
		UserToken:   m.userToken,
		ExternalID:  m.extID,
	}, nil
}

// mockVKClient is a test double for VKClient.
type mockVKClient struct {
	editPostFn         func(string, int, string) error
	deletePostFn       func(string, int) error
	publishPostFn      func(groupID, text string) (int64, error)
	schedulePostFn     func(groupID, text string, publishDate int64) (int64, error)
	postPhotoFn        func(groupID string, photoURL, caption string) (int64, error)
	updateGroupInfoFn  func(groupID, description string) error
	getCommentsFn      func(groupID string, postID, count int) ([]map[string]interface{}, error)
	replyCommentFn     func(groupID string, postID, commentID int, text string) (int, error)
	deleteCommentFn    func(groupID string, commentID int) error
	getCommunityInfoFn func(groupID string) (map[string]interface{}, error)
	getWallPostsFn     func(groupID string, count int) ([]map[string]interface{}, int, error)
}

func (m *mockVKClient) PublishPost(_ context.Context, groupID, text string) (int64, error) {
	return m.publishPostFn(groupID, text)
}
func (m *mockVKClient) SchedulePost(_ context.Context, groupID, text string, publishDate int64) (int64, error) {
	return m.schedulePostFn(groupID, text, publishDate)
}
func (m *mockVKClient) PostPhoto(_ context.Context, groupID, photoURL, caption string) (int64, error) {
	if m.postPhotoFn != nil {
		return m.postPhotoFn(groupID, photoURL, caption)
	}
	return 0, nil
}
func (m *mockVKClient) UpdateGroupInfo(_ context.Context, groupID, description string) error {
	return m.updateGroupInfoFn(groupID, description)
}
func (m *mockVKClient) GetComments(_ context.Context, groupID string, postID, count int) ([]map[string]interface{}, error) {
	return m.getCommentsFn(groupID, postID, count)
}
func (m *mockVKClient) ReplyComment(_ context.Context, groupID string, postID, commentID int, text string) (int, error) {
	if m.replyCommentFn != nil {
		return m.replyCommentFn(groupID, postID, commentID, text)
	}
	return 0, nil
}
func (m *mockVKClient) DeleteComment(_ context.Context, groupID string, commentID int) error {
	if m.deleteCommentFn != nil {
		return m.deleteCommentFn(groupID, commentID)
	}
	return nil
}
func (m *mockVKClient) GetCommunityInfo(_ context.Context, groupID string) (map[string]interface{}, error) {
	if m.getCommunityInfoFn != nil {
		return m.getCommunityInfoFn(groupID)
	}
	return nil, nil
}
func (m *mockVKClient) GetWallPosts(_ context.Context, groupID string, count int) (posts []map[string]interface{}, total int, err error) {
	if m.getWallPostsFn != nil {
		return m.getWallPostsFn(groupID, count)
	}
	return nil, 0, nil
}

// newFactory returns a factory that always yields the given client.
func newFactory(client agent.VKClient) agent.VKClientFactory {
	return func(_ string) agent.VKClient { return client }
}

func TestHandler_PublishPost(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-123456"}
	vkClient := &mockVKClient{
		publishPostFn: func(groupID, text string) (int64, error) {
			assert.Equal(t, "-123456", groupID)
			assert.Equal(t, "Hello VK!", text)
			return 123, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t1",
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"text":     "Hello VK!",
			"group_id": "-123456",
		},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	assert.Equal(t, float64(123), resp.Result["post_id"])
	assert.Equal(t, "https://vk.com/wall-123456_123", resp.Result["url"],
		"a landed wall post must report its public permalink")
}

// TestHandler_PublishPost_NonNumericGroupOmitsURL — a community resolved by a
// non-numeric screen name cannot form a wall permalink; the result must omit
// "url" rather than fabricate a broken link.
func TestHandler_PublishPost_NonNumericGroupOmitsURL(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "my_community"}
	vkClient := &mockVKClient{
		publishPostFn: func(_, _ string) (int64, error) { return 9, nil },
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t1",
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"text": "hi"},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	_, hasURL := resp.Result["url"]
	assert.False(t, hasURL, "non-numeric owner id must not produce a permalink")
	assert.Equal(t, float64(9), resp.Result["post_id"])
}

// TestHandler_PostPhoto_ResultCarriesPermalink — the photo publish path must
// report the same wall permalink shape as the text path.
func TestHandler_PostPhoto_ResultCarriesPermalink(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-777"}
	vkClient := &mockVKClient{
		postPhotoFn: func(_, _, _ string) (int64, error) { return 55, nil },
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t1",
		Tool:       tools.VKPostPhoto,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"photo_url": "https://images.example.test/pic.jpg",
			"caption":   "pic",
			"group_id":  "-777",
		},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "https://vk.com/wall-777_55", resp.Result["url"])
	assert.Equal(t, float64(55), resp.Result["post_id"])
}

func TestHandler_PublishPost_FetchesToken(t *testing.T) {
	tokens := &mockTokenFetcher{token: "vk-token-123"}
	var capturedToken string
	factory := func(token string) agent.VKClient {
		capturedToken = token
		return &mockVKClient{
			publishPostFn: func(groupID, text string) (int64, error) { return 42, nil },
		}
	}

	h := agent.NewHandler(tokens, factory, "", nil)
	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t2",
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"text": "hello", "group_id": "g1"},
	})
	require.NoError(t, err)
	assert.True(t, resp.Success)
	assert.Equal(t, float64(42), resp.Result["post_id"])
	assert.Equal(t, "vk-token-123", capturedToken)
}

func TestHandler_TokenError(t *testing.T) {
	tokens := &mockTokenFetcher{err: fmt.Errorf("token not found")}
	h := agent.NewHandler(tokens, nil, "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"group_id": "g1"},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "fetch token")
}

func TestHandler_UpdateGroupInfo(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-123456"}
	vkClient := &mockVKClient{
		updateGroupInfoFn: func(groupID, description string) error {
			assert.Equal(t, "-123456", groupID)
			assert.Equal(t, "Best coffee in town", description)
			return nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t3",
		Tool:       tools.VKUpdateGroupInfo,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"group_id":    "-123456",
			"description": "Best coffee in town",
		},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	assert.Equal(t, "updated", resp.Result["status"])
}

func TestHandler_GetComments(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", userToken: "user-tok", extID: "-123456"}
	vkClient := &mockVKClient{
		getCommentsFn: func(groupID string, postID, count int) ([]map[string]interface{}, error) {
			assert.Equal(t, "-123456", groupID)
			assert.Equal(t, 10, count)
			return []map[string]interface{}{{"id": "1", "text": "nice!"}}, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t4",
		Tool:       tools.VKGetComments,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"group_id": "-123456",
			"post_id":  float64(42),
			"count":    float64(10),
		},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	assert.Equal(t, 1, resp.Result["count"])
}

func TestHandler_GetComments_UsesServiceKeyWithoutUserToken(t *testing.T) {
	tokens := &mockTokenFetcher{token: "community-tok", userToken: ""}
	var capturedToken string
	vkClient := &mockVKClient{
		getCommentsFn: func(groupID string, postID, count int) ([]map[string]interface{}, error) {
			return []map[string]interface{}{{"id": 1, "text": "ok"}}, nil
		},
	}
	factory := func(token string) agent.VKClient {
		capturedToken = token
		return vkClient
	}
	h := agent.NewHandler(tokens, factory, "service-key-tok", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-service-key",
		Tool:       tools.VKGetComments,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"group_id": "-123456",
			"post_id":  float64(42),
		},
	})

	require.NoError(t, err)
	assert.Equal(t, "service-key-tok", capturedToken, "should use service key when no user token")
	assert.Equal(t, 1, resp.Result["count"])
}

func TestHandler_GetComments_NoPostID_WalksPostsWithComments(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", userToken: "user-tok"}
	calls := []int{}
	vkClient := &mockVKClient{
		getWallPostsFn: func(groupID string, count int) ([]map[string]interface{}, int, error) {
			assert.Equal(t, 20, count)
			return []map[string]interface{}{
				{"id": 14, "comments": 0},
				{"id": 11, "comments": 2},
				{"id": 9, "comments": 0},
			}, 3, nil
		},
		getCommentsFn: func(groupID string, postID, count int) ([]map[string]interface{}, error) {
			calls = append(calls, postID)
			return []map[string]interface{}{{"id": postID*100 + 1, "text": "x", "post_id": postID}}, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-walk",
		Tool:       tools.VKGetComments,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"group_id": "-123456"},
	})

	require.NoError(t, err)
	require.True(t, resp.Success)
	assert.Equal(t, []int{11}, calls, "should fetch comments only for posts with comments.count > 0")
	assert.Equal(t, 1, resp.Result["count"])
}

func TestHandler_GetComments_DefaultCount(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", userToken: "user-tok"}
	vkClient := &mockVKClient{
		getCommentsFn: func(groupID string, postID, count int) ([]map[string]interface{}, error) {
			assert.Equal(t, 20, count)
			return nil, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t5",
		Tool:       tools.VKGetComments,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"group_id": "-123456"},
	})

	require.NoError(t, err)
	assert.True(t, resp.Success)
}

func TestHandler_UnknownTool_ReturnsError(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, nil, "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID: "t6",
		Tool:   "vk__nonexistent",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown tool")
}

// --- Error classification tests ---

func TestClassifyVKError_PermanentCode5(t *testing.T) {
	vkClient := &mockVKClient{
		publishPostFn: func(_, _ string) (int64, error) {
			return 0, &vkapi.Error{Code: 5, Message: "invalid token"}
		},
	}
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"text": "hi", "group_id": "-1"},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}), "permanent code 5 should be NonRetryableError")
}

func TestClassifyVKError_RateLimitCode6(t *testing.T) {
	vkClient := &mockVKClient{
		publishPostFn: func(_, _ string) (int64, error) {
			return 0, &vkapi.Error{Code: 6, Message: "too many requests"}
		},
	}
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"text": "hi", "group_id": "-1"},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}), "rate limit code 6 should be NonRetryableError")
}

func TestClassifyVKError_TransientCode1(t *testing.T) {
	vkClient := &mockVKClient{
		publishPostFn: func(_, _ string) (int64, error) {
			return 0, &vkapi.Error{Code: 1, Message: "unknown error"}
		},
	}
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"text": "hi", "group_id": "-1"},
	})
	require.Error(t, err)
	assert.False(t, errors.Is(err, &a2a.NonRetryableError{}), "transient code 1 should NOT be NonRetryableError")
}

func TestClassifyVKError_NetworkError(t *testing.T) {
	vkClient := &mockVKClient{
		publishPostFn: func(_, _ string) (int64, error) {
			return 0, fmt.Errorf("connection refused")
		},
	}
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"text": "hi", "group_id": "-1"},
	})
	require.Error(t, err)
	assert.False(t, errors.Is(err, &a2a.NonRetryableError{}), "network error should NOT be NonRetryableError")
}

func TestClassifyVKError_TokenFetchFailure(t *testing.T) {
	tokens := &mockTokenFetcher{err: fmt.Errorf("token not found")}
	h := agent.NewHandler(tokens, nil, "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"group_id": "g1"},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}), "token fetch failure should be NonRetryableError")
}

func TestClassifyVKError_IntegrationNotFound_StampsTokenInvalid(t *testing.T) {
	tokens := &mockTokenFetcher{err: tokenclient.ErrIntegrationNotFound}
	h := agent.NewHandler(tokens, nil, "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"group_id": "g1"},
	})
	require.Error(t, err)
	assert.Equal(t, "integration_token_invalid", a2a.CodeOf(err),
		"a deleted integration must reach the FE as integration_token_invalid (reconnect CTA), not transient auto-retry")
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}),
		"a deleted integration is permanent until reconnect — must stay NonRetryable")
}

func TestClassifyVKError_TokenExpired_StampsTokenInvalid(t *testing.T) {
	tokens := &mockTokenFetcher{err: tokenclient.ErrTokenExpired}
	h := agent.NewHandler(tokens, nil, "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"group_id": "g1"},
	})
	require.Error(t, err)
	assert.Equal(t, "integration_token_invalid", a2a.CodeOf(err),
		"an expired token whose refresh failed must reach the FE as integration_token_invalid (reconnect CTA), not transient")
}

// --- Typed code tests (locked-enum contract) ---

func TestClassifyVKError_InvalidToken5_StampsTokenInvalid(t *testing.T) {
	out := agent.ClassifyVKError(&vkapi.Error{Code: 5, Message: "invalid token"})
	assert.Equal(t, "integration_token_invalid", a2a.CodeOf(out))
	assert.True(t, errors.Is(out, &a2a.NonRetryableError{}))
}

func TestClassifyVKError_AccessDenied15_StampsTokenInvalid(t *testing.T) {
	out := agent.ClassifyVKError(&vkapi.Error{Code: 15, Message: "access denied"})
	assert.Equal(t, "integration_token_invalid", a2a.CodeOf(out))
}

func TestClassifyVKError_InvalidUser113_StampsTokenInvalid(t *testing.T) {
	out := agent.ClassifyVKError(&vkapi.Error{Code: 113, Message: "invalid user id"})
	assert.Equal(t, "integration_token_invalid", a2a.CodeOf(out))
}

func TestClassifyVKError_TooManyReqs6_StampsRateLimit(t *testing.T) {
	out := agent.ClassifyVKError(&vkapi.Error{Code: 6, Message: "too many requests"})
	assert.Equal(t, "rate_limit_exceeded", a2a.CodeOf(out))
	assert.True(t, errors.Is(out, &a2a.NonRetryableError{}))
}

func TestClassifyVKError_FloodControl9_StampsRateLimit(t *testing.T) {
	out := agent.ClassifyVKError(&vkapi.Error{Code: 9, Message: "flood control"})
	assert.Equal(t, "rate_limit_exceeded", a2a.CodeOf(out))
}

func TestClassifyVKError_InvalidParam100_Community_StampsChannelNotFound(t *testing.T) {
	out := agent.ClassifyVKError(&vkapi.Error{Code: 100, Message: "community not found"})
	assert.Equal(t, "channel_not_found", a2a.CodeOf(out))
	assert.True(t, errors.Is(out, &a2a.NonRetryableError{}))
}

func TestClassifyVKError_InvalidParam100_Group_StampsChannelNotFound(t *testing.T) {
	out := agent.ClassifyVKError(&vkapi.Error{Code: 100, Message: "group is private"})
	assert.Equal(t, "channel_not_found", a2a.CodeOf(out))
}

func TestClassifyVKError_InvalidParam100_Generic_StampsTransient(t *testing.T) {
	out := agent.ClassifyVKError(&vkapi.Error{Code: 100, Message: "bad parameter foo"})
	assert.Equal(t, "transient", a2a.CodeOf(out))
	assert.False(t, errors.Is(out, &a2a.NonRetryableError{}))
}

func TestClassifyVKError_Generic_StampsTransient(t *testing.T) {
	out := agent.ClassifyVKError(&vkapi.Error{Code: 1, Message: "unknown"})
	assert.Equal(t, "transient", a2a.CodeOf(out))
}

func TestClassifyVKError_NonVKError_StampsTransient(t *testing.T) {
	out := agent.ClassifyVKError(fmt.Errorf("dial tcp: connection refused"))
	assert.Equal(t, "transient", a2a.CodeOf(out))
	assert.False(t, errors.Is(out, &a2a.NonRetryableError{}))
}

func TestClassifyVKError_Nil_ReturnsNil(t *testing.T) {
	assert.NoError(t, agent.ClassifyVKError(nil))
}

// --- Schedule post tests ---

func TestHandler_SchedulePost(t *testing.T) {
	futureTS := time.Now().Add(24 * time.Hour).Unix()
	tokens := &mockTokenFetcher{token: "tok", extID: "123456"}
	vkClient := &mockVKClient{
		schedulePostFn: func(groupID, text string, publishDate int64) (int64, error) {
			assert.Equal(t, "-123456", groupID)
			assert.Equal(t, "Scheduled!", text)
			assert.Equal(t, futureTS, publishDate)
			return 999, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-sched",
		Tool:       tools.VKSchedulePost,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"text":         "Scheduled!",
			"publish_date": strconv.FormatInt(futureTS, 10),
			"group_id":     "-123456",
		},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	assert.Equal(t, float64(999), resp.Result["post_id"])
	assert.Equal(t, true, resp.Result["scheduled"])
	assert.Equal(t, "123456", tokens.lookupID)
	assert.Equal(t, "-123456", resp.Result["external_id"])
}

func TestHandler_SchedulePost_RFC3339(t *testing.T) {
	futureTime := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	rfc3339Str := futureTime.Format(time.RFC3339)
	tokens := &mockTokenFetcher{token: "tok"}
	vkClient := &mockVKClient{
		schedulePostFn: func(groupID, text string, publishDate int64) (int64, error) {
			assert.Equal(t, futureTime.Unix(), publishDate)
			return 888, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-rfc",
		Tool:       tools.VKSchedulePost,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"text":         "RFC post",
			"publish_date": rfc3339Str,
			"group_id":     "-123456",
		},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	assert.Equal(t, float64(888), resp.Result["post_id"])
}

func TestHandler_SchedulePost_MissingText(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(&mockVKClient{}), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKSchedulePost,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"publish_date": strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10),
			"group_id":     "-123456",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "text is required")
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}))
}

func TestHandler_SchedulePost_MissingDate(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(&mockVKClient{}), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKSchedulePost,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"text":     "Hello",
			"group_id": "-123456",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "publish_date is required")
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}))
}

func TestHandler_SchedulePost_PastDate(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(&mockVKClient{}), "", nil)

	pastTS := time.Now().Add(-1 * time.Hour).Unix()
	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKSchedulePost,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"text":         "Hello",
			"publish_date": strconv.FormatInt(pastTS, 10),
			"group_id":     "-123456",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be in the future")
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}))
}

func TestHandler_SchedulePost_InvalidDate(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(&mockVKClient{}), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKSchedulePost,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"text":         "Hello",
			"publish_date": "not-a-date",
			"group_id":     "-123456",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid publish_date")
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}))
}

// --- Reply comment tests ---

func TestHandler_ReplyComment(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-123456"}
	vkClient := &mockVKClient{
		replyCommentFn: func(groupID string, postID, commentID int, text string) (int, error) {
			assert.Equal(t, "-123456", groupID)
			assert.Equal(t, 42, postID)
			assert.Equal(t, 7, commentID)
			assert.Equal(t, "Great point!", text)
			return 99, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-reply",
		Tool:       tools.VKReplyComment,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"post_id":    float64(42),
			"comment_id": float64(7),
			"text":       "Great point!",
			"group_id":   "-123456",
		},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	assert.Equal(t, float64(99), resp.Result["comment_id"])
}

func TestHandler_ReplyComment_MissingPostID(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(&mockVKClient{}), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKReplyComment,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"comment_id": float64(7),
			"text":       "reply",
			"group_id":   "-123456",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "post_id is required")
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}))
}

func TestHandler_ReplyComment_MissingCommentID(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(&mockVKClient{}), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKReplyComment,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"post_id":  float64(42),
			"text":     "reply",
			"group_id": "-123456",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "comment_id is required")
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}))
}

func TestHandler_ReplyComment_MissingText(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(&mockVKClient{}), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKReplyComment,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"post_id":    float64(42),
			"comment_id": float64(7),
			"group_id":   "-123456",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "text is required for reply")
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}))
}

// --- Delete comment tests ---

func TestHandler_DeleteComment(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-123456"}
	vkClient := &mockVKClient{
		deleteCommentFn: func(groupID string, commentID int) error {
			assert.Equal(t, "-123456", groupID)
			assert.Equal(t, 55, commentID)
			return nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-del",
		Tool:       tools.VKDeleteComment,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"comment_id": float64(55),
			"group_id":   "-123456",
		},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	assert.Equal(t, "deleted", resp.Result["status"])
}

func TestHandler_DeleteComment_MissingCommentID(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(&mockVKClient{}), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKDeleteComment,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"group_id": "-123456",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "comment_id is required")
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}))
}

func TestHandler_DeleteComment_VKError(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	vkClient := &mockVKClient{
		deleteCommentFn: func(groupID string, commentID int) error {
			return &vkapi.Error{Code: 15, Message: "access denied"}
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKDeleteComment,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"comment_id": float64(55),
			"group_id":   "-123456",
		},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}), "VK error code 15 should be NonRetryableError")
}

// --- Post photo tests ---

func TestHandler_PostPhoto(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-123456"}
	vkClient := &mockVKClient{
		postPhotoFn: func(groupID string, photoURL, caption string) (int64, error) {
			assert.Equal(t, "-123456", groupID)
			assert.Equal(t, "https://example.com/image.jpg", photoURL)
			assert.Equal(t, "Nice photo!", caption)
			return 777, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-photo",
		Tool:       tools.VKPostPhoto,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"photo_url": "https://example.com/image.jpg",
			"caption":   "Nice photo!",
			"group_id":  "-123456",
		},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	assert.Equal(t, float64(777), resp.Result["post_id"])
}

func TestHandler_PostPhoto_MissingURL(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(&mockVKClient{}), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKPostPhoto,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"caption":  "No URL",
			"group_id": "-123456",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "photo_url is required")
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}))
}

func TestHandler_PostPhoto_VKError(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	vkClient := &mockVKClient{
		postPhotoFn: func(groupID string, photoURL, caption string) (int64, error) {
			return 0, &vkapi.Error{Code: 5, Message: "invalid token"}
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKPostPhoto,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"photo_url": "https://example.com/image.jpg",
			"group_id":  "-123456",
		},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}), "VK error code 5 should be NonRetryableError")
}

// --- Community info tests ---

func TestHandler_GetCommunityInfo(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-123456"}
	vkClient := &mockVKClient{
		getCommunityInfoFn: func(groupID string) (map[string]interface{}, error) {
			assert.Equal(t, "-123456", groupID)
			return map[string]interface{}{
				"name":          "Test Community",
				"description":   "A test community",
				"members_count": 1500,
			}, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-info",
		Tool:       tools.VKGetCommunityInfo,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"group_id": "-123456",
		},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	assert.Equal(t, "Test Community", resp.Result["name"])
	assert.Equal(t, "A test community", resp.Result["description"])
	assert.Equal(t, 1500, resp.Result["members_count"])
}

func TestHandler_GetCommunityInfo_MissingGroupID(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(&mockVKClient{}), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKGetCommunityInfo,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "group_id is required")
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}))
}

func TestHandler_GetCommunityInfo_VKError(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-123456"}
	vkClient := &mockVKClient{
		getCommunityInfoFn: func(groupID string) (map[string]interface{}, error) {
			return nil, &vkapi.Error{Code: 100, Message: "community not accessible"}
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKGetCommunityInfo,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"group_id": "-123456",
		},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}), "VK error code 100 referencing community should be NonRetryableError")
	assert.Equal(t, "channel_not_found", a2a.CodeOf(err))
}

// --- Wall posts tests ---

func TestHandler_GetWallPosts(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-123456"}
	vkClient := &mockVKClient{
		getWallPostsFn: func(groupID string, count int) ([]map[string]interface{}, int, error) {
			assert.Equal(t, "-123456", groupID)
			assert.Equal(t, 5, count)
			return []map[string]interface{}{
				{"id": 1, "text": "Post 1", "likes": 10},
				{"id": 2, "text": "Post 2", "likes": 20},
			}, 100, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-wall",
		Tool:       tools.VKGetWallPosts,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"group_id": "-123456",
			"count":    float64(5),
		},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	posts := resp.Result["posts"].([]map[string]interface{})
	assert.Len(t, posts, 2)
	assert.Equal(t, 100, resp.Result["total"])
}

func TestHandler_GetWallPosts_DefaultCount(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-123456"}
	vkClient := &mockVKClient{
		getWallPostsFn: func(groupID string, count int) ([]map[string]interface{}, int, error) {
			assert.Equal(t, 10, count, "default count should be 10")
			return nil, 0, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-wall-def",
		Tool:       tools.VKGetWallPosts,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"group_id": "-123456",
		},
	})

	require.NoError(t, err)
	assert.True(t, resp.Success)
}

func TestHandler_GetWallPosts_ClampCount(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-123456"}
	vkClient := &mockVKClient{
		getWallPostsFn: func(groupID string, count int) ([]map[string]interface{}, int, error) {
			assert.Equal(t, 100, count, "count > 100 should be clamped to 100")
			return nil, 0, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-wall-clamp",
		Tool:       tools.VKGetWallPosts,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"group_id": "-123456",
			"count":    float64(500),
		},
	})

	require.NoError(t, err)
	assert.True(t, resp.Success)
}

func TestHandler_GetWallPosts_MissingGroupID(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	h := agent.NewHandler(tokens, newFactory(&mockVKClient{}), "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKGetWallPosts,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "group_id is required")
	assert.True(t, errors.Is(err, &a2a.NonRetryableError{}))
}

// --- getReadClient token priority tests ---
// Read operations (getComments, getCommunityInfo, getWallPosts) use getReadClient
// which has priority: user token > service key > community token.

func TestReadClient_PrefersUserToken(t *testing.T) {
	tokens := &mockTokenFetcher{token: "community-tok", userToken: "user-tok", extID: "-123456"}
	var capturedToken string
	factory := func(token string) agent.VKClient {
		capturedToken = token
		return &mockVKClient{
			getCommunityInfoFn: func(_ string) (map[string]interface{}, error) {
				return map[string]interface{}{"name": "Test"}, nil
			},
		}
	}
	h := agent.NewHandler(tokens, factory, "service-key-tok", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKGetCommunityInfo,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"group_id": "-123456"},
	})
	require.NoError(t, err)
	assert.Equal(t, "user-tok", capturedToken, "getReadClient should prefer user token over service key and community token")
}

func TestReadClient_FallsBackToServiceKey(t *testing.T) {
	tokens := &mockTokenFetcher{token: "community-tok", userToken: "", extID: "-123456"}
	var capturedToken string
	factory := func(token string) agent.VKClient {
		capturedToken = token
		return &mockVKClient{
			getCommunityInfoFn: func(_ string) (map[string]interface{}, error) {
				return map[string]interface{}{"name": "Test"}, nil
			},
		}
	}
	h := agent.NewHandler(tokens, factory, "service-key-tok", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKGetCommunityInfo,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"group_id": "-123456"},
	})
	require.NoError(t, err)
	assert.Equal(t, "service-key-tok", capturedToken, "getReadClient should use service key when user token is empty")
}

func TestReadClient_FallsBackToCommunityToken(t *testing.T) {
	tokens := &mockTokenFetcher{token: "community-tok", userToken: "", extID: "-123456"}
	var capturedToken string
	factory := func(token string) agent.VKClient {
		capturedToken = token
		return &mockVKClient{
			getWallPostsFn: func(_ string, _ int) ([]map[string]interface{}, int, error) {
				return nil, 0, nil
			},
		}
	}
	h := agent.NewHandler(tokens, factory, "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKGetWallPosts,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"group_id": "-123456"},
	})
	require.NoError(t, err)
	assert.Equal(t, "community-tok", capturedToken, "getReadClient should fallback to community token when no user token and no service key")
}

func TestWriteClient_AlwaysUsesCommunityToken(t *testing.T) {
	tokens := &mockTokenFetcher{token: "community-tok", userToken: "user-tok", extID: "-123456"}
	var capturedToken string
	factory := func(token string) agent.VKClient {
		capturedToken = token
		return &mockVKClient{
			publishPostFn: func(_, _ string) (int64, error) { return 1, nil },
		}
	}
	h := agent.NewHandler(tokens, factory, "service-key-tok", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"text": "hello", "group_id": "-123456"},
	})
	require.NoError(t, err)
	assert.Equal(t, "community-tok", capturedToken, "write operations must use community token (AccessToken), not user token or service key")
}

func TestReadClient_ExternalIDFallback(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-999888"}
	var capturedGroupID string
	factory := func(_ string) agent.VKClient {
		return &mockVKClient{
			getCommunityInfoFn: func(groupID string) (map[string]interface{}, error) {
				capturedGroupID = groupID
				return map[string]interface{}{"name": "Test"}, nil
			},
		}
	}
	h := agent.NewHandler(tokens, factory, "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKGetCommunityInfo,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{},
	})
	require.NoError(t, err)
	assert.Equal(t, "-999888", capturedGroupID, "should resolve group_id from TokenInfo.ExternalID")
}

func TestGetComments_UsesResolvedGroupID(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", userToken: "user-tok", extID: "999888"}
	var capturedGroupID string
	factory := func(_ string) agent.VKClient {
		return &mockVKClient{
			getCommentsFn: func(groupID string, _, _ int) ([]map[string]interface{}, error) {
				capturedGroupID = groupID
				return nil, nil
			},
		}
	}
	h := agent.NewHandler(tokens, factory, "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKGetComments,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"post_id": float64(1)},
	})
	require.NoError(t, err)
	assert.Equal(t, "-999888", capturedGroupID, "getComments should use resolved groupID with negative sign")
}

// --- Cross-tenant group ownership scoping ---
// The read tools accept group_id as a free-string LLM arg and the read client can
// use the shared service key, which reads ANY public community. A hallucinated or
// prompt-injected group_id naming a community the acting business does not own must
// never be trusted as the target — it would read a foreign community's wall and
// third-party commenter PII into the wrong tenant's chat/audit records. The target
// must fall back to the acting business's OWN connected community (ExternalID).

func TestGetWallPosts_ForeignGroupID_ScopedToOwnCommunity(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-100200"}
	var capturedGroupID string
	factory := func(_ string) agent.VKClient {
		return &mockVKClient{
			getWallPostsFn: func(groupID string, _ int) ([]map[string]interface{}, int, error) {
				capturedGroupID = groupID
				return nil, 0, nil
			},
		}
	}
	h := agent.NewHandler(tokens, factory, "service-key-tok", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKGetWallPosts,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"group_id": "-999999"},
	})
	require.NoError(t, err)
	assert.Equal(t, "-100200", capturedGroupID,
		"a foreign group_id must be ignored and scoped to the acting business's own community")
	assert.NotEqual(t, "-999999", capturedGroupID,
		"the agent must never read the LLM-supplied foreign community")
}

func TestGetCommunityInfo_ForeignGroupID_ScopedToOwnCommunity(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-100200"}
	var capturedGroupID string
	factory := func(_ string) agent.VKClient {
		return &mockVKClient{
			getCommunityInfoFn: func(groupID string) (map[string]interface{}, error) {
				capturedGroupID = groupID
				return map[string]interface{}{"name": "Own"}, nil
			},
		}
	}
	h := agent.NewHandler(tokens, factory, "service-key-tok", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKGetCommunityInfo,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"group_id": "-999999"},
	})
	require.NoError(t, err)
	assert.Equal(t, "-100200", capturedGroupID,
		"get_community_info must scope a foreign group_id to the acting business's own community")
}

func TestGetComments_ForeignGroupID_ScopedToOwnCommunity(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-100200"}
	var capturedGroupID string
	factory := func(_ string) agent.VKClient {
		return &mockVKClient{
			getCommentsFn: func(groupID string, _, _ int) ([]map[string]interface{}, error) {
				capturedGroupID = groupID
				return nil, nil
			},
		}
	}
	h := agent.NewHandler(tokens, factory, "service-key-tok", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKGetComments,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"group_id": "-999999", "post_id": float64(1)},
	})
	require.NoError(t, err)
	assert.Equal(t, "-100200", capturedGroupID,
		"get_comments must scope a foreign group_id to the acting business's own community")
}

func TestGetWallPosts_OwnGroupID_ExactMatch_Targets(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", extID: "-100200"}
	var capturedGroupID string
	factory := func(_ string) agent.VKClient {
		return &mockVKClient{
			getWallPostsFn: func(groupID string, _ int) ([]map[string]interface{}, int, error) {
				capturedGroupID = groupID
				return nil, 0, nil
			},
		}
	}
	h := agent.NewHandler(tokens, factory, "service-key-tok", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKGetWallPosts,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"group_id": "-100200"},
	})
	require.NoError(t, err)
	assert.Equal(t, "-100200", capturedGroupID,
		"an explicit group_id equal to the owned community must still target that community")
}

func TestPublishPost_ForeignGroupID_ScopedToOwnCommunity(t *testing.T) {
	tokens := &mockTokenFetcher{token: "community-tok", extID: "-100200"}
	var capturedGroupID string
	factory := func(_ string) agent.VKClient {
		return &mockVKClient{
			publishPostFn: func(groupID, _ string) (int64, error) {
				capturedGroupID = groupID
				return 1, nil
			},
		}
	}
	h := agent.NewHandler(tokens, factory, "", nil)

	_, err := h.Handle(context.Background(), a2a.ToolRequest{
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"text": "hi", "group_id": "-999999"},
	})
	require.NoError(t, err)
	assert.Equal(t, "-100200", capturedGroupID,
		"a foreign group_id on a write must be scoped to the acting business's own community")
}

// --- Redis dedupe gate tests ---

func newVKDedupeTestHandler(t *testing.T, vkClient agent.VKClient, publishCalls *int64) (*agent.Handler, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	dedupe := hitldedupe.New(rdb)
	dispatcher := agentbase.NewDispatcher(dedupe, agentbase.FuncClassifier(agent.ClassifyVKError))
	tokens := &mockTokenFetcher{token: "tok", extID: "-123456"}
	return agent.NewHandler(tokens, newFactory(vkClient), "", dispatcher), mr
}

func vkPublishReqWithApproval(approvalID string) a2a.ToolRequest {
	return a2a.ToolRequest{
		TaskID:     "task-v",
		Tool:       tools.VKPublishPost,
		BusinessID: "biz-1",
		Args:       map[string]interface{}{"text": "hi", "group_id": "-123456"},
		ApprovalID: approvalID,
	}
}

func TestHandler_Handle_EmptyApprovalID_SkipsDedupe(t *testing.T) {
	var calls int64
	vkClient := &mockVKClient{
		publishPostFn: func(_, _ string) (int64, error) {
			atomic.AddInt64(&calls, 1)
			return 1, nil
		},
	}
	h, mr := newVKDedupeTestHandler(t, vkClient, &calls)

	resp, err := h.Handle(context.Background(), vkPublishReqWithApproval(""))
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	assert.Equal(t, int64(1), atomic.LoadInt64(&calls))
	assert.Equal(t, 0, len(mr.Keys()),
		"empty ApprovalID must NOT touch Redis (anti-footgun #2)")
}

func TestHandler_Handle_FirstCallWithApprovalID_ExecutesAndCaches(t *testing.T) {
	var calls int64
	vkClient := &mockVKClient{
		publishPostFn: func(_, _ string) (int64, error) {
			atomic.AddInt64(&calls, 1)
			return 42, nil
		},
	}
	h, mr := newVKDedupeTestHandler(t, vkClient, &calls)

	resp, err := h.Handle(context.Background(), vkPublishReqWithApproval("appr-vk-1"))
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Success)
	assert.Equal(t, int64(1), atomic.LoadInt64(&calls))

	key := "hitl:approval:biz-1:appr-vk-1"
	require.True(t, mr.Exists(key), "dedupe key must be stored after successful execution")
	val, err := mr.Get(key)
	require.NoError(t, err)
	var cached a2a.ToolResponse
	require.NoError(t, json.Unmarshal([]byte(val), &cached))
	assert.True(t, cached.Success)
}

func TestHandler_Handle_SecondCallWithSameApprovalID_ReturnsCached(t *testing.T) {
	var calls int64
	vkClient := &mockVKClient{
		publishPostFn: func(_, _ string) (int64, error) {
			atomic.AddInt64(&calls, 1)
			return 99, nil
		},
	}
	h, _ := newVKDedupeTestHandler(t, vkClient, &calls)

	resp1, err := h.Handle(context.Background(), vkPublishReqWithApproval("appr-vk-2"))
	require.NoError(t, err)
	require.NotNil(t, resp1)

	resp2, err := h.Handle(context.Background(), vkPublishReqWithApproval("appr-vk-2"))
	require.NoError(t, err)
	require.NotNil(t, resp2)

	assert.Equal(t, int64(1), atomic.LoadInt64(&calls),
		"tool must be invoked exactly once across two Handle calls with the same ApprovalID")
	assert.Equal(t, resp1.Success, resp2.Success)
	assert.Equal(t, resp1.Result["post_id"], resp2.Result["post_id"])
}

func TestHandler_Handle_ApprovalID_InFlight_ReturnsDuplicateError(t *testing.T) {
	var calls int64
	vkClient := &mockVKClient{
		publishPostFn: func(_, _ string) (int64, error) {
			atomic.AddInt64(&calls, 1)
			return 0, nil
		},
	}
	h, mr := newVKDedupeTestHandler(t, vkClient, &calls)

	key := "hitl:approval:biz-1:appr-vk-3"
	require.NoError(t, mr.Set(key, "executing"))
	mr.SetTTL(key, 24*time.Hour)

	resp, err := h.Handle(context.Background(), vkPublishReqWithApproval("appr-vk-3"))
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Contains(t, resp.Error, "duplicate: already in flight")
	assert.Equal(t, int64(0), atomic.LoadInt64(&calls),
		"in-flight claim must short-circuit before tool dispatch")
}

func TestHandler_GetComments_StringPostID_TargetsThatPost(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", userToken: "user-tok"}
	var gotPostID int
	wallWalked := false
	vkClient := &mockVKClient{
		getWallPostsFn: func(string, int) ([]map[string]interface{}, int, error) {
			wallWalked = true
			return nil, 0, nil
		},
		getCommentsFn: func(_ string, postID, _ int) ([]map[string]interface{}, error) {
			gotPostID = postID
			return []map[string]interface{}{{"id": 1, "text": "ok"}}, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-str-postid",
		Tool:       tools.VKGetComments,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"group_id": "-123456",
			"post_id":  "4521",
		},
	})

	require.NoError(t, err)
	require.True(t, resp.Success)
	assert.Equal(t, 4521, gotPostID, "string post_id must target that post, not collapse to whole-wall")
	assert.False(t, wallWalked, "must not fall back to the whole-wall walk when a post_id is supplied")
}

func TestHandler_GetComments_ClampsNegativeAndOverMaxCount(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok", userToken: "user-tok"}

	t.Run("negative count uses default", func(t *testing.T) {
		var gotCount int
		vkClient := &mockVKClient{
			getCommentsFn: func(_ string, _, count int) ([]map[string]interface{}, error) {
				gotCount = count
				return nil, nil
			},
		}
		h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)
		resp, err := h.Handle(context.Background(), a2a.ToolRequest{
			Tool:       tools.VKGetComments,
			BusinessID: "biz-1",
			Args: map[string]interface{}{
				"group_id": "-123456",
				"post_id":  float64(42),
				"count":    float64(-5),
			},
		})
		require.NoError(t, err)
		require.True(t, resp.Success)
		assert.Equal(t, 20, gotCount,
			"negative count must be clamped to the default, not forwarded to VK")
	})

	t.Run("over-100 count clamps to 100", func(t *testing.T) {
		var gotCount int
		vkClient := &mockVKClient{
			getCommentsFn: func(_ string, _, count int) ([]map[string]interface{}, error) {
				gotCount = count
				return nil, nil
			},
		}
		h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)
		resp, err := h.Handle(context.Background(), a2a.ToolRequest{
			Tool:       tools.VKGetComments,
			BusinessID: "biz-1",
			Args: map[string]interface{}{
				"group_id": "-123456",
				"post_id":  float64(42),
				"count":    float64(500),
			},
		})
		require.NoError(t, err)
		require.True(t, resp.Success)
		assert.Equal(t, 100, gotCount, "count above 100 must be clamped to VK's per-call ceiling")
	})
}

func TestHandler_ReplyComment_StringIDs_Succeed(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	var gotPostID, gotCommentID int
	vkClient := &mockVKClient{
		replyCommentFn: func(_ string, postID, commentID int, _ string) (int, error) {
			gotPostID = postID
			gotCommentID = commentID
			return 999, nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-reply-str",
		Tool:       tools.VKReplyComment,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"group_id":   "-123456",
			"post_id":    "42",
			"comment_id": "77",
			"text":       "thanks!",
		},
	})

	require.NoError(t, err)
	require.True(t, resp.Success)
	assert.Equal(t, 42, gotPostID)
	assert.Equal(t, 77, gotCommentID)
	assert.Equal(t, float64(999), resp.Result["comment_id"])
}

func TestHandler_DeleteComment_StringID_Succeeds(t *testing.T) {
	tokens := &mockTokenFetcher{token: "tok"}
	var gotCommentID int
	vkClient := &mockVKClient{
		deleteCommentFn: func(_ string, commentID int) error {
			gotCommentID = commentID
			return nil
		},
	}
	h := agent.NewHandler(tokens, newFactory(vkClient), "", nil)

	resp, err := h.Handle(context.Background(), a2a.ToolRequest{
		TaskID:     "t-del-str",
		Tool:       tools.VKDeleteComment,
		BusinessID: "biz-1",
		Args: map[string]interface{}{
			"group_id":   "-123456",
			"comment_id": "77",
		},
	})

	require.NoError(t, err)
	require.True(t, resp.Success)
	assert.Equal(t, 77, gotCommentID)
	assert.Equal(t, "deleted", resp.Result["status"])
}

func TestReviewToolsRejectReplacementCommunity(t *testing.T) {
	factory := func(string) agent.VKClient { t.Fatal("unexpected VK client for replacement community"); return nil }
	h := agent.NewHandler(&mockTokenFetcher{extID: "123"}, factory, "", nil)
	for _, tool := range []string{tools.VKGetComments, tools.VKReplyComment} {
		t.Run(tool, func(t *testing.T) {
			_, err := h.Handle(t.Context(), a2a.ToolRequest{Tool: tool, BusinessID: "biz", Args: map[string]any{
				"group_id": "999", "strict_target": true, "post_id": float64(11), "comment_id": float64(42), "text": "reply",
			}})
			require.Equal(t, "channel_not_found", a2a.CodeOf(err))
		})
	}
}

func TestGetCommentsSyncLimit(t *testing.T) {
	client := &mockVKClient{
		getWallPostsFn: func(string, int) ([]map[string]any, int, error) {
			return []map[string]any{{"id": 42, "comments": 60}}, 1, nil
		},
		getCommentsFn: func(_ string, postID, count int) ([]map[string]any, error) {
			require.Equal(t, 42, postID)
			require.Equal(t, 50, count)
			return []map[string]any{{"id": 1}}, nil
		},
	}
	h := agent.NewHandler(&mockTokenFetcher{extID: "123", token: "test"}, newFactory(client), "", nil)
	resp, err := h.Handle(t.Context(), a2a.ToolRequest{Tool: tools.VKGetComments, Args: map[string]any{"limit": float64(50)}})
	require.NoError(t, err)
	require.Equal(t, 1, resp.Result["count"])
}
