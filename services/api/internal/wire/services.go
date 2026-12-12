// Package wire constructs the API service's dependency graph at startup.
//
// See docs/api/wire-services.md for the services DI graph + construction
// order, and docs/api/wire-handlers.md for the handlers DI graph.
package wire

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	natslib "github.com/nats-io/nats.go"
	goredis "github.com/redis/go-redis/v9"

	"github.com/google/uuid"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/audit"
	"github.com/f1xgun/onevoice/pkg/authz"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/legalconfig"
	"github.com/f1xgun/onevoice/pkg/llm"
	"github.com/f1xgun/onevoice/pkg/lockout"
	"github.com/f1xgun/onevoice/pkg/metrics"
	"github.com/f1xgun/onevoice/pkg/orchestratorclient"
	"github.com/f1xgun/onevoice/services/api/internal/config"
	"github.com/f1xgun/onevoice/services/api/internal/middleware"
	"github.com/f1xgun/onevoice/services/api/internal/platform"
	"github.com/f1xgun/onevoice/services/api/internal/repository"
	"github.com/f1xgun/onevoice/services/api/internal/service"
	"github.com/f1xgun/onevoice/services/api/internal/service/connhealth"
	"github.com/f1xgun/onevoice/services/api/internal/service/creditgrant"
	"github.com/f1xgun/onevoice/services/api/internal/service/planresolver"
	"github.com/f1xgun/onevoice/services/api/internal/service/presencehealth"
	"github.com/f1xgun/onevoice/services/api/internal/service/productmetrics"
	"github.com/f1xgun/onevoice/services/api/internal/storage"
	"github.com/f1xgun/onevoice/services/api/internal/taskhub"
)

const (
	verificationQueueSize = 64
	platformSyncQueueSize = 32
)

// Services aggregates every business-logic service the API consumes.
type Services struct {
	postSchedulerCancel context.CancelFunc
	User                service.UserService
	Business            service.BusinessService
	Integration         service.IntegrationService
	OAuth               *service.OAuthService
	Post                service.PostService
	ContentTemplate     *service.ContentTemplateService
	Review              service.ReviewService
	AgentTask           service.AgentTaskService
	TaskVerification    *service.TaskVerification
	Project             *service.ProjectService
	Conversation        *service.ConversationService
	HITL                *service.HITLService
	Titler              *service.Titler // may be nil — graceful disable

	// TelegramApproval consumes inline-button HITL approval callbacks published
	// by the Telegram agent and resolves them server-side. Constructed in
	// wire.Handlers (needs the shared chat-turn Turn as resumer); nil when the
	// HMAC secret is unset (plane disabled fail-closed).
	TelegramApproval *service.TelegramApprovalConsumer

	// TelegramOwnerLink mints the /start deep-link that binds a business's
	// VERIFIED Telegram owner user id, replacing the previous user-supplied id.
	// nil (Enabled() false) when TELEGRAM_BOT_USERNAME is unset — the mint
	// endpoint then returns 404 and no bind path exists.
	TelegramOwnerLink *service.TelegramOwnerLinkService

	// TelegramOwnerLinkConsumer consumes the /start handshake plane and binds
	// the authentic message.from.id as the verified owner. nil when the
	// handshake is disabled (no bot username).
	TelegramOwnerLinkConsumer *service.TelegramOwnerLinkConsumer
	Searcher                  *service.Searcher
	ToolsCache                *service.ToolsRegistryCache
	PlatformSync              platform.BusinessSyncer
	PlatformSyncRunner        *platform.SyncRunner
	ReviewSyncer              *service.ReviewSyncer
	ProductMetrics            *productmetrics.Collector
	Reconciler                *service.ReconciliationService
	TaskHub                   *taskhub.Hub
	ObjectStorage             *storage.MinioClient

	// OrchClient is the shared orchestrator HTTP client (chat / resume /
	// internal tool registry). Timeout=0 — per-call ctx bounds the budget so
	// SSE streams are not killed mid-flight.
	OrchClient *orchestratorclient.Client

	// AgentTaskPublisher is exposed so OAuthHandler can WithAgentTaskPublisher
	// when NATS is available. nil when NATS is unreachable.
	AgentTaskPublisher *platform.NATSTaskPublisher

	// AuthzCache backs RequireBusinessAccess. Non-nil — middleware panics on
	// nil cache at request time.
	AuthzCache *authz.Cache

	// AuditLogger is the fire-and-forget async audit writer.
	AuditLogger audit.Logger

	// PasswordReset is injected into AuthHandler via SetPasswordResetService.
	PasswordReset *service.PasswordResetService

	// EmailVerification is injected into AuthHandler via
	// SetEmailVerificationService AND into UserService.Register via
	// IssueAndEnqueueTx — token + outbox must commit in the same tx as the
	// user row + user_consents INSERT.
	EmailVerification *service.EmailVerificationService

	// AccountDeletion is wired into UserDeletionHandler + into cmd/main.go's
	// runHardDeleteSweeper / runDeletionWarningSweeper goroutines.
	AccountDeletion *service.AccountDeletionService

	// BusinessDeletion is wired into BusinessDeletionHandler + into
	// cmd/main.go's runBusinessHardDeleteSweeper goroutine.
	BusinessDeletion *service.BusinessDeletionService

	// Consent is wired into ConsentsHandler + into UserService.Register via
	// SetRegisterConsentService so the 3-row UPSERT runs in the same tx as
	// the user row.
	Consent *service.ConsentService

	// Telemetry persists frontend product-analytics events.
	Telemetry *service.TelemetryService

	// Feedback persists in-app user feedback + founder notification.
	Feedback *service.FeedbackService

	// ChannelRequest records demand for not-yet-supported channels (fake-door).
	ChannelRequest *service.ChannelRequestService

	// Landing records public marketing-landing capture: closed-beta waitlist
	// signups and fake-door channel votes.
	Landing *service.LandingService

	// PlanResolver resolves the per-business billing plan + rate-limit tier
	// (v1.6). Fail-safe: DB error / no subscription → Free. Injected into the
	// chat turn (tier forwarding) and the billing summary service.
	PlanResolver *planresolver.Resolver

	// CreditGrant grants each active business its plan's monthly credit
	// allowance, idempotently per (business, period). Started as a background
	// worker (StartCreditGrant) — the write side that makes the billing summary's
	// credit block meaningful (without it every business reads a 0 balance).
	CreditGrant *creditgrant.Service

	// OwnerBrief composes and dispatches the weekly proactive owner-brief DM.
	// Started as a background worker (StartOwnerBrief). nil when NATS is
	// unavailable (Mongo-only mode), which leaves the worker a no-op.
	OwnerBrief *service.OwnerBriefService

	// PresenceHealth composes the read-only composite presence-health score for
	// one business (backs the GET /businesses/{id}/presence-health handler).
	PresenceHealth *service.PresenceHealthService

	// PresenceHealthSnapshot stamps the weekly presence-health snapshot across
	// the active-business fleet. Started as a background worker
	// (StartPresenceHealthSnapshot).
	PresenceHealthSnapshot *presencehealth.Service
	WeeklyValueRecap       *service.WeeklyValueRecapService

	// ConnectionHealth re-probes active Yandex sessions and DMs the owner on a
	// fresh break. Started as a background worker (StartConnectionHealth).
	// Constructed in wire.Handlers (needs the connect-package probe); nil when
	// NATS is unavailable (Mongo-only mode), which leaves the worker a no-op.
	ConnectionHealth *connhealth.Worker

	// Lockout is non-nil whenever h.Redis is non-nil (Redis is the storage
	// layer). SmartCaptcha is always non-nil — Noop impl when
	// SMARTCAPTCHA_SECRET_KEY is empty so the handler has a stable
	// dependency to inject.
	Lockout      *lockout.Lockout
	SmartCaptcha service.SmartCaptchaVerifier

	// reviewSyncerCancel stops the background ticker. nil when ReviewSyncer
	// is nil.
	reviewSyncerCancel context.CancelFunc

	// productMetricsCancel stops the product-metrics gauge collector loop. nil
	// when ProductMetrics is nil.
	productMetricsCancel context.CancelFunc

	// reconcilerCancel stops the proactive-sync reconciler loop. nil when the
	// reconciler is not started (SYNC_RECONCILE_ENABLED=false).
	reconcilerCancel context.CancelFunc

	// creditGrantCancel stops the monthly credit-grant loop. nil when the grant
	// worker is not started (CREDIT_GRANT_ENABLED=false).
	creditGrantCancel context.CancelFunc

	// ownerBriefCancel stops the weekly owner-brief loop. nil when the worker is
	// not started (OWNER_BRIEF_ENABLED=false or OwnerBrief nil).
	ownerBriefCancel context.CancelFunc

	// presenceHealthSnapshotCancel stops the weekly presence-health snapshot loop.
	// nil when the worker is not started (PRESENCE_HEALTH_SNAPSHOT_ENABLED=false).
	presenceHealthSnapshotCancel context.CancelFunc
	weeklyValueRecapCancel       context.CancelFunc

	// connectionHealthCancel stops the connection-health loop. nil when the
	// worker is not started (CONNECTION_HEALTH_ENABLED=false or ConnectionHealth
	// nil).
	connectionHealthCancel context.CancelFunc

	// telegramApprovalUnsub releases the inbound approval-callback subscription.
	// nil when the plane is not started (no NATS or no HMAC secret).
	telegramApprovalUnsub func()

	// telegramOwnerLinkUnsub releases the inbound /start handshake subscription.
	// nil when the plane is not started (no NATS or no bot username).
	telegramOwnerLinkUnsub func()
}

// Close stops background goroutines (review syncer ticker). Safe to call
// multiple times. NATS connection lifecycle stays with DBHandles.
func (s *Services) Close() {
	if s == nil {
		return
	}
	if s.postSchedulerCancel != nil {
		s.postSchedulerCancel()
	}
	if s.reviewSyncerCancel != nil {
		s.reviewSyncerCancel()
	}
	if s.productMetricsCancel != nil {
		s.productMetricsCancel()
	}
	if s.reconcilerCancel != nil {
		s.reconcilerCancel()
	}
	if s.creditGrantCancel != nil {
		s.creditGrantCancel()
	}
	if s.ownerBriefCancel != nil {
		s.ownerBriefCancel()
	}
	if s.presenceHealthSnapshotCancel != nil {
		s.presenceHealthSnapshotCancel()
	}
	if s.weeklyValueRecapCancel != nil {
		s.weeklyValueRecapCancel()
	}
	if s.connectionHealthCancel != nil {
		s.connectionHealthCancel()
	}
	if s.telegramApprovalUnsub != nil {
		s.telegramApprovalUnsub()
	}
	if s.telegramOwnerLinkUnsub != nil {
		s.telegramOwnerLinkUnsub()
	}
}

// StartTelegramApproval subscribes the inbound approval-callback consumer on nc.
// Idempotent no-op when the consumer is nil (plane disabled) or nc is nil (no
// NATS). Subscribe itself refuses to attach when the HMAC secret is unset, so an
// unconfigured deployment never opens an unvalidated approval path. The
// subscription is released on Services.Close.
func (s *Services) StartTelegramApproval(log *slog.Logger, nc *natslib.Conn) {
	if s == nil || s.TelegramApproval == nil || nc == nil {
		return
	}
	unsub, err := s.TelegramApproval.Subscribe(nc)
	if err != nil {
		log.Warn("telegram approval plane not started", "error", err)
		return
	}
	s.telegramApprovalUnsub = unsub
	log.Info("telegram approval callback consumer started", "subject", a2a.TelegramApprovalCallbackSubject)
}

// StartTelegramOwnerLink subscribes the inbound /start owner-link handshake
// consumer on nc. Idempotent no-op when the consumer is nil (handshake disabled)
// or nc is nil (no NATS). Subscribe itself refuses to attach when the bot
// username is unset, so an unconfigured deployment never opens a bind path. The
// subscription is released on Services.Close.
func (s *Services) StartTelegramOwnerLink(log *slog.Logger, nc *natslib.Conn) {
	if s == nil || s.TelegramOwnerLinkConsumer == nil || nc == nil {
		return
	}
	unsub, err := s.TelegramOwnerLinkConsumer.Subscribe(nc)
	if err != nil {
		log.Warn("telegram owner-link plane not started", "error", err)
		return
	}
	s.telegramOwnerLinkUnsub = unsub
	log.Info("telegram owner-link handshake consumer started", "subject", a2a.TelegramOwnerLinkSubject)
}

// StartReviewSyncer starts the background review-syncer ticker. Idempotent
// no-op when the syncer is nil. The ticker stops when either the parent ctx
// cancels or Services.Close is called.
//
// The goroutine is registered on wg (wg.Add before the spawn, wg.Done on
// return) so the shutdown sequence joins an in-flight sync pass before the
// database pools close — without enrollment the syncer would race against
// mongoClient.Disconnect / NATS.Close / PG.Close and write to a closed pool.
func (s *Services) StartReviewSyncer(ctx context.Context, wg *sync.WaitGroup, log *slog.Logger, intervalMinutes int) {
	if s == nil || s.ReviewSyncer == nil {
		return
	}
	syncCtx, syncCancel := context.WithCancel(ctx)
	s.reviewSyncerCancel = syncCancel
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.ReviewSyncer.Start(syncCtx)
	}()
	log.Info("review syncer started", "interval_minutes", intervalMinutes)
}

// productMetricsInterval is how often the product-metrics gauges (North-Star +
// activation funnel) are recomputed. A gauge refresh, not an event path, so a
// coarse interval is fine; hardcoded to keep config surface minimal (promote to
// an env var if tuning is needed).
const productMetricsInterval = 15 * time.Minute

// StartProductMetrics starts the product-metrics gauge collector loop. No-op when
// the collector is nil (no PG or Mongo handle). Enrolled on wg and canceled by
// Close, exactly like StartReviewSyncer, so shutdown never writes to a closed
// handle.
func (s *Services) StartProductMetrics(ctx context.Context, wg *sync.WaitGroup, log *slog.Logger) {
	if s == nil || s.ProductMetrics == nil {
		return
	}
	collectCtx, collectCancel := context.WithCancel(ctx)
	s.productMetricsCancel = collectCancel
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.ProductMetrics.Start(collectCtx)
	}()
	log.Info("product metrics collector started", "interval", productMetricsInterval.String())
}

// StartReconciler starts the proactive platform-sync reconciler loop. It is a
// no-op when the reconciler is nil OR enabled is false — the reconciler SHIPS
// DARK, so the default deploy carries zero extra polling load while the
// sync_state table and the drift/verify endpoints still exist.
//
// The goroutine is enrolled on wg (wg.Add before the spawn, wg.Done on return)
// so shutdown joins an in-flight reconcile pass before the database pools close,
// exactly like StartReviewSyncer. The loop stops when the parent ctx cancels or
// Services.Close is called.
func (s *Services) StartReconciler(ctx context.Context, wg *sync.WaitGroup, log *slog.Logger, enabled bool, pollInterval time.Duration) {
	if s == nil || s.Reconciler == nil {
		return
	}
	if !enabled {
		log.Info("sync reconciler disabled (SYNC_RECONCILE_ENABLED=false)")
		return
	}
	metrics.MarkSweeperSuccess(metrics.SweeperSyncReconcile)
	syncCtx, syncCancel := context.WithCancel(ctx)
	s.reconcilerCancel = syncCancel
	wg.Add(1)
	go func() {
		defer wg.Done()
		runReconcileLoop(syncCtx, log, s.Reconciler.Reconcile, pollInterval)
	}()
	log.Info("sync reconciler started", "poll_interval", pollInterval.String())
}

// runReconcileLoop drives the reconciler: one pass per tick, each observed via
// the sweeper_* metrics (so a wedged reconcile is alertable via
// sweeper_last_success_timestamp) — the same heartbeat idiom as the compliance
// sweepers in cmd/main.go. Per-pass errors are logged + metric'd but never abort
// the loop. Bound to ctx so SIGTERM / Close cancels the ticker cleanly.
func runReconcileLoop(ctx context.Context, log *slog.Logger, fn func(context.Context) (int, error), interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := fn(ctx)
			if err != nil {
				metrics.IncSweeperRun(metrics.SweeperSyncReconcile, metrics.SweeperResultError)
				log.WarnContext(ctx, "sync reconcile pass failed", "err", err)
				continue
			}
			metrics.IncSweeperRun(metrics.SweeperSyncReconcile, metrics.SweeperResultOK)
			metrics.MarkSweeperSuccess(metrics.SweeperSyncReconcile)
			if n > 0 {
				metrics.AddSweeperItems(metrics.SweeperSyncReconcile, n)
				log.InfoContext(ctx, "sync reconcile: channels drifting", "count", n)
			}
		}
	}
}

// BuildServices constructs the business-logic layer. See
// docs/api/wire-services.md for the ordering invariants.
//
// Named BuildServices (not Services) because Go forbids a type and a
// function with identical identifiers in one package — Services is the
// returned aggregate type.
func BuildServices(ctx context.Context, log *slog.Logger, cfg *config.Config, repos *Repos, h *DBHandles) (*Services, error) {
	orchHTTP := orchestratorclient.WithInternalSecret(&http.Client{Timeout: 0}, cfg.OrchestratorInternalSecret)
	orchClient := orchestratorclient.New(cfg.OrchestratorURL, orchHTTP)

	s := &Services{
		TaskHub:     taskhub.New(),
		OrchClient:  orchClient,
		AuditLogger: audit.NewLoggerWithResolver(repos.AuditLog, userResolverAdapter{repo: repos.User}),
	}

	s.PlanResolver = planresolver.New(
		planresolver.NewRepoStore(repos.Subscription, repos.PlanDefinition),
		planresolver.DefaultTTL,
	)

	s.CreditGrant = creditgrant.New(repos.CreditGrant, repos.CreditGrant, s.PlanResolver, s.PlanResolver, log)

	titlerModel := cfg.TitlerModel
	llmRouter, err := buildTitlerRouter(cfg, log, h.Redis, repos.Billing)
	if err != nil {
		return nil, err
	}
	if llmRouter != nil {
		s.Titler = service.NewTitler(llmRouter, repos.Conversation, titlerModel)
		log.Info("auto-titler: service constructed", "model", titlerModel)
	}

	s.Searcher = service.NewSearcher(repos.Conversation, repos.Message)
	s.Searcher.MarkIndexesReady()

	userService, err := service.NewUserService(repos.User, h.Redis, cfg.JWTSecret)
	if err != nil {
		return nil, fmt.Errorf("wire: create user service: %w", err)
	}
	s.User = userService
	s.Business = service.NewBusinessService(repos.Business, repos.BusinessMembership, repos.Role, h.PG, s.AuditLogger, repository.NewActionActivationRepository(h.Mongo))

	s.AuthzCache = authz.NewCache(repos.MembershipLoader)

	var refresher service.TokenRefresher
	if cfg.GoogleClientID != "" && cfg.GoogleClientSecret != "" {
		refresher = NewGoogleTokenRefresher(
			cfg.GoogleClientID,
			cfg.GoogleClientSecret,
			&http.Client{Timeout: cfg.OrchestratorFetchTimeout},
		)
	}
	s.Integration = service.NewIntegrationService(repos.Integration, h.Envelope, h.PG, refresher, s.AuditLogger)
	s.Integration = service.WithActorGate(s.Integration, repos.User)
	s.Integration = service.WithMembershipGate(s.Integration, s.AuthzCache)
	s.Integration = service.WithBusinessGate(s.Integration, repos.Business)
	if h.NATS != nil {
		s.Integration = service.WithNATSPublisher(s.Integration, h.NATS)
	}
	s.OAuth = service.NewOAuthService(h.Redis)
	s.Post = service.WithPostApproval(service.WithPostScheduling(service.NewPostService(repos.Post, s.Business), repos.Integration), h.PendingToolCallRepo, repos.Conversation)
	if h.NATS != nil {
		s.Post = service.WithPostDispatcher(s.Post, h.NATS)
	}
	s.ContentTemplate = service.NewContentTemplateService(repos.ContentTemplate, repos.Post, repos.Review)
	s.Project = service.NewProjectService(repos.Project, s.AuditLogger)

	conversationService, err := service.NewConversationService(repos.Conversation, repos.Message, repos.Project, h.PendingToolCallRepo)
	if err != nil {
		return nil, fmt.Errorf("wire: create conversation service: %w", err)
	}
	s.Conversation = conversationService

	objectStorage, err := storage.NewMinioClient(ctx, storage.Config{
		Endpoint:        cfg.S3Endpoint,
		AccessKey:       cfg.S3AccessKey,
		SecretKey:       cfg.S3SecretKey,
		Bucket:          cfg.S3Bucket,
		UseSSL:          cfg.S3UseSSL,
		PublicURLPrefix: cfg.S3PublicURLPrefix,
	})
	if err != nil {
		return nil, fmt.Errorf("wire: init object storage: %w", err)
	}
	s.ObjectStorage = objectStorage
	s.Post = service.WithPostAttachmentStorage(s.Post, s.ObjectStorage)
	log.Info("connected to object storage", "endpoint", cfg.S3Endpoint, "bucket", cfg.S3Bucket)

	reviewDrafter := service.NewReviewDrafter(
		repos.Review,
		repos.Business,
		orchClient,
		cfg.ReviewDraftMaxExamples,
		cfg.ReviewDraftBatchLimit,
	)
	reviewDrafter.SetPlanResolver(s.PlanResolver)
	reviewDrafter.SetAutoPublishRedis(h.Redis)

	if h.NATS != nil {
		var passiveDrafter service.DraftPassRunner
		if cfg.ReviewDraftEnabled {
			passiveDrafter = reviewDrafter
			log.Info("review AI-drafter enabled",
				"orchestrator_url", cfg.OrchestratorURL,
				"max_examples", cfg.ReviewDraftMaxExamples,
				"batch_limit", cfg.ReviewDraftBatchLimit,
			)
		}
		syncInterval := time.Duration(cfg.ReviewSyncInterval) * time.Minute
		s.ReviewSyncer = service.NewReviewSyncer(h.NATS, repos.Integration, repos.Review, passiveDrafter, syncInterval)
	}

	// Product-metrics gauge collector — the North-Star is derived from the
	// durable `posts` record (Mongo) and the activation funnel from the
	// users/businesses/integrations tables (Postgres). Each source is wired only
	// when its handle is present; the collector runs whichever is available. The
	// interface vars stay nil (not typed-nil) when a handle is absent, so the
	// collector's per-source nil guards hold.
	var presenceSrc productmetrics.PresenceSource
	if h.Mongo != nil {
		presenceSrc = repository.NewPresenceRepository(h.Mongo)
	}
	var activationSrc productmetrics.ActivationSource
	if h.PG != nil {
		activationSrc = repository.NewActivationRepository(h.PG)
	}
	if presenceSrc != nil || activationSrc != nil {
		s.ProductMetrics = productmetrics.NewCollector(presenceSrc, activationSrc, productMetricsInterval, log)
	}

	var reviewRefresher service.ReviewRefresher
	if s.ReviewSyncer != nil {
		reviewRefresher = s.ReviewSyncer
	}
	s.Telemetry = service.NewTelemetryService(repos.TelemetryEvent)
	s.User = service.WithUserValueTelemetry(s.User, s.Telemetry)
	s.Business = service.WithBusinessValueTelemetry(s.Business, s.Telemetry)
	s.Integration = service.WithIntegrationValueTelemetry(s.Integration, s.Telemetry)
	s.Review = service.NewReviewService(repos.Review, s.Business, h.NATS, reviewRefresher, reviewDrafter, s.AuditLogger, s.Telemetry)
	s.Review = service.WithReviewValueTelemetry(s.Review, s.Telemetry)
	if h.NATS != nil {
		reviewDrafter.SetAutoPublisher(s.Review, s.AuditLogger)
	}

	adapter := IntegrationSyncAdapter(s.Integration)
	platformHTTPClient := &http.Client{Timeout: 10 * time.Second}
	if h.NATS != nil {
		s.AgentTaskPublisher = platform.NewNATSTaskPublisher(h.NATS)
	}
	var yandexPublisher platform.TaskPublisher
	if s.AgentTaskPublisher != nil {
		yandexPublisher = s.AgentTaskPublisher
	}
	telegramSyncer := platform.NewTelegramSyncer(adapter, nil, "", cfg.PublicURL)
	vkSyncer := platform.NewVKSyncer(adapter, platformHTTPClient, "")
	perPlatform := map[string]any{
		a2a.AgentTelegram:       telegramSyncer,
		a2a.AgentVK:             vkSyncer,
		a2a.AgentYandexBusiness: platform.NewYandexSyncer(yandexPublisher),
	}
	// Proactive platform-sync reconciler (ships DARK; the loop is only started
	// when SYNC_RECONCILE_ENABLED=true). The direct-API platforms are read via
	// their RemoteFetcher; Yandex is fetched over NATS by the reconciler itself.
	remoteFetchers := map[string]platform.RemoteFetcher{
		a2a.AgentTelegram: telegramSyncer,
		a2a.AgentVK:       vkSyncer,
	}
	s.TaskVerification = service.NewTaskVerification(repos.AgentTask, repos.Business, repos.Integration, remoteFetchers, h.NATS, s.TaskHub, verificationQueueSize)
	s.AgentTask = service.NewAgentTaskService(repos.AgentTask, s.Business, h.NATS, s.TaskVerification)
	platformSyncer := platform.NewSyncer(adapter, repos.AgentTask, s.TaskHub, perPlatform, s.TaskVerification)
	s.PlatformSyncRunner = platform.NewSyncRunner(platformSyncer, platformSyncQueueSize)
	s.PlatformSync = s.PlatformSyncRunner
	s.Reconciler = service.NewReconciliationService(
		repos.SyncState,
		repos.Integration,
		repos.Business,
		h.NATS,
		remoteFetchers,
		s.PlanResolver,
	)
	s.Reconciler.SetDriftAlerts(repos.AgentTask, cfg.DriftAlertDeliveryEnabled, cfg.PublicURL)
	s.Reconciler.SetScheduleAudit(s.AuditLogger)

	s.PresenceHealth = service.NewPresenceHealthService(repos.Review, repos.SyncState)
	s.PresenceHealthSnapshot = presencehealth.New(repos.PresenceHealthSnapshot, s.PresenceHealth, repos.PresenceHealthSnapshot, log)
	s.WeeklyValueRecap = service.NewWeeklyValueRecapService(repos.WeeklyValueRecap, repos.WeeklyValueRecapSource)

	s.ToolsCache = service.NewToolsRegistryCache(cfg.OrchestratorURL, orchHTTP, toolsCacheTTL)
	s.HITL = service.NewHITLService(
		h.PendingToolCallRepo,
		repos.Business,
		repos.Project,
		s.ToolsCache,
		orchClient,
	)
	s.HITL.SetApprovalTelemetry(s.Telemetry)
	s.HITL.SetAttachmentStorage(s.ObjectStorage)

	if h.Redis != nil {
		s.Lockout = lockout.New(h.Redis, lockout.Config{
			FailThresholdCaptcha: cfg.LockoutFailThresholdCaptcha,
			FailThresholdLock:    cfg.LockoutFailThresholdLock,
			Duration:             cfg.LockoutDuration,
		})
		log.Info("lockout: enabled",
			"captcha_threshold", cfg.LockoutFailThresholdCaptcha,
			"lock_threshold", cfg.LockoutFailThresholdLock,
			"duration", cfg.LockoutDuration,
		)
	} else {
		log.Warn("lockout: disabled (no Redis client) — /auth/login will not enforce brute-force protection")
	}

	s.PasswordReset = service.NewPasswordResetService(
		h.PG,
		repos.PasswordResetToken,
		repos.UserResetExt,
		repos.EmailOutbox,
		s.AuditLogger,
		h.Redis,
		s.Lockout,
		cfg.PublicURL,
	)

	s.EmailVerification = service.NewEmailVerificationService(
		h.PG,
		repos.EmailVerificationToken,
		repos.UserResetExt,
		repos.EmailOutbox,
		h.Redis,
		cfg.PublicURL,
	)
	s.EmailVerification.SetValueTelemetry(s.Telemetry)

	s.AccountDeletion = service.NewAccountDeletionService(
		h.PG,
		repos.UserResetExt,
		repos.Conversation,
		repos.EmailOutbox,
		s.AuditLogger,
	)

	s.BusinessDeletion = service.NewBusinessDeletionService(
		h.PG,
		repos.BusinessDeletionExt,
		repos.BusinessMembership,
		repos.User,
		repos.Conversation,
		h.PendingToolCallRepo,
		repos.EmailOutbox,
		s.AuditLogger,
	)
	s.BusinessDeletion.SetObjectStore(s.ObjectStorage)

	s.Consent = service.NewConsentService(
		h.PG,
		repos.UserConsents,
		s.AccountDeletion,
		s.AuditLogger,
		func(slug legalconfig.PolicySlug) (string, string) {
			return legalconfig.CurrentVersion(slug), ""
		},
	)

	s.Feedback = service.NewFeedbackService(h.PG, repos.ProductFeedback, repos.EmailOutbox, repos.User, cfg.FeedbackNotifyEmail)
	s.ChannelRequest = service.NewChannelRequestService(repos.ChannelDemandSignal)
	s.Landing = service.NewLandingService(repos.Landing)

	if h.NATS != nil && h.Mongo != nil {
		var briefRouter service.OwnerBriefRouter
		if llmRouter != nil {
			briefRouter = llmRouter
		}
		s.OwnerBrief = service.NewOwnerBriefService(
			repos.Integration,
			repos.Business,
			service.NewOwnerBriefStatsRepo(h.Mongo),
			briefRouter,
			cfg.OwnerBriefModel,
			h.NATS,
			s.Telemetry,
			repository.NewOwnerBriefLock(h.PG),
		)
		log.Info("owner brief: service constructed", "model", cfg.OwnerBriefModel, "llm_composer", briefRouter != nil)
	}

	if registerSetter, ok := s.User.(interface {
		SetRegisterCollaborators(
			pool service.RegisterTxPool,
			userRepo service.RegisterUserExt,
			consents service.ConsentInserter,
			verify service.RegisterVerifyIssuer,
			auditLogger audit.Logger,
		)
	}); ok {
		registerSetter.SetRegisterCollaborators(
			h.PG,
			repos.UserResetExt,
			repos.UserConsents,
			s.EmailVerification,
			s.AuditLogger,
		)
	}
	if consentSetter, ok := s.User.(interface {
		SetRegisterConsentService(consentSvc *service.ConsentService)
	}); ok {
		consentSetter.SetRegisterConsentService(s.Consent)
	}

	if err := middleware.InitTrustedProxies(cfg.TrustedProxyCIDRs); err != nil {
		return nil, fmt.Errorf("wire: init trusted proxies: %w", err)
	}
	if cfg.SmartCaptchaSecretKey != "" {
		s.SmartCaptcha = service.NewYandexSmartCaptcha(cfg.SmartCaptchaSecretKey, nil)
		log.Info("smartcaptcha: enabled (Yandex)")
	} else {
		s.SmartCaptcha = service.NewNoopSmartCaptcha()
		log.Warn("smartcaptcha: disabled (no SMARTCAPTCHA_SECRET_KEY) — captcha tier will not gate logins")
	}

	s.TelegramOwnerLink = service.NewTelegramOwnerLinkService(repos.TelegramOwnerLinkToken, s.Integration, cfg.TelegramBotUsername)
	if s.TelegramOwnerLink.Enabled() {
		s.TelegramOwnerLinkConsumer = service.NewTelegramOwnerLinkConsumer(s.TelegramOwnerLink)
		log.Info("telegram owner-link handshake enabled", "bot_username", cfg.TelegramBotUsername)
	} else {
		log.Warn("telegram owner-link handshake disabled (no TELEGRAM_BOT_USERNAME) — mint endpoint returns 404")
	}

	return s, nil
}

// buildTitlerRouter assembles the LLM Router that backs the auto-titler. It
// returns (nil, nil) when the titler is disabled (no TITLER_MODEL, or no
// provider API key) so the caller leaves Services.Titler nil and titling
// degrades gracefully.
//
// The Router is wired with three concerns, in order:
//   - provider options + pricing registry (LLMProviderOpts),
//   - the per-business daily-spend rate limiter (when Redis + billing present),
//   - the billing Writer (WithBilling) so every titler completion lands a
//     usage_logs row.
//
// WithBilling is load-bearing: pkg/llm/router.go gates logBilling on a non-nil
// billing sink, so omitting it (the pre-fix state) silently drops every titler
// usage_logs row. That under-counts the per-business daily-spend cap
// (billingRepository.GetDailySpend sums usage_logs) by the entire titler
// volume and under-reports real LLM spend in forensics. Mirrors the
// orchestrator's chat-path Router, which is likewise wired WithBilling.
// extraOpts is appended last so tests can inject a fake Selector (mirrors the
// orchestrator's wire.LLMRouter seam); production passes none.
func buildTitlerRouter(cfg *config.Config, log *slog.Logger, rdb *goredis.Client, billing llm.BillingRepository, extraOpts ...llm.RouterOption) (*llm.Router, error) {
	if cfg.TitlerModel == "" {
		log.Warn("auto-titler: disabled (TITLER_MODEL and LLM_MODEL both unset)")
		return nil, nil
	}

	registry := llm.NewRegistry()
	routerOpts := LLMProviderOpts(cfg, registry, log)
	if len(routerOpts) == 0 {
		log.Warn("auto-titler: disabled (no LLM provider API key set; set OPENROUTER_API_KEY, OPENAI_API_KEY, or ANTHROPIC_API_KEY to enable)")
		return nil, nil
	}

	if rdb != nil && billing != nil {
		rl, err := BuildAPIRateLimiter(cfg, log, rdb, billing)
		if err != nil {
			return nil, fmt.Errorf("api rate limiter: %w", err)
		}
		routerOpts = append(routerOpts, llm.WithRateLimiter(rl))
		log.Info("api rate limiter wired",
			"policy", cfg.RedisDownPolicy,
			"free_tier_daily_spend_usd", cfg.FreeTierDailySpendUSD,
		)
	} else {
		log.Warn("api rate limiter disabled — Redis or billing repo unavailable")
	}

	if billing != nil {
		routerOpts = append(routerOpts, llm.WithBilling(billing))
		log.Info("auto-titler: billing wired — titler completions write usage_logs")
	} else {
		log.Warn("auto-titler: billing disabled — titler LLM spend will not be recorded in usage_logs and the daily-spend cap will under-count")
	}

	routerOpts = append(routerOpts, extraOpts...)
	log.Info("auto-titler: llm router constructed", "model", cfg.TitlerModel, "providers", len(routerOpts))
	return llm.NewRouter(registry, routerOpts...), nil
}

// toolsCacheTTL caps how long the orchestrator tool registry is memoized
// for approval-validation lookups.
const toolsCacheTTL = 5 * time.Minute

// userResolverAdapter implements pkg/audit.UserResolver by delegating to
// domain.UserRepository.GetByID. Defined here (not pkg/audit) so pkg/audit
// stays free of the services/api/repository import.
type userResolverAdapter struct {
	repo domain.UserRepository
}

// EmailByID returns the user's current email; "" + nil on user-not-found so
// a deleted-mid-flight user doesn't surface as a resolver error.
func (a userResolverAdapter) EmailByID(ctx context.Context, userID uuid.UUID) (string, error) {
	u, err := a.repo.GetByID(ctx, userID)
	if err != nil {
		if errors.Is(err, domain.ErrUserNotFound) {
			return "", nil
		}
		return "", err
	}
	return u.Email, nil
}
