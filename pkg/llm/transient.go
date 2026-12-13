package llm

import (
	"errors"
	"net"
	"net/http"
	"strings"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	openai "github.com/sashabaranov/go-openai"
)

// isTransientLLMError reports whether a provider error is a candidate for a
// one-shot retry against a sibling registry entry. Transient classes:
//
//   - net.Error with Timeout()=true or Temporary()=true (in-flight network
//     blip; the next dial may succeed)
//   - typed SDK APIError carrying HTTP 429 (rate limited; a sibling provider
//     has its own bucket)
//   - typed SDK APIError carrying HTTP 5xx (upstream outage; sibling provider
//     is on a different upstream)
//
// 4xx other than 429 means the caller is at fault (bad request, invalid
// model, missing auth) — retrying against a sibling cannot help.
//
// The substring fallback catches errors whose typed shape we don't recognize
// (e.g. raw HTTP transport errors that never get wrapped in an APIError, or
// future SDK versions whose error type names drift). It is intentionally
// conservative: 429 / 502 / 503 / 504 are the only tokens checked because
// they are unambiguous status codes.
func isTransientLLMError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errNilProviderResponse) {
		return true
	}
	var netErr net.Error
	//nolint:staticcheck // SA1019: net.Error.Temporary() still useful for retry classification.
	if errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary()) {
		return true
	}
	var oaErr *openai.APIError
	if errors.As(err, &oaErr) {
		return transientStatus(oaErr.HTTPStatusCode)
	}
	var oaReqErr *openai.RequestError
	if errors.As(err, &oaReqErr) {
		return transientStatus(oaReqErr.HTTPStatusCode)
	}
	var anthErr *anthropic.Error
	if errors.As(err, &anthErr) {
		return transientStatus(anthErr.StatusCode)
	}
	msg := err.Error()
	return strings.Contains(msg, "429") ||
		strings.Contains(msg, "502") ||
		strings.Contains(msg, "503") ||
		strings.Contains(msg, "504")
}

func transientStatus(status int) bool {
	const endServerErrors = 600
	return status == http.StatusTooManyRequests || (status >= http.StatusInternalServerError && status < endServerErrors)
}
