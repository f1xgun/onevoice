package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"time"

	natslib "github.com/nats-io/nats.go"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/agentbase"
	"github.com/f1xgun/onevoice/pkg/hitldedupe"
	"github.com/f1xgun/onevoice/pkg/tokenclient"
	agentpkg "github.com/f1xgun/onevoice/services/agent-telegram/internal/agent"
	"github.com/f1xgun/onevoice/services/agent-telegram/internal/telegram"
)

// defaultAPIInternalURL is the dev-mode fallback for API_INTERNAL_URL —
// the local API service binding. Production must set the env var.
const defaultAPIInternalURL = "http://localhost:8443"

func main() {
	if err := run(); err != nil {
		slog.Error("fatal error", "error", err)
		os.Exit(1)
	}
}

func run() error {
	apiURL := agentbase.GetEnv("API_INTERNAL_URL", defaultAPIInternalURL)
	tc, err := tokenclient.New(apiURL, nil)
	if err != nil {
		return fmt.Errorf("tokenclient init: %w", err)
	}
	tokens := agentbase.NewTokenResolver(tc)
	rdb := agentbase.NewRedisClient(agentbase.GetEnv("REDIS_URL", "redis://redis:6379"))
	var dedupe *hitldedupe.DedupeClient
	if rdb != nil {
		defer func() { _ = rdb.Close() }()
		dedupe = hitldedupe.New(rdb)
	} else {
		slog.Warn("telegram agent: using volatile comment inbox, HITL dedupe disabled")
	}
	inbox := telegram.NewCommentInbox(rdb)
	dispatcher := agentbase.NewDispatcher(dedupe, agentbase.FuncClassifier(agentpkg.ClassifyTelegramError))

	approvalSecret := os.Getenv("TELEGRAM_APPROVAL_HMAC_SECRET")
	handler := agentpkg.NewHandler(tokens, func(botToken string) (agentpkg.Sender, error) {
		return telegram.New(botToken)
	}, dispatcher, agentpkg.WithApprovalHMACSecret(approvalSecret), agentpkg.WithCommentInbox(inbox))

	return agentbase.Run(agentbase.RunConfig{
		AgentID:    a2a.AgentTelegram,
		Name:       "telegram",
		NATSURL:    agentbase.GetEnv("NATS_URL", natslib.DefaultURL),
		HealthPort: agentbase.GetEnv("HEALTH_PORT", "8081"),
		Exec:       handler.Handle,
		OnNATSConn: func(nc *natslib.Conn) (func(), error) {
			revokeSub, err := agentbase.NewRevokeSubscriber(nc, tc, a2a.AgentTelegram)
			if err != nil {
				return nil, fmt.Errorf("revoke subscriber: %w", err)
			}
			stopPoller := startUpdatePoller(nc, inbox)
			return func() {
				stopPoller()
				_ = revokeSub.Close()
			}, nil
		},
	})
}

// The shared system bot must have exactly one getUpdates consumer.
func startUpdatePoller(nc *natslib.Conn, inbox telegram.CommentInbox) func() {
	botToken := os.Getenv("TELEGRAM_BOT_TOKEN")
	if botToken == "" {
		slog.Warn("telegram agent: TELEGRAM_BOT_TOKEN unset — update poller disabled")
		return func() {}
	}
	bot, err := telegram.New(botToken)
	if err != nil {
		slog.Error("telegram agent: failed to init system bot for update poller — plane disabled", "error", err)
		return func() {}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		pollErr := bot.PollUpdates(ctx, inbox, func(cq telegram.CallbackEvent) error {
			return publishApprovalCallback(bot, nc, cq)
		}, func(ev telegram.StartEvent) error {
			return publishOwnerLink(nc, ev)
		})
		if pollErr != nil && ctx.Err() == nil {
			slog.Error("telegram agent: update poller exited", "error", pollErr)
		}
	}()
	slog.Info("telegram agent: update poller started")
	return func() {
		cancel()
		<-done
	}
}

func publishOwnerLink(nc *natslib.Conn, ev telegram.StartEvent) error {
	payload, err := json.Marshal(a2a.TelegramOwnerLink{
		Token:    ev.Token,
		FromID:   ev.FromID,
		Username: ev.Username,
	})
	if err != nil {
		return err
	}
	return publishEvent(nc, a2a.TelegramOwnerLinkSubject, payload)
}

// publishApprovalCallback acks the callback (so Telegram stops the spinner) and
// publishes it for the api consumer. The ack carries no verdict text — the
// consumer sends the terminal toast after it validates + resolves — so a
// non-owner tap gets a bare ack here and is silently rejected server-side,
// leaking nothing about the batch.
func publishApprovalCallback(bot *telegram.Bot, nc *natslib.Conn, cq telegram.CallbackEvent) error {
	if err := bot.AnswerCallback(cq.QueryID, "", false); err != nil {
		slog.Warn("telegram agent: failed to ack callback_query", "error", err)
	}
	payload, err := json.Marshal(a2a.TelegramApprovalCallback{
		FromID:          cq.FromID,
		Data:            cq.Data,
		CallbackQueryID: cq.QueryID,
		ChatID:          cq.ChatID,
	})
	if err != nil {
		return err
	}
	return publishEvent(nc, a2a.TelegramApprovalCallbackSubject, payload)
}

// Wait for the NATS server to receive the publication before confirming Telegram.
func publishEvent(nc *natslib.Conn, subject string, payload []byte) error {
	if err := nc.Publish(subject, payload); err != nil {
		return err
	}
	const timeout = 5 * time.Second
	return nc.FlushTimeout(timeout)
}
