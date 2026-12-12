package platform

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/netdial"
)

func TestTelegramDefaultTransport(t *testing.T) {
	client := NewTelegramSyncer(&fakeIntegrations{}, nil, "", "").httpClient
	tr := client.Transport.(*http.Transport)
	require.Equal(t, reflect.ValueOf(netdial.TCP4DialContext).Pointer(), reflect.ValueOf(tr.DialContext).Pointer())
	require.Equal(t, defaultHTTPClientTimeout, tr.ResponseHeaderTimeout)
	require.Equal(t, defaultHTTPClientTimeout, tr.IdleConnTimeout)
}

func TestTelegramPhotoDownload(t *testing.T) {
	const png = "\x89PNG\r\n\x1a\n"
	for _, tc := range []struct {
		name                string
		status              int
		mime, body, wantErr string
	}{
		{"status", 404, "image/png", png, "404"},
		{"oversize", 200, "image/png", strings.Repeat("x", (10<<20)+1), "exceeds"},
		{"html", 200, "text/html", "<html>login</html>", "content type"},
		{"binary", 200, "application/octet-stream", "<html>error</html>", "content type"},
		{"empty", 200, "image/jpeg", "", "empty"},
		{"sniff", 200, "application/octet-stream", png, ""},
		{"header", 200, "image/png", png, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var uploaded atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					uploaded.Store(true)
					file, _, err := r.FormFile("photo")
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = file.Close() }()
					data, err := io.ReadAll(file)
					if err != nil || string(data) != tc.body {
						t.Errorf("invalid upload: %v", err)
					}
					_, _ = io.WriteString(w, `{"ok":true}`)
					return
				}
				w.Header().Set("Content-Type", tc.mime)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			syncer := NewTelegramSyncer(&fakeIntegrations{}, srv.Client(), srv.URL, srv.URL)
			err := syncer.syncTelegramPhoto(context.Background(), uuid.New(), "-11", "/photo.png")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.False(t, uploaded.Load())
			} else {
				require.NoError(t, err)
				require.True(t, uploaded.Load())
			}
		})
	}
}
