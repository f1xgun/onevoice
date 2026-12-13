// Package agentbase contains cross-cutting helpers shared by every platform
// agent (telegram, vk, yandex_business, google_business). Helpers here exist
// to eliminate copy-paste from each agent's cmd/main.go — they intentionally
// know nothing about the per-agent handler shape.
package agentbase

import (
	"context"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/f1xgun/onevoice/pkg/hitldedupe"
)

const dedupePingTimeout = 2 * time.Second

// NewDedupeClient disables dedupe only for missing or invalid configuration.
// A temporary outage must not bypass the approval gate after startup.
func NewDedupeClient(redisURL string) *hitldedupe.DedupeClient {
	rdb := NewRedisClient(redisURL)
	if rdb == nil {
		return nil
	}
	return hitldedupe.New(rdb)
}

// NewRedisClient opens one pool for optional agent features. The caller owns it.
func NewRedisClient(redisURL string) *redis.Client {
	if redisURL == "" {
		slog.Warn("REDIS_URL empty; Redis unavailable")
		return nil
	}
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		slog.Warn("REDIS_URL parse failed; Redis unavailable")
		return nil
	}
	// Apply the probe and receipt deadlines to socket reads and writes too.
	opts.ContextTimeoutEnabled = true
	rdb := redis.NewClient(opts)
	pingCtx, cancel := context.WithTimeout(context.Background(), dedupePingTimeout)
	defer cancel()
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		slog.Warn("Redis startup ping failed; keeping client for reconnect", "error", err)
		return rdb
	}
	slog.Info("Redis connected", "redis_url", redactConnURL(redisURL))
	return rdb
}
