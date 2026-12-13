package tokenclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/f1xgun/onevoice/pkg/mtls"
)

// defaultCacheTTL is how long a fetched token is reused before a fresh lookup.
// It doubles as the revoke backstop: when the NATS revoke fan-out is
// unavailable (broker down, late-joining pod), a deleted integration's token
// can linger in an agent cache for at most this long.
const defaultCacheTTL = 30 * time.Second

const (
	maxTokenRespBytes = 1 << 20
	expiryMargin      = 5 * time.Minute
)

type TokenResponse struct {
	IntegrationID    string                 `json:"integration_id"`
	Platform         string                 `json:"platform"`
	ExternalID       string                 `json:"external_id"`
	AccessToken      string                 `json:"access_token"`
	UserToken        string                 `json:"user_token,omitempty"`
	Metadata         map[string]interface{} `json:"metadata,omitempty"`
	ExpiresAt        *time.Time             `json:"expires_at,omitempty"`
	UserTokenExpires *time.Time             `json:"user_token_expires_at,omitempty"`
}

type cacheEntry struct {
	token     *TokenResponse
	fetchedAt time.Time
}

type Client struct {
	baseURL    string
	httpClient *http.Client
	cacheTTL   time.Duration

	mu              sync.RWMutex
	cache           map[string]cacheEntry
	invalidationGen uint64
}

// New constructs a token client. When mTLS is enabled
// (ONEVOICE_MTLS_ENABLED=true) and the cert/CA env paths cannot be loaded,
// New returns an error — there is no silent downgrade to plain HTTP. When
// mTLS is disabled, the transport is plain (preserves the dev/test path).
// When httpClient is non-nil, mTLS env state is ignored and the caller's
// client is used as-is.
func New(baseURL string, httpClient *http.Client) (*Client, error) {
	if httpClient == nil {
		c, err := defaultHTTPClient()
		if err != nil {
			return nil, err
		}
		httpClient = c
	}
	return &Client{
		baseURL:    baseURL,
		httpClient: httpClient,
		cacheTTL:   defaultCacheTTL,
		cache:      make(map[string]cacheEntry),
	}, nil
}

func defaultHTTPClient() (*http.Client, error) {
	tr := &http.Transport{}
	if mtls.IsEnabled() {
		paths, err := mtls.PathsFromEnv()
		if err != nil {
			return nil, fmt.Errorf("tokenclient: mtls enabled but env misconfigured: %w", err)
		}
		tlsCfg, err := mtls.LoadClientTLSConfig(paths)
		if err != nil {
			return nil, fmt.Errorf("tokenclient: mtls enabled but cert load failed: %w", err)
		}
		tr.TLSClientConfig = tlsCfg
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: tr}, nil
}

func cacheKey(businessID, platform, externalID string) string {
	return businessID + ":" + platform + ":" + externalID
}

// GetToken fetches a decrypted token from the API internal endpoint, caching
// the result by (businessID, platform, externalID). reason records the caller's
// purpose for the server-side decrypt audit row; it is forwarded as a URL query
// param and deliberately does NOT participate in the cache key.
func (c *Client) GetToken(ctx context.Context, businessID, platform, externalID, reason string) (*TokenResponse, error) {
	key := cacheKey(businessID, platform, externalID)

	c.mu.RLock()
	if entry, ok := c.cache[key]; ok {
		if time.Since(entry.fetchedAt) < c.cacheTTL && !tokenExpiringSoon(entry.token) {
			c.mu.RUnlock()
			return cloneToken(entry.token), nil
		}
	}
	genBefore := c.invalidationGen
	c.mu.RUnlock()

	u := fmt.Sprintf("%s/internal/v1/tokens?business_id=%s&platform=%s&external_id=%s&reason=%s",
		c.baseURL,
		url.QueryEscape(businessID),
		url.QueryEscape(platform),
		url.QueryEscape(externalID),
		url.QueryEscape(reason),
	)

	req, err := http.NewRequestWithContext(ctx, "GET", u, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("tokenclient: build request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: request: %w", ErrTransient, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrIntegrationNotFound
	}
	if resp.StatusCode == http.StatusGone {
		return nil, ErrTokenExpired
	}
	if resp.StatusCode >= http.StatusInternalServerError {
		return nil, fmt.Errorf("%w: unexpected status %d", ErrTransient, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tokenclient: unexpected status %d", resp.StatusCode)
	}

	var token TokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTokenRespBytes)).Decode(&token); err != nil {
		return nil, fmt.Errorf("tokenclient: decode response: %w", err)
	}

	c.mu.Lock()
	// A revoke during the request makes this response unsafe to cache.
	if c.invalidationGen == genBefore {
		c.cache[key] = cacheEntry{token: &token, fetchedAt: time.Now()}
	}
	c.mu.Unlock()

	return cloneToken(&token), nil
}

func tokenExpiringSoon(t *TokenResponse) bool {
	return (t.ExpiresAt != nil && time.Until(*t.ExpiresAt) < expiryMargin) ||
		(t.UserToken != "" && t.UserTokenExpires != nil && time.Until(*t.UserTokenExpires) < expiryMargin)
}

func cloneToken(t *TokenResponse) *TokenResponse {
	out := *t
	if t.ExpiresAt != nil {
		expiry := *t.ExpiresAt
		out.ExpiresAt = &expiry
	}
	if t.UserTokenExpires != nil {
		expiry := *t.UserTokenExpires
		out.UserTokenExpires = &expiry
	}
	if t.Metadata != nil {
		out.Metadata = cloneJSON(t.Metadata).(map[string]any)
	}
	return &out
}

// JSON metadata can contain nested maps and arrays, both mutable.
func cloneJSON(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = cloneJSON(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneJSON(item)
		}
		return out
	default:
		return v
	}
}

// Invalidate drops cached tokens for an integration so a subsequent GetToken
// re-fetches from the API. With a non-empty externalID it removes exactly the
// matching entry; with an empty externalID it removes every cached entry for
// the (businessID, platform) pair — the wildcard form used by the revoke
// fan-out, where the externalID of the deleted integration is not carried on
// the wire. It takes the write lock and is safe to call concurrently with
// GetToken.
func (c *Client) Invalidate(businessID, platform, externalID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.invalidationGen++
	if externalID != "" {
		delete(c.cache, cacheKey(businessID, platform, externalID))
		return
	}
	prefix := businessID + ":" + platform + ":"
	for k := range c.cache {
		if strings.HasPrefix(k, prefix) {
			delete(c.cache, k)
		}
	}
}
