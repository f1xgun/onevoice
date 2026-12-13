package orchestratorclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/f1xgun/onevoice/pkg/logger"
	"github.com/f1xgun/onevoice/pkg/sse"
	"github.com/f1xgun/onevoice/pkg/tools"
)

func TestListTools_ParsesEntries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/tools" {
			t.Errorf("path = %q, want /internal/tools", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"name":"telegram__send_channel_post","platform":"telegram","floor":"manual","editableFields":["text"],"description":"Send a Telegram channel post"},
			{"name":"vk__publish_post","platform":"vk","floor":"manual","editableFields":["text"],"description":"Publish a VK post"}
		]`))
	}))
	defer srv.Close()

	client := New(srv.URL, srv.Client())
	got, err := client.ListTools(context.Background(), "")
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if got[0].Name != tools.TelegramSendChannelPost || got[0].Platform != "telegram" || got[0].Floor != "manual" {
		t.Errorf("got[0] = %+v, want telegram entry", got[0])
	}
	if got[1].Name != tools.VKPublishPost {
		t.Errorf("got[1].Name = %q, want vk__publish_post", got[1].Name)
	}
}

// TestListTools_ForwardsAcceptLanguage verifies the per-locale tools
// projection round-trips correctly when the caller supplies a tag. The
// orchestrator's middleware.Locale resolves Accept-Language to the per-locale
// description; this test pins the wire contract from the API's cache side.
func TestListTools_ForwardsAcceptLanguage(t *testing.T) {
	var gotAcceptLang string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAcceptLang = r.Header.Get("Accept-Language")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	client := New(srv.URL, srv.Client())
	if _, err := client.ListTools(context.Background(), "en"); err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if gotAcceptLang != "en" {
		t.Errorf("Accept-Language = %q, want en", gotAcceptLang)
	}

	gotAcceptLang = "<unset>"
	if _, err := client.ListTools(context.Background(), ""); err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if gotAcceptLang != "" {
		t.Errorf("Accept-Language = %q, want empty (header not set)", gotAcceptLang)
	}
}

func TestListToolNames_ReturnsSet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/tools/names" {
			t.Errorf("path = %q, want /internal/tools/names", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"names": []string{tools.TelegramSendChannelPost, tools.VKPublishPost},
		})
	}))
	defer srv.Close()

	client := New(srv.URL, srv.Client())
	got, err := client.ListToolNames(context.Background())
	if err != nil {
		t.Fatalf("ListToolNames: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if _, ok := got[tools.TelegramSendChannelPost]; !ok {
		t.Error("missing telegram__send_channel_post in set")
	}
	if _, ok := got[tools.VKPublishPost]; !ok {
		t.Error("missing vk__publish_post in set")
	}
}

func TestNew_NilHTTPClient_DefaultsToHTTPDefaultClient(t *testing.T) {
	c := New("http://example.com/", nil)
	if c.httpClient != http.DefaultClient {
		t.Errorf("nil httpClient should fall back to http.DefaultClient; got %p (default %p)", c.httpClient, http.DefaultClient)
	}
	if c.baseURL != "http://example.com" {
		t.Errorf("baseURL = %q, want http://example.com (trailing slash trimmed)", c.baseURL)
	}
}

func TestDraftReply_PostsAndDecodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/draft-reply" {
			t.Errorf("path = %q, want /internal/draft-reply", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		var got DraftReplyRequest
		_ = json.NewDecoder(r.Body).Decode(&got)
		if got.ReviewText != "hello" {
			t.Errorf("reviewText = %q, want hello", got.ReviewText)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(DraftReplyResponse{DraftReply: "thanks", Provider: "openrouter"})
	}))
	defer srv.Close()

	client := New(srv.URL, srv.Client())
	got, err := client.DraftReply(context.Background(), DraftReplyRequest{
		BusinessID: "b1", BusinessName: "Cafe", Platform: "vk", ReviewText: "hello", Rating: 5,
	})
	if err != nil {
		t.Fatalf("DraftReply: %v", err)
	}
	if got.DraftReply != "thanks" {
		t.Errorf("DraftReply = %q, want thanks", got.DraftReply)
	}
	if got.Provider != "openrouter" {
		t.Errorf("Provider = %q, want openrouter", got.Provider)
	}
}

// --- StreamSSE ---------------------------------------------------------------

// recordingFlusher is an http.ResponseWriter+Flusher recorder used to inspect
// what StreamSSE actually wrote downstream. httptest.ResponseRecorder doesn't
// implement Flusher, so StreamSSE would error out — this stub does.
type recordingFlusher struct {
	headers http.Header
	status  int
	body    strings.Builder
}

func newRecordingFlusher() *recordingFlusher {
	return &recordingFlusher{headers: make(http.Header)}
}

func (r *recordingFlusher) Header() http.Header         { return r.headers }
func (r *recordingFlusher) WriteHeader(s int)           { r.status = s }
func (r *recordingFlusher) Write(b []byte) (int, error) { return r.body.Write(b) }
func (r *recordingFlusher) Flush()                      {}

// nonFlusher is an http.ResponseWriter that does NOT implement http.Flusher —
// used to assert StreamSSE's fail-fast guard.
type nonFlusher struct{}

func (nonFlusher) Header() http.Header         { return http.Header{} }
func (nonFlusher) WriteHeader(int)             {}
func (nonFlusher) Write(b []byte) (int, error) { return len(b), nil }

func TestStreamSSE_FreshChat_ForwardsBytesAndSetsSSEHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/conv-1" {
			t.Errorf("path = %q, want /chat/conv-1", r.URL.Path)
		}
		_, _ = w.Write([]byte("data: {\"type\":\"text\",\"content\":\"hi\"}\ndata: {\"type\":\"done\"}\n"))
	}))
	defer srv.Close()

	rec := newRecordingFlusher()
	err := New(srv.URL, srv.Client()).StreamSSE(context.Background(), StreamSSERequest{
		ConversationID: "conv-1",
		Body:           []byte(`{"message":"hi"}`),
		Writer:         rec,
	})
	if err != nil {
		t.Fatalf("StreamSSE: %v", err)
	}
	if rec.headers.Get("Content-Type") != "text/event-stream" {
		t.Errorf("Content-Type = %q", rec.headers.Get("Content-Type"))
	}
	if rec.headers.Get("X-Accel-Buffering") != "no" {
		t.Errorf("X-Accel-Buffering = %q, want no", rec.headers.Get("X-Accel-Buffering"))
	}
	if rec.status != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.status)
	}
	if !strings.Contains(rec.body.String(), "data: {\"type\":\"text\",\"content\":\"hi\"}") {
		t.Errorf("body missing forwarded frame; got %q", rec.body.String())
	}
}

func TestStreamSSE_Non200_ReturnsErrorWithoutCommitting200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"stream_capacity_exceeded"}`))
	}))
	defer srv.Close()

	rec := newRecordingFlusher()
	err := New(srv.URL, srv.Client()).StreamSSE(context.Background(), StreamSSERequest{
		ConversationID: "conv-1",
		Body:           []byte(`{"message":"hi"}`),
		Writer:         rec,
	})
	if err == nil {
		t.Fatal("StreamSSE: want error on non-200, got nil")
	}
	// The error carries the "stream chat" verb (so chatturn maps it to
	// OutcomeOrchestratorUnavailable), the status, and the body for logs.
	for _, want := range []string{"stream chat", "503", "stream_capacity_exceeded"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
	// Must NOT have committed a 200 to the client writer — otherwise the caller
	// can't surface the failure.
	if rec.status == http.StatusOK {
		t.Error("must not write 200 to the client on a non-200 upstream")
	}
}

func TestStreamSSE_ResumePath_SetsBatchIDQuery(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n"))
	}))
	defer srv.Close()

	err := New(srv.URL, srv.Client()).StreamSSE(context.Background(), StreamSSERequest{
		ConversationID: "conv-1",
		BatchID:        "batch-9",
		Writer:         newRecordingFlusher(),
	})
	if err != nil {
		t.Fatalf("StreamSSE: %v", err)
	}
	if gotPath != "/chat/conv-1/resume" {
		t.Errorf("path = %q, want /chat/conv-1/resume", gotPath)
	}
	if gotQuery != "batch_id=batch-9" {
		t.Errorf("query = %q, want batch_id=batch-9", gotQuery)
	}
}

func TestStreamSSE_OnEvent_InvokedPerParsedFrame(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(
			"data: {\"type\":\"text\",\"content\":\"hello\"}\n" +
				"data: {\"type\":\"tool_call\",\"tool_name\":\"t__a\"}\n" +
				"data: {\"type\":\"done\"}\n",
		))
	}))
	defer srv.Close()

	var got []string
	err := New(srv.URL, srv.Client()).StreamSSE(context.Background(), StreamSSERequest{
		ConversationID: "conv-1",
		Writer:         newRecordingFlusher(),
		OnEvent:        func(ev sse.Event) { got = append(got, ev.Type) },
	})
	if err != nil {
		t.Fatalf("StreamSSE: %v", err)
	}
	wantTypes := []string{"text", "tool_call", "done"}
	if len(got) != len(wantTypes) {
		t.Fatalf("OnEvent calls = %v, want %v", got, wantTypes)
	}
	for i, want := range wantTypes {
		if got[i] != want {
			t.Errorf("OnEvent[%d] = %q, want %q", i, got[i], want)
		}
	}
}

func TestStreamSSE_MalformedFrame_SkipsOnEventButForwardsRaw(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(
			"data: {garbage}\n" +
				"data: {\"type\":\"done\"}\n",
		))
	}))
	defer srv.Close()

	var got []string
	rec := newRecordingFlusher()
	err := New(srv.URL, srv.Client()).StreamSSE(context.Background(), StreamSSERequest{
		ConversationID: "conv-1",
		Writer:         rec,
		OnEvent:        func(ev sse.Event) { got = append(got, ev.Type) },
	})
	if err != nil {
		t.Fatalf("StreamSSE: %v", err)
	}
	if !strings.Contains(rec.body.String(), "{garbage}") {
		t.Errorf("body missing malformed frame; got %q", rec.body.String())
	}
	if len(got) != 1 || got[0] != "done" {
		t.Errorf("OnEvent calls = %v, want [done]", got)
	}
}

func TestStreamSSE_CorrelationIDFromCtx_PropagatedAsHeader(t *testing.T) {
	var gotCorrID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCorrID = r.Header.Get("X-Correlation-Id")
		_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n"))
	}))
	defer srv.Close()

	ctx := logger.WithCorrelationID(context.Background(), "corr-abc")
	err := New(srv.URL, srv.Client()).StreamSSE(ctx, StreamSSERequest{
		ConversationID: "conv-1",
		Writer:         newRecordingFlusher(),
	})
	if err != nil {
		t.Fatalf("StreamSSE: %v", err)
	}
	if gotCorrID != "corr-abc" {
		t.Errorf("X-Correlation-Id = %q, want corr-abc", gotCorrID)
	}
}

func TestStreamSSE_CallerHeaderWinsOverCtxCorrelation(t *testing.T) {
	var gotCorrID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCorrID = r.Header.Get("X-Correlation-Id")
		_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n"))
	}))
	defer srv.Close()

	ctx := logger.WithCorrelationID(context.Background(), "from-ctx")
	err := New(srv.URL, srv.Client()).StreamSSE(ctx, StreamSSERequest{
		ConversationID: "conv-1",
		Writer:         newRecordingFlusher(),
		Headers:        map[string]string{"X-Correlation-ID": "from-caller"},
	})
	if err != nil {
		t.Fatalf("StreamSSE: %v", err)
	}
	if gotCorrID != "from-caller" {
		t.Errorf("X-Correlation-Id = %q, want from-caller (caller override wins)", gotCorrID)
	}
}

func TestStreamSSE_WriterMissingFlusher_FailsFastNoWrites(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("upstream must NOT be contacted when Writer lacks Flusher")
	}))
	defer srv.Close()

	err := New(srv.URL, srv.Client()).StreamSSE(context.Background(), StreamSSERequest{
		ConversationID: "conv-1",
		Writer:         nonFlusher{},
	})
	if err == nil {
		t.Fatal("StreamSSE: want error for non-flusher writer, got nil")
	}
	if !strings.Contains(err.Error(), "Flusher") {
		t.Errorf("error = %v, want mention of Flusher", err)
	}
}

func TestStreamSSE_ClientGone_StopsWritesButDrainsUpstream(t *testing.T) {
	const totalFrames = 8
	var emittedFrames int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _ := w.(http.Flusher)
		for i := 0; i < totalFrames; i++ {
			_, _ = w.Write([]byte("data: {\"type\":\"text\",\"content\":\"x\"}\n"))
			f.Flush()
			atomic.AddInt32(&emittedFrames, 1)
			time.Sleep(2 * time.Millisecond)
		}
		_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n\n"))
	}))
	defer srv.Close()

	rec := newRecordingFlusher()
	clientCtx, cancel := context.WithCancel(context.Background())

	var seenViaOnEvent int32
	go func() {
		time.Sleep(5 * time.Millisecond)
		cancel()
	}()

	err := New(srv.URL, srv.Client()).StreamSSE(clientCtx, StreamSSERequest{
		ConversationID: "conv-1",
		Writer:         rec,
		OrchCtxBudget:  5 * time.Second,
		OnEvent:        func(ev sse.Event) { atomic.AddInt32(&seenViaOnEvent, 1) },
	})
	if err != nil {
		t.Fatalf("StreamSSE: %v", err)
	}

	if got := atomic.LoadInt32(&seenViaOnEvent); int(got) != totalFrames+1 {
		t.Errorf("OnEvent count = %d, want %d (full drain expected)", got, totalFrames+1)
	}
	writtenLines := strings.Count(rec.body.String(), "data: ")
	if writtenLines >= totalFrames {
		t.Errorf("writer received %d frames, expected at least one suppressed under clientGone", writtenLines)
	}
}

func TestDraftReplyStatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad review", http.StatusBadRequest)
	}))
	defer srv.Close()
	_, err := New(srv.URL, srv.Client()).DraftReply(context.Background(), DraftReplyRequest{})
	var status *HTTPStatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusBadRequest || status.Message != "bad review" {
		t.Fatalf("unexpected status error: %v", err)
	}
}
