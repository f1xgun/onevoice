package telegram

import "time"

// Network retry policy for transient TLS/connection errors. api.telegram.org
// drops a non-trivial fraction of TLS handshakes on some networks; retrying
// pre-response failures is safe (no message has been processed yet).
const (
	defaultBotRetryAttempts = 3
	defaultBotRetryDelay    = 500 * time.Millisecond
)

// tokenRedactionMarker substitutes for the bot token in error messages
// to prevent the credential from leaking through Go's net/url default
// Error() output.
const tokenRedactionMarker = "***REDACTED_BOT_TOKEN***" //nolint:gosec // G101: this is the redaction marker substituted FOR the credential, not a credential itself

// Keep the long poll below the HTTP deadline.
const updatePollTimeout = 25

// startCommandPrefix is the exact command token that opens a deep-link session.
// Telegram delivers "?start=<token>" as the message text "/start <token>".
const startCommandPrefix = "/start"
