package wire

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/domain"
)

type refreshTransport func(*http.Request) (*http.Response, error)

func (f refreshTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGoogleRefreshClassification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"transport", 0, "", domain.ErrServiceUnavailable},
		{"read", 200, "", domain.ErrServiceUnavailable},
		{"oversize", 400, strings.Repeat(" ", maxGoogleRefreshRespBytes+1), domain.ErrServiceUnavailable},
		{"quota", 429, `{"error":"invalid_grant"}`, domain.ErrServiceUnavailable},
		{"upstream", 503, "unavailable", domain.ErrServiceUnavailable},
		{"temporary", 400, `{"error":"temporarily_unavailable"}`, domain.ErrServiceUnavailable},
		{"malformed", 401, "not JSON", domain.ErrServiceUnavailable},
		{"rejected", 400, `{"error":"invalid_grant"}`, domain.ErrTokenExpired},
		{"client", 401, `{"error":"invalid_client"}`, domain.ErrTokenExpired},
		{"success", 200, `{"access_token":"fresh"}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: refreshTransport(func(*http.Request) (*http.Response, error) {
				if tc.status == 0 {
					return nil, errors.New("timeout")
				}
				var body io.Reader = strings.NewReader(tc.body)
				if tc.name == "read" {
					body = iotest.ErrReader(io.ErrUnexpectedEOF)
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(body)}, nil
			})}
			access, _, _, err := NewGoogleTokenRefresher("id", "", client).RefreshToken(t.Context(), "refresh")
			require.ErrorIs(t, err, tc.want)
			if tc.want == nil {
				require.Equal(t, "fresh", access)
			}
		})
	}
}
