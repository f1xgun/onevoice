package vk_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/safefetch"
	"github.com/f1xgun/onevoice/services/agent-vk/internal/vk"
)

// vkResponse wraps a value in the VK API response envelope.
func vkResponse(v interface{}) string {
	b, _ := json.Marshal(map[string]interface{}{"response": v})
	return string(b)
}

// vkError returns a VK-style error JSON.
func vkError(code int, msg string) string {
	b, _ := json.Marshal(map[string]interface{}{
		"error": map[string]interface{}{
			"error_code": code,
			"error_msg":  msg,
		},
	})
	return string(b)
}

// newMockVKServer creates a mock VK API server that handles all 9+ VK methods.
// The uploadURL parameter is set after creation to point the upload_url back to this server.
func newMockVKServer() *httptest.Server {
	mux := http.NewServeMux()

	mux.HandleFunc("/method/wall.post", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkResponse(map[string]interface{}{"post_id": 12345}))
	})

	mux.HandleFunc("/method/wall.get", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkResponse(map[string]interface{}{
			"count": 2,
			"items": []map[string]interface{}{
				{
					"id": 1, "text": "Hello", "date": 1700000000,
					"likes":    map[string]interface{}{"count": 5},
					"comments": map[string]interface{}{"count": 2},
					"reposts":  map[string]interface{}{"count": 1},
					"views":    map[string]interface{}{"count": 100},
				},
				{
					"id": 2, "text": "World", "date": 1700000100,
					"likes":    map[string]interface{}{"count": 10},
					"comments": map[string]interface{}{"count": 0},
					"reposts":  map[string]interface{}{"count": 0},
					"views":    map[string]interface{}{"count": 50},
				},
			},
		}))
	})

	mux.HandleFunc("/method/wall.createComment", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkResponse(map[string]interface{}{
			"comment_id":    777,
			"parents_stack": []int{},
		}))
	})

	mux.HandleFunc("/method/wall.deleteComment", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkResponse(1))
	})

	mux.HandleFunc("/method/wall.getComments", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkResponse(map[string]interface{}{
			"count": 1,
			"items": []map[string]interface{}{
				{"id": 1, "text": "Nice!", "date": 1700000000, "from_id": 12345},
			},
		}))
	})

	mux.HandleFunc("/method/groups.getById", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkResponse(map[string]interface{}{
			"groups": []map[string]interface{}{
				{
					"id":            123456,
					"name":          "Test Community",
					"screen_name":   "testcommunity",
					"description":   "Test desc",
					"members_count": 1000,
					"status":        "Active",
					"site":          "https://example.com",
					"photo_200":     "https://example.com/photo.jpg",
				},
			},
		}))
	})

	mux.HandleFunc("/method/groups.edit", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkResponse(1))
	})

	mux.HandleFunc("/method/photos.saveWallPhoto", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkResponse([]map[string]interface{}{
			{"id": 99, "owner_id": -123456},
		}))
	})

	var srv *httptest.Server

	mux.HandleFunc("/method/photos.getWallUploadServer", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkResponse(map[string]interface{}{
			"upload_url": srv.URL + "/upload",
		}))
	})

	mux.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(10 << 20)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"server": 1, "photo": "[]", "hash": "abc123"}`)
	})

	srv = httptest.NewServer(mux)
	return srv
}

// newErrorServer creates a mock server that always returns a VK API error.
func newErrorServer(code int, msg string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkError(code, msg))
	}))
}

// newClient creates a VK client pointing at the test server.
func newClient(srv *httptest.Server) *vk.Client {
	return vk.NewWithBaseURL("test-token", srv.URL+"/method/")
}

// --- Tests for existing tools ---

func TestClient_PublishPost_Success(t *testing.T) {
	srv := newMockVKServer()
	defer srv.Close()

	c := newClient(srv)
	postID, err := c.PublishPost(t.Context(), "-123456", "Hello")

	require.NoError(t, err)
	assert.Equal(t, int64(12345), postID)
}

func TestClient_UpdateGroupInfo_Success(t *testing.T) {
	srv := newMockVKServer()
	defer srv.Close()

	c := newClient(srv)
	err := c.UpdateGroupInfo(t.Context(), "-123456", "New desc")

	require.NoError(t, err)
}

func TestClient_GetComments_Success(t *testing.T) {
	srv := newMockVKServer()
	defer srv.Close()

	c := newClient(srv)
	comments, err := c.GetComments(t.Context(), "-123456", 42, 10)

	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, 1, comments[0]["id"])
	assert.Equal(t, "Nice!", comments[0]["text"])
	assert.Equal(t, 1700000000, comments[0]["date"])
	assert.Equal(t, 12345, comments[0]["from_id"])
	assert.Equal(t, 42, comments[0]["post_id"])
}

// --- Error path tests ---

func TestClient_PermanentError_Code5(t *testing.T) {
	srv := newErrorServer(5, "User authorization failed")
	defer srv.Close()

	c := newClient(srv)
	_, err := c.PublishPost(t.Context(), "-123456", "Hello")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "User authorization failed")
}

func TestClient_RateLimitError_Code6(t *testing.T) {
	srv := newErrorServer(6, "Too many requests per second")
	defer srv.Close()

	c := newClient(srv)
	_, err := c.PublishPost(t.Context(), "-123456", "Hello")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "Too many requests")
}

func TestClient_NetworkError(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	_ = l.Close()

	c := vk.NewWithBaseURL("test-token", "http://"+addr+"/method/")
	_, pubErr := c.PublishPost(t.Context(), "-123456", "Hello")

	require.Error(t, pubErr)
}

// --- Tests for new tools ---

func TestClient_PostPhoto_Success(t *testing.T) {
	srv := newMockVKServer()
	defer srv.Close()

	png1x1 := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00,
		0x0d, 0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00,
		0x00, 0x01, 0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde,
		0x00, 0x00, 0x00, 0x0c, 0x49, 0x44, 0x41, 0x54, 0x08, 0xd7, 0x63,
		0xf8, 0xcf, 0xc0, 0x00, 0x00, 0x00, 0x02, 0x00, 0x01, 0xe2, 0x21,
		0xbc, 0x33, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
		0x42, 0x60, 0x82,
	}
	restore := vk.SetPhotoFetcher(func(_ context.Context, _ string) ([]byte, string, error) {
		return png1x1, "image/png", nil
	})
	defer restore()

	c := newClient(srv)
	postID, err := c.PostPhoto(t.Context(), "-123456", "https://images.example.test/image.png", "My caption")

	require.NoError(t, err)
	assert.Equal(t, int64(12345), postID)
}

// TestClient_PostPhoto_RejectsSSRF asserts the SSRF guard blocks an
// LLM-supplied internal/non-https URL before any outbound request is made and
// before the VK API is touched. fetchCalled stays false because validation
// happens inside safefetch ahead of the dial.
func TestClient_PostPhoto_RejectsSSRF(t *testing.T) {
	srv := newMockVKServer()
	defer srv.Close()

	disallowed := []string{
		"http://example.com/photo.png", // non-https
		"https://127.0.0.1/photo.png",  // loopback
		"https://169.254.169.254/x",    // cloud metadata
		"https://10.0.0.1/photo.png",   // RFC1918
		"https://[::1]/photo.png",      // ipv6 loopback
	}
	c := newClient(srv)
	for _, raw := range disallowed {
		_, err := c.PostPhoto(t.Context(), "-123456", raw, "caption")
		require.Error(t, err, "PostPhoto(%q) must be rejected", raw)
		require.ErrorIs(t, err, safefetch.ErrUnsafeURL, "PostPhoto(%q) must fail closed with ErrUnsafeURL", raw)
		assert.Contains(t, err.Error(), "download image")
	}
}

func TestClient_SchedulePost_Success(t *testing.T) {
	var capturedPublishDate string
	mux := http.NewServeMux()
	mux.HandleFunc("/method/wall.post", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		capturedPublishDate = r.FormValue("publish_date")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkResponse(map[string]interface{}{"post_id": 54321}))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	futureTS := time.Now().Add(24 * time.Hour).Unix()
	c := vk.NewWithBaseURL("test-token", srv.URL+"/method/")
	postID, err := c.SchedulePost(t.Context(), "-123456", "Future post", futureTS)

	require.NoError(t, err)
	assert.Equal(t, int64(54321), postID)
	assert.NotEmpty(t, capturedPublishDate, "publish_date should be sent to VK API")
}

func TestClient_ReplyComment_Success(t *testing.T) {
	srv := newMockVKServer()
	defer srv.Close()

	c := newClient(srv)
	commentID, err := c.ReplyComment(t.Context(), "-123456", 1, 5, "Thanks!")

	require.NoError(t, err)
	assert.Equal(t, 777, commentID)
}

// from_group must carry the *positive* community id — per VK docs (v5.67+)
// it is the identifier of the community on whose behalf the comment is
// published, NOT a boolean flag. Passing 1 historically meant club1
// (VK's own API community), which obviously fails for any other community
// with "Method is not available for this profile type".
func TestClient_ReplyComment_SendsFromGroup(t *testing.T) {
	mux := http.NewServeMux()
	var capturedFromGroup string
	var capturedOwnerID string
	mux.HandleFunc("/method/wall.createComment", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		capturedFromGroup = r.FormValue("from_group")
		capturedOwnerID = r.FormValue("owner_id")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkResponse(map[string]interface{}{"comment_id": 1, "parents_stack": []int{}}))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newClient(srv)
	_, err := c.ReplyComment(t.Context(), "-123456", 1, 5, "x")
	require.NoError(t, err)
	assert.Equal(t, "-123456", capturedOwnerID, "owner_id should keep the leading minus")
	assert.Equal(t, "123456", capturedFromGroup, "from_group must be the positive community id, not a flag")
}

func TestClient_DeleteComment_Success(t *testing.T) {
	srv := newMockVKServer()
	defer srv.Close()

	c := newClient(srv)
	err := c.DeleteComment(t.Context(), "-123456", 5)

	require.NoError(t, err)
}

func TestClient_GetCommunityInfo_Success(t *testing.T) {
	srv := newMockVKServer()
	defer srv.Close()

	c := newClient(srv)
	info, err := c.GetCommunityInfo(t.Context(), "-123456")

	require.NoError(t, err)
	assert.Equal(t, "Test Community", info["name"])
	assert.Equal(t, 1000, info["members_count"])
	assert.Equal(t, "Test desc", info["description"])
	assert.Equal(t, "testcommunity", info["screen_name"])
	assert.Equal(t, "Active", info["status"])
	assert.Equal(t, "https://example.com", info["site"])
	assert.Equal(t, "https://example.com/photo.jpg", info["photo"])
}

func TestClient_GetWallPosts_Success(t *testing.T) {
	srv := newMockVKServer()
	defer srv.Close()

	c := newClient(srv)
	posts, total, err := c.GetWallPosts(t.Context(), "-123456", 10)

	require.NoError(t, err)
	assert.Equal(t, 2, total)
	require.Len(t, posts, 2)
	assert.Equal(t, 1, posts[0]["id"])
	assert.Equal(t, "Hello", posts[0]["text"])
	assert.Equal(t, 5, posts[0]["likes"])
	assert.Equal(t, 2, posts[0]["comments"])
	assert.Equal(t, 1, posts[0]["reposts"])
	assert.Equal(t, 100, posts[0]["views"])
}

// --- Additional error tests for new tools ---

func TestClient_UpdateGroupInfo_Error(t *testing.T) {
	srv := newErrorServer(5, "User authorization failed")
	defer srv.Close()

	c := newClient(srv)
	err := c.UpdateGroupInfo(t.Context(), "-123456", "desc")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "User authorization failed")
}

func TestClient_GetCommunityInfo_Error(t *testing.T) {
	srv := newErrorServer(100, "invalid param")
	defer srv.Close()

	c := newClient(srv)
	_, err := c.GetCommunityInfo(t.Context(), "-123456")

	require.Error(t, err)
}

func TestClient_GetWallPosts_Error(t *testing.T) {
	srv := newErrorServer(5, "auth failed")
	defer srv.Close()

	c := newClient(srv)
	_, _, err := c.GetWallPosts(t.Context(), "-123456", 10)

	require.Error(t, err)
}

func TestClient_GetComments_SurfacesOwnerReplyFromThread(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/method/wall.getComments", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkResponse(map[string]interface{}{
			"count": 2,
			"items": []map[string]interface{}{
				{
					"id":      10,
					"text":    "Top-level question",
					"date":    1700000000,
					"from_id": 999,
					"thread": map[string]interface{}{
						"count": 2,
						"items": []map[string]interface{}{
							{"id": 11, "text": "Older user reply", "date": 1700000050, "from_id": 888},
							{"id": 12, "text": "Root answer", "date": 1700000100, "from_id": -123456},
							{"id": 14, "text": "Owner answer", "date": 1700000300, "from_id": -123456, "reply_to_comment": 11},
						},
					},
				},
				{"id": 13, "text": "ignored", "date": 1700000200, "from_id": -123456, "reply_to_comment": 10},
			},
		}))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := vk.NewWithBaseURL("test-token", srv.URL+"/method/")
	comments, err := c.GetComments(t.Context(), "-123456", 42, 10)

	require.NoError(t, err)
	require.Len(t, comments, 2, "top-level + the user thread reply (owner replies are excluded)")
	assert.Equal(t, "Top-level question", comments[0]["text"])
	assert.Equal(t, "Root answer", comments[0]["reply"])
	assert.Equal(t, "Older user reply", comments[1]["text"])
	assert.Equal(t, "Owner answer", comments[1]["reply"])
}

func TestClient_GetComments_NestedUserReplyAfterOwnerHasNoReply(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/method/wall.getComments", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, vkResponse(map[string]interface{}{
			"count": 1,
			"items": []map[string]interface{}{
				{
					"id": 1, "text": "123123123", "date": 100, "from_id": 240508926,
					"thread": map[string]interface{}{
						"count": 2,
						"items": []map[string]interface{}{
							{"id": 2, "text": "test reply", "date": 200, "from_id": -123456},
							{"id": 3, "text": "[club123456|OneVoice], asdasd", "date": 300, "from_id": 240508926},
						},
					},
				},
			},
		}))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := vk.NewWithBaseURL("test-token", srv.URL+"/method/")
	comments, err := c.GetComments(t.Context(), "-123456", 7, 10)

	require.NoError(t, err)
	require.Len(t, comments, 2)
	assert.Equal(t, "123123123", comments[0]["text"])
	assert.Equal(t, "test reply", comments[0]["reply"])
	assert.Equal(t, "OneVoice, asdasd", comments[1]["text"])
	_, hasReply := comments[1]["reply"]
	assert.False(t, hasReply, "nested user reply that arrived after the operator's last message has no reply yet")
}

func TestClient_GetComments_Error(t *testing.T) {
	srv := newErrorServer(6, "Too many requests per second")
	defer srv.Close()

	c := newClient(srv)
	_, err := c.GetComments(t.Context(), "-123456", 1, 10)

	require.Error(t, err)
}

func TestClient_ReplyComment_Error(t *testing.T) {
	srv := newErrorServer(15, "access denied")
	defer srv.Close()

	c := newClient(srv)
	_, err := c.ReplyComment(t.Context(), "-123456", 1, 5, "reply")

	require.Error(t, err)
}

func TestClient_DeleteComment_Error(t *testing.T) {
	srv := newErrorServer(15, "access denied")
	defer srv.Close()

	c := newClient(srv)
	err := c.DeleteComment(t.Context(), "-123456", 5)

	require.Error(t, err)
}

// --- Invalid group ID tests ---

func TestClient_PostPhoto_InvalidGroupID(t *testing.T) {
	srv := newMockVKServer()
	defer srv.Close()

	restore := vk.SetPhotoFetcher(func(_ context.Context, _ string) ([]byte, string, error) {
		return []byte{0x89, 0x50, 0x4e, 0x47}, "image/png", nil
	})
	defer restore()

	c := newClient(srv)
	_, err := c.PostPhoto(t.Context(), "not-a-number", "https://images.example.test/img.png", "cap")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid group_id")
}

func TestClient_UpdateGroupInfo_InvalidGroupID(t *testing.T) {
	srv := newMockVKServer()
	defer srv.Close()

	c := newClient(srv)
	err := c.UpdateGroupInfo(t.Context(), "abc", "desc")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid group_id")
}

// --- HTTP-timeout tests ---
//
// The VK SDK defaults vk.Client to http.DefaultClient, which has no Timeout.
// Without an explicit bound, a peer that accepts the TCP connection but never
// responds blocks the calling goroutine forever, exhausting the agent's NATS
// worker semaphore. New/NewWithBaseURL must install a bounded client.

func TestNew_SetsBoundedHTTPTimeout(t *testing.T) {
	c := vk.New("test-token")
	assert.NotZero(t, c.HTTPTimeout(),
		"vk.New must set a non-zero HTTP timeout so a stalled VK peer cannot hang a worker")
}

func TestNewWithBaseURL_SetsBoundedHTTPTimeout(t *testing.T) {
	c := vk.NewWithBaseURL("test-token", "http://127.0.0.1:1/method/")
	assert.NotZero(t, c.HTTPTimeout(),
		"vk.NewWithBaseURL must set a non-zero HTTP timeout so a stalled VK peer cannot hang a worker")
}

// TestHTTPTimeoutMechanism_BoundsStalledPeer demonstrates the timeout MECHANISM:
// against a server that accepts the connection but never writes a response, a
// bounded HTTP client surfaces an error promptly instead of blocking forever.
// It injects a short timeout (bypassing the constructor) so it does not wait the
// full production bound, so it is a mechanism demo — not a fail-on-revert guard.
// The constructor wiring that installs the bound is guarded by
// TestNew_SetsBoundedHTTPTimeout and TestNewWithBaseURL_SetsBoundedHTTPTimeout.
func TestHTTPTimeoutMechanism_BoundsStalledPeer(t *testing.T) {
	blocked := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-blocked
	}))
	defer srv.Close()
	defer close(blocked)

	c := vk.NewWithBaseURL("test-token", srv.URL+"/method/")
	c.SetHTTPTimeout(200 * time.Millisecond)

	done := make(chan error, 1)
	go func() {
		_, err := c.PublishPost(t.Context(), "-123456", "Hello")
		done <- err
	}()

	select {
	case err := <-done:
		require.Error(t, err, "stalled peer must surface a timeout error, not a success")
	case <-time.After(5 * time.Second):
		t.Fatal("PublishPost blocked past the injected HTTP timeout: VK REST client is not bounded")
	}
}

func TestClient_GetComments_ResolvesAuthorsFromExtendedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		assert.Equal(t, "/method/wall.getComments", r.URL.Path)
		assert.Equal(t, "1", r.Form.Get("extended"))
		w.Header().Set("Content-Type", "application/json")
		assert.Equal(t, "-123456", r.Form.Get("owner_id"))
		_, _ = w.Write([]byte(`{"response": {
			"items": [
				{"id":1,"from_id":11,"text":"Top level","date":1,"thread":{"items":[
					{"id":2,"from_id":22,"text":"Thread","date":2},
					{"id":3,"from_id":-55,"text":"Community","date":3}
				]}},
				{"id":4,"from_id":33,"text":"Deleted","date":4},
				{"id":5,"from_id":44,"text":"Missing","date":5},
				{"id":6,"from_id":-66,"text":"Missing community","date":6},
				{"id":7,"from_id":77,"text":"Banned","date":7},
				{"id":8,"from_id":88,"text":"No name","date":8}
			],
			"profiles":[
				{"id":22,"first_name":" Мария ","last_name":" Иванова "},
				{"id":11,"first_name":"Иван","last_name":"Петров","is_closed":true},
				{"id":33,"first_name":"DELETED","deactivated":"deleted"},
				{"id":77,"first_name":"Old name","deactivated":"banned"},
				{"id":88,"first_name":"  ","last_name":" "}
			],
			"groups":[{"id":55,"name":"Кофейня"}]
		}}`))
	}))
	defer srv.Close()

	comments, err := newClient(srv).GetComments(t.Context(), "-123456", 42, 10)
	require.NoError(t, err)
	require.Len(t, comments, 8)
	for i, want := range []string{"Иван Петров", "Мария Иванова", "Кофейня", "Удалённый аккаунт ВКонтакте", "Пользователь ВКонтакте", "Сообщество ВКонтакте", "Заблокированный аккаунт ВКонтакте", "Пользователь ВКонтакте"} {
		assert.Equal(t, want, comments[i]["author"])
	}
}

func TestClient_SharesBudgetByCredential(t *testing.T) {
	c := vk.New("one")
	require.True(t, c.SharesLimiter(vk.New("one")))
	require.False(t, c.SharesLimiter(vk.New("two")))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := c.PublishPost(ctx, "-123", "test")
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.PostPhoto(ctx, "-123", "https://images.example.test/photo.png", "")
	require.ErrorIs(t, err, context.Canceled)
}

func TestPostPhoto_CancellationDuringUpload(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	restore := vk.SetPhotoFetcher(func(got context.Context, _ string) ([]byte, string, error) {
		require.Equal(t, ctx, got)
		return []byte("photo"), "image/jpeg", nil
	})
	defer restore()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/method/photos.getWallUploadServer":
			_, _ = fmt.Fprintf(w, `{"response":{"upload_url":"http://%s/upload"}}`, r.Host)
		case "/upload":
			assert.NoError(t, r.ParseMultipartForm(1024))
			cancel()
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
				t.Error("upload did not stop on cancellation")
			}
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	_, err := newClient(srv).PostPhoto(ctx, "-123", "https://images.example.test/photo.png", "")
	require.ErrorIs(t, err, context.Canceled)
}
