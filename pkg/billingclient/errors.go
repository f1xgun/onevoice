package billingclient

import "errors"

// invalidPayloadError lets the router detect wrapped permanent failures
// without importing the HTTP client.
type invalidPayloadError struct{}

func (*invalidPayloadError) Error() string   { return "billingclient: invalid payload" }
func (*invalidPayloadError) Permanent() bool { return true }

// Sentinel mapping (mirrored in client.go):
//
//   - ErrTransient — network failure (DNS / connection refused / TLS hiccup)
//     OR HTTP 5xx response. Retrying may succeed.
//
//   - ErrInvalidPayload — local validation failure (nil log, missing
//     BusinessID, marshal error) OR HTTP 400 from the API handler. The
//     payload itself is malformed; retrying verbatim will not help.
//
// Unexpected non-2xx, non-4xx, non-5xx responses (e.g. a stray 418) surface
// as a plain error WITHOUT a sentinel — matching tokenclient's
// "TestGetToken_UnexpectedNon5xx_NoSentinel" contract. The counter records
// these under reason="unexpected_status" so operators can spot misconfigured
// reverse proxies in front of the API.
var (
	// ErrTransient — network failure / 5xx response. Caller may safely retry.
	ErrTransient = errors.New("billingclient: transient API failure")
	// ErrInvalidPayload — local validation failure or 400. Caller MUST NOT retry verbatim.
	ErrInvalidPayload = &invalidPayloadError{}
)
