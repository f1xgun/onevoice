package wire

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/services/api/internal/service"
)

const maxGoogleRefreshRespBytes = 64 << 10

// googleTokenEndpoint is the Google OAuth2 token-exchange endpoint URL.
// Duplicated locally because the equivalent const in handler/oauth.go lives
// in a different package and we don't want to widen handler's API surface
// just for this one wire helper.
const googleTokenEndpoint = "https://oauth2.googleapis.com/token" //nolint:gosec // G101: token endpoint URL, not a credential

// googleTokenRefresher implements service.TokenRefresher for Google OAuth2.
type googleTokenRefresher struct {
	clientID     string
	clientSecret string
	httpClient   *http.Client
}

// NewGoogleTokenRefresher constructs a service.TokenRefresher backed by the
// Google OAuth2 token endpoint. clientID and clientSecret are mandatory —
// callers should gate construction on cfg.GoogleClientID/Secret being set.
// httpClient may be nil; defaults to http.DefaultClient.
func NewGoogleTokenRefresher(clientID, clientSecret string, httpClient *http.Client) service.TokenRefresher {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &googleTokenRefresher{
		clientID:     clientID,
		clientSecret: clientSecret,
		httpClient:   httpClient,
	}
}

func (r *googleTokenRefresher) RefreshToken(ctx context.Context, refreshToken string) (accessToken, newRefreshToken string, expiresIn int64, err error) {
	form := url.Values{
		"client_id":     {r.clientID},
		"client_secret": {r.clientSecret},
		"refresh_token": {refreshToken},
		"grant_type":    {"refresh_token"},
	}
	req, err := http.NewRequestWithContext(ctx, "POST", googleTokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", 0, fmt.Errorf("build refresh request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return "", "", 0, fmt.Errorf("refresh request: %w: %w", domain.ErrServiceUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGoogleRefreshRespBytes+1))
	if err != nil {
		return "", "", 0, fmt.Errorf("read refresh response: %w: %w", domain.ErrServiceUnavailable, err)
	}
	if len(body) > maxGoogleRefreshRespBytes {
		return "", "", 0, fmt.Errorf("oversized refresh response: %w", domain.ErrServiceUnavailable)
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
		return "", "", 0, fmt.Errorf("refresh HTTP %d: %w", resp.StatusCode, domain.ErrServiceUnavailable)
	}
	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Error        string `json:"error"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", "", 0, fmt.Errorf("parse refresh response: %w: %w", domain.ErrServiceUnavailable, err)
	}
	if tokenResp.Error != "" || resp.StatusCode != http.StatusOK || tokenResp.AccessToken == "" {
		cause := domain.ErrServiceUnavailable
		switch tokenResp.Error {
		case "", "temporarily_unavailable", "server_error", "rate_limit_exceeded", "slow_down":
		case "invalid_grant", "unauthorized_client", "invalid_client":
			cause = domain.ErrTokenExpired
		default:
			if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
				cause = domain.ErrTokenExpired
			}
		}
		return "", "", 0, fmt.Errorf("google refresh HTTP %d: %w", resp.StatusCode, cause)
	}
	return tokenResp.AccessToken, tokenResp.RefreshToken, tokenResp.ExpiresIn, nil
}
