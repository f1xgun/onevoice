package audit

import (
	"context"
	"encoding/json"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/f1xgun/onevoice/pkg/domain"
)

// Entry is the value passed to Logger.Log. Details is pre-marshaled JSON so
// the typed builders own the marshaling step (no map[string]any).
type Entry struct {
	Action     string
	Resource   string
	BusinessID *uuid.UUID
	UserID     *uuid.UUID
	Details    json.RawMessage
}

// Logger is the public audit-write surface. The Log method is intentionally
// non-blocking and non-error-returning (fire-and-forget): callers do not need
// to handle errors — terminal failures (3 retries exhausted) increment
// audit_log_write_failures_total and log via slog.
//
// LogSync persists the entry inline and returns the INSERT error verbatim.
// It is fail-closed and reserved for callers (e.g. token-decrypt audit) that
// MUST NOT proceed when the forensic row cannot be written.
type Logger interface {
	Log(ctx context.Context, e Entry)
	LogSync(ctx context.Context, e Entry) error
}

// UserResolver returns the email-at-event for a given userID, or "" + error
// if the user cannot be resolved (e.g. deleted post-event). The audit
// logger calls this BEFORE the INSERT so the row survives the user being
// hard-deleted later.
//
// Defined in this package (not domain) to avoid importing the API
// repository layer into pkg/audit. Production wiring (wire/services.go)
// passes a tiny adapter wrapping UserRepository.GetByID.
type UserResolver interface {
	EmailByID(ctx context.Context, userID uuid.UUID) (string, error)
}

// NopUserResolver always returns ("", nil). Used by NewLogger when no
// resolver is configured.
type NopUserResolver struct{}

// EmailByID always returns ("", nil) — the no-op resolver.
func (NopUserResolver) EmailByID(context.Context, uuid.UUID) (string, error) {
	return "", nil
}

// NewLogger returns a Logger that persists to repo asynchronously, with
// bounded retry and a fail-open metric increment.
//
// Uses NopUserResolver; production wiring SHOULD use NewLoggerWithResolver
// to populate user_email_at_event for post-delete audit retention.
func NewLogger(repo domain.AuditLogRepository) Logger {
	return &loggerImpl{repo: repo, resolver: NopUserResolver{}}
}

// NewLoggerWithResolver returns a Logger that additionally populates
// AuditLog.UserEmailAtEvent on every write by calling resolver.EmailByID
// BEFORE the INSERT. Resolver failure NEVER blocks
// the audit row — slog.Warn + empty string fallback.
//
// If resolver is nil, falls back to NopUserResolver (matches NewLogger
// semantics).
func NewLoggerWithResolver(repo domain.AuditLogRepository, resolver UserResolver) Logger {
	if resolver == nil {
		resolver = NopUserResolver{}
	}
	return &loggerImpl{repo: repo, resolver: resolver}
}

type loggerImpl struct {
	mu       sync.Mutex
	writes   sync.WaitGroup
	drained  chan struct{}
	repo     domain.AuditLogRepository
	resolver UserResolver
}

const (
	writeAttempts       = 3
	writeAttemptTimeout = 30 * time.Second
)

// Log spawns a goroutine that persists the entry asynchronously. The
// request context is passed in for slog correlation only; the actual DB
// write uses a detached context.Background-derived ctx so a
// response-time cancellation does not abort the write (Pitfall 1).
func (l *loggerImpl) Log(ctx context.Context, e Entry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.drained != nil {
		l.fail(ctx, e, context.Canceled)
		return
	}
	l.writes.Add(1)
	go func() { defer l.writes.Done(); l.write(ctx, e) }()
}

// Close stops accepting async entries and waits for all attempts, including retries.
func (l *loggerImpl) Close(ctx context.Context) error {
	l.mu.Lock()
	if l.drained == nil {
		l.drained = make(chan struct{})
		go func() { l.writes.Wait(); close(l.drained) }()
	}
	done := l.drained
	l.mu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *loggerImpl) write(reqCtx context.Context, e Entry) {
	spawnCtx, cancel := context.WithTimeout(context.Background(), writeAttemptTimeout)
	defer cancel()

	row := &domain.AuditLog{
		BusinessID: e.BusinessID,
		UserID:     e.UserID,
		Action:     e.Action,
		Resource:   e.Resource,
		Details:    e.Details,
	}

	if e.UserID != nil {
		email, err := l.resolver.EmailByID(spawnCtx, *e.UserID)
		if err != nil {
			slog.WarnContext(reqCtx, "audit: user resolver failed",
				"user_id", e.UserID,
				"action", e.Action,
				"error", err,
			)
		} else {
			row.UserEmailAtEvent = email
		}
	}

	var lastErr error
	for attempt := 0; attempt < writeAttempts; attempt++ {
		if attempt > 0 {
			sleep := time.Duration(1<<(attempt-1))*time.Second + jitter()
			select {
			case <-spawnCtx.Done():
				lastErr = spawnCtx.Err()
				l.fail(reqCtx, e, lastErr)
				return
			case <-time.After(sleep):
			}
		}
		if err := l.repo.Insert(spawnCtx, row); err == nil {
			return
		} else {
			lastErr = err
		}
	}

	l.fail(reqCtx, e, lastErr)
}

// LogSync persists the entry inline and returns the repository Insert error
// verbatim. No goroutine, no retry. A resolver failure is non-blocking
// (slog.Warn + empty email, parity with write); only an Insert failure is
// surfaced to the caller so security paths can fail closed.
func (l *loggerImpl) LogSync(ctx context.Context, e Entry) error {
	row := &domain.AuditLog{
		BusinessID: e.BusinessID,
		UserID:     e.UserID,
		Action:     e.Action,
		Resource:   e.Resource,
		Details:    e.Details,
	}
	if e.UserID != nil {
		email, err := l.resolver.EmailByID(ctx, *e.UserID)
		if err != nil {
			slog.WarnContext(ctx, "audit: user resolver failed during sync write",
				"user_id", e.UserID,
				"action", e.Action,
				"error", err,
			)
		} else {
			row.UserEmailAtEvent = email
		}
	}
	return l.repo.Insert(ctx, row)
}

// fail records a terminal failure: increments the metric + slog. NEVER
// includes e.Details in the slog attrs — Details may contain emails / IPs
func (l *loggerImpl) fail(reqCtx context.Context, e Entry, lastErr error) {
	IncWriteFailure(e.Action)
	slog.ErrorContext(reqCtx, "audit log write failed",
		"action", e.Action,
		"business_id", e.BusinessID,
		"user_id", e.UserID,
		"error", lastErr,
	)
}

// jitter returns [0, 1s) — added to the exponential backoff so concurrent
// retries don't thunder against the DB after a brief outage. Weak random
// is intentional: this is timing jitter, not a security primitive.
func jitter() time.Duration {
	return time.Duration(rand.Int64N(int64(time.Second))) //nolint:gosec // weak random is intentional for backoff jitter (parity with services/agent-yandex-business humanDelay)
}

// Nop returns a Logger that discards every entry. Intended for unit tests
// that exercise handlers / services through the audit-injection seam without
// asserting on audit emission. Production wiring MUST use NewLogger(repo).
func Nop() Logger { return nopLogger{} }

type nopLogger struct{}

func (nopLogger) Log(context.Context, Entry) {}

func (nopLogger) LogSync(context.Context, Entry) error { return nil }
