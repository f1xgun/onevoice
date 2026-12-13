package orchestratorclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/sse"
)

func TestStreamSSE_Termination(t *testing.T) {
	for _, tc := range []struct {
		name, ending string
		wantErr      bool
	}{
		{name: "done", ending: "data: {\"type\":\"done\"}\n\n"},
		{name: "explicit error", ending: "data: {\"type\":\"error\",\"code\":\"PROVIDER_ERROR\"}\n\n"},
		{name: "approval pause", ending: "data: {\"type\":\"tool_approval_required\"}\n\n"},
		{name: "scanner error", ending: strings.Repeat("x", sseScannerBufferBytes), wantErr: true},
		{name: "EOF without done", wantErr: true},
	} {
		for _, callback := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/no callback", true: "/callback"}[callback], func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, "data: {\"type\":\"text\",\"content\":\"Partial\"}\n\n"+tc.ending)
				}))
				defer server.Close()
				recorder := httptest.NewRecorder()
				req := StreamSSERequest{ConversationID: "conversation", Writer: recorder}
				var events []sse.Event
				if callback {
					req.OnEvent = func(ev sse.Event) { events = append(events, ev) }
				}
				err := New(server.URL, server.Client()).StreamSSE(context.Background(), req)
				if tc.wantErr {
					require.Error(t, err)
					assert.Contains(t, recorder.Body.String(), "STREAM_INTERRUPTED")
					if tc.ending == "" {
						assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
					}
					if callback {
						require.NotEmpty(t, events)
						assert.Equal(t, "STREAM_INTERRUPTED", events[len(events)-1].Code)
					}
				} else {
					require.NoError(t, err)
					assert.NotContains(t, recorder.Body.String(), "STREAM_INTERRUPTED")
				}
			})
		}
	}
}

type failingStreamWriter struct {
	*httptest.ResponseRecorder
	failFlush bool
	writes    int
}

func (w *failingStreamWriter) Write(p []byte) (int, error) {
	w.writes++
	if !w.failFlush {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(p)
}

func (w *failingStreamWriter) FlushError() error { return io.ErrClosedPipe }

func TestStreamSSE_ClientWriteFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "data: {\"type\":\"text\"}\n\ndata: {\"type\":\"done\"}\n\n")
	}))
	defer server.Close()
	for _, tc := range []struct {
		name      string
		failFlush bool
		budget    time.Duration
	}{
		{"write failure drains", false, time.Minute},
		{"flush failure drains", true, time.Minute},
		{"no budget aborts", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &failingStreamWriter{ResponseRecorder: httptest.NewRecorder(), failFlush: tc.failFlush}
			var events []string
			err := New(server.URL, server.Client()).StreamSSE(t.Context(), StreamSSERequest{
				ConversationID: "chat", Writer: w, OrchCtxBudget: tc.budget,
				OnEvent: func(ev sse.Event) { events = append(events, ev.Type) },
			})
			assert.Equal(t, 1, w.writes)
			if tc.budget == 0 {
				require.ErrorIs(t, err, io.ErrClosedPipe)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []string{"text", "done"}, events)
		})
	}
}

func TestStreamSSE_FailedClientSkipsInterruptionFrame(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "data: {\"type\":\"text\"}\n\n")
	}))
	defer server.Close()
	w := &failingStreamWriter{ResponseRecorder: httptest.NewRecorder()}
	var last sse.Event
	err := New(server.URL, server.Client()).StreamSSE(t.Context(), StreamSSERequest{
		ConversationID: "chat", Writer: w, OrchCtxBudget: time.Minute,
		OnEvent: func(ev sse.Event) { last = ev },
	})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Equal(t, "STREAM_INTERRUPTED", last.Code)
	assert.Equal(t, 1, w.writes)
}
