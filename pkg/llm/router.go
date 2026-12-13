package llm

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/f1xgun/onevoice/pkg/metrics"
)

var (
	// ErrNoProvider is returned when no enabled+registered provider serves the model.
	ErrNoProvider = errors.New("no healthy provider available for model")
	// ErrRateLimitExceeded is returned when the per-user/tier rate limit gate rejects the call.
	ErrRateLimitExceeded = errors.New("rate limit exceeded")

	// errNilProviderResponse marks the contract violation where a Provider.Chat
	// returns (nil, nil). Synthesized in Chat so the success path never
	// dereferences a nil response; classified transient so the router falls
	// through to the next candidate instead of surfacing a panic.
	errNilProviderResponse = errors.New("provider returned nil response without error")
)

// tokensPerMillion is the divisor used when converting per-1M-token list prices into per-token cost.
const tokensPerMillion = 1_000_000

// RateLimitChecker is a testable interface for rate limit enforcement.
// businessID == uuid.Nil skips the per-business daily-spend gate; userID ==
// uuid.Nil skips the per-user Redis buckets (system callers) while the
// per-business daily-spend gate still runs on a non-nil businessID.
type RateLimitChecker interface {
	CheckLimit(ctx context.Context, userID, businessID uuid.UUID, tier string, charge TokenCharge) (bool, error)
}

// TokenRecorder is the optional post-response reconcile seam. CheckLimit charges
// the token gates a pre-flight estimate; a checker that also implements this
// interface gets the true usage delta added best-effort after a successful
// response (see *RateLimiter.RecordTokens). The router type-asserts its checker
// to this interface, so checkers that don't implement it (e.g. test fakes)
// simply skip the reconcile.
type TokenRecorder interface {
	RecordTokens(ctx context.Context, userID, businessID uuid.UUID, tier string, deltaTokens int)
}

// Router brackets every LLM call with rate-limit, billing, metrics, and the
// one-shot sibling retry, delegating provider choice to a Selector.
// See docs/pkg/llm.md.
type Router struct {
	registry       *Registry
	selector       Selector
	rateLimiter    RateLimitChecker
	billing        Writer
	billingWG      sync.WaitGroup
	billingBackoff [billingMaxAttempts - 1]time.Duration
	billingMu      sync.Mutex
	billingClosed  bool
	providers      map[string]Provider
	commission     CommissionConfig
}

// RouterOption is a functional option for Router construction.
type RouterOption func(*Router)

// WithRateLimiter sets a concrete *RateLimiter as the rate limit checker.
func WithRateLimiter(rl *RateLimiter) RouterOption {
	return func(r *Router) { r.rateLimiter = rl }
}

// WithRateLimitChecker sets any RateLimitChecker (useful for testing with fakes).
func WithRateLimitChecker(rlc RateLimitChecker) RouterOption {
	return func(r *Router) { r.rateLimiter = rlc }
}

// WithBilling sets the billing writer. Accepts the narrow Writer interface so
// production can pass a Writer-only HTTP adapter (pkg/billingclient).
func WithBilling(w Writer) RouterOption {
	return func(r *Router) { r.billing = w }
}

// WithBillingBackoff sets the delays before the second and third usage writes.
func WithBillingBackoff(first, second time.Duration) RouterOption {
	return func(r *Router) { r.billingBackoff = [billingMaxAttempts - 1]time.Duration{first, second} }
}

// WithProvider registers a Provider implementation by name.
func WithProvider(p Provider) RouterOption {
	return func(r *Router) {
		if p == nil {
			return
		}
		r.providers[p.Name()] = p
	}
}

// WithCommission sets the commission configuration for billing.
func WithCommission(cfg CommissionConfig) RouterOption {
	return func(r *Router) { r.commission = cfg }
}

// WithSelector injects a Selector. Production callers don't need this;
// NewRouter auto-wraps a defaultSelector. Tests use this option to skip
// the registry+entries dance.
func WithSelector(s Selector) RouterOption {
	return func(r *Router) { r.selector = s }
}

// NewRouter creates a Router with the given registry and options.
// If no Selector is injected via WithSelector, a defaultSelector is constructed.
func NewRouter(registry *Registry, opts ...RouterOption) *Router {
	r := &Router{
		registry:       registry,
		billingBackoff: [billingMaxAttempts - 1]time.Duration{billingFirstBackoff, billingSecondBackoff},
		providers:      make(map[string]Provider),
	}
	for _, o := range opts {
		o(r)
	}
	if r.selector == nil {
		r.selector = NewSelector(registry, r.providers)
	}
	return r
}

// tierFromRequest returns the effective tier for rate limiting (defaults to "free").
func tierFromRequest(req ChatRequest) string {
	if req.Tier == "" {
		return "free"
	}
	return req.Tier
}

// checkRateLimit enforces the per-user/tier and per-business gates before any
// provider work. Shared by Chat and ChatStream so they cannot drift.
//
// A call with neither a user nor a business carries no gate identity, so it is
// left ungated. A business-attributed call still reaches CheckLimit even when
// UserID is Nil: system callers (the review drafter, the titler) set UserID=Nil
// with a real BusinessID precisely so the per-business daily-spend gate can
// attribute them. CheckLimit skips the per-user Redis buckets for a Nil user, so
// those system callers never collide on one shared bucket.
func (r *Router) checkRateLimit(ctx context.Context, req ChatRequest) error {
	if r.rateLimiter == nil {
		return nil
	}
	if req.UserID == uuid.Nil && req.BusinessID == uuid.Nil {
		return nil
	}
	allowed, err := r.rateLimiter.CheckLimit(ctx, req.UserID, req.BusinessID, tierFromRequest(req), estimateRequestCharge(req))
	if err != nil {
		return err
	}
	if !allowed {
		return ErrRateLimitExceeded
	}
	return nil
}

// reconcileTokens best-effort tops up the token rate-limit counter with the
// difference between the provider's actual usage and the pre-flight estimate
// charged by checkRateLimit, so the (monthly) budget tracks real consumption.
//
// It is fire-and-forget (mirrors logBilling): the request has already succeeded,
// so the reconcile must NEVER fail or delay it. Skipped entirely when the
// checker has no daily/token state (no TokenRecorder) or there is no user to
// attribute. The delta is clamped at zero — the estimate already charged the
// gate, and an over-estimate must not credit tokens back.
//
// actual sums every consumed token class directly rather than reading the
// shared TotalTokens field: Anthropic sets TotalTokens to InputTokens+
// OutputTokens, which excludes CacheReadTokens/CacheCreationTokens (its
// InputTokens is post-cache), so a cache-heavy turn would under-charge the
// monthly budget gate. The cache fields are zero for providers without a
// cache surface, so the explicit sum is provider-agnostic.
func (r *Router) reconcileTokens(req ChatRequest, resp *ChatResponse) {
	if r.rateLimiter == nil || req.UserID == uuid.Nil {
		return
	}
	recorder, ok := r.rateLimiter.(TokenRecorder)
	if !ok {
		return
	}
	actual := resp.Usage.InputTokens + resp.Usage.OutputTokens +
		resp.Usage.CacheReadTokens + resp.Usage.CacheCreationTokens
	delta := actual - estimateRequestTokens(req)
	if delta <= 0 {
		return
	}
	go recorder.RecordTokens(context.Background(), req.UserID, req.BusinessID, tierFromRequest(req), delta)
}

// retryLabel maps an attempt index to the llm_router_retry_total label value.
// Values past index 1 collapse to "unknown" so a future policy change to N>2
// attempts cannot silently mint new series.
func retryLabel(attempt int) string {
	switch attempt {
	case 0:
		return "first"
	case 1:
		return "second"
	default:
		return "unknown"
	}
}

// maxChatAttempts caps the candidate walk at primary + one sibling.
// Same-entry retry is intentionally skipped — without backoff it amplifies
// provider outages, and the second-most-preferred entry is a stronger
// fallback signal than a same-shot retry.
const maxChatAttempts = 2

// Chat performs a blocking LLM chat request with a one-shot sibling retry on
// transient errors. See docs/pkg/llm.md and docs/llm-router-retry.md.
func (r *Router) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	billable := r.billing != nil && req.BusinessID != uuid.Nil
	if billable {
		// Detached title requests may still be waiting on the provider at shutdown.
		// Enroll before calling it so Close cannot race the first billing write.
		r.billingMu.Lock()
		if r.billingClosed {
			r.billingMu.Unlock()
			return nil, errors.New("router: billing closed")
		}
		r.billingWG.Add(1)
		r.billingMu.Unlock()
		defer r.billingWG.Done()
	}

	if err := r.checkRateLimit(ctx, req); err != nil {
		return nil, err
	}

	candidates := r.selector.Candidates(req.Model, req.Strategy)
	if len(candidates) == 0 {
		return nil, ErrNoProvider
	}

	var lastErr error
	for attempt, cand := range candidates {
		if attempt >= maxChatAttempts {
			break
		}

		start := time.Now()
		resp, callErr := cand.Provider.Chat(ctx, req)
		if callErr == nil && resp == nil {
			callErr = errNilProviderResponse
		}
		providerLatency := time.Duration(0)
		if resp != nil {
			providerLatency = resp.Latency
		}
		r.selector.Record(cand.Entry, Outcome{
			Success: callErr == nil,
			Latency: providerLatency,
			Model:   req.Model,
			Wall:    time.Since(start),
		})

		if callErr == nil {
			metrics.LLMRouterRetry.WithLabelValues("success", retryLabel(attempt)).Inc()
			resp.Provider = cand.Entry.Provider
			if billable {
				usage := resp.Usage
				r.billingWG.Add(1)
				go func() {
					defer r.billingWG.Done()
					r.logBilling(context.Background(), req, cand.Entry, usage)
				}()
			}
			r.reconcileTokens(req, resp)
			return resp, nil
		}

		lastErr = callErr
		if !isTransientLLMError(callErr) {
			metrics.LLMRouterRetry.WithLabelValues("nonretryable", retryLabel(attempt)).Inc()
			return nil, callErr
		}
		if attempt == 0 && len(candidates) >= 2 {
			metrics.LLMRouterRetry.WithLabelValues("retrying", retryLabel(attempt)).Inc()
			continue
		}
		metrics.LLMRouterRetry.WithLabelValues("exhausted", retryLabel(attempt)).Inc()
		return nil, callErr
	}

	return nil, lastErr
}

// ChatStream performs a streaming LLM chat request using the selected provider.
// Intentionally NOT retried — mid-stream errors are not safely idempotent.
// See docs/pkg/llm.md and docs/llm-router-retry.md.
func (r *Router) ChatStream(ctx context.Context, req ChatRequest) (<-chan StreamChunk, error) {
	if err := r.checkRateLimit(ctx, req); err != nil {
		return nil, err
	}

	start := time.Now()
	entry, ch, err := Invoke(r.selector, req.Model, req.Strategy,
		func(p Provider) (<-chan StreamChunk, time.Duration, error) {
			out, callErr := p.ChatStream(ctx, req)
			if callErr != nil {
				return nil, 0, callErr
			}
			return out, 0, nil
		})
	if err != nil || ch == nil {
		return ch, err
	}

	out := make(chan StreamChunk, cap(ch))
	go func() {
		defer close(out)
		var once sync.Once
		for chunk := range ch {
			once.Do(func() {
				metrics.RecordLLMFirstToken(req.Model, entry.Provider, time.Since(start))
			})
			out <- chunk
		}
	}()
	return out, nil
}

// cachePricingMultiplierRead is Anthropic's cache-read rate as a fraction of input rate (0.1×).
const cachePricingMultiplierRead = 0.1

// cachePricingMultiplierCreation is Anthropic's cache-write rate as a fraction of input rate (1.25×).
const cachePricingMultiplierCreation = 1.25

const (
	billingMaxAttempts   = 3
	billingFirstBackoff  = 200 * time.Millisecond
	billingSecondBackoff = 500 * time.Millisecond
	billingPostTimeout   = 5 * time.Second // total budget including backoff
)

// Close stops new billable chats and waits for outstanding billing writes.
// A caller may wait again with a fresh context after a timeout.
func (r *Router) Close(ctx context.Context) error {
	r.billingMu.Lock()
	r.billingClosed = true
	r.billingMu.Unlock()

	done := make(chan struct{})
	go func() {
		r.billingWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// logBilling computes the cache-aware provider cost and forwards a UsageLog
// entry to the configured Writer. See docs/pkg/llm.md.
func (r *Router) logBilling(ctx context.Context, req ChatRequest, entry *ModelProviderEntry, usage TokenUsage) {
	ctx, cancel := context.WithTimeout(ctx, billingPostTimeout)
	defer cancel()

	billableInput := float64(usage.InputTokens) +
		float64(usage.CacheReadTokens)*cachePricingMultiplierRead +
		float64(usage.CacheCreationTokens)*cachePricingMultiplierCreation
	inputCostUSD := billableInput * entry.InputCostPer1MTok / tokensPerMillion
	outputCostUSD := float64(usage.OutputTokens) * entry.OutputCostPer1MTok / tokensPerMillion
	providerCost := inputCostUSD + outputCostUSD

	tier := tierFromRequest(req)
	commission := CalculateCommission(providerCost, r.commission.Mode, tier)

	usageLog := &UsageLog{
		ID:                  uuid.New(),
		BusinessID:          req.BusinessID,
		UserID:              req.UserID,
		ConversationID:      req.ConversationID,
		RequestID:           req.RequestID,
		Model:               req.Model,
		Provider:            entry.Provider,
		InputTokens:         usage.InputTokens,
		OutputTokens:        usage.OutputTokens,
		CacheReadTokens:     usage.CacheReadTokens,
		CacheCreationTokens: usage.CacheCreationTokens,
		ProviderCostUSD:     providerCost,
		CommissionUSD:       commission,
		UserCostUSD:         providerCost + commission,
		UserTier:            tier,
		CreatedAt:           time.Now(),
	}

	var err error
retry:
	for attempt := 0; attempt < billingMaxAttempts; attempt++ {
		err = r.billing.LogUsage(ctx, usageLog)
		if err == nil {
			return
		}
		var permanent interface{ Permanent() bool }
		if attempt == billingMaxAttempts-1 || (errors.As(err, &permanent) && permanent.Permanent()) {
			break
		}
		select {
		case <-ctx.Done():
			break retry
		case <-time.After(r.billingBackoff[attempt]):
		}
	}
	slog.ErrorContext(ctx, "billing: usage write failed",
		"business_id", usageLog.BusinessID, "usage_log_id", usageLog.ID,
		"model", usageLog.Model, "provider", usageLog.Provider, "error", err)
}
