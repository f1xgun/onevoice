// Package main is the orchestrator entry point. Wiring lives in
// internal/wire/; this file only owns process lifecycle: signal handling,
// chi-router middleware chain, http.Server start, graceful drain. The
// budget caps this file at 200 LOC — anything longer than the
// run/runServers pair below belongs in wire/.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"

	"github.com/f1xgun/onevoice/pkg/billingclient"
	"github.com/f1xgun/onevoice/pkg/health"
	"github.com/f1xgun/onevoice/pkg/i18n"
	"github.com/f1xgun/onevoice/pkg/llm"
	"github.com/f1xgun/onevoice/pkg/logger"
	"github.com/f1xgun/onevoice/pkg/metrics"
	"github.com/f1xgun/onevoice/pkg/mtls"
	"github.com/f1xgun/onevoice/services/orchestrator/internal/config"
	"github.com/f1xgun/onevoice/services/orchestrator/internal/httpauth"
	"github.com/f1xgun/onevoice/services/orchestrator/internal/orchestrator"
	"github.com/f1xgun/onevoice/services/orchestrator/internal/streamlimit"
	"github.com/f1xgun/onevoice/services/orchestrator/internal/wire"
)

const (
	billingDrainTimeout  = 5 * time.Second
	mongoShutdownTimeout = 5 * time.Second
	httpReadTimeout      = 15 * time.Second
	redisPingTimeout     = 3 * time.Second
)

// errDegradedRateLimiter is the readiness-check error surfaced on /health/ready
// when the orchestrator boots without the LLM cost guard (no REDIS_URL). It
// marks the service degraded so an operator probe and dashboards can see that
// daily-spend / per-business caps are not enforced.
var errDegradedRateLimiter = errors.New("rate limiter disabled: REDIS_URL unset — LLM cost guards inactive")

// newRedisClient builds a *redis.Client from a connection string and verifies
// connectivity with a short Ping. Returns an error on dial / auth failure so
// the orchestrator fails to boot rather than handing the rate limiter a
// half-broken client.
func newRedisClient(ctx context.Context, url string) (*redis.Client, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse REDIS_URL: %w", err)
	}
	rdb := redis.NewClient(opts)
	pingCtx, cancel := context.WithTimeout(ctx, redisPingTimeout)
	defer cancel()
	if perr := rdb.Ping(pingCtx).Err(); perr != nil {
		return nil, fmt.Errorf("redis ping: %w", perr)
	}
	return rdb, nil
}

func main() {
	log := logger.New("orchestrator")
	slog.SetDefault(log)

	cfg, err := config.Load()
	if err != nil {
		log.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	if err := run(log, cfg); err != nil {
		log.Error("application error", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, cfg *config.Config) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	log.Info("mtls", "enabled", mtls.IsEnabled())

	if err := cfg.RequireInternalSecret(); err != nil {
		return err
	}
	log.Info("internal inbound auth", "shared_secret", cfg.InternalSecret != "")

	billingHTTP, err := billingclient.New(cfg.APIInternalURL, nil)
	if err != nil {
		return fmt.Errorf("billingclient init: %w", err)
	}
	log.Info("billing client wired", "url", cfg.APIInternalURL)

	rlDecision, err := cfg.RateLimiterGate()
	if err != nil {
		return err
	}

	routerOpts := []llm.RouterOption{llm.WithBilling(billingHTTP)}
	if rlDecision.Enabled {
		rdb, redisErr := newRedisClient(ctx, cfg.RedisURL)
		if redisErr != nil {
			return fmt.Errorf("redis: %w", redisErr)
		}
		rl, rlErr := wire.BuildRateLimiter(cfg, log, rdb, billingHTTP)
		if rlErr != nil {
			return fmt.Errorf("rate limiter: %w", rlErr)
		}
		routerOpts = append(routerOpts, llm.WithRateLimiter(rl))
		log.Info("rate limiter wired",
			"policy", cfg.RedisDownPolicy,
			"free_tier_daily_spend_usd", cfg.FreeTierDailySpendUSD,
		)
	} else {
		log.Warn("rate limiter disabled: REDIS_URL is unset — LLM cost guards inactive, third-party spend is unbounded")
	}
	metrics.SetRateLimiterEnabled(rlDecision.Enabled)

	router, err := wire.LLMRouter(cfg, log, routerOpts...)
	if err != nil {
		return err
	}

	mongoDB, pendingRepo, err := wire.Mongo(ctx, log, cfg)
	if err != nil {
		return err
	}
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), mongoShutdownTimeout)
		defer shutCancel()
		_ = mongoDB.Client().Disconnect(shutCtx)
	}()

	registry, nc, err := wire.Tools(ctx, log, cfg, billingHTTP, mongoDB)
	if err != nil {
		return err
	}
	defer func() {
		if nc != nil {
			_ = nc.Drain()
		}
	}()

	hc := health.New(health.WithCheckTimeout(cfg.HealthCheckTimeout))
	health.RegisterDefaultChecks(hc, nil, mongoDB.Client(), nil, nc)
	if rlDecision.Degraded {
		hc.AddCheck("rate_limiter", func(context.Context) error {
			return errDegradedRateLimiter
		})
	}

	orch := orchestrator.NewWithHITL(router, registry, pendingRepo, orchestrator.Options{
		MaxIterations:         cfg.MaxIterations,
		ToolExecTimeout:       cfg.ToolExecTimeout,
		ConversationInputCap:  cfg.ConversationInputCap,
		ConversationOutputCap: cfg.ConversationOutputCap,
		RedactOutboundPDn:     !cfg.AllowTransborderLLM,
	})
	handlers := wire.Handlers(orch, registry, router, cfg)

	defer func() {
		drainCtx, cancelDrain := context.WithTimeout(context.Background(), billingDrainTimeout)
		defer cancelDrain()
		if err := router.Close(drainCtx); err != nil {
			log.Warn("billing drain timed out", "error", err)
		}
	}()
	return runServers(ctx, log, cfg, handlers, hc)
}

// recoverer replaces chi's Recoverer so a panicking handler is both alertable
// (app_errors_total{service="orchestrator"}) and logged with the request's
// correlation_id via slog.ErrorContext. It responds 500 with the same JSON
// error envelope the orchestrator handlers already emit. http.ErrAbortHandler
// is re-raised so the stdlib server's abort semantics are preserved.
func recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(rec)
				}
				metrics.IncAppError(metrics.ServiceOrchestrator)
				slog.ErrorContext(r.Context(), "recovered from panic",
					slog.Any("panic", rec),
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
					slog.String("stack", string(debug.Stack())),
				)
				http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// runServers builds the chi router (middleware + routes), starts the
// http.Server in a goroutine, and waits for either a fatal listen error or
// signal-driven shutdown. Mirrors the historical lifecycle block at
// services/orchestrator/cmd/main.go:157-225 — same middleware order, same
// route paths, same drain timeout. Process-lifecycle code lives here, not
// in wire/.
func runServers(ctx context.Context, log *slog.Logger, cfg *config.Config, h *wire.HandlerSet, hc *health.Checker) error {
	r := chi.NewRouter()
	r.Use(chimiddleware.RequestID)
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			rctx := req.Context()
			if corrID := req.Header.Get("X-Correlation-ID"); corrID != "" {
				rctx = logger.WithCorrelationID(rctx, corrID)
			}
			next.ServeHTTP(w, req.WithContext(rctx))
		})
	})
	r.Use(i18n.LocaleMiddleware)
	r.Use(chimiddleware.Logger)
	r.Use(recoverer)
	r.Use(metrics.HTTPMiddleware)

	// A single limiter instance shared by both stream routes caps total
	// concurrent SSE streams this process serves (the api caps per-user; this is
	// the aggregate backstop). The internal tool/draft routes are not streams
	// and are intentionally left uncapped.
	//
	// Every route below trusts request-body identity/tier, so all of them sit
	// behind the shared-secret guard; health and metrics stay outside it so
	// operator/liveness probes never need the secret.
	streamLimit := streamlimit.Middleware(cfg.MaxConcurrentStreams)
	r.Group(func(pr chi.Router) {
		pr.Use(httpauth.InternalSecret(cfg.InternalSecret))
		pr.With(streamLimit).Post("/chat/{conversationID}", h.Chat.Chat)
		pr.With(streamLimit).Post("/chat/{conversationID}/resume", h.Resume.Resume)
		pr.Get("/internal/tools/names", h.Tools.Names)
		pr.Get("/internal/tools", h.ToolsAll.ServeHTTP)
		pr.Post("/internal/draft-reply", h.DraftReply.ServeHTTP)
	})
	r.Handle("/metrics", promhttp.Handler())
	r.Get("/health/live", hc.LiveHandler())
	r.Get("/health/ready", hc.ReadyHandler())
	r.Get("/health", hc.LiveHandler())

	addr := ":" + cfg.Port
	srv := &http.Server{
		Addr:         addr,
		Handler:      r,
		ReadTimeout:  httpReadTimeout,
		WriteTimeout: 0,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("orchestrator listening", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down orchestrator")
	case err := <-errCh:
		return fmt.Errorf("server error: %w", err)
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer shutCancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		log.Error("http shutdown error", "error", err)
	}
	log.Info("orchestrator stopped")
	return nil
}
