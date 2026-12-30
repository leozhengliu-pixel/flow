package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	appconfig "flow/api/internal/config"
	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/objectstore"
	"flow/api/internal/outbound"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
	"flow/api/internal/websearch"
)

var (
	errNotFound = errors.New("not found")
	errInvalid  = errors.New("invalid input")
	errConflict = errors.New("version conflict")
)

type server struct {
	documentFolds     sync.Map
	documentSnapshots documentSnapshotCache
	applicationGrants applicationGrantMemory
	// webhookReconciles has the last and the waiting reconcile of each
	// workspace's application webhooks.
	webhookReconciles sync.Map
	coverageLogs      sync.Map // logged coverage failures by pass and workspace
	documentValidator documentCheckpointValidator
	store             *store.SQLiteStore
	telemetry         *telemetry.Recorder
	browserTelemetry  *browserTelemetry
	backgroundOnce    sync.Once
	background        *serverBackground
	waitingEvents     waitingEvents
	// reloadWorkspaceFn is used by focused freshness tests to exercise the
	// shared reload failure path without replacing the concrete store.
	reloadWorkspaceFn func(context.Context, string) error
	// fileSigningAllowAll lets pipeline tests sign fixture names that no record
	// references; production never sets it.
	fileSigningAllowAll bool
	// metadataGate bounds concurrent workspace metadata projections (metadata_read_gate.go).
	metadataGate          *metadataReadGate
	issueBootstrapBatches issueBootstrapBatches
	bootstrapEncodings    *bootstrapEncodingRenderer
	// projectionGate bounds resource requests that build the viewer's projection (projection_gate.go).
	projectionGate *metadataReadGate
	// coldProjectionGate bounds COLD requests' projections apart from HOT
	// ones (cold_authorization.go).
	coldProjectionGate     *metadataReadGate
	coldProjectionGateOnce sync.Once
	// coding is the coding-session runtime (coding_runtime.go).
	coding *codingServices
	// agentAutoTitle names new Agent chats with a small extra model call (off in test fixtures).
	agentAutoTitle bool
	uploadPath     string
	objectStore    objectstore.Store
	staticPath     string
	// assets answers /assets/ files another release built (static_assets.go); nil when not configured.
	assets *assetFallback
	// securityHeaders is the response security header policy
	// (security_headers.go); nil uses the defaults.
	securityHeaders                *appconfig.SecurityHeadersConfig
	authDisabled                   bool
	documentTeamRestrictions       bool
	devLoopbackCodeHosts           bool // FLOW_DEV_ALLOW_LOOPBACK_CODE_HOSTS (development only): loopback GitLab with auth on
	mailer                         *smtpMailer
	authLimiter                    authRateLimitBackend
	realtime                       *realtimeHub
	coordinator                    *coordination.Redis
	coordinationStarted            atomic.Bool
	peerSyncUnavailableOnce        sync.Once
	renamedKeysAdopted             atomic.Bool       // the maintenance pass checked every recorded rename once (storage_maintenance.go)
	healthDegraded                 atomic.Bool       // the last health probe found the coordinator unreachable (health.go)
	remoteEvents                   remoteEventQueue  // peer events waiting to be applied (redis_coordination.go)
	coordinationContext            context.Context   // ends the peer event subscription (nil: never; tests)
	workspaceVersions              workspaceVersions // peer change versions this instance has applied (workspace_freshness.go)
	socketAccess                   socketAccessQueue // pending collaboration access re-checks (collaboration_access.go)
	socketAccessSweepStarted       atomic.Bool
	reviewImportLimits             *reviewImportLimits // per-run bounds of the pull/merge request import (nil: defaults; review_import.go)
	workflowSchedulerStarted       atomic.Bool
	deliverySchedulerStarted       atomic.Bool
	chatInterrupted                sync.Map // workspace keys with an unfinished chat round
	notificationEmailPending       atomic.Bool
	notificationEmailQueue         []string // distinct workspace keys, guarded by deliverySchedulerMu
	workspaceLastSweep             atomic.Int64
	settingsLastSweep              atomic.Int64
	exportCursor                   atomic.Pointer[store.ExportCursor]
	importCursors                  atomic.Pointer[map[string]*store.ImportRecoveryCursor]
	agentOrigin                    atomic.Value // last browser origin on an agent request; loop-run links fall back to it
	deliverySchedulerMu            sync.Mutex
	deliverySchedulerCancel        context.CancelFunc
	deliverySchedulerDone          chan struct{}
	deliverySchedulerInterval      time.Duration
	externalAuth                   *externalAuth
	agent                          appconfig.AgentConfig
	agentClient                    *http.Client
	agentPromptCacheOff            atomic.Bool // the provider rejected prompt_cache_key; later requests leave it out
	agentForcedToolChoiceOff       atomic.Bool // the provider cannot force a tool choice; structured requests only offer the tool
	agentNativeWebSearchOff        atomic.Bool // the provider rejected its hosted web search tool; later requests leave it out
	tts                            appconfig.TTSConfig
	ttsClient                      *http.Client
	webSearch                      websearch.Provider // nil when no provider is configured
	webFetcher                     *websearch.Fetcher
	triageRuns                     sync.Map
	triageRunState                 triageRunState // serializes triageRuns/triageRefreshFailures completion snapshots
	triageEdits                    sync.Map       // debounced regeneration after material title/description edits
	triageUpgrades                 sync.Map       // last attempt to replace heuristic suggestions with model ones
	triageRecoveryCursor           sync.Map       // next indexed recovery page per workspace and team
	triageRefreshFailures          sync.Map       // recent manual refresh failures by issue
	triageEditDebounce             time.Duration  // zero means triageAIEditDebounce
	recurringNormalized            sync.Map       // workspace keys whose legacy recurring schedules were upgraded
	agentRuns                      sync.Map
	agentToolCalls                 agentToolCallLog // write calls of chat replies by call id (agent_tool_once.go)
	allowedOrigin                  string
	workspaceRegionSelectorEnabled bool
	workspaceDefaultRegion         string
	workspaceTutorial              bool   // seed the "Getting started" issues into workspaces created from the app
	defaultLanguage                string // defaults.user.language of the config file, for sign-in pages ("" follows the browser)
	agentApprovalsMu               sync.Mutex
	agentApprovals                 map[string]*agentApproval
	agentElicitations              map[string]*agentElicitation
	importSlots                    chan struct{}
	importSizes                    importSizeCache
	// Loop run execution: budgets (nil reads FLOW_LOOP_* variables), the
	// runs executing in this process and the lease owner name.
	loopRunLimits         atomic.Pointer[loopRunLimits]
	loopRunsOnce          sync.Once
	loopRuns              *loopRunRegistry
	loopInstanceOnce      sync.Once
	loopInstance          string
	loopReconcilerStarted atomic.Bool
	// loopContractMigration reads existing loops' output contracts in the background (off in test fixtures);
	// loopContractDebounce delays the read after a save.
	loopContractMigration bool
	loopContractDebounce  time.Duration
	// loopContractLive asks the model for output contracts even in tests (see loopContractStub).
	loopContractLive bool
	loopIssueMatches loopIssueMatchCache
	// agentRunReconcilerStarted guards the agent runtime's lease reconciler (agent_runtime_api.go).
	agentRunReconcilerStarted atomic.Bool
	// agentLiveReplies holds the replies this process is writing, by message id (agent_live_reply.go).
	agentLiveReplies      sync.Map
	agentLiveSweepStarted atomic.Bool
	// Public API request/complexity budgets (api_rate_limit.go).
	apiRateLimiter     *apiRateLimiter
	apiRateLimiterOnce sync.Once
	// Bound on Flow tool calls in flight (tool_call_limiter.go).
	toolCallLimiter     *toolCallLimiter
	toolCallLimiterOnce sync.Once
	// Audit log retention (FLOW_AUDIT_LOG_RETENTION_DAYS; 0 keeps every
	// entry) and how it keeps client addresses (FLOW_AUDIT_LOG_IP).
	auditRetention time.Duration
	auditLogIP     string
}

func main() {
	startedAt := time.Now()
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		os.Exit(runHealthcheck())
	}
	// coding sessions (track H): Squid helper for the sandbox egress proxy.
	if len(os.Args) >= 2 && os.Args[1] == "egress-acl" {
		os.Exit(runEgressACLCommand(os.Args[2:]))
	}
	// Operators check every audit log hash chain (exit status 1 when one
	// does not verify) with `server audit-verify`.
	if len(os.Args) >= 2 && os.Args[1] == "audit-verify" {
		os.Exit(runAuditVerifyCommand(os.Args[2:]))
	}
	// Optional foreground journal and catalog maintenance.
	if len(os.Args) >= 2 && os.Args[1] == "metadata-prepare" {
		os.Exit(runMetadataPrepareCommand(os.Args[2:]))
	}
	if len(os.Args) >= 2 && os.Args[1] == "documents" {
		os.Exit(runDocumentsCommand(os.Args[2:]))
	}
	if len(os.Args) >= 2 && os.Args[1] == "project-progress" {
		os.Exit(runProjectProgressCommand(os.Args[2:]))
	}
	// MySQL record journal capture maintenance (status, resync, trigger
	// removal after a switch to application capture).
	if len(os.Args) >= 2 && os.Args[1] == "record-journal-capture" {
		os.Exit(runRecordJournalCaptureCommand(os.Args[2:]))
	}
	// The YAML configuration file (--config or FLOW_CONFIG_FILE) is read
	// first: its server settings become environment values the environment
	// does not set, so logging and every later reader see them.
	configFile, err := appconfig.LoadFileFromArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	initLogging()
	if configFile.Path != "" {
		message := fmt.Sprintf("config file %s: %d server settings applied", configFile.Path, len(configFile.Applied))
		if len(configFile.Overridden) > 0 {
			message += "; the environment overrides " + strings.Join(configFile.Overridden, ", ")
		}
		log.Print(message)
	}
	domain.SetCreationDefaults(configFile.Defaults)
	applicationConfig, err := appconfig.Load()
	if err != nil {
		log.Fatal(err)
	}
	startup := telemetry.NewStartup(startedAt)
	signalContext, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	shutdownSignal, cancelStartup := context.WithCancelCause(startup.Context(signalContext))
	defer cancelStartup(nil)
	earlyHTTP, err := listenForStartup(shutdownSignal, applicationConfig, cancelStartup)
	if err != nil {
		log.Fatal(err)
	}
	httpServer := earlyHTTP.server
	defer httpServer.Close()
	log.Printf("Flow API %s (commit %s) listening on %s using database=%s storage=%s redis=%s", version, commit, earlyHTTP.address, applicationConfig.Database.Driver, applicationConfig.Storage.Driver, applicationConfig.Redis.Mode)
	for _, warning := range applicationConfig.Warnings {
		log.Printf("WARNING: %s", warning)
	}
	recorder, err := configureTelemetry(applicationConfig)
	if err != nil {
		log.Fatal(err)
	}
	if recorder != nil {
		recorder.SetStartup(startup)
		recorder.InstallCompatibilityMetrics()
		recorder.Start()
		applicationConfig.Database.Telemetry = recorder
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			recorder.Close(ctx)
		}()
	}
	if outboundPolicy, err = outbound.New(applicationConfig.Outbound); err != nil {
		log.Fatal(err)
	}
	if outboundPolicy.HasTrustedEndpoints() {
		log.Printf("outbound: operator-trusted private endpoints %v in networks %v", applicationConfig.Outbound.TrustedHosts, applicationConfig.Outbound.TrustedNetworks)
	}
	if strings.EqualFold(applicationConfig.Storage.Driver, "s3") {
		// Offloaded database content (document revisions, long agent
		// transcript parts) lives beside uploads under its own prefix.
		content := applicationConfig.Storage
		content.Prefix = applicationConfig.ContentStoragePrefix
		if applicationConfig.Database.ContentStore, err = objectstore.Open(context.Background(), content); err != nil {
			log.Fatal(err)
		}
	}
	// A malformed key must stop the start before the data migrations run:
	// without a usable key they cannot seal secrets (see
	// store.migrateIntegrationOAuthTokens).
	if err := store.ValidateSecretKeys(); err != nil {
		log.Fatal(err)
	}
	_, stopLoadRigMetrics := startLoadRigMetrics()
	defer stopLoadRigMetrics()
	var repository *store.SQLiteStore
	err = telemetry.RunStartupPhase(shutdownSignal, telemetry.StartupDatabase, func() error {
		var err error
		repository, err = store.OpenDatabaseContext(shutdownSignal, applicationConfig.Database)
		return err
	})
	if err != nil {
		_ = store.RemoveMetadataSpoolDirectory()
		if signalContext.Err() != nil {
			return
		}
		log.Fatal(err)
	}
	recordLoadRigMetadataMode(repository.BoundedMetadataEnabled())
	objects, err := objectstore.Open(context.Background(), applicationConfig.Storage)
	if err != nil {
		log.Fatal(err)
	}
	registerInternalErrorEndpoint(applicationConfig.Storage.Endpoint)
	trashRetention = applicationConfig.Retention.Trash
	uploadMaxBytes.Store(applicationConfig.UploadMaxBytes)
	documentBodyMaxBytes.Store(applicationConfig.DocumentRequestBodyMaxBytes)
	workspaceDeletionGrace = applicationConfig.Retention.WorkspaceDeletionGrace
	repository.SetChangeLogMinRows(applicationConfig.Retention.ChangeLogMinRows)
	redisCoordinator, err := coordination.Open(context.Background(), applicationConfig.Redis)
	if err != nil {
		log.Fatal(err)
	}
	if redisCoordinator != nil {
		repository.SetWorkspaceCoordinator(redisCoordinator)
	}
	external, err := newExternalAuth(context.Background(), applicationConfig.Auth, applicationConfig.AppURL)
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		// The store waits on its own and the server's workers under one budget.
		err := repository.Close()
		if err != nil {
			log.Printf("close workspace store: %v", err)
		}
		if redisCoordinator != nil {
			_ = redisCoordinator.Close()
		}
		// A surviving worker may still hold a spool file. After a timeout
		// the next process's spool scavenger will clean up this directory.
		if !errors.Is(err, context.DeadlineExceeded) {
			_ = store.RemoveMetadataSpoolDirectory()
		}
	}()
	s := &server{
		agentAutoTitle:                 true,
		loopContractMigration:          true,
		loopContractDebounce:           2 * time.Second,
		store:                          repository,
		telemetry:                      recorder,
		uploadPath:                     applicationConfig.Storage.LocalPath,
		objectStore:                    objects,
		staticPath:                     applicationConfig.StaticPath,
		assets:                         newAssetFallback(applicationConfig.Assets),
		securityHeaders:                &applicationConfig.SecurityHeaders,
		authDisabled:                   applicationConfig.AuthDisabled,
		documentTeamRestrictions:       applicationConfig.DocumentTeamRestrictions,
		devLoopbackCodeHosts:           applicationConfig.DevAllowLoopbackCodeHosts,
		coordinator:                    redisCoordinator,
		mailer:                         smtpMailerFromEnv(),
		externalAuth:                   external,
		agent:                          applicationConfig.Agent,
		agentClient:                    newAgentHTTPClient(),
		tts:                            applicationConfig.TTS,
		ttsClient:                      &http.Client{Timeout: applicationConfig.TTS.Timeout},
		webSearch:                      websearch.New(websearch.Config{Provider: applicationConfig.WebSearch.Provider, APIKey: applicationConfig.WebSearch.APIKey, URL: applicationConfig.WebSearch.URL}, nil),
		webFetcher:                     &websearch.Fetcher{},
		allowedOrigin:                  applicationConfig.AppURL,
		workspaceRegionSelectorEnabled: applicationConfig.WorkspaceRegionSelectorEnabled,
		workspaceDefaultRegion:         applicationConfig.WorkspaceDefaultRegion,
		workspaceTutorial:              applicationConfig.WorkspaceTutorial,
		defaultLanguage:                configFile.DefaultLanguage,
		auditRetention:                 applicationConfig.Retention.AuditLog,
		auditLogIP:                     applicationConfig.AuditLogIP,
	}
	if applicationConfig.Telemetry.Frontend && !s.authDisabled {
		s.browserTelemetry = newBrowserTelemetry(applicationConfig.Telemetry.FrontendSampleRate)
	}
	// A workspace rename moves the coding harness state saved under its key.
	repository.SetWorkspaceKeyObjects(codingHarnessKeyObjects{objects: objects})

	var handler http.Handler
	_ = telemetry.RunStartupPhase(shutdownSignal, telemetry.StartupServerSetup, func() error {
		handler = newHandler(s).next // Each listener guards its entire dispatch, including startup.
		return nil
	})
	if recorder != nil {
		recorder.SetSource(s.telemetryStats)
	}
	observeLoadRigGates(s)
	s.initCoding(applicationConfig.Coding)
	// coding sessions (track B): optional dedicated runtime listener (FLOW_CODING_RUNTIME_ADDR).
	runtimeServer, _, err := s.serveCodingRuntime(earlyHTTP.runtimeHandler(handler))
	if err != nil {
		log.Fatalf("coding runtime listener: %v", err)
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-shutdownSignal.Done()
		s.drainHTTP(httpServer, runtimeServer)
	}()
	defer func() {
		cancelStartup(nil)
		// ListenAndServe returns before Shutdown has drained the requests.
		// Wait for both listeners to drain before closing the store.
		<-shutdownDone
	}()
	s.startBackgroundWorkers()
	// Replicas starting together would otherwise race to install the same
	// built-in application rows; the database startup lock makes them take
	// turns, and later ones find the rows current.
	// The startup syncs run as COLD work with bounded metadata on.
	if err := s.store.WithStartupLock(store.WithColdWork(shutdownSignal, "startup"), "built-in applications", func(ctx context.Context) error {
		s.ensureBuiltinApplications(ctx)
		if err := s.store.SyncAllApplicationIdentities(ctx); err != nil {
			log.Printf("sync application identities: %v", err)
		}
		// Icons and logos uploaded before owners were recorded.
		if recorded, err := s.store.BackfillUploadOwners(ctx); err != nil {
			log.Printf("backfill upload owners: %v", err)
		} else if recorded > 0 {
			log.Printf("backfill upload owners: recorded %d", recorded)
		}
		return nil
	}); err != nil {
		if errors.Is(err, context.Canceled) && shutdownSignal.Err() != nil {
			return
		}
		log.Fatal(err)
	}
	// With bounded metadata on, operators see the aggregate catalog state
	// once and the COLD path counters periodically (FLOW_BOUNDED_METADATA_STATS_INTERVAL).
	if s.store.BoundedMetadataEnabled() {
		s.store.LogMetadataCatalogCompleteness(store.WithColdWork(shutdownSignal, "catalog-report"))
		s.goWorker(func(ctx context.Context) { store.RunColdMetricsLog(ctx, store.BoundedMetadataStatsInterval()) })
	}
	// Other replicas look here for this release's assets once it serves pages.
	s.startSharedAssetPublish(applicationConfig.Assets, 30*time.Second)
	// Background work that reaches COLD consumers runs COLD per operation
	// with bounded metadata on (route temperature guard background roots, bounded startup). The coding
	// service calls back into the server (its notifier and hooks) with the
	// context runCoding hands its reconcilers.
	s.goWorker(func(ctx context.Context) { s.runCoding(store.WithColdWork(ctx, "coding")) })
	s.goWorker(func(ctx context.Context) {
		s.runApplicationAgentWorker(store.WithColdWork(ctx, "application-agent-worker"))
	})
	s.goWorker(s.runRecurringIssueScheduler)
	s.goWorker(s.runReviewImportScheduler)
	s.goWorker(s.runPersonalConnectionScheduler)
	s.goWorker(func(ctx context.Context) {
		s.runStorageMaintenance(store.WithColdWork(ctx, "storage-maintenance"), applicationConfig.Retention.DomainEvents)
	})
	s.goWorker(s.resealStoredSecrets)
	if s.agentRuntimeWorker() {
		log.Printf("FLOW_AGENT_RUNTIME=worker: the internal runtime API is on; chat replies, comment threads, delegated issues and loop runs execute on the agent worker")
	}
	if shutdownSignal.Err() == nil {
		handler = s.codingMainHandler(handler)
		earlyHTTP.serving.Store(&handler)
		startup.Ready()
	}
	if err := <-earlyHTTP.done; err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func runHealthcheck() int {
	endpoint := strings.TrimSpace(os.Getenv("FLOW_HEALTHCHECK_URL"))
	if endpoint == "" {
		endpoint = "http://127.0.0.1:8080/api/live"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Get(endpoint)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		fmt.Fprintf(os.Stderr, "health endpoint returned %s\n", response.Status)
		return 1
	}
	return 0
}

func newHandler(s *server) pathGuard {
	if s.metadataGate == nil {
		s.metadataGate = metadataReadGateFromEnv(s.store != nil && s.store.BoundedMetadataEnabled())
	}
	if s.bootstrapEncodings == nil && s.store != nil && s.store.BoundedMetadataEnabled() {
		s.bootstrapEncodings = newBootstrapEncodingRenderer(store.BoundedBootstrapEncodingBytes())
	}
	if s.projectionGate == nil {
		s.projectionGate = projectionGateFromEnv()
	}
	if s.store != nil && !s.store.BoundedMetadataEnabled() {
		if s.projectionGate.projectionBudget == nil {
			s.projectionGate.projectionBudget = newLegacyProjectionBudget(s.hydratedLegacySnapshotReservation, legacyProjectionBudgetBytes())
		}
		s.metadataGate.projectionBudget = s.projectionGate.projectionBudget
	}
	if s.importSlots == nil {
		s.importSlots = make(chan struct{}, 2)
	}
	if s.authLimiter == nil {
		if s.coordinator != nil {
			s.authLimiter = s.coordinator
		} else {
			s.authLimiter = newAuthRateLimiter()
		}
	}
	if s.realtime == nil {
		s.realtime = newRealtimeHub()
	}
	s.realtime.background.Store(s.backgroundWork())
	if s.coordinator != nil {
		s.realtime.mu.Lock()
		s.realtime.ordered, s.realtime.node = true, realtimeNodeTag(s.coordinator.InstanceID())
		s.realtime.mu.Unlock()
	}
	if s.authDisabled {
		s.store.SetSignInOff()
	}
	s.store.SetRealtimeSink(s.publishRealtime)
	s.store.SetWebhookSink(s.dispatchDomainEvent)
	s.store.SetAgentReplyListener(s.notifyAgentReply)
	s.store.SetAccountAccessSink(s.accountAccessChanged)
	s.store.SetSaveCatchUpSink(s.startSaveCatchUp, s.copyFollowsPeers)
	s.startCoordination(time.After)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.health)
	mux.HandleFunc("GET /api/live", live)
	mux.HandleFunc("POST /api/telemetry", s.ingestTelemetry)
	mux.HandleFunc("POST /api/email-intake/{token}/receive", s.receiveEmailIntake)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.oauthProtectedResource)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", s.oauthProtectedResource)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp/readonly", s.oauthProtectedResource)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.oauthAuthorizationServer)
	mux.HandleFunc("POST /oauth/register", uncached(s.registerOAuthClient))
	mux.HandleFunc("POST /oauth/token", uncached(s.exchangeMCPToken))
	mux.HandleFunc("POST /oauth/revoke", uncached(s.revokeOAuthToken))
	readWriteMCP, readOnlyMCP := s.mcpHTTP(false), s.mcpHTTP(true)
	mux.HandleFunc("POST /mcp", readWriteMCP)
	mux.HandleFunc("POST /mcp/readonly", readOnlyMCP)
	mux.HandleFunc("/mcp", readWriteMCP)
	mux.HandleFunc("/mcp/readonly", readOnlyMCP)
	mux.HandleFunc("PUT /api/mcp/uploads/{token}", s.putMCPUpload)
	s.registerAgentRuntimeRoutes(mux)
	mux.HandleFunc("GET /api/oauth/authorization-request", s.getOAuthAuthorizationRequest)
	mux.HandleFunc("POST /api/oauth/authorization-request", s.decideOAuthAuthorization)
	mux.HandleFunc("DELETE /api/oauth/authorizations/{id}", s.revokeOAuthAuthorization)
	s.registerOAuthPlatformRoutes(mux)
	mux.Handle("POST /api/auth/register", s.requireEmailAuth(s.limitAuth("register", 5, 15*time.Minute, http.HandlerFunc(s.register))))
	mux.Handle("POST /api/auth/verify-email", s.requireEmailAuth(s.limitAuth("verify-email", 10, 15*time.Minute, http.HandlerFunc(s.verifyEmail))))
	mux.Handle("POST /api/auth/resend-verification", s.requireEmailAuth(s.limitAuth("resend-verification", 5, 15*time.Minute, http.HandlerFunc(s.resendVerification))))
	mux.Handle("POST /api/auth/login", s.requireEmailAuth(s.limitAuth("login", 8, 15*time.Minute, http.HandlerFunc(s.login))))
	mux.HandleFunc("POST /api/auth/logout", s.logout)
	mux.HandleFunc("GET /api/auth/session", s.authSession)
	mux.Handle("POST /api/auth/forgot-password", s.requireEmailAuth(s.limitAuth("forgot-password", 5, 15*time.Minute, http.HandlerFunc(s.forgotPassword))))
	mux.Handle("POST /api/auth/reset-password", s.requireEmailAuth(s.limitAuth("reset-password", 8, 15*time.Minute, http.HandlerFunc(s.resetPassword))))
	mux.Handle("POST /api/auth/token-login", s.requireEmailAuth(s.limitAuth("token-login", 8, 15*time.Minute, http.HandlerFunc(s.tokenLogin))))
	mux.Handle("POST /api/auth/magic-link", s.requireEmailAuth(s.limitAuth("magic-link", 5, 15*time.Minute, http.HandlerFunc(s.magicLink))))
	mux.HandleFunc("GET /api/auth/providers", s.authProviders)
	mux.HandleFunc("GET /api/auth/discovery", s.discoverWorkspaceSSO)
	mux.HandleFunc("GET /api/auth/enterprise/{id}/start", s.startEnterpriseOIDC)
	mux.HandleFunc("GET /api/auth/enterprise/{id}/callback", s.finishEnterpriseOIDC)
	mux.HandleFunc("GET /api/auth/{provider}/start", s.startOIDC)
	mux.HandleFunc("GET /api/auth/{provider}/callback", s.finishOIDC)
	mux.HandleFunc("GET /api/auth/saml/start", s.startSAML)
	if s.externalAuth != nil && s.externalAuth.saml != nil {
		mux.Handle("GET /api/auth/saml/metadata", s.externalAuth.saml)
		mux.Handle("POST /api/auth/saml/acs", guardSAMLACS(s.externalAuth.saml))
		mux.Handle("GET /api/auth/saml/complete", s.externalAuth.saml.RequireAccount(http.HandlerFunc(s.finishSAML)))
	}
	mux.HandleFunc("POST /api/invitations/accept", s.acceptInvitation)
	mux.HandleFunc("GET /api/invitations/preview/{token}", s.invitationPreview)
	mux.HandleFunc("GET /api/invite-links/preview/{token}", s.inviteLinkPreview)
	mux.HandleFunc("GET /api/email/unsubscribe", s.unsubscribeEmails)
	mux.HandleFunc("POST /api/email/unsubscribe", s.unsubscribeEmails)
	mux.HandleFunc("POST /api/invite-links/join", s.joinOrganization)
	mux.HandleFunc("GET /api/account/bootstrap", s.accountBootstrap)
	mux.HandleFunc("PUT /api/account/last-workspace", s.setLastWorkspace)
	mux.HandleFunc("GET /api/account/settings", s.getUserSettings)
	mux.HandleFunc("PATCH /api/account/settings", s.updateUserSettings)
	mux.HandleFunc("GET /api/account/signing-key", s.getCommitSigningKey)
	mux.HandleFunc("POST /api/account/signing-key", s.addCommitSigningKey)
	mux.HandleFunc("DELETE /api/account/signing-key", s.removeCommitSigningKey)
	mux.HandleFunc("PATCH /api/account/profile", s.updateAccountProfile)
	mux.HandleFunc("GET /api/account/sessions", s.listAccountSessions)
	mux.HandleFunc("DELETE /api/account/sessions/others", s.revokeOtherSessions)
	mux.HandleFunc("DELETE /api/account/sessions/{id}", s.revokeAccountSession)
	mux.HandleFunc("GET /api/account/passkeys", s.listPasskeys)
	mux.HandleFunc("POST /api/account/mfa/start", s.beginMFA)
	mux.HandleFunc("POST /api/account/mfa/finish", s.finishMFA)
	mux.HandleFunc("POST /api/account/passkeys/register/start", s.beginPasskeyRegistration)
	mux.HandleFunc("POST /api/account/passkeys/register/finish", s.finishPasskeyRegistration)
	mux.HandleFunc("PATCH /api/account/passkeys/{id}", s.updatePasskey)
	mux.HandleFunc("DELETE /api/account/passkeys/{id}", s.deletePasskey)
	mux.HandleFunc("GET /api/account/identities", s.listAccountIdentities)
	mux.HandleFunc("DELETE /api/account/identities/{id}", s.unlinkAccountIdentity)
	mux.HandleFunc("GET /api/account/identities/link/enterprise/{id}/start", s.startEnterpriseOIDCLink)
	mux.HandleFunc("GET /api/account/identities/link/{provider}/start", s.startOIDCLink)
	mux.HandleFunc("POST /api/account/change-password", s.changeAccountPassword)
	mux.HandleFunc("DELETE /api/account", s.deleteAccount)
	mux.HandleFunc("GET /api/account/data-exports", s.listPersonalDataExports)
	mux.HandleFunc("POST /api/account/data-exports", s.createPersonalDataExport)
	mux.HandleFunc("GET /api/account/data-exports/{id}/download", s.downloadPersonalDataExport)
	s.registerCodeHostAccountRoutes(mux)
	s.registerPersonalConnectionRoutes(mux)
	mux.HandleFunc("GET /api/realtime/events", s.realtimeEvents)
	mux.HandleFunc("GET /api/realtime/changes", s.realtimeChanges)
	mux.HandleFunc("GET /api/sync/changes", s.syncChanges)
	s.registerSyncRoutes(mux)
	mux.HandleFunc("GET /api/realtime/socket", s.realtimeSocket)
	mux.HandleFunc("GET /api/realtime/presence", s.listPresence)
	mux.HandleFunc("POST /api/realtime/presence", s.updatePresence)
	mux.HandleFunc("GET /api/search", s.searchWorkspace)
	mux.HandleFunc("DELETE /api/search/history", s.clearSearchHistory)
	mux.HandleFunc("POST /api/recent", s.recordRecentResource)
	mux.HandleFunc("GET /api/agent/status", s.agentStatus)
	mux.HandleFunc("POST /api/agent/chat", s.agentChat)
	mux.HandleFunc("GET /api/agent/sessions", s.listAgentSessions)
	mux.HandleFunc("POST /api/agent/sessions", s.createAgentSession)
	mux.HandleFunc("POST /api/agent/uploads", s.uploadAgentFile)
	mux.HandleFunc("POST /api/agent/sessions/stream", s.createAgentSessionStream)
	mux.HandleFunc("GET /api/agent/sessions/{id}", s.getAgentSession)
	mux.HandleFunc("PATCH /api/agent/sessions/{id}", s.updateAgentSession)
	mux.HandleFunc("DELETE /api/agent/sessions/{id}", s.deleteAgentSession)
	mux.HandleFunc("POST /api/agent/sessions/{id}/restore", s.restoreAgentSession)
	mux.HandleFunc("POST /api/agent/sessions/{id}/messages", s.createAgentSessionMessage)
	mux.HandleFunc("POST /api/agent/sessions/{id}/messages/stream", s.createAgentSessionMessageStream)
	mux.HandleFunc("PATCH /api/agent/sessions/{id}/messages/{messageId}", s.updateAgentSessionMessage)
	mux.HandleFunc("PATCH /api/agent/sessions/{id}/messages/{messageId}/stream", s.updateAgentSessionMessageStream)
	mux.HandleFunc("POST /api/agent/sessions/{id}/approvals/{approvalId}", s.resolveAgentApproval)
	mux.HandleFunc("POST /api/agent/sessions/{id}/elicitations/{elicitationId}", s.resolveAgentElicitation)
	mux.HandleFunc("POST /api/agent/sessions/{id}/stop", s.stopAgentSession)
	mux.HandleFunc("POST /api/agent/sessions/{id}/read", s.markAgentSessionRead)
	mux.HandleFunc("POST /api/agent/sessions/{id}/feedback", s.createAgentSessionFeedback)
	mux.HandleFunc("PUT /api/agent/sessions/{id}/messages/{messageId}/feedback", s.updateAgentMessageFeedback)
	mux.HandleFunc("POST /api/agent/sessions/{id}/messages/{messageId}/undo", s.undoAgentMessageChanges)
	mux.HandleFunc("POST /api/agent/sessions/{id}/messages/{messageId}/restore", s.restoreAgentMessageChanges)
	mux.HandleFunc("GET /api/agent/skills", s.listAgentSkillsHTTP)
	mux.HandleFunc("POST /api/agent/skills", s.createAgentSkill)
	mux.HandleFunc("PATCH /api/agent/skills/{id}", s.updateAgentSkill)
	mux.HandleFunc("DELETE /api/agent/skills/{id}", s.deleteAgentSkill)
	mux.HandleFunc("POST /api/workspaces", s.createWorkspace)
	mux.HandleFunc("PATCH /api/workspaces/{workspaceKey}", s.updateWorkspace)
	mux.HandleFunc("POST /api/workspaces/{workspaceKey}/logo", s.uploadWorkspaceLogo)
	mux.HandleFunc("DELETE /api/workspaces/{workspaceKey}/logo", s.deleteWorkspaceLogo)
	mux.HandleFunc("DELETE /api/workspaces/{workspaceKey}", s.deleteWorkspace)
	mux.HandleFunc("POST /api/workspaces/{workspaceKey}/cancel-deletion", s.cancelWorkspaceDeletion)
	mux.HandleFunc("GET /api/workspaces/{workspaceKey}/access-status", s.workspaceAccessStatus)
	mux.HandleFunc("POST /api/workspaces/{workspaceKey}/teams", s.createTeam)
	mux.HandleFunc("PATCH /api/workspaces/{workspaceKey}/teams/{teamId}", s.updateTeam)
	mux.HandleFunc("DELETE /api/workspaces/{workspaceKey}/teams/{teamId}", s.deleteTeam)
	mux.HandleFunc("GET /api/workspaces/{workspaceKey}/deleted-teams", s.listDeletedTeams)
	mux.HandleFunc("GET /api/workspace/audit-log", s.listAuditLog)
	mux.HandleFunc("GET /api/workspace/audit-log/types", s.listAuditEntryTypes)
	mux.HandleFunc("GET /api/workspace/audit-log/verify", s.verifyAuditLog)
	mux.HandleFunc("GET /api/workspace/audit-log-stream", s.getAuditStream)
	mux.HandleFunc("POST /api/workspace/audit-log-stream", s.createAuditStream)
	mux.HandleFunc("PATCH /api/workspace/audit-log-stream", s.updateAuditStream)
	mux.HandleFunc("DELETE /api/workspace/audit-log-stream", s.deleteAuditStream)
	mux.HandleFunc("POST /api/workspaces/{workspaceKey}/deleted-teams/{teamId}/restore", s.restoreDeletedTeam)
	mux.HandleFunc("POST /api/workspaces/{workspaceKey}/invitations", s.createInvitation)
	mux.HandleFunc("GET /api/workspaces/{workspaceKey}/invite-link", s.getWorkspaceInviteLink)
	mux.HandleFunc("POST /api/workspaces/{workspaceKey}/invite-link", s.createOrRotateWorkspaceInviteLink)
	mux.HandleFunc("DELETE /api/workspaces/{workspaceKey}/invite-link", s.disableWorkspaceInviteLink)
	mux.HandleFunc("DELETE /api/workspaces/{workspaceKey}/invitations/{invitationId}", s.revokeInvitation)
	mux.HandleFunc("POST /api/workspaces/{workspaceKey}/invitations/{invitationId}/resend", s.resendInvitation)
	mux.HandleFunc("PATCH /api/workspaces/{workspaceKey}/members/{userId}", s.updateMemberRole)
	mux.HandleFunc("POST /api/workspaces/{workspaceKey}/members/{userId}/suspend", s.suspendMember)
	mux.HandleFunc("POST /api/workspaces/{workspaceKey}/members/{userId}/resume", s.resumeMember)
	mux.HandleFunc("DELETE /api/workspaces/{workspaceKey}/members/{userId}", s.removeMember)
	mux.HandleFunc("POST /api/workspaces/{workspaceKey}/members/{userId}/erase", s.eraseMember)
	mux.HandleFunc("PUT /api/workspaces/{workspaceKey}/teams/{teamId}/members/{userId}", s.updateTeamMember)
	mux.HandleFunc("GET /api/teams/{id}/default-favorites", s.listTeamDefaultFavorites)
	mux.HandleFunc("PUT /api/teams/{id}/default-favorites", s.replaceTeamDefaultFavorites)
	mux.HandleFunc("POST /api/customers", s.createCustomer)
	mux.HandleFunc("PATCH /api/customers/{id}", s.updateCustomer)
	mux.HandleFunc("DELETE /api/customers/{id}", s.deleteCustomer)
	mux.HandleFunc("POST /api/customers/{id}/merge", s.mergeCustomer)
	mux.HandleFunc("POST /api/customer-requests", s.createCustomerRequest)
	mux.HandleFunc("PATCH /api/customer-requests/{id}", s.updateCustomerRequest)
	mux.HandleFunc("DELETE /api/customer-requests/{id}", s.deleteCustomerRequest)
	mux.HandleFunc("POST /api/customer-requests/{id}/attachments", s.createCustomerRequestAttachment)
	mux.HandleFunc("DELETE /api/customer-requests/{id}/attachments/{attachmentId}", s.deleteCustomerRequestAttachment)
	mux.HandleFunc("GET /api/documents", connectionOr(s.listDocuments, s.listDocumentsConnection))
	mux.HandleFunc("POST /api/documents", s.createPortfolioDocument)
	mux.HandleFunc("GET /api/documents/{id}", s.getDocument)
	mux.HandleFunc("PATCH /api/documents/{id}", s.updateDocument)
	mux.HandleFunc("PATCH /api/documents/{id}/checkpoint", s.stageDocumentSnapshot)
	mux.HandleFunc("POST /api/documents/{id}/restore", s.restoreDeletedDocument)
	mux.HandleFunc("GET /api/documents/{id}/subscribers", s.listDocumentSubscribers)
	mux.HandleFunc("POST /api/documents/{id}/subscribers", s.addDocumentSubscribers)
	mux.HandleFunc("DELETE /api/documents/{id}/subscribers/{userId}", s.removeDocumentSubscriber)
	mux.HandleFunc("DELETE /api/documents/{id}", s.deletePortfolioDocument)
	mux.HandleFunc("POST /api/documents/{id}/reminders", s.createDocumentReminder)
	mux.HandleFunc("GET /api/documents/{id}/permissions", s.listDocumentPermissions)
	mux.HandleFunc("GET /api/documents/{id}/access", s.getDocumentAccess)
	mux.HandleFunc("PATCH /api/documents/{id}/access", s.updateDocumentAccess)
	mux.HandleFunc("PUT /api/documents/{id}/permissions", s.replaceDocumentPermissions)
	mux.HandleFunc("PATCH /api/documents/{id}/permissions/{permissionId}", s.updateDocumentPermission)
	mux.HandleFunc("DELETE /api/documents/{id}/permissions/{permissionId}", s.deleteDocumentPermission)
	mux.HandleFunc("GET /api/documents/{id}/comments", s.listDocumentComments)
	mux.HandleFunc("POST /api/documents/{id}/comments", s.createDocumentComment)
	mux.HandleFunc("PATCH /api/documents/{id}/comments/{commentId}", s.updateDocumentComment)
	mux.HandleFunc("DELETE /api/documents/{id}/comments/{commentId}", s.deleteDocumentComment)
	mux.HandleFunc("POST /api/documents/{id}/comments/{commentId}/reactions", s.toggleDocumentCommentReaction)
	mux.HandleFunc("PUT /api/documents/{id}/comments/{commentId}/subscription", s.setDocumentThreadSubscription)
	mux.HandleFunc("DELETE /api/documents/{id}/comments/{commentId}/subscription", s.setDocumentThreadSubscription)
	mux.HandleFunc("POST /api/documents/{id}/restore/{revisionId}", s.restoreDocumentRevision)
	mux.HandleFunc("POST /api/releases", s.createRelease)
	mux.HandleFunc("GET /api/releases", connectionOr(s.listReleases, s.listReleasesConnection))
	mux.HandleFunc("GET /api/releases/{id}", s.getRelease)
	mux.HandleFunc("POST /api/releases/reorder", s.reorderReleases)
	mux.HandleFunc("PATCH /api/releases/{id}", s.updateRelease)
	mux.HandleFunc("DELETE /api/releases/{id}", s.deleteRelease)
	mux.HandleFunc("POST /api/release-pipelines", s.createReleasePipeline)
	mux.HandleFunc("GET /api/release-pipelines", s.listReleasePipelines)
	mux.HandleFunc("GET /api/release-pipelines/{id}", s.getReleasePipeline)
	mux.HandleFunc("POST /api/release-pipelines/reorder", s.reorderReleasePipelines)
	mux.HandleFunc("POST /api/release-pipelines/{id}/access-key", s.rotateReleasePipelineAccessKey)
	mux.HandleFunc("DELETE /api/release-pipelines/{id}/access-key", s.revokeReleasePipelineAccessKey)
	mux.HandleFunc("POST /api/release-pipelines/{id}/events", s.receiveReleasePipelineEvent)
	// CI endpoints authenticated by a pipeline access key alone (the reference app's *ByAccessKey operations).
	mux.HandleFunc("GET /api/release-ci/pipeline", s.releaseCIPipelineSettings)
	mux.HandleFunc("GET /api/release-ci/releases", s.releaseCIRecentReleases)
	mux.HandleFunc("POST /api/release-ci/sync", s.releaseCISync)
	mux.HandleFunc("POST /api/release-ci/complete", s.releaseCIComplete)
	mux.HandleFunc("POST /api/release-ci/update", s.releaseCIUpdate)
	mux.HandleFunc("PATCH /api/release-pipelines/{id}", s.updateReleasePipeline)
	mux.HandleFunc("DELETE /api/release-pipelines/{id}", s.deleteReleasePipeline)
	mux.HandleFunc("POST /api/custom-emojis", s.createCustomEmoji)
	mux.HandleFunc("PATCH /api/custom-emojis/{id}", s.updateCustomEmoji)
	mux.HandleFunc("POST /api/asks", s.createAsk)
	mux.HandleFunc("PATCH /api/asks/{id}", s.updateAsk)
	mux.HandleFunc("POST /api/asks/{id}/decision", s.decideAsk)
	mux.HandleFunc("DELETE /api/asks/{id}", s.deleteAsk)
	mux.HandleFunc("GET /api/loops", s.listLoops)
	mux.HandleFunc("POST /api/loops", s.createLoop)
	mux.HandleFunc("GET /api/loops/{id}", s.withLoopRef(s.getLoop))
	mux.HandleFunc("PATCH /api/loops/{id}", s.withLoopRef(s.updateLoop))
	mux.HandleFunc("DELETE /api/loops/{id}", s.withLoopRef(s.deleteLoop))
	mux.HandleFunc("POST /api/loops/{id}/output-contract", s.withLoopRef(s.analyzeLoopOutputs))
	mux.HandleFunc("GET /api/loops/{id}/runs", s.withLoopRef(s.listLoopRuns))
	mux.HandleFunc("POST /api/loops/{id}/runs", s.withLoopRef(s.runLoopNow))
	mux.HandleFunc("GET /api/loops/{id}/runs/{runId}", s.withLoopRef(s.getLoopRun))
	mux.HandleFunc("POST /api/loops/{id}/duplicate", s.withLoopRef(s.duplicateLoop))
	mux.HandleFunc("GET /api/loop-templates", s.listLoopTemplates)
	mux.HandleFunc("GET /api/loop-config", s.getLoopConfig)
	mux.HandleFunc("GET /api/workspace/loop-settings", s.getLoopConfig)
	mux.HandleFunc("PATCH /api/workspace/loop-settings", s.updateLoopSettings)
	mux.HandleFunc("POST /api/loops/attachments", s.uploadLoopAttachment)
	mux.HandleFunc("GET /api/loops/{id}/versions", s.withLoopRef(s.listLoopVersions))
	mux.HandleFunc("GET /api/loops/{id}/versions/{versionId}", s.withLoopRef(s.getLoopVersion))
	mux.HandleFunc("POST /api/loops/{id}/versions/{versionId}/restore", s.withLoopRef(s.restoreLoopVersion))
	mux.HandleFunc("POST /api/loops/{id}/runs/{runId}/feedback", s.withLoopRef(s.setLoopRunFeedback))
	mux.HandleFunc("POST /api/loops/{id}/runs/{runId}/replies", s.withLoopRef(s.replyLoopRun))
	mux.HandleFunc("POST /api/loops/{id}/runs/{runId}/cancel", s.withLoopRef(s.cancelLoopRun))
	mux.HandleFunc("GET /api/loops/{id}/runs/{runId}/events", s.withLoopRef(s.listLoopRunEvents))
	mux.HandleFunc("GET /api/project-templates", s.listProjectTemplates)
	mux.HandleFunc("POST /api/project-templates", s.createProjectTemplate)
	mux.HandleFunc("PATCH /api/project-templates/{id}", s.updateProjectTemplate)
	mux.HandleFunc("DELETE /api/project-templates/{id}", s.deleteProjectTemplate)
	mux.HandleFunc("GET /api/issue-templates", s.listWorkspaceIssueTemplates)
	mux.HandleFunc("POST /api/issue-templates", s.createWorkspaceIssueTemplate)
	mux.HandleFunc("PATCH /api/issue-templates/{id}", s.updateWorkspaceIssueTemplate)
	mux.HandleFunc("DELETE /api/issue-templates/{id}", s.deleteWorkspaceIssueTemplate)
	mux.HandleFunc("GET /api/document-templates", s.listDocumentTemplateOptions)
	mux.HandleFunc("POST /api/document-templates", s.createDocumentTemplate)
	mux.HandleFunc("PATCH /api/document-templates/{id}", s.updateDocumentTemplate)
	mux.HandleFunc("DELETE /api/document-templates/{id}", s.deleteDocumentTemplate)
	mux.HandleFunc("GET /api/labels", s.listWorkspaceLabels)
	mux.HandleFunc("POST /api/labels", s.createWorkspaceLabel)
	mux.HandleFunc("PATCH /api/labels/{id}", s.updateWorkspaceLabel)
	mux.HandleFunc("POST /api/labels/{id}/move-to-teams", s.moveWorkspaceLabelToTeams)
	mux.HandleFunc("POST /api/labels/merge", s.mergeLabels)
	mux.HandleFunc("DELETE /api/labels/{id}", s.deleteWorkspaceLabel)
	mux.HandleFunc("POST /api/label-groups", s.createLabelGroup)
	mux.HandleFunc("PATCH /api/label-groups/{id}", s.updateLabelGroup)
	mux.HandleFunc("DELETE /api/label-groups/{id}", s.deleteLabelGroup)
	mux.HandleFunc("POST /api/label-groups/{id}/move-to-teams", s.moveWorkspaceLabelGroupToTeams)
	mux.HandleFunc("POST /api/project-statuses", s.createProjectStatus)
	mux.HandleFunc("PATCH /api/project-statuses/{id}", s.updateProjectStatus)
	mux.HandleFunc("DELETE /api/project-statuses/{id}", s.deleteProjectStatus)
	mux.HandleFunc("POST /api/project-statuses/reorder", s.reorderProjectStatuses)
	mux.HandleFunc("GET /api/workspace/preferences", s.getWorkspacePreferences)
	mux.HandleFunc("PATCH /api/workspace/preferences", s.updateWorkspacePreferences)
	mux.HandleFunc("PATCH /api/workspace/agent-guidance", s.updateWorkspaceAgentGuidance)
	mux.HandleFunc("GET /api/workspace/ai-credits", s.getAIUsageCredits)
	mux.HandleFunc("GET /api/workspace/agent-feedback", s.listAgentFeedback)
	mux.HandleFunc("POST /api/workspace/welcome-message/test", s.testWelcomeMessage)
	mux.HandleFunc("GET /api/api-keys", s.listAPIKeys)
	mux.HandleFunc("POST /api/api-keys", s.createAPIKey)
	mux.HandleFunc("PATCH /api/api-keys/{id}", s.updateAPIKey)
	mux.HandleFunc("DELETE /api/api-keys/{id}", s.revokeAPIKey)
	mux.HandleFunc("POST /api/api-keys/{id}/rotate-secret", s.rotateAPIKeySecret)
	mux.HandleFunc("GET /api/oauth-applications", s.listOAuthApplications)
	mux.HandleFunc("POST /api/oauth-applications", s.createOAuthApplication)
	mux.HandleFunc("PATCH /api/oauth-applications/{id}", s.updateOAuthApplication)
	mux.HandleFunc("DELETE /api/oauth-applications/{id}", s.deleteOAuthApplication)
	mux.HandleFunc("POST /api/oauth-applications/{id}/developer-token", s.createApplicationDeveloperToken)
	mux.HandleFunc("POST /api/oauth-applications/{id}/rotate-secret", s.rotateOAuthApplicationSecret)
	mux.HandleFunc("GET /api/oauth-applications/{id}/failures", s.listOAuthAppFailures)
	mux.HandleFunc("GET /api/oauth-applications/{id}/sync-groups", s.listOAuthSyncGroupRequests)
	mux.HandleFunc("POST /api/oauth-applications/{id}/sync-groups/{requestId}", s.decideOAuthSyncGroupRequest)
	mux.HandleFunc("GET /api/webhooks", connectionOr(s.listWebhooks, s.listWebhooksConnection))
	mux.HandleFunc("POST /api/webhooks", s.createWebhook)
	mux.HandleFunc("PATCH /api/webhooks/{id}", s.updateWebhook)
	mux.HandleFunc("DELETE /api/webhooks/{id}", s.deleteWebhook)
	mux.HandleFunc("GET /api/webhooks/{id}/failures", s.listWebhookFailures)
	mux.HandleFunc("POST /api/webhooks/{id}/rotate-secret", s.rotateWebhookSecret)
	mux.HandleFunc("POST /api/webhooks/{id}/revoke-secret", s.revokeWebhookSecret)
	mux.HandleFunc("GET /api/webhooks/{id}", s.getWebhook)
	mux.HandleFunc("GET /api/webhooks/{id}/deliveries", s.listWebhookDeliveries)
	mux.HandleFunc("GET /api/webhooks/{id}/deliveries/{deliveryId}", s.getWebhookDelivery)
	mux.HandleFunc("POST /api/webhooks/{id}/deliveries/{deliveryId}/redeliver", s.redeliverWebhookDelivery)
	mux.HandleFunc("POST /api/webhooks/{id}/test", s.testWebhook)
	mux.HandleFunc("GET /api/oauth-applications/{id}/webhook", s.getApplicationWebhook)
	mux.HandleFunc("PUT /api/oauth-applications/{id}/webhook", s.updateApplicationWebhook)
	mux.HandleFunc("POST /api/oauth-applications/{id}/webhook/rotate-secret", s.rotateApplicationWebhookSecret)
	mux.HandleFunc("POST /api/oauth/token", uncached(s.exchangeOAuthToken))
	mux.HandleFunc("GET /api/integrations", s.listIntegrations)
	mux.HandleFunc("GET /api/integrations/file-preview", s.filePreview)
	mux.HandleFunc("GET /api/integrations/link-preview", s.linkPreview)
	mux.HandleFunc("GET /api/identity-providers", s.listIdentityProviders)
	mux.HandleFunc("POST /api/identity-providers", s.createIdentityProvider)
	mux.HandleFunc("PATCH /api/identity-providers/{id}", s.updateIdentityProvider)
	mux.HandleFunc("DELETE /api/identity-providers/{id}", s.deleteIdentityProvider)
	mux.HandleFunc("POST /api/identity-providers/{id}/verify", s.verifyIdentityProvider)
	mux.HandleFunc("GET /api/scim/tokens", s.listSCIMTokens)
	mux.HandleFunc("POST /api/scim/tokens", s.createSCIMToken)
	mux.HandleFunc("DELETE /api/scim/tokens/{id}", s.revokeSCIMToken)
	mux.HandleFunc("POST /api/scim/tokens/{id}/rotate", s.rotateSCIMToken)
	mux.HandleFunc("GET /scim/v2/{workspace}/ServiceProviderConfig", s.scimServiceProviderConfig)
	mux.HandleFunc("GET /scim/v2/{workspace}/ResourceTypes", s.scimResourceTypes)
	mux.HandleFunc("GET /scim/v2/{workspace}/ResourceTypes/{id}", s.scimResourceTypes)
	mux.HandleFunc("GET /scim/v2/{workspace}/Schemas", s.scimSchemas)
	mux.HandleFunc("GET /scim/v2/{workspace}/Schemas/{id}", s.scimSchemas)
	mux.HandleFunc("GET /scim/v2/{workspace}/Users", s.scimUsers)
	mux.HandleFunc("POST /scim/v2/{workspace}/Users", s.scimUsers)
	mux.HandleFunc("GET /scim/v2/{workspace}/Users/{id}", s.scimUser)
	mux.HandleFunc("PUT /scim/v2/{workspace}/Users/{id}", s.scimUser)
	mux.HandleFunc("PATCH /scim/v2/{workspace}/Users/{id}", s.scimUser)
	mux.HandleFunc("DELETE /scim/v2/{workspace}/Users/{id}", s.scimUser)
	mux.HandleFunc("GET /scim/v2/{workspace}/Groups", s.scimGroups)
	mux.HandleFunc("POST /scim/v2/{workspace}/Groups", s.scimGroups)
	mux.HandleFunc("GET /scim/v2/{workspace}/Groups/{id}", s.scimGroup)
	mux.HandleFunc("PATCH /scim/v2/{workspace}/Groups/{id}", s.scimGroup)
	mux.HandleFunc("PUT /scim/v2/{workspace}/Groups/{id}", s.scimGroup)
	mux.HandleFunc("DELETE /scim/v2/{workspace}/Groups/{id}", s.scimGroup)
	mux.HandleFunc("POST /scim/v2/{workspace}/Bulk", s.scimBulk)
	mux.HandleFunc("POST /scim/v2/{workspace}/Users/.search", s.scimSearch)
	mux.HandleFunc("POST /scim/v2/{workspace}/Groups/.search", s.scimSearch)
	mux.HandleFunc("POST /scim/v2/{workspace}/.search", s.scimSearch)
	mux.HandleFunc("/scim/v2/{workspace}/{rest...}", s.scimUnknown)
	mux.HandleFunc("PUT /api/integrations/{provider}", supportedIntegrationHandler(s.connectIntegration))
	mux.HandleFunc("GET /api/jira/links", s.listJiraLinks)
	mux.HandleFunc("POST /api/jira/links", s.createJiraLink)
	mux.HandleFunc("PATCH /api/jira/links/{id}", s.updateJiraLink)
	mux.HandleFunc("DELETE /api/jira/links/{id}", s.deleteJiraLink)
	mux.HandleFunc("GET /api/jira/remote/projects", s.listJiraRemoteProjects)
	mux.HandleFunc("GET /api/jira/remote/projects/{projectId}/statuses", s.listJiraRemoteStatuses)
	mux.HandleFunc("GET /api/application-policies", s.listApplicationPolicies)
	mux.HandleFunc("GET /api/application-policies/{id}/authorization", s.connectorAuthStatus)
	mux.HandleFunc("POST /api/application-policies/{id}/oauth/start", s.startConnectorOAuth)
	mux.HandleFunc("DELETE /api/application-policies/{id}/authorization", s.disconnectConnectorOAuth)
	mux.HandleFunc("PUT /api/application-policies/{id}/headers", s.saveConnectorHeaders)
	mux.HandleFunc("POST /api/application-policies/{id}/connect", s.connectConnector)
	mux.HandleFunc("GET /api/connector-oauth/callback", s.finishConnectorOAuth)
	mux.HandleFunc("GET /api/connector-oauth/client-metadata", s.connectorClientMetadata)
	mux.HandleFunc("PUT /api/application-policies", s.saveApplicationPolicy)
	mux.HandleFunc("DELETE /api/application-policies/{id}", s.deleteApplicationPolicy)
	mux.HandleFunc("POST /api/integrations/{provider}/oauth/start", supportedIntegrationHandler(s.startIntegrationOAuth))
	mux.HandleFunc("GET /api/integrations/{provider}/oauth/callback", supportedIntegrationHandler(s.finishIntegrationOAuth))
	mux.HandleFunc("POST /api/integrations/{provider}/oauth/finish", supportedIntegrationHandler(s.finishIntegrationOAuthJSON))
	mux.HandleFunc("POST /api/integrations/{provider}/{id}/oauth/refresh", supportedIntegrationHandler(s.refreshIntegrationOAuth))
	mux.HandleFunc("DELETE /api/integrations/{provider}/{id}/oauth/token", supportedIntegrationHandler(s.revokeIntegrationOAuth))
	mux.HandleFunc("DELETE /api/integrations/{provider}", supportedIntegrationHandler(s.disconnectIntegration))
	mux.HandleFunc("POST /api/integrations/{provider}/webhook", supportedIntegrationHandler(s.codeWebhook))
	s.registerChatIntegrationRoutes(mux)
	mux.HandleFunc("POST /api/integrations/{provider}/{id}/chat/webhook", s.handleChatWebhook)
	s.registerChatMessageActionRoutes(mux)
	mux.HandleFunc("POST /api/integrations/{provider}/test", supportedIntegrationHandler(s.testIntegrationConnection))
	mux.HandleFunc("POST /api/integrations/{provider}/{id}/test", supportedIntegrationHandler(s.testIntegrationConnection))
	mux.HandleFunc("POST /api/integrations/gitlab/{id}/token", s.updateGitLabToken)
	mux.HandleFunc("POST /api/integrations/gitlab/{id}/token/rotate", s.rotateGitLabToken)
	mux.HandleFunc("PUT /api/integrations/gitlab/{id}/token/rotation", s.setGitLabRotation)
	mux.HandleFunc("PATCH /api/integrations/{provider}/{id}", supportedIntegrationHandler(s.updateIntegration))
	mux.HandleFunc("DELETE /api/integrations/{provider}/{id}", supportedIntegrationHandler(s.disconnectIntegrationConnection))
	mux.HandleFunc("POST /api/integration-deliveries", s.createIntegrationDelivery)
	mux.HandleFunc("POST /api/integration-deliveries/{id}/retry", s.retryIntegrationDelivery)
	mux.HandleFunc("POST /api/git-automations", s.upsertGitAutomation)
	mux.HandleFunc("PUT /api/git-automations/{id}", s.upsertGitAutomation)
	mux.HandleFunc("DELETE /api/git-automations/{id}", s.deleteGitAutomation)
	mux.HandleFunc("POST /api/target-branches", s.upsertTargetBranch)
	mux.HandleFunc("PUT /api/target-branches/{id}", s.upsertTargetBranch)
	mux.HandleFunc("DELETE /api/target-branches/{id}", s.deleteTargetBranch)
	mux.HandleFunc("GET /api/attachments/by-url", s.findAttachmentsByURL)
	mux.HandleFunc("GET /api/reviews", s.listReviews)
	mux.HandleFunc("GET /api/reviews/{id}", s.getReview)
	mux.HandleFunc("PATCH /api/reviews/{id}", s.updateReview)
	mux.HandleFunc("PUT /api/reviews/{id}/previews", s.putReviewPreview)
	mux.HandleFunc("POST /api/reviews/{id}/submit", s.submitReview)
	mux.HandleFunc("POST /api/reviews/{id}/comments", s.commentOnReview)
	mux.HandleFunc("POST /api/reviews/{id}/reactions", s.toggleReviewReaction)
	mux.HandleFunc("POST /api/reviews/{id}/comment-attachments", s.createReviewCommentAttachment)
	mux.HandleFunc("PATCH /api/reviews/{id}/comments/{commentId}", s.resolveReviewThread)
	mux.HandleFunc("POST /api/reviews/{id}/sync", s.syncReviewFromCodeHost)
	mux.HandleFunc("GET /api/reviews/import", s.getReviewImport)
	mux.HandleFunc("POST /api/reviews/import", s.importReviewsFromCodeHosts)
	mux.HandleFunc("PATCH /api/reviews/import", s.updateReviewImport)
	mux.HandleFunc("POST /api/sla-rules", s.createSLARule)
	mux.HandleFunc("POST /api/sla-rules/reorder", s.reorderSLARules)
	mux.HandleFunc("PATCH /api/sla-rules/{id}", s.updateSLARule)
	mux.HandleFunc("DELETE /api/sla-rules/{id}", s.deleteSLARule)
	mux.HandleFunc("PUT /api/sla-settings", s.updateSLASettings)
	mux.HandleFunc("PUT /api/project-update-settings", s.updateProjectUpdateSettings)
	mux.HandleFunc("POST /api/drafts", s.createDraft)
	mux.HandleFunc("GET /api/drafts", s.listDrafts)
	mux.HandleFunc("DELETE /api/drafts", s.deleteAllDrafts)
	mux.HandleFunc("PATCH /api/drafts/{id}", s.updateDraft)
	mux.HandleFunc("DELETE /api/drafts/{id}", s.deleteDraft)
	mux.HandleFunc("PUT /api/favorites/{type}/{id}", s.addFavorite)
	mux.HandleFunc("GET /api/resource-preferences", s.resourcePreferences)
	mux.HandleFunc("PATCH /api/favorites/{type}/{id}", s.updateFavorite)
	mux.HandleFunc("DELETE /api/favorites/{type}/{id}", s.removeFavorite)
	mux.HandleFunc("POST /api/favorite-folders", s.createFavoriteFolder)
	mux.HandleFunc("PATCH /api/favorite-folders/{id}", s.updateFavoriteFolder)
	mux.HandleFunc("DELETE /api/favorite-folders/{id}", s.deleteFavoriteFolder)
	mux.HandleFunc("PUT /api/subscriptions/{type}/{id}", s.addSubscription)
	mux.HandleFunc("DELETE /api/subscriptions/{type}/{id}", s.removeSubscription)
	mux.HandleFunc("POST /api/trash/{id}/restore", s.restoreTrashEntry)
	mux.HandleFunc("DELETE /api/trash/{id}", s.purgeTrashEntry)
	mux.HandleFunc("POST /api/imports/preview", s.previewImport)
	mux.HandleFunc("POST /api/imports/{id}/commit", s.commitImport)
	mux.HandleFunc("GET /api/imports", s.listImports)
	mux.HandleFunc("GET /api/imports/{id}", s.getImport)
	mux.HandleFunc("POST /api/imports/{id}/cancel", s.cancelImport)
	mux.HandleFunc("POST /api/imports/{id}/retry", s.retryImport)
	mux.HandleFunc("POST /api/imports/{id}/resume", s.resumeImport)
	mux.HandleFunc("POST /api/exports", s.createExport)
	mux.HandleFunc("GET /api/exports", s.listExports)
	mux.HandleFunc("GET /api/exports/{id}", s.getExport)
	mux.HandleFunc("POST /api/exports/{id}/retry", s.retryExport)
	mux.Handle("GET /api/exports/{id}/download", detachLegacyDownload(http.HandlerFunc(s.downloadExport)))
	mux.HandleFunc("GET /api/migrations", s.listMigrations)
	mux.HandleFunc("POST /api/migrations/preview", s.previewMigration)
	mux.HandleFunc("GET /api/migrations/{id}", s.getMigration)
	mux.HandleFunc("GET /api/migrations/{id}/manifest", s.downloadMigrationManifest)
	mux.HandleFunc("PATCH /api/migrations/{id}/mappings", s.updateMigrationMappings)
	mux.HandleFunc("POST /api/migrations/{id}/invite-users", s.inviteMigrationUsers)
	mux.HandleFunc("POST /api/migrations/{id}/linear/scan", s.scanLinearMigrationTarget)
	mux.HandleFunc("POST /api/migrations/{id}/execute", s.executeMigration)
	mux.HandleFunc("POST /api/migrations/{id}/rollback", s.rollbackMigration)
	mux.HandleFunc("GET /api/migrations/bundle", s.downloadMigrationBundle)
	mux.HandleFunc("GET /api/analytics/overview", s.workspaceAnalytics)
	mux.HandleFunc("GET /api/dashboards", s.listDashboards)
	mux.HandleFunc("POST /api/dashboards", s.createDashboard)
	mux.HandleFunc("PATCH /api/dashboards/{id}", s.updateDashboard)
	mux.HandleFunc("DELETE /api/dashboards/{id}", s.deleteDashboard)
	mux.HandleFunc("GET /api/dashboards/{id}/results", s.dashboardResults)
	mux.HandleFunc("POST /api/dashboards/{id}/preview", s.previewDashboardWidget)
	mux.HandleFunc("GET /api/dashboards/{id}/export", s.exportDashboard)
	mux.HandleFunc("PUT /api/dashboards/{id}/subscription", s.subscribeDashboard)
	mux.HandleFunc("DELETE /api/dashboards/{id}/subscription", s.subscribeDashboard)
	mux.HandleFunc("POST /api/dashboards/{id}/share", s.shareDashboard)
	mux.HandleFunc("DELETE /api/dashboards/{id}/share", s.shareDashboard)
	mux.HandleFunc("GET /api/shared/dashboards/{token}", s.getSharedDashboard)
	mux.HandleFunc("GET /api/posts", s.listPosts)
	mux.HandleFunc("POST /api/posts", s.createPost)
	mux.HandleFunc("PATCH /api/posts/{id}", s.updatePost)
	mux.HandleFunc("DELETE /api/posts/{id}", s.deletePost)
	mux.HandleFunc("GET /api/feed", s.listFeedItems)
	mux.HandleFunc("GET /api/meetings", s.listMeetings)
	mux.HandleFunc("POST /api/meetings", s.createMeeting)
	mux.HandleFunc("PATCH /api/meetings/{id}", s.updateMeeting)
	mux.HandleFunc("DELETE /api/meetings/{id}", s.deleteMeeting)
	mux.HandleFunc("GET /api/search/semantic", s.semanticSearch)
	mux.HandleFunc("POST /api/ai/issue-filter", s.aiIssueFilter)
	mux.HandleFunc("GET /api/search/filter-suggestions", s.filterSuggestions)
	mux.HandleFunc("GET /api/projects/{id}/relations", s.listProjectRelations)
	mux.HandleFunc("POST /api/projects/{id}/relations", s.createProjectRelation)
	mux.HandleFunc("PATCH /api/projects/{id}/relations/{relationId}", s.updateProjectRelation)
	mux.HandleFunc("DELETE /api/projects/{id}/relations/{relationId}", s.deleteProjectRelation)
	mux.HandleFunc("GET /api/projects/{id}/history", s.projectHistory)
	mux.HandleFunc("GET /api/initiatives/{id}/relations", s.listInitiativeRelations)
	mux.HandleFunc("POST /api/initiatives/{id}/relations", s.createInitiativeRelation)
	mux.HandleFunc("PATCH /api/initiatives/{id}/relations/{relationId}", s.updateInitiativeRelation)
	mux.HandleFunc("DELETE /api/initiatives/{id}/relations/{relationId}", s.deleteInitiativeRelation)
	mux.HandleFunc("GET /api/initiatives/{id}/history", s.initiativeHistory)
	mux.HandleFunc("GET /api/documents/{id}/drafts", s.listDocumentDrafts)
	mux.HandleFunc("POST /api/documents/{id}/drafts", s.createDocumentDraft)
	mux.HandleFunc("PATCH /api/documents/{id}/drafts/{draftId}", s.updateDocumentDraft)
	mux.HandleFunc("DELETE /api/documents/{id}/drafts/{draftId}", s.deleteDocumentDraft)
	mux.HandleFunc("POST /api/documents/{id}/drafts/{draftId}/publish", s.publishDocumentDraft)
	mux.HandleFunc("GET /api/documents/{id}/history", s.documentContentHistory)
	s.registerScaleRoutes(mux)
	mux.HandleFunc("POST /api/workspace/documents/{id}/revisions/import", s.importDocumentRevision)
	mux.HandleFunc("GET /api/customer-taxonomy", s.listCustomerTaxonomy)
	mux.HandleFunc("POST /api/customer-statuses", s.createCustomerTaxonomy)
	mux.HandleFunc("PATCH /api/customer-statuses/{id}", s.updateCustomerTaxonomy)
	mux.HandleFunc("DELETE /api/customer-statuses/{id}", s.deleteCustomerTaxonomy)
	mux.HandleFunc("POST /api/customer-tiers", s.createCustomerTaxonomy)
	mux.HandleFunc("PATCH /api/customer-tiers/{id}", s.updateCustomerTaxonomy)
	mux.HandleFunc("DELETE /api/customer-tiers/{id}", s.deleteCustomerTaxonomy)
	mux.HandleFunc("POST /api/customer-requests/{id}/archive", s.archiveCustomerNeed)
	mux.HandleFunc("DELETE /api/customer-requests/{id}/archive", s.archiveCustomerNeed)
	mux.HandleFunc("GET /api/releases/{id}/notes", s.listReleaseNotes)
	mux.HandleFunc("POST /api/releases/{id}/notes", s.createReleaseNote)
	mux.HandleFunc("PATCH /api/releases/{id}/notes/{noteId}", s.updateReleaseNote)
	mux.HandleFunc("DELETE /api/releases/{id}/notes/{noteId}", s.deleteReleaseNote)
	mux.HandleFunc("GET /api/releases/{id}/history", s.releaseHistory)
	mux.HandleFunc("GET /api/teams/{id}/resources", s.listTeamResources)
	mux.HandleFunc("POST /api/teams/{id}/resource-sections", s.createTeamResourceSection)
	mux.HandleFunc("PATCH /api/teams/{id}/resource-sections/{sectionId}", s.updateTeamResourceSection)
	mux.HandleFunc("DELETE /api/teams/{id}/resource-sections/{sectionId}", s.deleteTeamResourceSection)
	mux.HandleFunc("POST /api/teams/{id}/resources", s.createTeamPinnedResource)
	mux.HandleFunc("PATCH /api/teams/{id}/resources/{resourceId}", s.updateTeamResource)
	mux.HandleFunc("DELETE /api/teams/{id}/resources/{resourceId}", s.deleteTeamResource)
	mux.HandleFunc("GET /api/agent/activities", s.listAgentActivities)
	mux.HandleFunc("POST /api/agent/activities", s.createAgentActivity)
	mux.HandleFunc("PATCH /api/agent/activities/{id}", s.updateAgentActivity)
	mux.HandleFunc("GET /api/ai/conversations", s.listAIConversations)
	mux.HandleFunc("POST /api/ai/conversations", s.createAIConversation)
	mux.HandleFunc("PATCH /api/ai/conversations/{id}", s.updateAIConversation)
	mux.HandleFunc("POST /api/ai/prompt-progress", s.createAIPromptProgress)
	mux.HandleFunc("GET /api/issue-suggestions", s.previewIssueSuggestions)
	mux.Handle("GET /api/bootstrap", detachLegacyDownload(http.HandlerFunc(s.bootstrap)))
	mux.HandleFunc("PUT /api/workspace/project-display-default", s.updateProjectDisplayDefault)
	mux.HandleFunc("PUT /api/workspace/settings", s.updateWorkspaceSettings)
	mux.HandleFunc("GET /api/notifications", s.listNotifications)
	mux.HandleFunc("PATCH /api/notifications/{id}", s.updateNotification)
	mux.HandleFunc("POST /api/notifications/batch", s.batchNotifications)
	mux.HandleFunc("GET /api/push-subscriptions", s.listPushSubscriptions)
	mux.HandleFunc("POST /api/push-subscriptions", s.createPushSubscription)
	mux.HandleFunc("DELETE /api/push-subscriptions/{id}", s.deletePushSubscription)
	mux.HandleFunc("GET /api/workflows", s.listWorkflowDefinitions)
	mux.HandleFunc("POST /api/workflows", s.createWorkflowDefinition)
	mux.HandleFunc("PATCH /api/workflows/{id}", s.updateWorkflowDefinition)
	mux.HandleFunc("DELETE /api/workflows/{id}", s.deleteWorkflowDefinition)
	mux.HandleFunc("POST /api/workflows/{id}/run", s.runWorkflowDefinition)
	mux.HandleFunc("GET /api/workflow-runs", s.listWorkflowRuns)
	mux.HandleFunc("POST /api/workflow-runs/{runId}/retry", s.retryWorkflowRun)
	mux.HandleFunc("GET /api/notification-preferences", s.getNotificationPreferences)
	mux.HandleFunc("PATCH /api/notification-preferences", s.updateNotificationPreferences)
	mux.HandleFunc("GET /api/notification-deliveries", s.listNotificationDeliveries)
	mux.HandleFunc("POST /api/notification-deliveries/{id}/retry", s.retryNotificationDelivery)
	mux.HandleFunc("POST /api/desktop-notifications/ack", s.acknowledgeDesktopNotifications)
	mux.HandleFunc("POST /api/views", s.createSavedView)
	mux.HandleFunc("PATCH /api/views/{id}", s.updateSavedView)
	mux.HandleFunc("DELETE /api/views/{id}", s.deleteSavedView)
	mux.HandleFunc("POST /api/views/{id}/share", s.shareSavedView)
	mux.HandleFunc("DELETE /api/views/{id}/share", s.unshareSavedView)
	mux.HandleFunc("GET /api/shared/views/{token}", s.getSharedView)
	mux.HandleFunc("POST /api/issues/{id}/share", s.shareIssue)
	mux.HandleFunc("DELETE /api/issues/{id}/share", s.unshareIssue)
	mux.HandleFunc("GET /api/shared/issues/{token}", s.getSharedIssue)
	mux.HandleFunc("GET /api/issues", s.listIssues)
	mux.HandleFunc("GET /api/application-installations", s.listApplicationInstallations)
	mux.HandleFunc("POST /api/application-installations", s.configureApplicationInstallation)
	mux.HandleFunc("PATCH /api/application-installations/{id}", s.configureApplicationInstallation)
	mux.HandleFunc("DELETE /api/application-installations/{id}", s.uninstallApplicationInstallation)
	mux.HandleFunc("GET /api/oauth/installation-teams", s.applicationConsentTeams)
	mux.HandleFunc("GET /api/agent-tasks", s.listApplicationAgentTasks)
	mux.HandleFunc("GET /api/agent-tasks/{id}", s.getApplicationAgentTask)
	mux.HandleFunc("POST /api/agent-tasks/{id}/activities", s.appendApplicationAgentActivity)
	mux.HandleFunc("POST /api/agent-tasks/{id}/archive", s.archiveApplicationAgentTask)
	mux.HandleFunc("POST /api/agent-tasks", s.createApplicationAgentTask)
	mux.HandleFunc("PATCH /api/agent-tasks/{id}", s.updateApplicationAgentTask)
	mux.HandleFunc("GET /api/issue-records", s.listIssueRecords)
	mux.HandleFunc("POST /api/issue-records", s.createIssueRecord)
	mux.HandleFunc("POST /api/issue-records/batch", s.issueRecordAlias(s.batchUpdate))
	mux.HandleFunc("POST /api/issue-records/batch/delete", s.issueRecordAlias(s.deleteIssue))
	mux.HandleFunc("GET /api/issue-records/project-summary", s.issueRecordProjectSummary)
	mux.Handle("GET /api/issue-records/bootstrap", s.batchIssueBootstrap(http.HandlerFunc(s.issueRecordsBootstrap)))
	mux.HandleFunc("GET /api/issue-records/groups", s.listIssueRecordGroups)
	mux.HandleFunc("GET /api/issue-records/search-ids", s.searchIssueRecordIDs)
	mux.HandleFunc("GET /api/issue-records/{id}", s.getIssueRecord)
	mux.HandleFunc("GET /api/issue-records/{id}/context", s.getIssueRecordContext)
	mux.HandleFunc("GET /api/issue-records/{id}/history", s.getIssueRecordHistory)
	mux.HandleFunc("GET /api/issue-records/{id}/related", s.getIssueRecordRelated)
	mux.HandleFunc("GET /api/issue-records/{id}/similar", s.getIssueRecordSimilar)
	mux.HandleFunc("POST /api/issue-records/visibility", s.issueRecordVisibility)
	mux.HandleFunc("PATCH /api/issue-records/{id}", s.updateIssueRecord)
	mux.HandleFunc("DELETE /api/issue-records/{id}", s.issueRecordAlias(s.deleteIssue))
	mux.HandleFunc("POST /api/issue-records/{id}/share", s.issueRecordAlias(s.shareIssue))
	mux.HandleFunc("DELETE /api/issue-records/{id}/share", s.issueRecordAlias(s.unshareIssue))
	mux.HandleFunc("GET /api/issue-records/{id}/permissions", s.issueRecordAlias(s.listIssuePermissions))
	mux.HandleFunc("PUT /api/issue-records/{id}/permissions", s.issueRecordAlias(s.replaceIssuePermissions))
	mux.HandleFunc("PATCH /api/issue-records/{id}/permissions/{permissionId}", s.issueRecordAlias(s.updateIssuePermission))
	mux.HandleFunc("DELETE /api/issue-records/{id}/permissions/{permissionId}", s.issueRecordAlias(s.deleteIssuePermission))
	mux.HandleFunc("POST /api/issue-records/{id}/reactions", s.discussionRoute(s.issueRecordAlias(s.toggleIssueReaction), s.toggleIssueReaction))
	mux.HandleFunc("POST /api/issue-records/{id}/comments", s.discussionRoute(s.issueRecordAlias(s.createComment), s.createComment))
	mux.HandleFunc("PUT /api/issue-records/{id}/comments/{commentId}/subscription", s.discussionRoute(s.issueRecordAlias(s.setThreadSubscription), s.setThreadSubscription))
	mux.HandleFunc("DELETE /api/issue-records/{id}/comments/{commentId}/subscription", s.discussionRoute(s.issueRecordAlias(s.clearThreadSubscription), s.clearThreadSubscription))
	mux.HandleFunc("PATCH /api/issue-records/{id}/comments/{commentId}", s.discussionRoute(s.issueRecordAlias(s.updateComment), s.updateComment))
	mux.HandleFunc("DELETE /api/issue-records/{id}/comments/{commentId}", s.discussionRoute(s.issueRecordAlias(s.deleteComment), s.deleteComment))
	mux.HandleFunc("POST /api/issue-records/{id}/comments/{commentId}/reactions", s.discussionRoute(s.issueRecordAlias(s.toggleCommentReaction), s.toggleCommentReaction))
	mux.HandleFunc("POST /api/issue-records/{id}/relations", s.issueRecordAlias(s.createRelation))
	mux.HandleFunc("DELETE /api/issue-records/{id}/relations/{relationId}", s.issueRecordAlias(s.deleteRelation))
	mux.HandleFunc("POST /api/issue-records/{id}/attachments", s.issueRecordAlias(s.createAttachment))
	mux.HandleFunc("POST /api/issue-records/{id}/attachments/from-url", s.issueRecordAlias(s.createAttachmentFromURL))
	mux.HandleFunc("POST /api/issue-records/{id}/links", s.issueRecordAlias(s.createIssueLink))
	mux.HandleFunc("DELETE /api/issue-records/{id}/attachments/{attachmentId}", s.issueRecordAlias(s.deleteAttachment))
	mux.HandleFunc("POST /api/issue-records/{id}/reminders", s.issueRecordAlias(s.createIssueReminder))
	mux.HandleFunc("POST /api/issue-records/{id}/loop-runs", s.issueRecordAlias(s.createIssueLoopRun))
	mux.HandleFunc("PUT /api/issue-records/{id}/releases", s.issueRecordAlias(s.setIssueReleases))
	mux.HandleFunc("POST /api/issue-records/{id}/suggestions/refresh", s.issueRecordAlias(s.refreshIssueSuggestions))
	mux.HandleFunc("GET /api/issue-records/{id}/suggestions", s.listIssueSuggestions)
	mux.HandleFunc("POST /api/issue-records/{id}/suggestions/{suggestionId}/accept", s.issueRecordAlias(s.acceptIssueSuggestion))
	mux.HandleFunc("POST /api/issue-records/{id}/suggestions/{suggestionId}/dismiss", s.issueRecordAlias(s.dismissIssueSuggestion))
	mux.HandleFunc("POST /api/issues", s.createIssue)
	mux.HandleFunc("POST /api/issues/{id}/suggestions/refresh", s.refreshIssueSuggestions)
	mux.HandleFunc("GET /api/issues/{id}/suggestions", s.listIssueSuggestions)
	mux.HandleFunc("POST /api/issues/{id}/suggestions/{suggestionId}/accept", s.acceptIssueSuggestion)
	mux.HandleFunc("POST /api/issues/{id}/suggestions/{suggestionId}/dismiss", s.dismissIssueSuggestion)
	mux.HandleFunc("GET /api/issues/{id}/permissions", s.listIssuePermissions)
	mux.HandleFunc("PUT /api/issues/{id}/permissions", s.replaceIssuePermissions)
	mux.HandleFunc("PATCH /api/issues/{id}/permissions/{permissionId}", s.updateIssuePermission)
	mux.HandleFunc("DELETE /api/issues/{id}/permissions/{permissionId}", s.deleteIssuePermission)
	mux.HandleFunc("PATCH /api/teams/{id}/cycle-settings", s.updateCycleSettings)
	mux.HandleFunc("DELETE /api/teams/{id}/cycles", s.deleteTeamCycles)
	mux.HandleFunc("GET /api/teams/{id}/states", s.listWorkflowStates)
	mux.HandleFunc("POST /api/teams/{id}/states", s.createWorkflowState)
	mux.HandleFunc("PATCH /api/teams/{id}/states/{stateId}", s.updateWorkflowState)
	mux.HandleFunc("DELETE /api/teams/{id}/states/{stateId}", s.deleteWorkflowState)
	mux.HandleFunc("POST /api/teams/{id}/states/reorder", s.reorderWorkflowStates)
	mux.HandleFunc("GET /api/teams/{id}/settings", s.getTeamSettings)
	mux.HandleFunc("GET /api/teams/{id}/triage-responsibilities", s.listTriageResponsibilities)
	mux.HandleFunc("POST /api/teams/{id}/triage-responsibilities", s.createTriageResponsibility)
	mux.HandleFunc("PATCH /api/teams/{id}/triage-responsibilities/{responsibilityId}", s.updateTriageResponsibility)
	mux.HandleFunc("DELETE /api/teams/{id}/triage-responsibilities/{responsibilityId}", s.deleteTriageResponsibility)
	mux.HandleFunc("GET /api/teams/{id}/triage-rules", s.listTriageRules)
	mux.HandleFunc("POST /api/teams/{id}/triage-rules", s.createTriageRule)
	mux.HandleFunc("PATCH /api/teams/{id}/triage-rules/{ruleId}", s.updateTriageRule)
	mux.HandleFunc("DELETE /api/teams/{id}/triage-rules/{ruleId}", s.deleteTriageRule)
	mux.HandleFunc("GET /api/teams/{id}/email-intake-addresses", s.listEmailIntakeAddresses)
	mux.HandleFunc("POST /api/teams/{id}/email-intake-addresses", s.createEmailIntakeAddress)
	mux.HandleFunc("PATCH /api/teams/{id}/email-intake-addresses/{addressId}", s.updateEmailIntakeAddress)
	mux.HandleFunc("POST /api/teams/{id}/email-intake-addresses/{addressId}/verify", s.verifyEmailIntakeAddress)
	mux.HandleFunc("POST /api/teams/{id}/email-intake-addresses/{addressId}/rotate", s.rotateEmailIntakeAddress)
	mux.HandleFunc("DELETE /api/teams/{id}/email-intake-addresses/{addressId}", s.deleteEmailIntakeAddress)
	mux.HandleFunc("PATCH /api/teams/{id}/settings", s.updateStructuredTeamSettings)
	mux.HandleFunc("GET /api/teams/{id}/templates", s.listIssueTemplates)
	mux.HandleFunc("POST /api/teams/{id}/templates", s.createIssueTemplate)
	mux.HandleFunc("PATCH /api/teams/{id}/templates/{templateId}", s.updateIssueTemplate)
	mux.HandleFunc("DELETE /api/teams/{id}/templates/{templateId}", s.deleteIssueTemplate)
	mux.HandleFunc("GET /api/teams/{id}/recurring-issues", s.listTeamRecurringIssues)
	mux.HandleFunc("POST /api/teams/{id}/recurring-issues", s.createTeamRecurringIssue)
	mux.HandleFunc("GET /api/teams/{id}/labels", s.listTeamLabels)
	mux.HandleFunc("POST /api/teams/{id}/labels", s.createTeamLabel)
	mux.HandleFunc("PATCH /api/teams/{id}/labels/{labelId}", s.updateTeamLabel)
	mux.HandleFunc("DELETE /api/teams/{id}/labels/{labelId}", s.deleteTeamLabel)
	mux.HandleFunc("DELETE /api/teams/{id}/label-groups/{groupId}", s.deleteTeamLabelGroup)
	mux.HandleFunc("PATCH /api/cycles/{id}", s.updateCycle)
	mux.HandleFunc("GET /api/cycles/{id}/capacity", s.getCycleCapacity)
	mux.HandleFunc("GET /api/cycles/{id}/graph", s.getCycleGraph)
	mux.HandleFunc("PUT /api/cycles/{id}/capacity", s.updateCycleCapacity)
	mux.HandleFunc("POST /api/cycles/{id}/start", s.startCycle)
	mux.HandleFunc("POST /api/cycles/{id}/resources", s.createCycleResource)
	mux.HandleFunc("DELETE /api/cycles/{id}/resources/{resourceId}", s.deleteCycleResource)
	mux.HandleFunc("POST /api/cycles/{id}/calendar-token", s.cycleCalendarToken)
	mux.HandleFunc("GET /api/calendar/cycles/{id}", s.cycleCalendar)
	mux.HandleFunc("GET /api/projects", connectionOr(s.listProjectRecords, s.listProjectsConnection))
	mux.HandleFunc("POST /api/projects", s.createProject)
	mux.HandleFunc("PATCH /api/projects/{id}", s.updatePortfolioProject)
	mux.HandleFunc("DELETE /api/projects/{id}", s.deleteProject)
	mux.HandleFunc("POST /api/projects/{id}/reminders", s.createProjectReminder)
	mux.HandleFunc("POST /api/projects/{id}/resources", s.createProjectResource)
	mux.HandleFunc("PATCH /api/projects/{id}/resources/{resourceId}", s.updateProjectResource)
	mux.HandleFunc("DELETE /api/projects/{id}/resources/{resourceId}", s.deleteProjectResource)
	mux.HandleFunc("POST /api/projects/{id}/milestones", s.createProjectMilestone)
	mux.HandleFunc("POST /api/projects/{id}/milestones/reorder", s.reorderProjectMilestones)
	mux.HandleFunc("PATCH /api/projects/{id}/milestones/{milestoneId}", s.updateProjectMilestone)
	mux.HandleFunc("DELETE /api/projects/{id}/milestones/{milestoneId}", s.deleteProjectMilestone)
	mux.HandleFunc("POST /api/projects/{id}/comments", s.createProjectComment)
	mux.HandleFunc("PATCH /api/projects/{id}/comments/{commentId}", s.updateProjectComment)
	mux.HandleFunc("DELETE /api/projects/{id}/comments/{commentId}", s.deleteProjectComment)
	mux.HandleFunc("POST /api/projects/{id}/comments/{commentId}/reactions", s.toggleProjectCommentReaction)
	mux.HandleFunc("PUT /api/projects/{id}/comments/{commentId}/subscription", projectRecordHandler("project", "comment", s.setProjectThreadSubscription))
	mux.HandleFunc("DELETE /api/projects/{id}/comments/{commentId}/subscription", projectRecordHandler("project", "comment", s.clearProjectThreadSubscription))
	mux.HandleFunc("POST /api/projects/{id}/comment-attachments", projectRecordHandler("project", "comment", s.createProjectCommentAttachment))
	mux.HandleFunc("POST /api/initiatives/{id}/comment-attachments", projectRecordHandler("initiative", "comment", s.createInitiativeCommentAttachment))
	mux.HandleFunc("POST /api/documents/{id}/attachments", s.createDocumentAttachment)
	mux.HandleFunc("GET /api/pulse/feed", s.getPulseFeed)
	mux.HandleFunc("GET /api/pulse/unread", s.getPulseUnread)
	mux.HandleFunc("POST /api/pulse/seen", s.postPulseSeen)
	mux.HandleFunc("GET /api/pulse/capabilities", s.getPulseCapabilities)
	mux.HandleFunc("GET /api/pulse/subscriptions/initiative/{id}/project-updates", s.getInitiativeProjectUpdatesSubscription)
	mux.HandleFunc("PUT /api/pulse/subscriptions/initiative/{id}/project-updates", s.setInitiativeProjectUpdatesSubscription(true))
	mux.HandleFunc("DELETE /api/pulse/subscriptions/initiative/{id}/project-updates", s.setInitiativeProjectUpdatesSubscription(false))
	mux.HandleFunc("GET /api/pulse/subscriptions/{type}/{id}", s.getPulseSubscription)
	mux.HandleFunc("PUT /api/pulse/subscriptions/{type}/{id}", s.setPulseSubscription(true))
	mux.HandleFunc("DELETE /api/pulse/subscriptions/{type}/{id}", s.setPulseSubscription(false))
	mux.HandleFunc("GET /api/pulse/summaries/{id}", s.getPulseSummary)
	mux.HandleFunc("POST /api/pulse/summaries/{id}/report", s.reportPulseSummary)
	mux.HandleFunc("GET /api/pulse/summaries/{id}/audio", s.getPulseSummaryAudio)
	mux.HandleFunc("GET /api/projects/{id}/updates", s.listProjectUpdates)
	mux.HandleFunc("GET /api/projects/{id}/updates/diff-preview", s.projectUpdateDiffPreview)
	mux.HandleFunc("GET /api/initiatives/{id}/updates", s.listInitiativeUpdates)
	mux.HandleFunc("GET /api/initiatives/{id}/updates/diff-preview", s.initiativeUpdateDiffPreview)
	mux.HandleFunc("POST /api/projects/{id}/updates", s.createProjectUpdate)
	mux.HandleFunc("PATCH /api/projects/{id}/updates/{updateId}", s.updateProjectUpdate)
	mux.HandleFunc("DELETE /api/projects/{id}/updates/{updateId}", s.deleteProjectUpdate)
	mux.HandleFunc("POST /api/projects/{id}/updates/{updateId}/comments", s.createProjectUpdateComment)
	mux.HandleFunc("POST /api/projects/{id}/updates/{updateId}/reactions", s.toggleProjectUpdateReaction)
	mux.HandleFunc("POST /api/projects/{id}/updates/{updateId}/attachments", projectRecordHandler("project", "update", s.createPulseUpdateAttachment("project")))
	mux.HandleFunc("DELETE /api/projects/{id}/updates/{updateId}/attachments/{attachmentId}", projectRecordHandler("project", "update", s.deletePulseUpdateAttachment("project")))
	mux.HandleFunc("POST /api/initiatives", s.createInitiative)
	mux.HandleFunc("PATCH /api/initiatives/{id}", s.updateInitiative)
	mux.HandleFunc("DELETE /api/initiatives/{id}", s.deleteInitiative)
	mux.HandleFunc("POST /api/initiatives/{id}/reminders", s.createInitiativeReminder)
	mux.HandleFunc("POST /api/initiatives/{id}/resources", s.createInitiativeResource)
	mux.HandleFunc("PATCH /api/initiatives/{id}/resources/{resourceId}", s.updateInitiativeResource)
	mux.HandleFunc("DELETE /api/initiatives/{id}/resources/{resourceId}", s.deleteInitiativeResource)
	mux.HandleFunc("POST /api/initiatives/{id}/comments", s.createInitiativeComment)
	mux.HandleFunc("PATCH /api/initiatives/{id}/comments/{commentId}", s.updateInitiativeComment)
	mux.HandleFunc("DELETE /api/initiatives/{id}/comments/{commentId}", s.deleteInitiativeComment)
	mux.HandleFunc("POST /api/initiatives/{id}/comments/{commentId}/reactions", s.toggleInitiativeCommentReaction)
	mux.HandleFunc("PUT /api/initiatives/{id}/comments/{commentId}/subscription", projectRecordHandler("initiative", "comment", s.setInitiativeThreadSubscription))
	mux.HandleFunc("DELETE /api/initiatives/{id}/comments/{commentId}/subscription", projectRecordHandler("initiative", "comment", s.clearInitiativeThreadSubscription))
	mux.HandleFunc("POST /api/initiatives/{id}/updates", s.createInitiativeUpdate)
	mux.HandleFunc("PATCH /api/initiatives/{id}/updates/{updateId}", s.updateInitiativeUpdate)
	mux.HandleFunc("DELETE /api/initiatives/{id}/updates/{updateId}", s.deleteInitiativeUpdate)
	mux.HandleFunc("POST /api/initiatives/{id}/updates/{updateId}/comments", s.createInitiativeUpdateComment)
	mux.HandleFunc("POST /api/initiatives/{id}/updates/{updateId}/reactions", s.toggleInitiativeUpdateReaction)
	mux.HandleFunc("POST /api/initiatives/{id}/updates/{updateId}/attachments", projectRecordHandler("initiative", "update", s.createPulseUpdateAttachment("initiative")))
	mux.HandleFunc("DELETE /api/initiatives/{id}/updates/{updateId}/attachments/{attachmentId}", projectRecordHandler("initiative", "update", s.deletePulseUpdateAttachment("initiative")))
	mux.HandleFunc("PATCH /api/issues/{id}", s.updateIssue)
	mux.HandleFunc("PUT /api/issues/{id}/releases", s.setIssueReleases)
	mux.HandleFunc("DELETE /api/issues/{id}", s.deleteIssue)
	mux.HandleFunc("POST /api/issues/{id}/reactions", s.discussionRoute(s.toggleIssueReaction, s.toggleIssueReaction))
	mux.HandleFunc("POST /api/issues/batch", s.batchUpdate)
	mux.HandleFunc("POST /api/issues/batch/delete", s.issueRecordAlias(s.deleteIssue))
	mux.HandleFunc("POST /api/issues/{id}/comments", s.discussionRoute(s.createComment, s.createComment))
	mux.HandleFunc("GET /api/issues/{id}/comment-actions", s.listCommentActions)
	mux.HandleFunc("POST /api/issues/{id}/comment-actions/{actionId}", s.resolveCommentAction)
	mux.HandleFunc("GET /api/issue-records/{id}/comment-actions", s.issueRecordAlias(s.listCommentActions))
	mux.HandleFunc("POST /api/issue-records/{id}/comment-actions/{actionId}", s.issueRecordAlias(s.resolveCommentAction))
	mux.HandleFunc("PUT /api/issues/{id}/comments/{commentId}/subscription", s.discussionRoute(s.setThreadSubscription, s.setThreadSubscription))
	mux.HandleFunc("DELETE /api/issues/{id}/comments/{commentId}/subscription", s.discussionRoute(s.clearThreadSubscription, s.clearThreadSubscription))
	mux.HandleFunc("PATCH /api/issues/{id}/comments/{commentId}", s.discussionRoute(s.updateComment, s.updateComment))
	mux.HandleFunc("DELETE /api/issues/{id}/comments/{commentId}", s.discussionRoute(s.deleteComment, s.deleteComment))
	mux.HandleFunc("POST /api/issues/{id}/comments/{commentId}/reactions", s.discussionRoute(s.toggleCommentReaction, s.toggleCommentReaction))
	mux.HandleFunc("POST /api/issues/{id}/relations", s.createRelation)
	mux.HandleFunc("DELETE /api/issues/{id}/relations/{relationId}", s.deleteRelation)
	mux.HandleFunc("POST /api/issues/{id}/attachments", s.createAttachment)
	mux.HandleFunc("POST /api/issues/{id}/attachments/from-url", s.createAttachmentFromURL)
	mux.HandleFunc("POST /api/issues/{id}/links", s.createIssueLink)
	mux.HandleFunc("POST /api/issues/{id}/reminders", s.createIssueReminder)
	mux.HandleFunc("POST /api/issues/{id}/loop-runs", s.createIssueLoopRun)
	mux.HandleFunc("DELETE /api/issues/{id}/attachments/{attachmentId}", s.deleteAttachment)
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("GET /uploads/{name}", s.serveUploadOrAsset)
	s.registerPublicAPIRoutes(mux)
	s.registerCodingRoutes(mux)

	// A person's write is marked before authentication, whose authorization
	// reads are part of its admission (write_admission.go).
	api := s.limitAuthenticatedAPI(s.withHTTPCreateReceipts(mux, mux))
	handler := s.withStaticFiles(markInteractiveWrites(boundedLegacyIssueWrites(s.limitFailedAuthentication(s.waitForContendedReads(s.projectionGate.holdProjections(s.withColdMetadataRouteMux(mux, s.authenticate(api)))))), s.store))
	securityConfig := appconfig.DefaultSecurityHeaders()
	if s.securityHeaders != nil {
		securityConfig = *s.securityHeaders
	}
	security := newSecurityHeaderPolicy(securityConfig, s.allowedOrigin, s.staticPath)
	// Handlers read the forwarding headers only as the trust settings allow
	// (request_origin.go); without configuration they read the environment.
	var forwarding *forwardingPolicy
	if s.securityHeaders != nil {
		forwarding = forwardingPolicyFromConfig(securityConfig, s.allowedOrigin)
	}
	// The issue bootstrap's first-byte bound sits inside the detached response
	// spool (which sends the status as soon as it is written) and outside
	// authentication, whose authorization can wait for metadata work.
	handler = compressAPIResponses(s.signedFileURLs(apiErrorEnvelope(boundIssueBootstrapFirstByte(requestBodyBudget(s.documentRequestBodies(stripQueryNUL(handler)))))))
	handler = s.cors(admitLegacyDownloads(mux, handler, compatibilityBootstrapBudget))
	handler = withForwardingPolicy(forwarding, withSecurityHeaders(security, recoverPanics(requestLog(mux, s.routeBrowserTelemetry(mux, handler)))))
	return pathGuard{next: telemetryHandler(s.telemetry, mux, handler, s.browserTelemetry != nil), policy: security}
}

// serverRoute reports whether path is answered by the API rather than the
// built web app.
func serverRoute(path string) bool {
	return strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/scim/") || strings.HasPrefix(path, "/uploads/") || strings.HasPrefix(path, "/.well-known/oauth-") || strings.HasPrefix(path, "/internal/") || path == "/mcp" || path == "/mcp/readonly" || path == "/oauth/register" || path == "/oauth/token" || path == "/oauth/revoke" || path == "/oauth/introspect"
}

func (s *server) withStaticFiles(next http.Handler) http.Handler {
	if s.staticPath == "" {
		return next
	}
	files := http.FileServer(http.Dir(s.staticPath))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serverRoute(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		path := strings.TrimPrefix(filepath.Clean("/"+strings.TrimPrefix(r.URL.Path, "/")), string(filepath.Separator))
		if strings.HasPrefix(strings.ToLower(filepath.ToSlash(path)), "assets/") || strings.HasPrefix(r.URL.Path, "/assets/") {
			name, ok := hashedAssetName(r.URL.Path)
			if ok && (serveDiskAsset(w, r, assetDir{path: s.staticPath}, name) || s.assets != nil && s.serveFallbackAsset(w, r, name)) {
				return
			}
			ext := strings.ToLower(filepath.Ext(path))
			fileRequest := staticAssetExtensions[ext] || ext == ".br" || ext == ".gz"
			if strings.Contains(r.URL.Path, "/../") || fileRequest && !namedPagePath(r.URL.EscapedPath()) {
				w.Header().Set("Cache-Control", "no-store")
				http.NotFound(w, r)
				return
			}
			path = "" // A workspace named assets can still have page routes.
		}
		w, finish := compressStaticResponse(w, r)
		defer finish()
		if path == "" {
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeFile(w, r, filepath.Join(s.staticPath, "index.html"))
			return
		}
		// Directories (assets/, fonts/, tour/) are not pages: a workspace whose
		// URL key matches one still gets the app.
		if info, err := os.Stat(filepath.Join(s.staticPath, path)); err == nil && !info.IsDir() {
			if r.URL.Path == "/sw.js" {
				// The worker script must always revalidate so a fix or kill switch reaches clients.
				w.Header().Set("Cache-Control", "no-cache")
			} else if strings.HasPrefix(r.URL.Path, "/fonts/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else if strings.HasPrefix(r.URL.Path, "/tour/") || strings.HasPrefix(r.URL.Path, "/email/") {
				// Tutorial clips and email images keep their names across releases.
				w.Header().Set("Cache-Control", "public, max-age=86400")
			}
			files.ServeHTTP(w, r)
			return
		}
		// A missing asset is a 404, not the app: a stale client asking for an
		// old chunk hash must see the failure instead of parsing HTML as JS.
		// Decided by extension, not prefix, since "assets" can be a URL key.
		// no-store: no cache may keep the 404 once the file is available.
		if staticAssetExtensions[strings.ToLower(filepath.Ext(path))] && !namedPagePath(r.URL.EscapedPath()) {
			w.Header().Set("Cache-Control", "no-store")
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, r, filepath.Join(s.staticPath, "index.html"))
	})
}

// Profiles and labels carry a user-chosen name in their last segment.
func namedPagePath(path string) bool {
	parts := strings.SplitN(strings.Trim(path, "/"), "/", 4)
	if len(parts) != 3 || parts[2] == "" {
		return false
	}
	switch parts[1] {
	case "profiles", "issue-label", "project-label", "initiative-label":
		return true
	}
	return false
}

var staticAssetExtensions = map[string]bool{
	".js": true, ".mjs": true, ".css": true, ".map": true, ".json": true, ".wasm": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".avif": true, ".svg": true, ".ico": true,
	".mp4": true, ".webm": true, ".txt": true, ".xml": true, ".webmanifest": true,
}

func (s *server) accountBootstrap(w http.ResponseWriter, r *http.Request) {
	var account domain.AccountBootstrap
	var err error
	if s.authDisabled {
		if s.store.BoundedMetadataEnabled() {
			read, err := s.store.BeginAccountRead(r.Context())
			if err != nil {
				respondMutation(w, err, http.StatusOK, nil)
				return
			}
			defer read.Close()
			account = read.Account
		} else {
			account = s.store.Account()
		}
	} else {
		account, err = s.store.AccountForUser(r.Context(), authUser(r).ID)
	}
	account.WorkspaceRegionSelectorEnabled = s.regionSelectorEnabled()
	account.WorkspaceDefaultRegion = s.defaultWorkspaceRegion()
	account.ChatPlatform = chatPlatform()
	if previous := r.URL.Query().Get("previousKey"); previous != "" && err == nil {
		id := s.store.WorkspaceAtPreviousKey(r.Context(), previous)
		for _, item := range account.Workspaces {
			if id != "" && item.Workspace.ID == id && item.Workspace.URLKey != previous {
				writeJSON(w, http.StatusOK, struct {
					domain.AccountBootstrap
					RenamedWorkspaceID string `json:"renamedWorkspaceId"`
				}{account, id})
				return
			}
		}
	}
	respondMutation(w, err, http.StatusOK, account)
}

func (s *server) regionSelectorEnabled() bool {
	return s.workspaceDefaultRegion == "" || s.workspaceRegionSelectorEnabled
}
func (s *server) defaultWorkspaceRegion() string {
	if s.workspaceDefaultRegion == "" {
		return "us"
	}
	return s.workspaceDefaultRegion
}

func (s *server) bootstrap(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	if r.Header.Get("X-Flow-Projection") == "issue-detail" {
		s.issueRecordsBootstrap(w, r)
		return
	}
	if s.store.BoundedMetadataEnabled() {
		s.generalBootstrapBounded(w, r)
		return
	}
	hidden, err := s.hiddenNotifications(r)
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	ctx, release, err := s.store.BeginWorkspaceRead(r.Context(), workspaceKey(r))
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	defer release()
	r = r.WithContext(ctx)
	s.setChangeCursor(w, r, workspaceKey(r))
	userID := ""
	if !s.authDisabled {
		userID = authUser(r).ID
	}
	data, err := s.store.BootstrapOutline(r.Context(), workspaceKey(r), userID)
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	if !s.authDisabled {
		store.OmitAdminPrivateTeamsFromDirectory(&data)
	}
	filterBootstrapForAPIKey(&data, r)
	s.filterCycleResources(r, &data)
	if err := s.filterPreferenceIssueTeams(r, &data); err != nil {
		issueRecordsError(w, err)
		return
	}
	if slices.ContainsFunc(data.Issues, func(issue domain.Issue) bool { return issue.AgentSessionID != "" }) {
		// Decorate a copy: the issue slice may be shared with the store snapshot.
		data.Issues = slices.Clone(data.Issues)
		if err := s.decorateAgentSessionStates(r.Context(), data.Workspace.URLKey, data.Issues); err != nil {
			issueRecordsError(w, err)
			return
		}
	}
	projectList := projectListBootstrapRequested(r)
	if projectList {
		r = captureBootstrapCredentialVisibility(r, data)
		store.ProjectListBootstrapProjection(&data)
	} else if err := s.store.PopulateReleaseProgress(r.Context(), &data); err != nil {
		issueRecordsError(w, err)
		return
	}
	// Before development members are synthesized, so both bootstraps count the same team members.
	if err := s.decorateCycleCapacity(r.Context(), &data); err != nil {
		issueRecordsError(w, err)
		return
	}
	if s.authDisabled {
		if err := s.store.ApplyTeamDefaultFavorites(r.Context(), &data, data.Viewer.ID); err != nil {
			issueRecordsError(w, err)
			return
		}
		materializeDevelopmentMembers(&data)
	}
	sanitizeBootstrap(&data)
	s.applyCalendarAway(r.Context(), &data)
	s.hideUnreadableLoops(r, &data)
	s.applyLoopRunCounts(r.Context(), data.Workspace.URLKey, data.Loops)
	if leanBootstrapRequested(r) {
		// Everything before the streamed body; the body is a pure encode of data.
		w.Header().Set("Server-Timing", fmt.Sprintf("lean;dur=%.2f", float64(time.Since(started).Microseconds())/1000))
	} else {
		w.Header().Set("Server-Timing", fmt.Sprintf("bootstrap;dur=%.2f", float64(time.Since(started).Microseconds())/1000))
	}
	scope := bootstrapStreamScope{projectList: projectList, hidden: hidden.ids}
	if !projectList {
		scope.issueDetails = planningIssueDetails(r, data)
	}
	s.writeStoredBootstrap(w, r, data, scope)
}

func sanitizeBootstrap(data *domain.Bootstrap) {
	store.OmitBootstrapProjectProgress(data)
	stripPulseSnapshots(data)
	data.ProviderJobs = nil
	delete(data.Settings, "providerJobs")
	data.TrashRetentionDays = trashRetentionDays()
	data.ChatPlatform = chatPlatform()
	data.UploadMaxBytes = uploadLimit()
	availability, _ := data.Settings["calendarAvailability"].(map[string]any)
	for i := range data.Users {
		if raw, ok := availability[data.Users[i].ID].(string); ok {
			if until, err := time.Parse(time.RFC3339, raw); err == nil && until.After(time.Now()) {
				data.Users[i].OutOfOfficeUntil = &until
			}
		}
	}
	delete(data.Settings, "applicationPolicies")
	delete(data.Settings, "pulseDeliveryCursors")
	for index := range data.Users {
		data.Users[index].JobTitle = data.UserSettings[data.Users[index].ID].JobTitle
	}
	for index := range data.Members {
		data.Members[index].User.JobTitle = data.UserSettings[data.Members[index].User.ID].JobTitle
	}
	data.Viewer.JobTitle = data.UserSettings[data.Viewer.ID].JobTitle
	applyUsernames(data)
	presentDepartedMembers(data)
	if settings, ok := data.UserSettings[data.Viewer.ID]; ok {
		data.UserSettings = map[string]domain.UserSettings{data.Viewer.ID: settings}
	} else {
		data.UserSettings = map[string]domain.UserSettings{}
	}
	// These collections have per-resource visibility rules and are served only
	// through their paginated endpoints. Keeping them in the persisted settings
	// envelope avoids a second transaction, but they must never leak through the
	// workspace bootstrap response.
	// Loop run history is served by /api/loops/{id}/runs; run counts come
	// from the run records (applyLoopRunCounts).
	if len(data.Loops) > 0 {
		loops := make([]domain.Loop, len(data.Loops))
		for index, loop := range data.Loops {
			loops[index] = presentLoop(nil, loop)
		}
		data.Loops = loops
	}
	data.LoopRuns = nil
	data.LoopVersions = nil
	data.LoopAttachments = nil
	delete(data.Settings, dashboardsSettingsKey)
	delete(data.Settings, postsSettingsKey)
	delete(data.Settings, feedSettingsKey)
	delete(data.Settings, meetingsSettingsKey)
	for index := range data.Invitations {
		data.Invitations[index].Token = ""
	}
	// The join link token is a credential for whoever may invite; everyone
	// else gets no link at all (the role comes from the viewer's own record).
	// Disabled links never expose their revoked token in bootstrap.
	if !workspacePermissionAllows(data.WorkspaceSettings, "invite", data.ViewerRole) || !data.WorkspaceSettings.InviteLinksEnabled {
		data.WorkspaceInviteLink = nil
	} else if data.WorkspaceInviteLink != nil && !data.WorkspaceInviteLink.Enabled {
		data.WorkspaceInviteLink = &domain.WorkspaceInviteLink{Enabled: false, UpdatedAt: data.WorkspaceInviteLink.UpdatedAt}
	}
	data.DocumentContentDrafts = slices.DeleteFunc(data.DocumentContentDrafts, func(item domain.DocumentContentDraft) bool { return item.UserID != data.Viewer.ID })
	data.AgentSessions = slices.DeleteFunc(data.AgentSessions, func(item domain.AgentSession) bool { return item.UserID != data.Viewer.ID || item.DeletedAt != nil })
	for index := range data.AgentSessions {
		data.AgentSessions[index] = agentSessionSummary(data.AgentSessions[index])
	}
	data.AgentSkills = slices.DeleteFunc(data.AgentSkills, func(item domain.PersonalAgentSkill) bool { return item.UserID != data.Viewer.ID })
	data.Favorites = slices.DeleteFunc(data.Favorites, func(item domain.Favorite) bool { return item.UserID != data.Viewer.ID })
	data.ProjectEstimates()
	store.OmitDirectoryExcludedTeams(data)
	data.FavoriteFolders = slices.DeleteFunc(data.FavoriteFolders, func(item domain.FavoriteFolder) bool { return item.UserID != data.Viewer.ID })
	// Passkey credentials are account-scoped. Expose only public metadata for
	// the current viewer and never serialize in-flight registration sessions.
	data.Passkeys = slices.DeleteFunc(data.Passkeys, func(item domain.Passkey) bool { return item.UserID != data.Viewer.ID })
	for index := range data.Passkeys {
		data.Passkeys[index].CredentialJSON = ""
	}
	data.PasskeyRegistrationChallenges = nil
	// Connected OAuth applications are personal approvals, not workspace
	// directory data. Keep only the viewer's records in account/bootstrap.
	data.OAuthAuthorizations = slices.DeleteFunc(data.OAuthAuthorizations, func(item domain.OAuthAuthorization) bool { return item.UserID != data.Viewer.ID })
	for index := range data.Cycles {
		data.Cycles[index].CalendarToken = ""
	}
	if !strings.EqualFold(data.ViewerRole, "admin") && !strings.EqualFold(data.ViewerRole, "owner") {
		// Credentials are workspace-scoped resources. Members may inspect only
		// keys they created; guests receive none. This keeps bootstrap useful for
		// settings while preventing credential metadata from becoming a side
		// channel for workspace enumeration.
		if data.ViewerRole == "guest" {
			data.APIKeys = []domain.APIKey{}
		} else {
			data.APIKeys = slices.DeleteFunc(data.APIKeys, func(item domain.APIKey) bool { return item.CreatorID != data.Viewer.ID })
		}
		data.OAuthApplications = []domain.OAuthApplication{}
		if data.ViewerRole == "guest" {
			data.Webhooks = []domain.Webhook{}
		} else {
			data.Webhooks = slices.DeleteFunc(data.Webhooks, func(item domain.Webhook) bool {
				return item.CreatorID != data.Viewer.ID || !webhookVisibleToBootstrap(data, item)
			})
		}
	}
	// The audit log stream has its own endpoint and page.
	data.Webhooks = slices.DeleteFunc(data.Webhooks, func(item domain.Webhook) bool { return item.AuditLog })
	for index := range data.APIKeys {
		data.APIKeys[index].SecretHash = ""
		data.APIKeys[index].ClientSecretHash = ""
		if data.APIKeys[index].Scopes != nil {
			for scopeIndex, scope := range data.APIKeys[index].Scopes {
				data.APIKeys[index].Scopes[scopeIndex] = canonicalAPIKeyScope(scope)
			}
		}
	}
	for index := range data.ReleasePipelines {
		data.ReleasePipelines[index] = publicReleasePipeline(data.ReleasePipelines[index])
	}
	for index := range data.OAuthApplications {
		data.OAuthApplications[index].ClientSecret = ""
	}
	for index := range data.IntegrationConnections {
		data.IntegrationConnections[index] = redactIntegrationConnection(data.IntegrationConnections[index])
	}
	// Failure events are listed via GET /api/webhooks/{id}/failures to keep bootstrap lean.
	data.WebhookFailureEvents = []domain.WebhookFailureEvent{}
	if !workspaceAdminRole(data.ViewerRole) {
		data.IdentityProviders = []domain.IdentityProvider{}
		data.IntegrationDeliveries = []domain.IntegrationDelivery{}
		data.GitAutomationStates = []domain.GitAutomationState{}
		data.TargetBranches = []domain.TargetBranch{}
	} else {
		if len(data.IntegrationDeliveries) > 100 {
			data.IntegrationDeliveries = data.IntegrationDeliveries[len(data.IntegrationDeliveries)-100:]
		}
		for index := range data.IntegrationDeliveries {
			data.IntegrationDeliveries[index].Payload = nil
		}
	}
	for index := range data.MigrationJobs {
		data.MigrationJobs[index].Bundle = nil
	}
	for index := range data.EmailIntakeAddresses {
		data.EmailIntakeAddresses[index].InboundTokenHash = ""
		for aliasIndex := range data.EmailIntakeAddresses[index].Aliases {
			data.EmailIntakeAddresses[index].Aliases[aliasIndex].TokenHash = ""
		}
	}
	data.PushSubscriptions = slices.DeleteFunc(data.PushSubscriptions, func(item domain.PushSubscription) bool { return item.UserID != data.Viewer.ID })
	data.ThreadSubscriptions = slices.DeleteFunc(data.ThreadSubscriptions, func(item domain.ThreadSubscription) bool { return item.UserID != data.Viewer.ID })
	for index := range data.PushSubscriptions {
		data.PushSubscriptions[index].P256DH = ""
		data.PushSubscriptions[index].Auth = ""
	}
}

// workspaceScope reports whether a label or label-group scope means the
// whole workspace rather than a single team.
func workspaceScope(scope string) bool {
	scope = strings.TrimSpace(scope)
	return scope == "" || strings.EqualFold(scope, "workspace")
}

// Count candidates by team ID before allocating the projection. This leaves
// the handoff's rows untouched without copying a whole workspace for a small
// key. Inherited links and trash payloads are checked in the fill pass.
func keyProjectionBuffer[T any](rows []T, ids func(*T) []string, allowed func(string) bool) []T {
	if len(rows) == 0 {
		return slices.Clip(rows)
	}
	n := 0
	for i := range rows {
		if teams := ids(&rows[i]); len(teams) == 0 || slices.ContainsFunc(teams, allowed) {
			n++
		}
	}
	return make([]T, 0, n)
}

// Decide roles while all parent links and grants are still present. A
// previously projected read already has its decisions from the original rows.
func filterKeyDocuments(data *domain.Bootstrap, key domain.APIKey, teams map[string]bool) map[string]bool {
	allowed := func(id string) bool { return teams[id] }
	var roles *store.DocumentRoleEvaluator
	single := len(data.Documents)+len(data.Trash) == 1
	forDocument := func(doc domain.Document) *store.DocumentRoleEvaluator {
		if roles == nil {
			view := *data
			if single {
				view = store.DocumentRolePolicy(view, doc)
			}
			roles = store.NewSelectedDocumentRoleEvaluator(view, key.Actor == "app", teams)
		}
		return roles
	}
	save := !data.DocumentRolesProjected
	data.DocumentRolesProjected = true
	kept := keyProjectionBuffer(data.Documents, func(doc *domain.Document) []string { return doc.TeamIDs }, allowed)
	var hiddenRestricted map[string]bool
	for _, doc := range data.Documents {
		evaluator := forDocument(doc)
		var keep bool
		if save {
			doc.ProjectedRole, keep = evaluator.ProjectedRole(doc)
		} else {
			keep = evaluator.WithinKeyTeams(doc)
		}
		if doc.Restricted && (!keep || projectedDocumentRole(doc) == "none") {
			if hiddenRestricted == nil {
				hiddenRestricted = make(map[string]bool)
			}
			hiddenRestricted[doc.ID] = true
		}
		if keep {
			kept = append(kept, doc)
		}
	}
	data.Documents = kept
	var policy func(domain.Document) domain.Document
	trash := keyProjectionBuffer(data.Trash, func(entry *domain.TrashEntry) []string { return entry.TeamIDs }, allowed)
	for _, entry := range data.Trash {
		if len(entry.TeamIDs) > 0 && !slices.ContainsFunc(entry.TeamIDs, allowed) {
			continue
		}
		if entry.ResourceType == "document" {
			var doc domain.Document
			if json.Unmarshal(entry.Payload, &doc) == nil {
				if !forDocument(doc).WithinKeyTeams(doc) {
					continue
				}
				if save {
					if policy == nil {
						policy = deletedDocumentPolicies(*data)
					}
					entry.ProjectedDocumentRole = roles.Role(policy(doc))
				}
			}
		}
		trash = append(trash, entry)
	}
	data.Trash = trash
	return hiddenRestricted
}

// Return the same restricted IDs for callers that restore additional resource rows.
func filterBootstrapForAPIKey(data *domain.Bootstrap, r *http.Request) map[string]bool {
	data.CommentActions = nil
	if slices.ContainsFunc(data.IssueSuggestions, domain.IssueSuggestion.IsSelfTarget) {
		data.IssueSuggestions = slices.DeleteFunc(slices.Clone(data.IssueSuggestions), domain.IssueSuggestion.IsSelfTarget)
	}
	key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	if !ok {
		return nil
	}
	filterApplicationScopeProjection(data, key)
	// Never expose other credentials through a token-authenticated bootstrap,
	// even when the token owner is a workspace admin.
	data.APIKeys = slices.DeleteFunc(data.APIKeys, func(item domain.APIKey) bool { return item.ID != key.ID })
	data.Passkeys = slices.DeleteFunc(data.Passkeys, func(item domain.Passkey) bool { return item.UserID != key.CreatorID })
	for index := range data.Passkeys {
		data.Passkeys[index].CredentialJSON = ""
	}
	data.WebhookFailureEvents = []domain.WebhookFailureEvent{}
	if !apiKeyHasScope(key, "admin") {
		data.OAuthApplications = []domain.OAuthApplication{}
		data.Webhooks = []domain.Webhook{}
		data.IdentityProviders = []domain.IdentityProvider{}
		data.IntegrationDeliveries = []domain.IntegrationDelivery{}
	}
	// Personal authorizations belong to the user who approved them. A bearer
	// key may only see the authorization that minted that key, never another
	// user's connected applications.
	data.OAuthAuthorizations = slices.DeleteFunc(data.OAuthAuthorizations, func(item domain.OAuthAuthorization) bool {
		return key.AuthorizationID == "" || item.ID != key.AuthorizationID
	})
	if !apiKeyTeamRestrictionSelected(key) {
		return nil
	}
	teams := apiKeyTeamSet(key)
	allowed := func(id string) bool { return teams[id] }
	var hiddenRestricted map[string]bool
	if len(data.Documents) > 0 || len(data.Trash) > 0 {
		hiddenRestricted = filterKeyDocuments(data, key, teams)
	}
	data.Teams = slices.DeleteFunc(data.Teams, func(item domain.Team) bool { return !allowed(item.ID) })
	data.States = slices.DeleteFunc(data.States, func(item domain.WorkflowState) bool { return item.TeamID != "" && !allowed(item.TeamID) })
	// Labels and label groups share one scope convention: empty or
	// "workspace" (any case, surrounding space ignored) is workspace-wide;
	// anything else is a team ID that must be on the key's allow-list.
	teamScopedOutside := func(scope string) bool {
		return !workspaceScope(scope) && !allowed(scope)
	}
	data.Labels = slices.DeleteFunc(data.Labels, func(item domain.IssueLabel) bool { return teamScopedOutside(item.Scope) })
	visibleLabel := func(id string) bool {
		return slices.ContainsFunc(data.Labels, func(item domain.IssueLabel) bool { return item.ID == id })
	}
	data.LabelGroups = slices.DeleteFunc(data.LabelGroups, func(item domain.LabelGroup) bool { return teamScopedOutside(item.Scope) })
	visibleLabelGroup := func(id string) bool {
		return slices.ContainsFunc(data.LabelGroups, func(item domain.LabelGroup) bool { return item.ID == id })
	}
	for index := range data.Labels {
		if data.Labels[index].GroupID != "" && !visibleLabelGroup(data.Labels[index].GroupID) {
			data.Labels[index].GroupID = ""
		}
	}
	data.Issues = slices.DeleteFunc(data.Issues, func(item domain.Issue) bool { return !allowed(item.Team.ID) })
	for index := range data.Issues {
		data.Issues[index].Labels = slices.DeleteFunc(data.Issues[index].Labels, func(label domain.IssueLabel) bool { return !visibleLabel(label.ID) })
	}
	issueIDs := make(map[string]bool, len(data.Issues))
	for _, issue := range data.Issues {
		issueIDs[issue.ID] = true
	}
	visibleIssue := func(id string) bool {
		return issueIDs[id] || (data.IssueCollectionPaged && len(data.Issues) == 0)
	}
	data.IssueSuggestions = slices.DeleteFunc(data.IssueSuggestions, func(item domain.IssueSuggestion) bool {
		return !visibleIssue(item.IssueID)
	})
	data.Cycles = slices.DeleteFunc(data.Cycles, func(item domain.Cycle) bool { return !allowed(item.TeamID) })
	data.Projects = slices.DeleteFunc(data.Projects, func(item domain.Project) bool { return !slices.ContainsFunc(item.TeamIDs, allowed) })
	projectIDs := make(map[string]bool, len(data.Projects))
	for _, project := range data.Projects {
		projectIDs[project.ID] = true
	}
	visibleProject := func(id string) bool { return projectIDs[id] }
	data.IssueSuggestions = slices.DeleteFunc(data.IssueSuggestions, func(item domain.IssueSuggestion) bool {
		if item.SuggestedIssueID != "" && !visibleIssue(item.SuggestedIssueID) {
			return true
		}
		if item.SuggestedProjectID != "" && !visibleProject(item.SuggestedProjectID) {
			return true
		}
		return item.SuggestedTeamID != "" && !allowed(item.SuggestedTeamID)
	})
	data.ProjectRelations = slices.DeleteFunc(data.ProjectRelations, func(relation domain.ProjectRelation) bool {
		return !visibleProject(relation.ProjectID) || !visibleProject(relation.RelatedProjectID)
	})
	data.ProjectTemplates = slices.DeleteFunc(data.ProjectTemplates, func(item domain.ProjectTemplate) bool {
		return len(item.TeamIDs) > 0 && !slices.ContainsFunc(item.TeamIDs, allowed)
	})
	for id := range data.Comments {
		if !visibleIssue(id) && !visibleProject(id) && !slices.ContainsFunc(data.Documents, func(item domain.Document) bool { return item.ID == id || item.SlugID == id }) {
			delete(data.Comments, id)
		}
	}
	for index := range data.Issues {
		issue := &data.Issues[index]
		if issue.ParentID != nil && !visibleIssue(*issue.ParentID) {
			issue.ParentID = nil
		}
		issue.SubIssueIDs = slices.DeleteFunc(issue.SubIssueIDs, func(id string) bool { return !visibleIssue(id) })
		issue.Relations = slices.DeleteFunc(issue.Relations, func(relation domain.IssueRelation) bool {
			return relation.IssueID != "" && !visibleIssue(relation.IssueID) || !visibleIssue(relation.RelatedIssueID)
		})
		if issue.Project != nil && !visibleProject(issue.Project.ID) {
			issue.Project = nil
		}
	}
	data.Reviews = slices.DeleteFunc(data.Reviews, func(review domain.CodeReview) bool {
		if len(review.IssueIDs) == 0 {
			return false
		}
		return !slices.ContainsFunc(review.IssueIDs, visibleIssue)
	})
	for index := range data.Reviews {
		data.Reviews[index].IssueIDs = slices.DeleteFunc(data.Reviews[index].IssueIDs, func(id string) bool { return !visibleIssue(id) })
		data.Reviews[index].TeamReviewers = slices.DeleteFunc(data.Reviews[index].TeamReviewers, func(id string) bool { return !allowed(id) })
	}
	data.IssueSLAs = slices.DeleteFunc(data.IssueSLAs, func(item domain.IssueSLA) bool { return !visibleIssue(item.IssueID) })
	data.SLAEvents = slices.DeleteFunc(data.SLAEvents, func(item domain.SLAEvent) bool { return !visibleIssue(item.IssueID) })
	data.SLARules = slices.DeleteFunc(data.SLARules, func(item domain.SLARule) bool {
		return len(item.TeamIDs) > 0 && !slices.ContainsFunc(item.TeamIDs, allowed)
	})
	for index := range data.SLARules {
		data.SLARules[index].TeamIDs = slices.DeleteFunc(data.SLARules[index].TeamIDs, func(id string) bool { return !allowed(id) })
	}
	data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(item domain.TeamMember) bool { return !allowed(item.TeamID) })
	for id := range data.TeamSettings {
		if !allowed(id) {
			delete(data.TeamSettings, id)
		}
	}
	for id := range data.CycleSettings {
		if !allowed(id) {
			delete(data.CycleSettings, id)
		}
	}
	data.CustomerRequests = slices.DeleteFunc(data.CustomerRequests, func(item domain.CustomerRequest) bool {
		return item.IssueID != "" && !visibleIssue(item.IssueID) || item.ProjectID != "" && !visibleProject(item.ProjectID)
	})
	// Releases follow their pipeline's team access, as in the store's
	// per-user projection: a release in a workspace or allowed-team pipeline
	// is visible even before any project or issue is attached. Releases
	// without a pipeline stay visible when unlinked, or when linked to
	// something the key can read. Links to hidden resources are scrubbed.
	data.ReleasePipelines = slices.DeleteFunc(data.ReleasePipelines, func(item domain.ReleasePipeline) bool {
		return len(item.TeamIDs) > 0 && !slices.ContainsFunc(item.TeamIDs, allowed)
	})
	visiblePipeline := func(id string) bool {
		return slices.ContainsFunc(data.ReleasePipelines, func(item domain.ReleasePipeline) bool { return item.ID == id })
	}
	for index := range data.ReleasePipelines {
		data.ReleasePipelines[index].TeamIDs = slices.DeleteFunc(data.ReleasePipelines[index].TeamIDs, func(id string) bool { return !allowed(id) })
	}
	data.Releases = slices.DeleteFunc(data.Releases, func(item domain.Release) bool {
		if item.PipelineID != "" {
			return !visiblePipeline(item.PipelineID)
		}
		if len(item.ProjectIDs) == 0 && len(item.IssueIDs) == 0 {
			return false
		}
		return !slices.ContainsFunc(item.ProjectIDs, visibleProject) && !slices.ContainsFunc(item.IssueIDs, visibleIssue)
	})
	for index := range data.Releases {
		data.Releases[index].ProjectIDs = slices.DeleteFunc(data.Releases[index].ProjectIDs, func(id string) bool { return !visibleProject(id) })
		data.Releases[index].IssueIDs = slices.DeleteFunc(data.Releases[index].IssueIDs, func(id string) bool { return !visibleIssue(id) })
	}
	data.Asks = slices.DeleteFunc(data.Asks, func(item domain.Ask) bool { return item.TeamID != "" && !allowed(item.TeamID) })
	data.Initiatives = slices.DeleteFunc(data.Initiatives, func(item domain.Initiative) bool { return !slices.ContainsFunc(item.ProjectIDs, visibleProject) })
	visibleInitiative := func(id string) bool {
		return slices.ContainsFunc(data.Initiatives, func(item domain.Initiative) bool { return item.ID == id })
	}
	for i := range data.Initiatives {
		data.Initiatives[i].ParentInitiativeIDs = slices.DeleteFunc(data.Initiatives[i].ParentInitiativeIDs, func(id string) bool { return !visibleInitiative(id) })
	}
	data.InitiativeRelations = slices.DeleteFunc(data.InitiativeRelations, func(relation domain.InitiativeRelation) bool {
		return !visibleInitiative(relation.InitiativeID) || !visibleInitiative(relation.RelatedInitiativeID)
	})
	visibleResource := func(kind, id string) bool {
		switch kind {
		case "issue":
			return visibleIssue(id)
		case "project":
			return visibleProject(id)
		case "initiative":
			return visibleInitiative(id)
		case "document":
			return slices.ContainsFunc(data.Documents, func(item domain.Document) bool { return item.ID == id || item.SlugID == id })
		case "team", "triage":
			return allowed(id)
		case "cycle":
			return slices.ContainsFunc(data.Cycles, func(item domain.Cycle) bool { return item.ID == id })
		case "release":
			return slices.ContainsFunc(data.Releases, func(item domain.Release) bool { return item.ID == id })
		case "release_pipeline":
			return slices.ContainsFunc(data.ReleasePipelines, func(item domain.ReleasePipeline) bool { return item.ID == id })
		case "customer":
			return slices.ContainsFunc(data.Customers, func(item domain.Customer) bool { return item.ID == id })
		case "view":
			return slices.ContainsFunc(data.SavedViews, func(item domain.SavedView) bool { return item.ID == id || item.SlugID == id })
		case "dashboard":
			return slices.ContainsFunc(settingCollection[domain.Dashboard](*data, dashboardsSettingsKey), func(item domain.Dashboard) bool { return item.ID == id })
		default:
			return false
		}
	}
	data.Favorites = slices.DeleteFunc(data.Favorites, func(item domain.Favorite) bool { return !visibleResource(item.ResourceType, item.ResourceID) })
	data.Subscriptions = slices.DeleteFunc(data.Subscriptions, func(item domain.Subscription) bool { return !visibleResource(item.ResourceType, item.ResourceID) })
	data.Webhooks = slices.DeleteFunc(data.Webhooks, func(item domain.Webhook) bool {
		return !webhookWithinKeyTeams(item, key)
	})
	store.HideRestrictedDocumentLinks(data, hiddenRestricted)
	finishAPIKeyProjection(data, key, teams)
	return hiddenRestricted
}

func (s *server) updateWorkspaceSettings(w http.ResponseWriter, r *http.Request) {
	var input map[string]any
	if !decodeJSON(w, r, &input) {
		return
	}
	if input == nil {
		input = map[string]any{}
	}
	// This route stores the free-form settings blob only. Feature flags and the typed workspace policies live in
	// WorkspaceSettings, saved by PATCH /api/workspace/preferences. Clients send the blob back whole, and blobs
	// saved by older versions may still carry these keys, so they are dropped (never stored here) rather than
	// refused; the response header says so.
	for _, key := range []string{"featureFlags", "codingAgentSettings"} {
		if _, ok := input[key]; ok {
			delete(input, key)
			w.Header().Add("X-Flow-Ignored-Settings", key)
		}
	}
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "workspace.settings_updated", "workspace", input, func(data *domain.Bootstrap) error {
		// Security approvals are managed through their permission-checked API.
		input["applicationPolicies"] = data.Settings["applicationPolicies"]
		input["pulseDeliveryCursors"] = data.Settings["pulseDeliveryCursors"]
		input["providerJobs"] = data.Settings["providerJobs"]
		input["calendarAvailability"] = data.Settings["calendarAvailability"]
		if unchangedJSON(jsonSnapshot(data.Settings), input) {
			return store.ErrNoMutation
		}
		data.Settings = input
		return nil
	})
	respondMutation(w, err, http.StatusOK, input)
}

func (s *server) createWorkspace(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Name   string `json:"name"`
		URLKey string `json:"urlKey"`
		Region string `json:"region"`
		// Locale is the creator's interface language (en-US or zh-CN); the
		// tutorial issues are written in it.
		Locale string `json:"locale"`
		// Tutorial false skips the "Getting started" issues, for clients that
		// create a workspace to import into.
		Tutorial *bool `json:"tutorial"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	input.URLKey = normalizeWorkspaceKey(input.URLKey)
	if input.Name == "" || input.URLKey == "" {
		writeError(w, http.StatusBadRequest, "name and URL are required")
		return
	}
	if !s.regionSelectorEnabled() {
		input.Region = s.defaultWorkspaceRegion()
	}
	if input.Region == "" {
		input.Region = s.defaultWorkspaceRegion()
	}
	region, ok := appconfig.NormalizeWorkspaceRegion(input.Region)
	if !ok {
		writeError(w, http.StatusBadRequest, "unsupported workspace region")
		return
	}
	input.Region = region
	var seed store.WorkspaceSeed
	if s.workspaceTutorial && (input.Tutorial == nil || *input.Tutorial) {
		locale := tutorialLocale(input.Locale, r.Header.Get("Accept-Language"))
		seed = func(data *domain.Bootstrap) error { return seedWorkspaceTutorial(data, locale) }
	}
	data, err := s.store.CreateWorkspaceWith(r.Context(), input.Name, input.URLKey, input.Region, seed)
	if err == nil {
		s.ensureBuiltinApplication(r.Context(), data.Workspace.URLKey)
	}
	respondMutation(w, err, http.StatusCreated, data)
}

func (s *server) updateWorkspace(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("workspaceKey")
	data, ok := s.store.WorkspaceMetadataFields(key)
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	var input struct {
		Name    *string `json:"name"`
		URLKey  *string `json:"urlKey"`
		Icon    *string `json:"icon"`
		LogoURL *string `json:"logoUrl"`
		Color   *string `json:"color"`
		Region  *string `json:"region"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	workspace := data.Workspace
	if input.Name != nil {
		workspace.Name = strings.TrimSpace(*input.Name)
	}
	if input.URLKey != nil {
		workspace.URLKey = normalizeWorkspaceKey(*input.URLKey)
	}
	if input.Icon != nil {
		workspace.Icon = *input.Icon
	}
	if input.LogoURL != nil {
		if err := s.checkWorkspaceLogoInput(r.Context(), data.Workspace, *input.LogoURL); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		workspace.LogoURL = strings.TrimSpace(*input.LogoURL)
	}
	if input.Color != nil {
		workspace.Color = *input.Color
	}
	if input.Region != nil {
		// The region is declared when the workspace is created and is a label
		// only (docs/configuration.md, "Workspace region and data residency"):
		// sending the current value is accepted, any other value is refused.
		region, ok := appconfig.NormalizeWorkspaceRegion(*input.Region)
		switch {
		case region == strings.ToLower(strings.TrimSpace(data.Workspace.Region)):
		case !ok:
			writeError(w, http.StatusBadRequest, "unsupported workspace region")
			return
		default:
			writeError(w, http.StatusBadRequest, "The workspace region is set when the workspace is created and cannot be changed")
			return
		}
	}
	if workspace.Name == "" || workspace.URLKey == "" {
		writeError(w, http.StatusBadRequest, "name and URL are required")
		return
	}
	updated, err := s.store.UpdateWorkspace(r.Context(), key, workspace)
	if err == nil && updated.Workspace.URLKey != key {
		s.forgetSaveRetry(key)
		s.queueApplicationWebhookReconcile(updated.Workspace.URLKey, false)
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) uploadWorkspaceLogo(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("workspaceKey")
	data, ok := s.store.WorkspaceMetadataFields(key)
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if !s.authDisabled {
		role, status, err := s.store.WorkspaceRole(r.Context(), data.Workspace.ID, authUser(r).ID)
		if writeAuthCheckFailure(w, err) {
			markCreateReceiptRefused(w)
			return
		}
		if err != nil || status != "active" || !workspaceAdminRole(role) {
			writeError(w, http.StatusForbidden, "admin access required")
			return
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, 6<<20)
	if err := r.ParseMultipartForm(5 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid logo")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "logo file is required")
		return
	}
	defer file.Close()
	extension := strings.ToLower(filepath.Ext(header.Filename))
	payload, readErr := io.ReadAll(io.LimitReader(file, (5<<20)+1))
	if readErr != nil {
		writeError(w, http.StatusBadRequest, "invalid logo")
		return
	}
	if len(payload) > 5<<20 {
		writeError(w, http.StatusRequestEntityTooLarge, "logo exceeds 5 MB")
		return
	}
	contentType, validationErr := validateWorkspaceLogo(extension, payload)
	if validationErr != nil {
		writeError(w, http.StatusBadRequest, "logo must be PNG, JPEG, WebP, or a safe SVG")
		return
	}
	storage, err := s.storage()
	if err != nil {
		markCreateReceiptRefused(w)
		writeError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	objectKey := fmt.Sprintf("workspace_logo_%s_%s%s", data.Workspace.ID, idgen.Stamp(), extension)
	size, err := storage.Put(r.Context(), objectKey, bytes.NewReader(payload), contentType)
	if err != nil {
		_ = deleteStoredFile(r.Context(), storage, objectKey)
		writeError(w, http.StatusInternalServerError, "logo upload failed")
		return
	}
	if size != int64(len(payload)) {
		_ = deleteStoredFile(r.Context(), storage, objectKey)
		writeError(w, http.StatusInternalServerError, "logo upload incomplete")
		return
	}
	// The owner row makes the object this workspace's logo (owned_images.go).
	owner := store.FileUpload{WorkspaceKey: data.Workspace.URLKey, UserID: requestActor(s, r).ID, ObjectKey: objectKey, Filename: "logo" + extension, ContentType: contentType, ActualSize: size, Purpose: store.FileUploadPurposeWorkspaceLogo}
	if err := s.store.RecordStoredUpload(r.Context(), owner, time.Now().UTC()); err != nil {
		discardFailedUpload(r.Context(), storage, key, objectKey, err)
		writeStoreFailure(w, err, "logo upload failed")
		return
	}
	previous := data.Workspace.LogoURL
	data.Workspace.LogoURL = "/uploads/" + objectKey
	updated, err := s.store.UpdateWorkspace(r.Context(), key, data.Workspace)
	if err != nil {
		if uploadCleanupAllowed(r.Context(), key, objectKey, err) {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer cancel()
			_ = storage.Delete(cleanup, objectKey)
			_ = s.store.DeleteStoredUpload(cleanup, objectKey)
		}
	} else {
		s.deleteWorkspaceLogoObject(r.Context(), data.Workspace, previous)
	}
	respondMutation(w, err, http.StatusOK, updated)
}

// deleteWorkspaceLogoObject deletes a replaced or removed workspace logo's
// object and owner row, when it is a logo this workspace uploaded (a logo URL
// naming any other file leaves that file alone).
func (s *server) deleteWorkspaceLogoObject(ctx context.Context, workspace domain.Workspace, logoURL string) {
	name, ok := strings.CutPrefix(logoURL, "/uploads/")
	if !ok || name == "" || filepath.Base(name) != name {
		return
	}
	owner, err := s.store.FileUploadByObject(ctx, name)
	owned := err == nil && owner.Purpose == store.FileUploadPurposeWorkspaceLogo && owner.WorkspaceKey == workspace.URLKey
	if !owned && !(errors.Is(err, store.ErrFileUploadNotFound) && strings.HasPrefix(name, "workspace_logo_"+workspace.ID+"_")) {
		return
	}
	if storage, storageErr := s.storage(); storageErr == nil {
		_ = storage.Delete(ctx, name)
	}
	_ = s.store.DeleteStoredUpload(ctx, name)
}

func validateWorkspaceLogo(extension string, payload []byte) (string, error) {
	allowed := map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".svg": "image/svg+xml"}
	expected, ok := allowed[extension]
	if !ok || len(payload) == 0 {
		return "", errInvalid
	}
	if extension == ".svg" {
		if err := validateWorkspaceLogoSVG(payload); err != nil {
			return "", err
		}
		return expected, nil
	}
	if detected := http.DetectContentType(payload); detected != expected {
		return "", errInvalid
	}
	return expected, nil
}

func validateWorkspaceLogoSVG(payload []byte) error {
	decoder := xml.NewDecoder(bytes.NewReader(payload))
	rootSeen := false
	blockedElements := map[string]bool{"script": true, "style": true, "foreignobject": true, "iframe": true, "object": true, "embed": true, "link": true}
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errInvalid
		}
		switch value := token.(type) {
		case xml.StartElement:
			name := strings.ToLower(value.Name.Local)
			if !rootSeen {
				if name != "svg" {
					return errInvalid
				}
				rootSeen = true
			}
			if blockedElements[name] {
				return errInvalid
			}
			for _, attribute := range value.Attr {
				attributeName := strings.ToLower(attribute.Name.Local)
				attributeValue := strings.ToLower(strings.TrimSpace(attribute.Value))
				if strings.HasPrefix(attributeName, "on") || strings.Contains(attributeValue, "javascript:") || strings.Contains(attributeValue, "expression(") || strings.Contains(attributeValue, "@import") {
					return errInvalid
				}
				if (attributeName == "href" || attributeName == "src") && attributeValue != "" && !strings.HasPrefix(attributeValue, "#") {
					return errInvalid
				}
				if attributeName == "style" && strings.Contains(attributeValue, "url(") {
					return errInvalid
				}
			}
		case xml.Directive:
			return errInvalid
		case xml.ProcInst:
			if !strings.EqualFold(value.Target, "xml") {
				return errInvalid
			}
		}
	}
	if !rootSeen {
		return errInvalid
	}
	return nil
}

func (s *server) deleteWorkspaceLogo(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("workspaceKey")
	data, ok := s.store.WorkspaceMetadataFields(key)
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if !s.authDisabled {
		role, status, err := s.store.WorkspaceRole(r.Context(), data.Workspace.ID, authUser(r).ID)
		if writeAuthCheckFailure(w, err) {
			return
		}
		if err != nil || status != "active" || !workspaceAdminRole(role) {
			writeError(w, http.StatusForbidden, "admin access required")
			return
		}
	}
	previous := data.Workspace.LogoURL
	data.Workspace.LogoURL = ""
	updated, err := s.store.UpdateWorkspace(r.Context(), key, data.Workspace)
	if err == nil {
		s.deleteWorkspaceLogoObject(r.Context(), data.Workspace, previous)
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func newTeamSettings(data *domain.Bootstrap, team domain.Team, defaults domain.TeamCreationDefaults) domain.TeamSettings {
	settings := domain.TeamSettings{TeamID: team.ID, Timezone: "Etc/UTC", EstimateType: "notUsed", DefaultStateID: sharedDefaultStateID(data), Access: "public", MembershipRestriction: "open", SettingsPermission: "allMembers", LabelPermission: "allMembers", TemplatePermission: "allMembers", AgentSkillPermission: "allMembers", LoopPermission: "allMembers", MemberPermission: "allMembers", PinnedViewPermission: "allMembers", SlackNotifications: map[string]bool{}, PRAutomations: map[string]string{}, StaleMonths: 6, AutoArchiveMonths: 6, ProgressOrder: "first", TriageEnabled: true, TriageAction: "none", ReleaseAutomations: []domain.TeamAutomationRule{}, TriageRules: []domain.TeamAutomationRule{}, AgentSkills: []domain.TeamAgentSkill{}, ResolvedSummaries: true}
	defaults.Apply(&settings)
	if team.Private {
		settings.Access = "private"
	}
	return settings
}

func (s *server) createTeam(w http.ResponseWriter, r *http.Request) {
	workspaceKey := r.PathValue("workspaceKey")
	var input struct {
		Name           string `json:"name"`
		Key            string `json:"key"`
		Color          string `json:"color"`
		Icon           string `json:"icon"`
		Private        bool   `json:"private"`
		ParentTeamID   string `json:"parentTeamId"`
		CopyFromTeamID string `json:"copyFromTeamId"`
		Timezone       string `json:"timezone"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	input.Key = strings.ToUpper(strings.TrimSpace(input.Key))
	if input.Name == "" || input.Key == "" {
		writeError(w, http.StatusBadRequest, "name and key are required")
		return
	}
	// The key starts every issue identifier (issue_records.identifier is a VARCHAR(191)).
	if err := checkNewTeamKey(input.Key); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if input.Color == "" {
		input.Color = "#5E6AD2"
	}
	teamDefaults := domain.CurrentCreationDefaults().Team
	creatorTimezone := ""
	if input.Timezone == "" && teamDefaults.Timezone == nil && input.ParentTeamID == "" && input.CopyFromTeamID == "" {
		actor := requestActor(s, r)
		preferences, _, err := s.requestAccountSettings(r.Context(), workspaceKey, actor.ID)
		if err != nil {
			markCreateReceiptRefused(w)
			if !writeRequestCanceled(w, err) {
				respondMutation(w, err, http.StatusCreated, nil)
			}
			return
		}
		creatorTimezone = preferences.Timezone
		if creatorTimezone == "UTC" {
			creatorTimezone = "Etc/UTC"
		}
	}
	var persistedTeamMembers []domain.TeamMember
	if data, ok := s.store.WorkspaceSettingsMetadata(workspaceKey); ok {
		var err error
		persistedTeamMembers, err = s.store.ListTeamMembers(r.Context(), data.Workspace.ID)
		if writeAuthCheckFailure(w, err) {
			markCreateReceiptRefused(w)
			return
		}
	}
	var workspaceID, developmentCreatorID string
	now := time.Now().UTC()
	team := domain.Team{ID: idgen.New("team_"), Name: input.Name, Key: input.Key, Color: input.Color, Icon: input.Icon, Private: input.Private, CreatedAt: &now, UpdatedAt: &now}
	create := func(data *domain.Bootstrap) error {
		workspaceID = data.Workspace.ID
		if domain.TeamKeyTaken(data, team.Key, team.ID) {
			return errTeamKeyTaken
		}
		if input.ParentTeamID != "" && !teamExists(data, input.ParentTeamID) || input.CopyFromTeamID != "" && !teamExists(data, input.CopyFromTeamID) {
			return errInvalid
		}
		if err := domain.ValidateTeamParent(data, team.ID, input.ParentTeamID); err != nil {
			return fmt.Errorf("%w: %s", errInvalid, err)
		}
		if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && input.ParentTeamID != "" && apiKeyTeamRestrictionSelected(key) && !slices.Contains(key.TeamIDs, input.ParentTeamID) {
			return store.ErrAuthForbidden
		}
		if len(data.TeamMembers) == 0 && len(persistedTeamMembers) > 0 {
			data.TeamMembers = slices.Clone(persistedTeamMembers)
		}
		data.Teams = append(data.Teams, team)
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		settings := newTeamSettings(data, team, teamDefaults)
		sourceTeamID := input.CopyFromTeamID
		if input.ParentTeamID != "" {
			sourceTeamID = input.ParentTeamID
		}
		if sourceTeamID != "" {
			if _, exists := data.TeamSettings[sourceTeamID]; exists {
				source := domain.EffectiveEstimates(data.TeamSettings, sourceTeamID)
				source.Access = settings.Access
				settings = source
				settings.TeamID = team.ID
				settings.SlackNotifications = map[string]bool{}
			}
		}
		if input.Timezone != "" {
			settings.Timezone = input.Timezone
		} else if creatorTimezone != "" {
			settings.Timezone = creatorTimezone
		}
		settings.ParentTeamID = input.ParentTeamID
		settings.InheritIssueEstimation = input.ParentTeamID != ""
		settings.InheritWorkflowStatuses = input.ParentTeamID != ""
		settings.InheritProjectStatuses = input.ParentTeamID != ""
		settings.InheritCycles = input.ParentTeamID != ""
		data.TeamSettings[team.ID] = settings
		if data.CycleSettings == nil {
			data.CycleSettings = map[string]domain.CycleSettings{}
		}
		cycleSettings := teamDefaults.NewTeamCycleSettings()
		copiedCycles := false
		if sourceTeamID != "" {
			if source, exists := data.CycleSettings[sourceTeamID]; exists {
				cycleSettings, copiedCycles = source, true
			}
		}
		data.CycleSettings[team.ID] = cycleSettings
		if !copiedCycles && cycleSettings.Enabled && cycleSettings.AutoCreate {
			ensureUpcomingCycles(data, team.ID, now)
		}
		if sourceTeamID != "" {
			stateMap := map[string]string{}
			for _, source := range statesForTeam(data, sourceTeamID) {
				clone := source
				clone.ID, clone.TeamID = fmt.Sprintf("%s_%s", team.ID, source.ID), team.ID
				stateMap[source.ID] = clone.ID
				data.States = append(data.States, clone)
			}
			if mapped := stateMap[settings.DefaultStateID]; mapped != "" {
				settings.DefaultStateID = mapped
				data.TeamSettings[team.ID] = settings
			}
		}
		if s.authDisabled {
			developmentCreatorID = data.Viewer.ID
			materializeDevelopmentMembers(data)
			if !slices.ContainsFunc(data.TeamMembers, func(member domain.TeamMember) bool {
				return member.TeamID == team.ID && member.UserID == data.Viewer.ID
			}) {
				data.TeamMembers = append(data.TeamMembers, domain.TeamMember{TeamID: team.ID, UserID: data.Viewer.ID, Role: "owner", JoinedAt: time.Now().UTC()})
			}
			domain.SyncTeamAncestorMembers(data)
		}
		return nil
	}
	// A sub-team needs an owner of its parent team. The creator joins the
	// parent teams with it, so each of them decides about it, as for joining a
	// team. Both are checked on the stored memberships, in the write.
	creator := store.TeamMembershipChangeRequest{TeamID: team.ID, UserID: authUser(r).ID, Member: true, Role: "owner", Origin: defaultTeamMemberOrigin(r), RetryConcurrentWrites: true, Creator: true}
	ctx := r.Context()
	if !s.authDisabled {
		checkTeamMembershipGains(r, &creator)
		ctx = store.WithTeamCreator(ctx, creator)
	}
	var err error
	if s.store.BoundedMetadataEnabled() {
		err = s.createTeamRecords(ctx, workspaceKey, team.ID, input.ParentTeamID, input.CopyFromTeamID, input, create)
	} else {
		err = s.store.MutateWorkspace(ctx, workspaceKey, "team.created", team.ID, input, create)
	}
	if err == nil {
		// Without auth the development viewer is the creator; the in-memory row added above
		// is not the persisted team_memberships row that issue visibility reads.
		creator.WorkspaceID = workspaceID
		if s.authDisabled {
			creator.UserID = developmentCreatorID
		}
		// The team is committed: a lost write race of the creator's
		// membership is rerun, never answered as a conflict (409 says
		// nothing was written, and a client retry would find the key taken).
		var created store.TeamMembershipChangeResult
		created, err = s.store.ChangeTeamMembership(r.Context(), creator)
		if err == nil {
			s.recordCreatedTeamMemberAudit(r.Context(), workspaceKey, requestTeamMemberActor(r, ""), teamMemberReasonTeamCreated, created.Changes)
		} else if errors.Is(err, store.ErrConcurrentWrite) {
			log.Printf("team creator membership workspace=%s team=%s: %v", workspaceKey, team.ID, err)
			err = nil
		}
	}
	if err == nil {
		// The built-in Flow agent works in every team, including new ones.
		s.ensureBuiltinApplication(r.Context(), workspaceKey)
	}
	respondMutation(w, err, http.StatusCreated, team)
}

func (s *server) updateTeam(w http.ResponseWriter, r *http.Request) {
	workspaceKey, teamID := r.PathValue("workspaceKey"), r.PathValue("teamId")
	var input domain.TeamMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	var persistedTeamMembers []domain.TeamMember
	if data, ok := s.store.WorkspaceSettingsMetadata(workspaceKey); ok {
		var err error
		persistedTeamMembers, err = s.store.ListTeamMembers(r.Context(), data.Workspace.ID)
		if writeAuthCheckFailure(w, err) {
			return
		}
	}
	var updated domain.Team
	ctx := store.WithMetadataFields(r.Context(), "teams", "teamSettings", "teamMembers", "users")
	err := s.store.MutateWorkspace(ctx, workspaceKey, "team.updated", teamID, input, func(data *domain.Bootstrap) error {
		if len(data.TeamMembers) == 0 && len(persistedTeamMembers) > 0 {
			data.TeamMembers = slices.Clone(persistedTeamMembers)
		}
		for index := range data.Teams {
			if data.Teams[index].ID != teamID {
				continue
			}
			before, settingsBefore := data.Teams[index], data.TeamSettings[teamID]
			if input.Name != nil {
				data.Teams[index].Name = strings.TrimSpace(*input.Name)
			}
			if input.Key != nil {
				key := strings.ToUpper(strings.TrimSpace(*input.Key))
				if !teamIdentifierPattern.MatchString(key) {
					return invalidField("Team keys must be 2–5 letters (A–Z) or digits and start with a letter.")
				}
				if domain.TeamKeyTaken(data, key, teamID) {
					return errTeamKeyTaken
				}
				data.Teams[index].Key = key
			}
			if input.Color != nil {
				data.Teams[index].Color = *input.Color
			}
			if input.Icon != nil {
				data.Teams[index].Icon = *input.Icon
			}
			if input.Private != nil {
				data.Teams[index].Private = *input.Private
				if settings, exists := data.TeamSettings[teamID]; exists {
					if *input.Private {
						settings.Access = "private"
					} else if strings.EqualFold(settings.Access, "private") {
						settings.Access = "public"
					}
					data.TeamSettings[teamID] = settings
				}
			}
			// Retiring a retired team keeps it (and its sub-teams) as they are.
			if input.Retired != nil && !(*input.Retired && data.Teams[index].RetiredAt != nil) {
				if *input.Retired {
					now := time.Now().UTC()
					descendants := teamDescendantIDs(data, teamID)
					if len(descendants) > 0 {
						switch input.SubTeamAction {
						case "retire":
							for index := range data.Teams {
								if slices.Contains(descendants, data.Teams[index].ID) {
									data.Teams[index].RetiredAt = &now
								}
							}
						case "detach":
							for index := range data.Teams {
								if data.TeamSettings[data.Teams[index].ID].ParentTeamID != teamID {
									continue
								}
								child := data.TeamSettings[data.Teams[index].ID]
								child.ParentTeamID = ""
								child.InheritIssueEstimation = false
								child.InheritWorkflowStatuses = false
								child.InheritProjectStatuses = false
								child.InheritCycles = false
								data.TeamSettings[data.Teams[index].ID] = child
							}
						default:
							return fmt.Errorf("%w: choose how to handle sub-teams", errInvalid)
						}
					}
					data.Teams[index].RetiredAt = &now
				} else {
					data.Teams[index].RetiredAt = nil
					if input.SubTeamAction == "retire" {
						for _, descendantID := range teamDescendantIDsIncludingRetired(data, teamID) {
							for teamIndex := range data.Teams {
								if data.Teams[teamIndex].ID == descendantID {
									data.Teams[teamIndex].RetiredAt = nil
								}
							}
						}
					}
				}
			}
			if unchangedEdit(before, data.Teams[index]) && unchangedEdit(settingsBefore, data.TeamSettings[teamID]) && (input.Retired == nil || input.SubTeamAction == "" || data.Teams[index].RetiredAt != nil) {
				updated = before
				return store.ErrNoMutation
			}
			now := time.Now().UTC()
			data.Teams[index].UpdatedAt = &now
			updated = data.Teams[index]
			return nil
		}
		return errNotFound
	})
	respondMutation(w, err, http.StatusOK, updated)
}

// purgeTeam permanently deletes a team and everything it owns.
func (s *server) purgeTeam(ctx context.Context, workspaceKey, teamID string) error {
	ctx = store.WithColdWork(ctx, "purge team")
	ctx, postCommit := store.WithPostCommitPlan(ctx, "team.deleted")
	err := s.store.MutateWorkspace(ctx, workspaceKey, "team.deleted", teamID, nil, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		err := store.ApplyTeamDeletion(data, teamID)
		if errors.Is(err, store.ErrTeamNotFound) {
			return errNotFound
		}
		if err == nil {
			stageSuggestionPrune(postCommit, data.Workspace.URLKey, "team", []string{teamID})
		}
		return err
	})
	if errors.Is(err, store.ErrTeamArchiveChanged) {
		return nil
	}
	if err == nil {
		// Only the workspace id is needed; BootstrapFor would load every issue.
		data, _ := s.store.WorkspaceSettingsMetadata(workspaceKey)
		err = s.store.DeleteTeamMemberships(ctx, data.Workspace.ID, teamID)
	}
	return err
}

type customerInput = publicapi.CustomerInput

func (s *server) createCustomer(w http.ResponseWriter, r *http.Request) {
	if !s.allowManualCustomerEdit(w, r) {
		return
	}
	var input customerInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	if err := checkCustomerInput(input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := time.Now().UTC()
	customer := domain.Customer{ID: idgen.New("customer_"), Name: strings.TrimSpace(*input.Name), Status: "active", Domains: []string{}, CreatedAt: now, UpdatedAt: now}
	applyCustomerInput(&customer, input)
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "customer.created", customer.ID, input, func(data *domain.Bootstrap) error {
		if err := manualCustomerEditAllowed(r.Context(), data); err != nil {
			return err
		}
		if input.Status == nil {
			customer.Status = defaultCustomerStatus(data)
		} else if status, ok := resolveCustomerStatus(data, *input.Status); ok {
			customer.Status = status
		} else {
			return fmt.Errorf("%w: unknown customer status", errInvalid)
		}
		for _, value := range customer.Domains {
			if customerDomainMatches(value, data.WorkspaceSettings.FeatureSettings.CustomerGenericDomains) {
				return fmt.Errorf("%w: generic domains cannot identify a customer", errInvalid)
			}
		}
		if err := validateCustomerIdentity(data, customer); err != nil {
			return err
		}
		data.Customers = append(data.Customers, customer)
		return nil
	})
	respondMutation(w, err, http.StatusCreated, customer)
}

func (s *server) updateCustomer(w http.ResponseWriter, r *http.Request) {
	if !s.allowManualCustomerEdit(w, r) {
		return
	}
	id := r.PathValue("id")
	var input customerInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if err := checkCustomerInput(input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var updated domain.Customer
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "customer.updated", id, input, func(data *domain.Bootstrap) error {
		if err := manualCustomerEditAllowed(r.Context(), data); err != nil {
			return err
		}
		index := slices.IndexFunc(data.Customers, func(customer domain.Customer) bool { return customer.ID == id })
		if index < 0 {
			return errNotFound
		}
		before := data.Customers[index]
		applyCustomerInput(&data.Customers[index], input)
		if input.Status != nil {
			status, ok := resolveCustomerStatus(data, *input.Status)
			if !ok {
				return fmt.Errorf("%w: unknown customer status", errInvalid)
			}
			data.Customers[index].Status = status
		}
		for _, value := range data.Customers[index].Domains {
			if customerDomainMatches(value, data.WorkspaceSettings.FeatureSettings.CustomerGenericDomains) {
				return fmt.Errorf("%w: generic domains cannot identify a customer", errInvalid)
			}
		}
		if strings.TrimSpace(data.Customers[index].Name) == "" {
			return errInvalid
		}
		if err := validateCustomerIdentity(data, data.Customers[index]); err != nil {
			return err
		}
		if unchangedEdit(before, data.Customers[index]) {
			updated = before
			return store.ErrNoMutation
		}
		data.Customers[index].UpdatedAt = time.Now().UTC()
		updated = data.Customers[index]
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteCustomer(w http.ResponseWriter, r *http.Request) {
	// Deleting a customer is a manual edit like creating or updating one.
	if !s.allowManualCustomerEdit(w, r) {
		return
	}
	id := r.PathValue("id")
	ctx, postCommit := store.WithPostCommitPlan(r.Context(), "customer.deleted")
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "customer.deleted", id, nil, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		if err := manualCustomerEditAllowed(r.Context(), data); err != nil {
			return err
		}
		index := slices.IndexFunc(data.Customers, func(customer domain.Customer) bool { return customer.ID == id })
		if index < 0 {
			return errNotFound
		}
		removed := data.Customers[index]
		// Like the reference app, deleting a customer is permanent and deletes its
		// requests with it.
		data.Customers = slices.Delete(data.Customers, index, index+1)
		appendAudit(data, "deleted", "customer", removed.ID, map[string]any{"title": removed.Name, "permanent": true})
		removeResourcePreferences(data, "customer", removed.ID)
		var uploads []string
		for _, request := range data.CustomerRequests {
			if request.CustomerID == id {
				raw, _ := json.Marshal(request.Attachments)
				uploads = append(uploads, store.AttachmentUploads(raw)...)
			}
		}
		data.CustomerRequests = slices.DeleteFunc(data.CustomerRequests, func(item domain.CustomerRequest) bool { return item.CustomerID == id })
		// Its requests already in the trash can no longer be restored.
		trashedRequest := func(entry domain.TrashEntry) bool {
			var request domain.CustomerRequest
			return entry.ResourceType == "customer_request" && json.Unmarshal(entry.Payload, &request) == nil && request.CustomerID == id
		}
		uploads = append(uploads, trashedUploads(data.Trash, trashedRequest)...)
		data.Trash = slices.DeleteFunc(data.Trash, trashedRequest)
		data.Drafts = slices.DeleteFunc(data.Drafts, func(item domain.Draft) bool { return draftBelongsToResource(item, "customer", id) })
		for projectIndex := range data.Projects {
			data.Projects[projectIndex].Customers = slices.DeleteFunc(data.Projects[projectIndex].Customers, func(value string) bool { return value == id })
		}
		stageTrashCleanup(postCommit, data.Workspace.URLKey, nil, nil, uploads)
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

// resolveCustomerStatus accepts a workspace customer status (by id or name)
// or the legacy "active"/"inactive" values and returns the value to store.
func resolveCustomerStatus(data *domain.Bootstrap, value string) (string, bool) {
	value = strings.TrimSpace(value)
	for _, status := range data.CustomerStatuses {
		if status.ArchivedAt == nil && (status.ID == value || strings.EqualFold(status.Name, value)) {
			if status.ID == value {
				return status.ID, true
			}
			if value == "active" || value == "inactive" {
				return value, true
			}
			return status.ID, true
		}
	}
	return value, value == "active" || value == "inactive"
}

// defaultCustomerStatus is the status new customers get: the first workspace
// status by position (the reference app's defaultCustomerStatus), else "active".
func defaultCustomerStatus(data *domain.Bootstrap) string {
	var first *domain.CustomerStatus
	for index := range data.CustomerStatuses {
		status := &data.CustomerStatuses[index]
		if status.ArchivedAt == nil && (first == nil || status.Position < first.Position) {
			first = status
		}
	}
	if first == nil || strings.EqualFold(first.Name, "active") {
		return "active"
	}
	return first.ID
}

// checkCustomerInput bounds the customer fields copied into the
// customer_filter_records VARCHAR(191) columns (tier, owner).
func checkCustomerInput(input customerInput) error {
	if input.Tier != nil {
		if err := checkTextLength("tier", strings.TrimSpace(*input.Tier), 191); err != nil {
			return err
		}
	}
	if input.OwnerID != nil {
		if err := checkTextLength("ownerId", strings.TrimSpace(*input.OwnerID), 191); err != nil {
			return err
		}
	}
	return nil
}

func applyCustomerInput(customer *domain.Customer, input customerInput) {
	if input.Name != nil {
		customer.Name = strings.TrimSpace(*input.Name)
	}
	if input.LogoURL != nil {
		customer.LogoURL = strings.TrimSpace(*input.LogoURL)
	}
	if input.OwnerID != nil {
		customer.OwnerID = strings.TrimSpace(*input.OwnerID)
	}
	if input.Tier != nil {
		customer.Tier = strings.TrimSpace(*input.Tier)
	}
	if input.AnnualRevenue != nil {
		customer.AnnualRevenue = *input.AnnualRevenue
	}
	if input.Size != nil {
		customer.Size = *input.Size
	}
	if input.Domains != nil {
		customer.Domains = normalizedStrings(*input.Domains)
	}
	if input.ExternalIDs != nil {
		customer.ExternalIDs = normalizedStrings(*input.ExternalIDs)
	}
}

func normalizeWorkspaceKey(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var builder strings.Builder
	lastSeparator := false
	count := 0
	for _, r := range value {
		if count >= 48 {
			break
		}
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			builder.WriteRune(r)
			lastSeparator = false
			count++
			continue
		}
		if (r == '-' || r == '_' || unicode.IsSpace(r)) && builder.Len() > 0 && !lastSeparator {
			builder.WriteByte('-')
			lastSeparator = true
			count++
		}
	}
	return strings.Trim(builder.String(), "-")
}

func workspaceKey(r *http.Request) string {
	if key, ok := r.Context().Value(workspaceKeyContextKey{}).(string); ok && strings.TrimSpace(key) != "" {
		return strings.TrimSpace(key)
	}
	if key := strings.TrimSpace(r.Header.Get("X-Workspace-Key")); key != "" {
		return key
	}
	return strings.TrimSpace(r.URL.Query().Get("workspace"))
}

func (s *server) workspaceData(r *http.Request) domain.Bootstrap {
	data, _ := s.workspaceDataWithError(r)
	return data
}

func (s *server) workspaceDataWithError(r *http.Request) (domain.Bootstrap, error) {
	if metadataReadRequest(r) || r.URL.Path == "/api/views" || strings.HasPrefix(r.URL.Path, "/api/views/") ||
		legacyPagedMetadataReadRequest(r) && !s.authDisabled && !s.store.BoundedMetadataEnabled() {
		if !s.authDisabled {
			data, handedOff := takePagedMetadata(r, workspaceKey(r), authUser(r).ID)
			var err error
			if !handedOff {
				// Share the projection limit with callers that still wait for a slot.
				if !acquireProjectionWaiting(r) {
					return domain.Bootstrap{}, r.Context().Err()
				}
				data, err = s.store.PagedWorkspaceMetadata(r.Context(), workspaceKey(r), authUser(r).ID)
			}
			if filterErr := s.filterPagedMeetingsForAPIKey(&data, r); err == nil {
				err = filterErr
			}
			return data, err
		}
		data, _ := s.store.WorkspaceMetadata(workspaceKey(r))
		data.ViewerRole = "admin"
		return data, nil
	}
	if data, ok := r.Context().Value(issueRecordAuthorizationContext{}).(domain.Bootstrap); ok {
		if complete, scoped := r.Context().Value(issueRecordCompleteProjectionKey{}).(*issueRecordCompleteProjection); scoped {
			return s.completeIssueRecordProjection(r, complete, data)
		}
		return data, nil
	}
	if pagedRealtimeRequest(r) {
		data, _, err := s.pagedRealtimeMetadata(r)
		return data, err
	}
	if !s.authDisabled {
		data, _, err := s.store.BootstrapForUser(r.Context(), workspaceKey(r), authUser(r).ID)
		filterBootstrapForAPIKey(&data, r)
		return data, err
	}
	data, _ := s.store.BootstrapFor(workspaceKey(r))
	// Development mode emulates the seeded owner account. Keep the role on
	// every handler-facing projection, not only on the bootstrap endpoint, so
	// admin-only security controls (including API-key scopes) behave the same
	// in the local stack.
	data.ViewerRole = "admin"
	return data, nil
}

func (s *server) updateProjectDisplayDefault(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Display json.RawMessage `json:"display"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if len(input.Display) == 0 || !json.Valid(input.Display) {
		writeError(w, http.StatusBadRequest, "display must be valid JSON")
		return
	}
	var object map[string]any
	if err := json.Unmarshal(input.Display, &object); err != nil || object == nil {
		writeError(w, http.StatusBadRequest, "display must be an object")
		return
	}

	var updated json.RawMessage
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "project_display_default.updated", "workspace", object, store.MetadataRecordScope{Fields: []string{"projectDisplayDefault"}}, func(data *domain.Bootstrap) error {
		if len(data.ProjectDisplayDefault) > 0 && sameRawJSON(data.ProjectDisplayDefault, input.Display) {
			updated = append(json.RawMessage(nil), data.ProjectDisplayDefault...)
			return store.ErrNoMutation
		}
		data.ProjectDisplayDefault = append(json.RawMessage(nil), input.Display...)
		updated = append(json.RawMessage(nil), data.ProjectDisplayDefault...)
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

// listNotifications returns Inbox-visible notifications by default. Archived,
// deleted, and future-snoozed records remain available through explicit query
// flags so all lifecycle state is preserved without leaking into the inbox.
func (s *server) listNotifications(w http.ResponseWriter, r *http.Request) {
	includeArchived, ok := queryBool(w, r, "includeArchived")
	if !ok {
		return
	}
	includeDeleted, ok := queryBool(w, r, "includeDeleted")
	if !ok {
		return
	}
	includeSnoozed, ok := queryBool(w, r, "includeSnoozed")
	if !ok {
		return
	}
	read, ok := optionalQueryBool(w, r, "read")
	if !ok {
		return
	}
	pendingDesktop, ok := queryBool(w, r, "pendingDesktop")
	if !ok {
		return
	}
	id := r.URL.Query().Get("id")
	if _, key := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); key && (id != "" || pendingDesktop) {
		writeError(w, http.StatusBadRequest, "notification selection requires a browser session")
		return
	}

	data, ok := s.notificationReadMetadata(r)
	if !ok {
		writeError(w, 404, "workspace not found")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	query := store.NotificationQuery{Workspace: data.Workspace.URLKey, UserID: requestActor(s, r).ID, IncludeArchived: includeArchived, IncludeDeleted: includeDeleted, IncludeSnoozed: includeSnoozed, Read: read, Cursor: r.URL.Query().Get("cursor"), Limit: listPageSize(r, limit)}
	query.ID, query.PendingDesktop = id, pendingDesktop
	skip, ok := queryBool(w, r, "skipUnreadCount")
	if !ok {
		return
	}
	skip = skip && query.Cursor != ""
	query.SkipUnreadCount = id != "" || pendingDesktop || skip
	var result store.NotificationPage
	var err error
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) {
		if s.store.BoundedMetadataEnabled() {
			access, accessErr := s.store.ResolveAccess(r.Context(), data.Workspace.URLKey, query.UserID, &key)
			if accessErr != nil {
				issueRecordsError(w, accessErr)
				return
			}
			reader, readErr := s.store.BeginNotificationVisibilityRead(r.Context(), access)
			if readErr != nil {
				issueRecordsError(w, readErr)
				return
			}
			defer reader.Close()
			result, err = reader.Query(query)
		} else {
			projected, ok := s.publicMetadata(w, r)
			if !ok {
				return
			}
			result, err = s.queryAPIKeyNotifications(r.Context(), key, projected, query)
		}
	} else {
		result, err = s.queryReadableNotifications(r.Context(), query)
		if !s.validateNotificationRead(w, r, &err) {
			return
		}
	}
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	if skip {
		writeJSON(w, http.StatusOK, publicapi.InboxContinuation{Notifications: result.Notifications, NextCursor: result.NextCursor, HasMore: result.HasMore})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *server) updateNotification(w http.ResponseWriter, r *http.Request) {
	var input domain.NotificationMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if !hasNotificationMutation(input) {
		writeError(w, http.StatusBadRequest, "notification update is required")
		return
	}
	snoozeProvided, snoozedUntil, err := parseSnoozedUntil(input.SnoozedUntil)
	if err != nil {
		writeError(w, http.StatusBadRequest, "snoozedUntil must be an RFC3339 timestamp or null")
		return
	}

	id := r.PathValue("id")
	metadata, ok := s.store.WorkspaceSettingsMetadata(workspaceKey(r))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	viewer := requestActor(s, r).ID
	readable, err := s.notificationReadable(r.Context(), metadata.Workspace.URLKey, viewer, id)
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	if !readable {
		respondMutation(w, errNotFound, http.StatusOK, nil)
		return
	}
	updated, err := s.store.UpdateNotificationRecord(r.Context(), metadata.Workspace.URLKey, viewer, id, notificationEventType(input), input, func(notification *domain.Notification) {
		applyNotificationUpdate(notification, input, snoozeProvided, snoozedUntil)
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = errNotFound
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) createSavedView(w http.ResponseWriter, r *http.Request) {
	var input domain.SavedViewMutationInput
	if !decodeJSON(w, r, &input) || input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	var created domain.SavedView
	err := s.mutateSavedViewWithAggregate(r, "view.created", "", input, func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		createdID := idgen.New("view_")
		created = domain.SavedView{ID: createdID, SlugID: savedViewSlugID(*input.Name, createdID), CreatedAt: now, UpdatedAt: now}
		if input.Resource != nil && *input.Resource == "pulse" {
			scope, ownerID := "personal", data.Viewer.ID
			input.Scope, input.OwnerID = &scope, &ownerID
		}
		if err := applySavedViewUpdate(data, &created, input); err != nil {
			return "", err
		}
		data.SavedViews = append(data.SavedViews, created)
		return created.ID, nil
	})
	respondSavedViewMutation(w, r, err, http.StatusCreated, created)
}

func (s *server) updateSavedView(w http.ResponseWriter, r *http.Request) {
	var input domain.SavedViewMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	var updated domain.SavedView
	err := s.mutateSavedView(r, favoriteMutationEvent("view.updated", input), id, input, func(data *domain.Bootstrap) error {
		view, err := savedViewByID(data, id)
		if err != nil {
			return errNotFound
		}
		if target := r.Context().Value(agentReplayKey{}); target != nil {
			if target != view.ID {
				return errNotFound
			}
			replay, ok := r.Context().Value(agentViewReplayKey{}).(*agentViewReplay)
			if !ok {
				return errConflict
			}
			fields := agentViewFields(*view)
			for _, field := range replay.fields {
				if !agentValuesEqual(fields[field], replay.expected[field]) {
					replay.conflict = field
					return errConflict
				}
			}
		}
		before, favoritesBefore := *view, len(data.Favorites)
		if err := applySavedViewUpdate(data, view, input); err != nil {
			return err
		}
		if unchangedEdit(before, *view) && len(data.Favorites) == favoritesBefore {
			updated = before
			return store.ErrNoMutation
		}
		view.UpdatedAt = time.Now().UTC()
		updated = *view
		return nil
	})
	respondSavedViewMutation(w, r, err, http.StatusOK, updated)
}

func (s *server) deleteSavedView(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.mutateSavedView(r, "view.deleted", id, map[string]string{"id": id}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.SavedViews, func(view domain.SavedView) bool { return view.ID == id || view.SlugID == id })
		if target := r.Context().Value(agentReplayKey{}); index < 0 || target != nil && target != data.SavedViews[index].ID {
			return errNotFound
		}
		removedID := data.SavedViews[index].ID
		data.SavedViews = slices.Delete(data.SavedViews, index, index+1)
		removeResourcePreferences(data, "view", removedID)
		return nil
	})
	respondSavedViewMutation(w, r, err, http.StatusNoContent, nil)
}

// shareSavedView issues a revocable, opaque token. Unlike an authenticated view
// URL, the token can be opened by collaborators without a Flow session while
// still exposing only the saved-view definition (not workspace bootstrap data).
func (s *server) shareSavedView(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var view domain.SavedView
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "view.shared", id, nil, func(data *domain.Bootstrap) error {
		item, err := savedViewByID(data, id)
		if err != nil {
			return err
		}
		if item.ShareToken == "" {
			token, tokenErr := randomSecret("view_share_")
			if tokenErr != nil {
				return tokenErr
			}
			now := time.Now().UTC()
			item.ShareToken, item.SharedAt = token, &now
		}
		view = *item
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"view": view, "token": view.ShareToken, "url": "/api/shared/views/" + url.PathEscape(view.ShareToken) + "?workspace=" + url.QueryEscape(workspaceKey(r))})
}

func (s *server) unshareSavedView(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "view.unshared", id, nil, func(data *domain.Bootstrap) error {
		item, err := savedViewByID(data, id)
		if err != nil {
			return err
		}
		item.ShareToken, item.SharedAt = "", nil
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) getSharedView(w http.ResponseWriter, r *http.Request) {
	workspace := strings.TrimSpace(r.URL.Query().Get("workspace"))
	if workspace == "" {
		writeError(w, http.StatusBadRequest, "workspace is required")
		return
	}
	data, closeRead, ok := s.sharedViewInputs(r, workspace)
	defer closeRead()
	if !ok {
		writeSharedResourceNotFound(w)
		return
	}
	token := r.PathValue("token")
	for _, item := range data.SavedViews {
		if item.ShareToken == token {
			// The shared view read returns only teams that prevent sharing.
			if len(data.Teams) != 0 {
				break
			}
			writeJSON(w, http.StatusOK, map[string]any{"view": item, "workspace": data.Workspace})
			return
		}
	}
	writeSharedResourceNotFound(w)
}

// deleteTeamCycles permanently removes a team's historical cycles. Cycles must
// be disabled first so no active schedule is left pointing at deleted data.
func (s *server) deleteTeamCycles(w http.ResponseWriter, r *http.Request) {
	teamID := r.PathValue("id")
	ctx := cycleIssueScope(r.Context(), true, func(domain.Bootstrap) []string { return []string{teamID} })
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "cycle.team_cycles_deleted", teamID, nil, func(data *domain.Bootstrap) error {
		if !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID }) {
			return errNotFound
		}
		if settings, exists := data.CycleSettings[teamID]; exists && settings.Enabled {
			return fmt.Errorf("%w: disable cycles before deleting cycle data", errInvalid)
		}
		removed := map[string]bool{}
		data.Cycles = slices.DeleteFunc(data.Cycles, func(cycle domain.Cycle) bool {
			if cycle.TeamID != teamID {
				return false
			}
			removed[cycle.ID] = true
			return true
		})
		for index := range data.Issues {
			if data.Issues[index].CycleID != nil && removed[*data.Issues[index].CycleID] {
				data.Issues[index].CycleID = nil
			}
		}
		appendAudit(data, "deleted", "team_cycles", teamID, map[string]any{"cycles": len(removed)})
		return nil
	})
	respondMutation(w, err, http.StatusOK, map[string]bool{"deleted": err == nil})
}

func (s *server) updateCycleSettings(w http.ResponseWriter, r *http.Request) {
	var input domain.CycleSettingsMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	teamID := r.PathValue("id")
	var updated domain.CycleSettings
	err := s.store.MutateWorkspace(cycleIssueScope(r.Context(), false, teamAndDescendants(teamID)), workspaceKey(r), "cycle.settings_updated", teamID, input, func(data *domain.Bootstrap) error {
		if !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID }) {
			return errNotFound
		}
		if teamSettings(data, teamID).InheritCycles {
			return fmt.Errorf("%w: cycles are inherited from the parent team", errInvalid)
		}
		settings := data.CycleSettings[teamID]
		if settings.DurationWeeks == 0 {
			// A team without stored settings starts from the built-in defaults
			// (the values a new team gets), with cycles turned on.
			settings = domain.TeamCreationDefaults{}.NewTeamCycleSettings()
			settings.Enabled = true
		}
		if input.Enabled != nil {
			settings.Enabled = *input.Enabled
		}
		if input.DurationWeeks != nil {
			settings.DurationWeeks = *input.DurationWeeks
		}
		if input.CooldownWeeks != nil {
			settings.CooldownWeeks = *input.CooldownWeeks
		}
		if input.StartsOn != nil {
			settings.StartsOn = *input.StartsOn
		}
		if input.UpcomingCount != nil {
			settings.UpcomingCount = *input.UpcomingCount
		}
		if input.AutoAddStarted != nil {
			settings.AutoAddStarted = *input.AutoAddStarted
		}
		if input.AutoAddCompleted != nil {
			settings.AutoAddCompleted = *input.AutoAddCompleted
		}
		if input.Capacity != nil {
			settings.Capacity = *input.Capacity
		}
		if input.AutoCreate != nil {
			settings.AutoCreate = *input.AutoCreate
		}
		if input.AutoAddActive != nil {
			settings.AutoAddActive = *input.AutoAddActive
		}
		if input.AutoAddDueDate != nil {
			settings.AutoAddDueDate = *input.AutoAddDueDate
		}
		if input.AutoMigrate != nil {
			settings.AutoMigrate = *input.AutoMigrate
		}
		if input.FavoriteView != nil {
			settings.FavoriteView = *input.FavoriteView
		}
		if settings.DurationWeeks < 1 || settings.DurationWeeks > 8 || settings.CooldownWeeks < 0 || settings.CooldownWeeks > 8 || settings.StartsOn < 0 || settings.StartsOn > 6 || settings.UpcomingCount < 1 || settings.UpcomingCount > 15 || settings.Capacity < 0 || settings.Capacity > 10000 {
			return errInvalid
		}
		if stored, ok := data.CycleSettings[teamID]; ok && unchangedEdit(stored, settings) {
			updated = stored
			return store.ErrNoMutation
		}
		if data.CycleSettings == nil {
			data.CycleSettings = map[string]domain.CycleSettings{}
		}
		data.CycleSettings[teamID] = settings
		if settings.Enabled && settings.AutoCreate {
			ensureUpcomingCycles(data, teamID, time.Now().UTC())
		}
		syncInheritedCycles(data, teamID)
		updated = settings
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) updateCycle(w http.ResponseWriter, r *http.Request) {
	var input domain.CycleMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	var updated domain.Cycle
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), favoriteMutationEvent("cycle.updated", input), id, input, func(data *domain.Bootstrap) error {
		cycle, err := cycleByID(data, id)
		if err != nil {
			return err
		}
		before, favoritesBefore := *cycle, len(data.Favorites)
		if input.Name != nil {
			name := strings.TrimSpace(*input.Name)
			if name == "" || len(name) > 100 {
				return errInvalid
			}
			cycle.Name = name
		}
		if input.Description != nil {
			cycle.Description = strings.TrimSpace(*input.Description)
		}
		var startsAt, endsAt *time.Time
		if input.StartsAt != nil {
			parsed, err := parseCycleDate(*input.StartsAt)
			if err != nil {
				return errInvalid
			}
			startsAt = &parsed
		}
		if input.EndsAt != nil {
			parsed, err := parseCycleDate(*input.EndsAt)
			if err != nil {
				return errInvalid
			}
			endsAt = &parsed
		}
		if cycle.Status == "completed" {
			if startsAt != nil {
				cycle.StartsAt = *startsAt
			}
			if endsAt != nil {
				cycle.EndsAt = *endsAt
			}
		} else if err := moveCycleDates(data, cycle, startsAt, endsAt, input.ShiftFollowing != nil && *input.ShiftFollowing, cycleClock(data, cycle.TeamID, time.Now())); err != nil {
			return err
		}
		if !cycle.EndsAt.After(cycle.StartsAt) {
			return errInvalid
		}
		if input.Capacity.Set {
			if err := setCycleCapacityOverride(cycle, input.Capacity.Value); err != nil {
				return err
			}
		}
		if input.CapacityByMember != nil {
			for memberID, days := range input.CapacityByMember {
				if !slices.ContainsFunc(data.TeamMembers, func(member domain.TeamMember) bool { return member.TeamID == cycle.TeamID && member.UserID == memberID }) {
					return errInvalid
				}
				for day, value := range days {
					if value < 0 || value > 24 || !validCycleCapacityDay(*cycle, day) {
						return errInvalid
					}
				}
			}
			cycle.CapacityByMember = input.CapacityByMember
		}
		if input.Favorite != nil {
			cycle.Favorite = *input.Favorite
			setFavoriteRecord(data, "cycle", cycle.ID, *input.Favorite)
		}
		if input.Status != nil {
			if !slices.Contains([]string{"upcoming", "current", "completed"}, *input.Status) {
				return errInvalid
			}
			if current := currentCycle(data, cycle.TeamID); *input.Status == "current" && current != nil && current.ID != cycle.ID {
				return errInvalid
			}
			cycle.Status = *input.Status
		}
		if input.Insight != nil {
			measure, slice, segment := input.Insight["measure"], input.Insight["slice"], input.Insight["segment"]
			if !slices.Contains([]string{"Issue count", "Estimate"}, measure) || !slices.Contains([]string{"Status", "Assignee"}, slice) || !slices.Contains([]string{"Priority", "Project"}, segment) {
				return errInvalid
			}
			cycle.Insight = map[string]string{"measure": measure, "slice": slice, "segment": segment}
		}
		if unchangedEdit(before, *cycle) && len(data.Favorites) == favoritesBefore {
			updated = s.cycleForViewer(r, data, before)
			return store.ErrNoMutation
		}
		cycle.UpdatedAt = time.Now().UTC()
		updated = s.cycleForViewer(r, data, *cycle)
		return nil
	})
	s.respondCycle(w, r, err, updated)
}

func (s *server) startCycle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var started domain.Cycle
	ctx := store.WithMutationScope(r.Context(), store.MutationScope{})
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "cycle.started", id, map[string]string{"id": id}, func(data *domain.Bootstrap) error {
		cycle, err := cycleByID(data, id)
		if err != nil {
			return err
		}
		if cycle.Status != "upcoming" || currentCycle(data, cycle.TeamID) != nil || earliestUpcomingCycle(data, cycle.TeamID).ID != id {
			return errInvalid
		}
		now := time.Now().UTC()
		// "Start cycle today" starts it on the team's today.
		clock := cycleClock(data, cycle.TeamID, now)
		if err := moveCycleStart(data, cycle, cycleDay(clock), false, clock); err != nil {
			return err
		}
		startCycleOn(cycle, clock)
		started = s.cycleForViewer(r, data, *cycle)
		return nil
	})
	s.respondCycle(w, r, err, started)
}

// cycleDay is the calendar day (UTC midnight) of a time; cycle dates are whole days.
func cycleDay(value time.Time) time.Time {
	value = value.UTC()
	return time.Date(value.Year(), value.Month(), value.Day(), 0, 0, 0, 0, time.UTC)
}

// cycleClock is now on the team's wall clock, written as a UTC time. Cycle dates are calendar
// days stored as UTC midnights, and a cycle day begins and ends at midnight in the team's
// timezone, so comparing cycle dates with the cycle clock compares team-local days.
func cycleClock(data *domain.Bootstrap, teamID string, now time.Time) time.Time {
	local := now.In(teamLocation(data.TeamSettings[teamID].Timezone))
	return time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), local.Second(), local.Nanosecond(), time.UTC)
}

// cycleEnded reports whether a cycle's last day (EndsAt is inclusive) is over on clock, the
// team's cycle clock.
func cycleEnded(cycle *domain.Cycle, clock time.Time) bool {
	return !clock.Before(cycleDay(cycle.EndsAt).AddDate(0, 0, 1))
}

// completeCurrentCycle marks an ended cycle completed and moves its open issues to next
// when the team migrates them.
func completeCurrentCycle(data *domain.Bootstrap, previous, next *domain.Cycle, now time.Time) {
	previous.Status = "completed"
	previous.UpdatedAt = now
	if next == nil || !data.CycleSettings[previous.TeamID].AutoMigrate {
		return
	}
	for i := range data.Issues {
		issue := &data.Issues[i]
		if issue.CycleID != nil && *issue.CycleID == previous.ID && issue.State.Type != "completed" && issue.State.Type != "canceled" && issue.State.Type != "backlog" {
			issue.CycleID = stringPointer(next.ID)
			issue.UpdatedAt = now
			appendActivity(data, issue.ID, "issue.updated", data.Viewer, map[string]string{"cycle": next.ID, "cycleBefore": previous.ID})
		}
	}
}

// startCycleOn makes target the current cycle. A cycle started before its planned start begins
// today and keeps its planned end, so the cycles after it and the cooldowns between them stay
// where they were; one whose planned days are already over runs its length from today.
// clock is the team's cycle clock (cycleClock), so today is the team's today.
func startCycleOn(target *domain.Cycle, clock time.Time) {
	today := cycleDay(clock)
	length := cycleDay(target.EndsAt).Sub(cycleDay(target.StartsAt))
	if length < 0 {
		length = 13 * 24 * time.Hour
	}
	if target.StartsAt.After(today) {
		target.StartsAt = today
	}
	// A cycle shrunk to a single day (start and end on the same day) keeps that end.
	if cycleDay(target.EndsAt).Before(today) || target.EndsAt.Before(target.StartsAt) {
		target.StartsAt = today
		target.EndsAt = today.Add(length)
	}
	target.Status = "current"
	target.UpdatedAt = time.Now().UTC()
}

func ensureUpcomingCycles(data *domain.Bootstrap, teamID string, now time.Time) {
	settings := data.CycleSettings[teamID]
	wanted := settings.UpcomingCount
	if wanted < 1 {
		wanted = 2
	}
	for countUpcomingCycles(data, teamID) < wanted {
		appendFutureCycle(data, teamID, latestCycle(data, teamID), now)
	}
}

func appendFutureCycle(data *domain.Bootstrap, teamID string, previous *domain.Cycle, now time.Time) *domain.Cycle {
	settings := data.CycleSettings[teamID]
	weeks := settings.DurationWeeks
	if weeks < 1 {
		weeks = 2
	}
	cooldown := settings.CooldownWeeks
	var start time.Time
	number := 1
	if previous != nil {
		start = previous.EndsAt.AddDate(0, 0, 1+cooldown*7)
		number = previous.Number + 1
	} else {
		today := cycleDay(cycleClock(data, teamID, now))
		days := (settings.StartsOn - int(today.Weekday()) + 7) % 7
		if days == 0 {
			days = 7
		}
		start = today.AddDate(0, 0, days)
	}
	// Capacity is automatic (cycle_capacity.go) until someone overrides it.
	cycle := domain.Cycle{ID: idgen.New("cycle_"), Number: number, Name: fmt.Sprintf("Cycle %d", number), TeamID: teamID, StartsAt: start, EndsAt: start.AddDate(0, 0, weeks*7-1), Status: "upcoming", Resources: []domain.CycleResource{}, CreatedAt: now, UpdatedAt: now}
	data.Cycles = append(data.Cycles, cycle)
	return &data.Cycles[len(data.Cycles)-1]
}

func countUpcomingCycles(data *domain.Bootstrap, teamID string) int {
	count := 0
	for _, cycle := range data.Cycles {
		if cycle.TeamID == teamID && cycle.Status == "upcoming" {
			count++
		}
	}
	return count
}

func latestCycle(data *domain.Bootstrap, teamID string) *domain.Cycle {
	var latest *domain.Cycle
	for i := range data.Cycles {
		cycle := &data.Cycles[i]
		if cycle.TeamID == teamID && (latest == nil || cycle.EndsAt.After(latest.EndsAt)) {
			latest = cycle
		}
	}
	return latest
}

func earliestUpcomingCycle(data *domain.Bootstrap, teamID string) *domain.Cycle {
	var earliest *domain.Cycle
	for i := range data.Cycles {
		cycle := &data.Cycles[i]
		if cycle.TeamID == teamID && cycle.Status == "upcoming" && (earliest == nil || cycle.StartsAt.Before(earliest.StartsAt)) {
			earliest = cycle
		}
	}
	return earliest
}

func cycleByID(data *domain.Bootstrap, id string) (*domain.Cycle, error) {
	for i := range data.Cycles {
		if data.Cycles[i].ID == id {
			return &data.Cycles[i], nil
		}
	}
	return nil, errNotFound
}

func parseCycleDate(value string) (time.Time, error) {
	if parsed, err := time.Parse("2006-01-02", value); err == nil {
		return parsed.UTC(), nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	return parsed.UTC(), err
}

func stringPointer(value string) *string { return &value }

func (s *server) createIssue(w http.ResponseWriter, r *http.Request) {
	prepare := telemetry.Begin(r.Context(), telemetry.IssueCreatePrepare)
	defer func() { prepare.End() }()
	var input domain.IssueCreateInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if strings.TrimSpace(input.Title) == "" && input.TemplateID == "" {
		writeError(w, http.StatusBadRequest, "title is required")
		return
	}
	if err := checkIssueTitle(strings.TrimSpace(input.Title)); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var created domain.Issue
	if !s.authDisabled && input.TeamID == "" {
		var projected domain.Bootstrap
		var ok bool
		var err error
		if store.UsesIssueRecordMutations(r.Context()) {
			if s.store.BoundedMetadataEnabled() {
				var release func()
				projected, release, err = s.boundedIssueCreateDefaultTeam(r)
				if release != nil {
					defer finishIssueCreateRead(r.Context(), release)
				}
			} else {
				projected, err = s.store.PagedWorkspaceMetadata(r.Context(), workspaceKey(r), authUser(r).ID)
			}
			ok = err == nil
		} else {
			projected, ok, err = s.store.BootstrapForUser(r.Context(), workspaceKey(r), authUser(r).ID)
		}
		if writeAuthCheckFailure(w, err) {
			return
		}
		if err != nil || !ok || len(projected.Teams) == 0 {
			writeError(w, http.StatusForbidden, "Join a team before creating an issue")
			return
		}
		if store.UsesIssueRecordMutations(r.Context()) {
			filterBootstrapForAPIKey(&projected, r)
			if len(projected.Teams) == 0 {
				writeError(w, 403, "Join a permitted team before creating an issue")
				return
			}
		}
		input.TeamID = projected.Teams[0].ID
	}
	var templateViewer templateAccess
	if input.TemplateID != "" {
		viewer, err := s.requestTemplateAccess(r)
		if err != nil {
			respondMutation(w, err, http.StatusCreated, nil)
			return
		}
		templateViewer = viewer
	}
	prepare.End()
	prepare = telemetry.Timing{}
	ctx, postCommit := store.WithPostCommitPlan(r.Context(), "issue.created")
	setCreateReceiptRefused(w, false)
	err := s.store.MutateWorkspaceWithAggregate(ctx, workspaceKey(r), "issue.created", input, func(data *domain.Bootstrap) (string, error) {
		created = domain.Issue{}
		postCommit.Reset()
		if err := issueCreateTemplateUsable(data, templateViewer, input); err != nil {
			return "", err
		}
		id, err := createIssueInWorkspace(data, input, store.IssueCreationKey(ctx), &created)
		if err == nil {
			s.stageTriageWork(postCommit, r, data, []domain.Issue{created})
		}
		return id, err
	})
	// Only the session epoch check requests a restart, before COMMIT.
	if errors.Is(err, store.ErrIssueAuthorizationPolicyChanged) && bufferedAuthorizationJSON(r) != nil && deferAuthorizationRetry(r, err) {
		markCreateReceiptRefused(w)
		return
	}
	defer telemetry.Begin(ctx, telemetry.ResponseGenerate).End()
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) createProject(w http.ResponseWriter, r *http.Request) {
	markCreateReceiptRefused(w)
	var input domain.ProjectMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if (input.Name == nil || strings.TrimSpace(*input.Name) == "") && input.TemplateID == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	var created domain.Project
	if !s.authDisabled && len(input.TeamIDs) == 0 {
		projected, err := s.store.PagedWorkspaceMetadata(r.Context(), workspaceKey(r), authUser(r).ID)
		if writeAuthCheckFailure(w, err) {
			return
		}
		if err != nil || len(projected.Teams) == 0 {
			writeError(w, http.StatusForbidden, "Join a team before creating a project")
			return
		}
		input.TeamIDs = []string{projected.Teams[0].ID}
	}
	ctx := r.Context()
	if input.TemplateID != "" {
		// The template's legacy linked issues move into the new project and
		// its template issues are created there.
		ctx = projectTemplateScope(ctx, nil, input.TemplateID)
	}
	ctx = projectRecordScope(ctx, "project", "create", "", input)
	// create fills input from the template, so each attempt starts from the
	// request.
	request := input
	var mayJoin func(string) bool
	create := func(data *domain.Bootstrap, nextPosition *float64) (string, error) {
		var template *domain.ProjectTemplate
		if input.TemplateID != "" {
			index := slices.IndexFunc(data.ProjectTemplates, func(template domain.ProjectTemplate) bool { return template.ID == input.TemplateID })
			if index < 0 {
				return "", errNotFound
			}
			found := data.ProjectTemplates[index]
			template = &found
			if input.Name == nil || strings.TrimSpace(*input.Name) == "" {
				input.Name = &template.ProjectName
				if strings.TrimSpace(*input.Name) == "" {
					input.Name = &template.Name
				}
			}
			if input.Summary == nil && template.Summary != "" {
				input.Summary = &template.Summary
			}
			if input.Description == nil && template.Description != "" {
				input.Description = &template.Description
			}
			if input.Icon == nil && template.Icon != "" {
				input.Icon = &template.Icon
			}
			if input.Color == nil && template.Color != "" {
				input.Color = &template.Color
			}
			if input.StatusID == nil && template.StatusID != "" {
				input.StatusID = &template.StatusID
			}
			if input.Priority == nil {
				input.Priority = &template.Priority
			}
			if len(input.TeamIDs) == 0 {
				input.TeamIDs = slices.Clone(template.TeamIDs)
			}
			if input.LabelIDs == nil {
				input.LabelIDs = slices.Clone(template.LabelIDs)
			}
			if input.LeadID == nil && template.LeadID != "" {
				input.LeadID = &template.LeadID
			}
			if len(input.MemberIDs) == 0 {
				input.MemberIDs = slices.Clone(template.MemberIDs)
			}
			if len(input.DependencyIDs) == 0 && input.DependencyRelations == nil {
				input.DependencyIDs, input.DependencyRelations = projectTemplateDependencyInput(data, *template)
			}
			if len(input.Initiatives) == 0 {
				input.Initiatives = slices.DeleteFunc(slices.Clone(template.InitiativeIDs), func(id string) bool {
					_, err := initiativeByID(data, id)
					return err != nil || !mayJoin(id)
				})
			}
		}
		if input.Name == nil || strings.TrimSpace(*input.Name) == "" {
			return "", errInvalid
		}
		now := time.Now().UTC()
		id := idgen.New("project_")
		status := defaultProjectStatus(data)
		teamIDs := input.TeamIDs
		if len(teamIDs) == 0 {
			teamIDs = []string{data.Teams[0].ID}
		}
		position := nextProjectPosition(data.Projects)
		if nextPosition != nil {
			position = *nextPosition
		}
		created = domain.Project{ID: id, Name: strings.TrimSpace(*input.Name), SlugID: domain.SlugWithSuffix(*input.Name, domain.NewSlugSuffix()), Icon: "Project", Color: "#5e6ad2", PriorityLabel: "No priority", Position: position, Health: "noUpdate", Status: status, MemberIDs: []string{}, TeamIDs: teamIDs, DependencyIDs: []string{}, Initiatives: []string{}, Customers: []string{}, Resources: []domain.ProjectResource{}, Milestones: []domain.ProjectMilestone{}, Comments: []domain.Comment{}, DescriptionRevisions: []domain.ProjectDescriptionRevision{}, UpdateCadence: "none", CreatedAt: now, UpdatedAt: now}
		creator := authUser(r)
		if creator.ID == "" {
			creator = data.Viewer
		}
		if creator.ID != "" {
			created.CreatorID = creator.ID
			created.Creator = &creator
			created.BotActor = viewerBotActor(data, creator)
		}
		if err := applyProjectUpdate(data, &created, input); err != nil {
			return "", err
		}
		linkProjectInitiatives(data, &created, nil, nil)
		// Template milestone id -> new project milestone id, for template issues.
		templateMilestones := map[string]string{}
		if template != nil && input.MilestoneDetails == nil {
			// Clients that send milestoneDetails list the template's milestones
			// themselves; API callers get them appended.
			for milestoneIndex, milestone := range template.Milestones {
				item := domain.ProjectMilestone{
					ID: fmt.Sprintf("project_milestone_%s_%d", idgen.Stamp(), milestoneIndex), ProjectID: created.ID,
					Name: milestone.Name, Description: milestone.Description, CreatedAt: now, UpdatedAt: now,
				}
				templateMilestones[milestone.ID] = item.ID
				store.ChildrenOf(&created).AddMilestone(item)
			}
		}
		legacyMilestones := input.Milestones
		if len(input.MilestoneDetails) > 0 {
			legacyMilestones = nil
		}
		for milestoneIndex, name := range legacyMilestones {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			store.ChildrenOf(&created).AddMilestone(domain.ProjectMilestone{
				ID: fmt.Sprintf("project_milestone_%s_l%d", idgen.Stamp(), milestoneIndex), ProjectID: created.ID,
				Name: name, CreatedAt: now, UpdatedAt: now,
			})
		}
		for milestoneIndex, milestone := range input.MilestoneDetails {
			if milestone.Name == nil || strings.TrimSpace(*milestone.Name) == "" {
				continue
			}
			item := domain.ProjectMilestone{
				ID: fmt.Sprintf("project_milestone_%s_d%d", idgen.Stamp(), milestoneIndex), ProjectID: created.ID,
				Name: strings.TrimSpace(*milestone.Name), CreatedAt: now, UpdatedAt: now,
			}
			if template != nil && milestone.TemplateMilestoneID != "" {
				if _, mapped := templateMilestones[milestone.TemplateMilestoneID]; !mapped {
					templateMilestones[milestone.TemplateMilestoneID] = item.ID
				}
			}
			if milestone.Description != nil {
				item.Description = strings.TrimSpace(*milestone.Description)
			}
			if milestone.TargetDate != nil {
				item.TargetDate = optionalString(*milestone.TargetDate)
			}
			store.ChildrenOf(&created).AddMilestone(item)
		}
		data.Projects = append([]domain.Project{created}, data.Projects...)
		if template != nil {
			for issueIndex := range data.Issues {
				if slices.Contains(template.IssueIDs, data.Issues[issueIndex].ID) {
					data.Issues[issueIndex].Project = &domain.ProjectSummary{ID: created.ID, Name: created.Name, Icon: created.Icon, Color: created.Color}
				}
			}
			if _, err := createProjectTemplateIssues(data, *template, created, templateMilestones); err != nil {
				return "", err
			}
		}
		return created.ID, nil
	}
	s.answerLinkWrite(w, r, http.StatusCreated, func() any { return created }, func() (func(string) bool, string, error) {
		return s.newProjectLinks(r, request)
	}, func(may func(string) bool, epoch string) error {
		input, mayJoin = request, may
		setCreateReceiptRefused(w, false)
		return s.store.CreateProjectRecord(store.WithExpectedAuthzEpoch(ctx, epoch), workspaceKey(r), input, create)
	})
}

func (s *server) updateProject(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.updatePortfolioProject(w, r)
		return
	}
	var input domain.ProjectMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	var updated domain.Project
	ctx, postCommit := store.WithPostCommitPlan(r.Context(), "project.updated")
	s.answerProjectEdit(w, r, id, input, &updated, func(removable func(string) bool, epoch string) error {
		mutate := projectEditWithSuggestionPrune(ctx, postCommit, id, input, removable, &updated)
		return s.store.UpdatePortfolioProject(store.WithExpectedAuthzEpoch(ctx, epoch), workspaceKey(r), id, input, mutate)
	})
}

func (s *server) deleteProject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx, postCommit := store.WithPostCommitPlan(projectRecordScope(projectIssueScope(r.Context(), id), "project", "delete", id, nil), "project.deleted")
	mutate := func(data *domain.Bootstrap) error {
		postCommit.Reset()
		index := slices.IndexFunc(data.Projects, func(project domain.Project) bool { return project.ID == id })
		if index < 0 {
			return errNotFound
		}
		removed := data.Projects[index]
		// Restore rebuilds history after relinking the issues. Keep the trash
		// payload independent of the history format.
		store.OmitProjectProgress(&removed)
		if err := appendTrashWithLinks(data, "project", removed.ID, removed.Name, deletedProjectPayload{Project: removed, Updates: data.ProjectUpdates[id]}, captureProjectLinks(data, id)); err != nil {
			return err
		}
		postCommit.Add(store.PostCommitJob{Kind: store.PostCommitPrune, Workspace: data.Workspace.URLKey, Subject: "project", IDs: []string{id}, Before: data.Trash[0].DeletedAt})
		captureTrashExpiry(r.Context(), data.Trash[0])
		data.Projects = slices.Delete(data.Projects, index, index+1)
		for projectIndex := range data.Projects {
			data.Projects[projectIndex].DependencyIDs = slices.DeleteFunc(data.Projects[projectIndex].DependencyIDs, func(projectID string) bool { return projectID == id })
		}
		data.ProjectRelations = slices.DeleteFunc(data.ProjectRelations, func(relation domain.ProjectRelation) bool {
			return relation.ProjectID == id || relation.RelatedProjectID == id
		})
		removeResourcePreferences(data, "project", removed.ID)
		data.Drafts = slices.DeleteFunc(data.Drafts, func(item domain.Draft) bool { return draftBelongsToResource(item, "project", id) })
		for i := range data.Issues {
			if data.Issues[i].Project != nil && data.Issues[i].Project.ID == id {
				// Like the reference app, the deleted project's issues are archived and
				// leave the project; restoring it brings them back.
				data.Issues[i].Project, data.Issues[i].ProjectMilestoneID = nil, nil
				if data.Issues[i].ArchivedAt == nil {
					now := time.Now().UTC()
					data.Issues[i].ArchivedAt, data.Issues[i].UpdatedAt = &now, now
					appendActivity(data, data.Issues[i].ID, "issue.updated", data.Viewer, map[string]string{"archived": "true", "project": id})
				}
			}
		}
		delete(data.ProjectUpdates, id)
		return nil
	}
	workspace := s.store.ResolveWorkspaceKey(workspaceKey(r))
	err := store.ErrTransactionWriteBudget
	if !s.store.DeletionTooLarge(r.Context(), workspace, id, "", nil) {
		err = s.store.MutateWorkspace(ctx, workspace, "project.deleted", id, map[string]string{"id": id}, mutate)
	}
	respondBudgetedMutation(w, err, http.StatusNoContent, nil, deletionAdvice)
}

func (s *server) createInitiative(w http.ResponseWriter, r *http.Request) {
	var input domain.InitiativeMutationInput
	if !decodeJSON(w, r, &input) || input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	var created domain.Initiative
	err := s.store.MutateWorkspaceWithAggregate(projectRecordScope(r.Context(), "initiative", "create", "", input), workspaceKey(r), "initiative.created", input, func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		created = domain.Initiative{ID: idgen.New("initiative_"), Name: strings.TrimSpace(*input.Name), SlugID: domain.SlugWithSuffix(*input.Name, domain.NewSlugSuffix()), Icon: "Initiative", Color: "#d15f64", Status: "active", PriorityLabel: "No priority", Position: nextInitiativePosition(data.Initiatives), Health: "noUpdate", Creator: data.Viewer, BotActor: viewerBotActor(data, data.Viewer), ContributingTeamIDs: []string{}, LabelIDs: []string{}, ParentInitiativeIDs: []string{}, ProjectIDs: []string{}, Resources: []domain.InitiativeResource{}, Comments: []domain.Comment{}, NotificationRules: domain.InitiativeNotificationRules{DescriptionChanges: true, NewUpdate: true}, UpdateSchedule: domain.InitiativeUpdateSchedule{Cadence: "none", Weekday: 1, TimeRange: "09:00-12:00"}, DescriptionHistory: []domain.InitiativeDescriptionRevision{}, CreatedAt: now, UpdatedAt: now}
		if err := applyInitiativeUpdate(data, &created, input); err != nil {
			return "", err
		}
		data.Initiatives = append([]domain.Initiative{created}, data.Initiatives...)
		if data.InitiativeUpdates == nil {
			data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
		}
		data.InitiativeUpdates[created.ID] = []domain.InitiativeUpdate{}
		syncInitiativeProjects(data, created.ID, nil, created.ProjectIDs)
		appendInitiativeAudit(data, nil, created)
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateInitiative(w http.ResponseWriter, r *http.Request) {
	var input domain.InitiativeMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	var updated domain.Initiative
	ctx := r.Context()
	event := favoriteMutationEvent("initiative.updated", input)
	// An initiative edit can reconcile reciprocal project links even when
	// projectIds is omitted. The bounded point writer cannot own that cascade.
	if event == "initiative.updated" && !s.store.BoundedMetadataEnabled() {
		ctx = projectRecordScope(ctx, "initiative", "edit", id, input)
	}
	s.answerInitiativeEdit(w, r, id, input, &updated, func(removable func(string) bool, epoch string) error {
		return s.store.MutateWorkspace(store.WithExpectedAuthzEpoch(ctx, epoch), workspaceKey(r), event, id, input, func(data *domain.Bootstrap) error {
			initiative, err := initiativeByID(data, id)
			if err != nil {
				return err
			}
			before := slices.Clone(initiative.ProjectIDs)
			original, favoritesBefore := *initiative, len(data.Favorites)
			previous := initiativeTrackedProperties(*initiative)
			input := input // The callback can run again.
			if input.ParentInitiativeIDs != nil {
				parents := keepUnseenLinks(domain.InitiativeParents(data)[initiative.ID], normalizedStrings(*input.ParentInitiativeIDs), removable, func(id string) bool {
					_, err := initiativeByID(data, id)
					return err == nil
				})
				input.ParentInitiativeIDs = &parents
			}
			if err := applyInitiativeUpdate(data, initiative, input); err != nil {
				return err
			}
			if input.ContributingTeamIDs != nil {
				initiative.ContributingTeamIDs = keepUnseenLinks(original.ContributingTeamIDs, initiative.ContributingTeamIDs, removable, func(id string) bool {
					return slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == id })
				})
			}
			if input.ProjectIDs != nil {
				initiative.ProjectIDs = initiativeProjectLinks(data, id, before, initiative.ProjectIDs, removable)
			}
			if unchangedEdit(original, *initiative) && len(data.Favorites) == favoritesBefore {
				updated = original
				return store.ErrNoMutation
			}
			initiative.UpdatedAt = time.Now().UTC()
			syncInitiativeProjects(data, id, before, initiative.ProjectIDs)
			appendInitiativeAudit(data, previous, *initiative)
			updated = *initiative
			return nil
		})
	})
}

func (s *server) deleteInitiative(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "initiative", "delete", id, nil), workspaceKey(r), "initiative.deleted", id, map[string]string{"id": id}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.Initiatives, func(item domain.Initiative) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		removed := data.Initiatives[index]
		if err := appendTrashWithLinks(data, "initiative", removed.ID, removed.Name, deletedInitiativePayload{Initiative: removed, Updates: data.InitiativeUpdates[id]}, captureInitiativeLinks(data, id)); err != nil {
			return err
		}
		captureTrashExpiry(r.Context(), data.Trash[0])
		for i := range data.Projects {
			data.Projects[i].Initiatives = removeString(data.Projects[i].Initiatives, id)
		}
		data.Initiatives = slices.Delete(data.Initiatives, index, index+1)
		for i := range data.Initiatives {
			data.Initiatives[i].ParentInitiativeIDs = removeString(data.Initiatives[i].ParentInitiativeIDs, id)
		}
		data.InitiativeRelations = slices.DeleteFunc(data.InitiativeRelations, func(relation domain.InitiativeRelation) bool {
			return relation.InitiativeID == id || relation.RelatedInitiativeID == id
		})
		removeResourcePreferences(data, "initiative", removed.ID)
		data.Drafts = slices.DeleteFunc(data.Drafts, func(item domain.Draft) bool { return draftBelongsToResource(item, "initiative", id) })
		delete(data.InitiativeUpdates, id)
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) createInitiativeReminder(w http.ResponseWriter, r *http.Request) {
	var input struct {
		RemindAt string `json:"remindAt"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	remindAt, err := time.Parse(time.RFC3339, strings.TrimSpace(input.RemindAt))
	if err != nil || !remindAt.After(time.Now().UTC()) {
		writeError(w, http.StatusBadRequest, "remindAt must be a future RFC3339 timestamp")
		return
	}
	id := r.PathValue("id")
	var reminder domain.Notification
	ctx := projectContentScope(r.Context(), id)
	err = s.store.MutateWorkspace(projectRecordScope(ctx, "initiative", "reminder", id, input), workspaceKey(r), "initiative.reminder_created", id, input, func(data *domain.Bootstrap) error {
		initiative, initiativeErr := initiativeByID(data, id)
		if initiativeErr != nil {
			return initiativeErr
		}
		now := time.Now().UTC()
		reminder = domain.Notification{ID: idgen.New("notification_initiative_reminder_"), RecipientID: data.Viewer.ID, Type: "initiativeReminder", SourceType: "initiative", SourceID: id, Actor: data.Viewer, Category: "reminders", GroupKey: "initiative-reminder:" + id + ":" + strconv.FormatInt(remindAt.Unix(), 10), OccurrenceCount: 1, LatestActorIDs: []string{data.Viewer.ID}, SnoozedUntil: &remindAt, CreatedAt: now, UpdatedAt: now}
		data.Notifications = append([]domain.Notification{reminder}, data.Notifications...)
		appendActivity(data, id, "initiative.reminder_created", data.Viewer, map[string]string{"initiativeName": initiative.Name, "remindAt": remindAt.Format(time.RFC3339)})
		return nil
	})
	respondMutation(w, err, http.StatusCreated, reminder)
}

func (s *server) createInitiativeResource(w http.ResponseWriter, r *http.Request) {
	var input domain.ProjectResourceMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	var created domain.InitiativeResource
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "initiative", "resource", id, input), workspaceKey(r), "initiative.resource_created", id, input, func(data *domain.Bootstrap) error {
		initiative, err := initiativeByID(data, id)
		if err != nil {
			return err
		}
		resourceType := "link"
		if input.Type != nil && *input.Type != "" {
			resourceType = *input.Type
		}
		if !slices.Contains([]string{"link", "document"}, resourceType) {
			return errInvalid
		}
		documentID := ""
		resourceURL := ""
		if input.DocumentID != nil {
			documentID = strings.TrimSpace(*input.DocumentID)
		}
		if resourceType == "document" {
			if documentID == "" {
				return errInvalid
			}
			document, documentErr := documentByID(data, documentID)
			if documentErr != nil {
				return documentErr
			}
			resourceURL = "/" + data.Workspace.URLKey + "/document/" + document.SlugID
			if input.Title == nil || strings.TrimSpace(*input.Title) == "" {
				title := documentDisplayTitle(document.Title)
				input.Title = &title
			}
		} else {
			if input.URL == nil || strings.TrimSpace(*input.URL) == "" {
				return errInvalid
			}
			resourceURL = strings.TrimSpace(*input.URL)
		}
		title := resourceURL
		if resourceType == "link" {
			title = resourceLinkName(resourceURL)
		}
		if input.Title != nil && strings.TrimSpace(*input.Title) != "" {
			title = strings.TrimSpace(*input.Title)
		}
		created = domain.InitiativeResource{ID: idgen.New("initiative_resource_"), InitiativeID: id, Type: resourceType, Title: title, URL: resourceURL, DocumentID: documentID, CreatedAt: time.Now().UTC()}
		initiative.Resources = append(initiative.Resources, created)
		initiative.UpdatedAt = created.CreatedAt
		return nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateInitiativeResource(w http.ResponseWriter, r *http.Request) {
	var input domain.ProjectResourceMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	initiativeID, resourceID := r.PathValue("id"), r.PathValue("resourceId")
	var updated domain.InitiativeResource
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "initiative", "resource", initiativeID, input), workspaceKey(r), "initiative.resource_updated", initiativeID, input, func(data *domain.Bootstrap) error {
		initiative, err := initiativeByID(data, initiativeID)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(initiative.Resources, func(resource domain.InitiativeResource) bool { return resource.ID == resourceID })
		if index < 0 {
			return errNotFound
		}
		resource := &initiative.Resources[index]
		before := *resource
		if input.Type != nil {
			if !slices.Contains([]string{"link", "document"}, *input.Type) {
				return errInvalid
			}
			resource.Type = *input.Type
		}
		if input.Title != nil {
			resource.Title = strings.TrimSpace(*input.Title)
		}
		if input.URL != nil {
			if strings.TrimSpace(*input.URL) == "" {
				return errInvalid
			}
			resource.URL = strings.TrimSpace(*input.URL)
		}
		if input.DocumentID != nil {
			document, documentErr := documentByID(data, strings.TrimSpace(*input.DocumentID))
			if documentErr != nil {
				return documentErr
			}
			resource.Type = "document"
			resource.DocumentID = document.ID
			resource.URL = "/" + data.Workspace.URLKey + "/document/" + document.SlugID
			if resource.Title == "" {
				resource.Title = documentDisplayTitle(document.Title)
			}
		}
		updated = *resource
		if unchangedEdit(before, updated) {
			return store.ErrNoMutation
		}
		initiative.UpdatedAt = time.Now().UTC()
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteInitiativeResource(w http.ResponseWriter, r *http.Request) {
	initiativeID, resourceID := r.PathValue("id"), r.PathValue("resourceId")
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "initiative", "resource", initiativeID, nil), workspaceKey(r), "initiative.resource_deleted", initiativeID, map[string]string{"id": resourceID}, func(data *domain.Bootstrap) error {
		initiative, err := initiativeByID(data, initiativeID)
		if err != nil {
			return err
		}
		before := len(initiative.Resources)
		initiative.Resources = slices.DeleteFunc(initiative.Resources, func(resource domain.InitiativeResource) bool { return resource.ID == resourceID })
		if len(initiative.Resources) == before {
			return errNotFound
		}
		initiative.UpdatedAt = time.Now().UTC()
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) createInitiativeComment(w http.ResponseWriter, r *http.Request) {
	var input domain.CommentCreateInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Body) == "" {
		writeError(w, http.StatusBadRequest, "comment body is required")
		return
	}
	if err := normalizeCommentAnchor(&input); err != nil {
		writeCommentCreateError(w, err)
		return
	}
	id := r.PathValue("id")
	var created domain.Comment
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "initiative", "comment", id, input), workspaceKey(r), "initiative.commented", id, input, func(data *domain.Bootstrap) error {
		initiative, err := initiativeByID(data, id)
		if err != nil {
			return err
		}
		// Replies join their thread's root; an inline thread's anchor is unique.
		parentID, err := threadReplyParent(initiative.Comments, input.ParentID)
		if err != nil {
			return err
		}
		if commentAnchorTaken(initiative.Comments, input.AnchorID) {
			return errConflict
		}
		if err := refuseNewFormerMemberMentions(data, nil, input.BodyData); err != nil {
			return err
		}
		created = domain.Comment{ID: idgen.New("initiative_comment_"), Version: 1, Body: strings.TrimSpace(input.Body), BodyData: input.BodyData, ParentID: parentID, Reactions: map[string][]string{}, CreatedAt: time.Now().UTC(), User: data.Viewer, BotActor: viewerBotActor(data, data.Viewer), AnchorID: input.AnchorID, QuotedText: input.QuotedText}
		initiative.Comments = append(initiative.Comments, created)
		initiative.UpdatedAt = created.CreatedAt
		return nil
	})
	if writeCommentCreateError(w, err) {
		return
	}
	respondMutation(w, err, http.StatusCreated, created)
}

// updateInitiativeComment edits a comment's body (its author only, like a
// project comment) or, with a body-less {"resolved": bool} patch, resolves or
// re-opens the comment's thread, which any member may do.
func (s *server) updateInitiativeComment(w http.ResponseWriter, r *http.Request) {
	var input domain.CommentUpdateInput
	if !decodeJSON(w, r, &input) {
		return
	}
	resolveOnly := commentUpdateIsResolveOnly(input)
	if !resolveOnly && strings.TrimSpace(input.Body) == "" {
		writeError(w, http.StatusBadRequest, "comment body is required")
		return
	}
	id, commentID := r.PathValue("id"), r.PathValue("commentId")
	var updated, current domain.Comment
	eventType := "initiative.comment_updated"
	if resolveOnly {
		eventType = "initiative.comment_resolved"
		if !*input.Resolved {
			eventType = "initiative.comment_unresolved"
		}
	}
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "initiative", "comment", id, input), workspaceKey(r), eventType, id, input, func(data *domain.Bootstrap) error {
		initiative, err := initiativeByID(data, id)
		if err != nil {
			return err
		}
		if resolveOnly {
			comment, err := resolveInitiativeComment(initiative, commentID, input)
			if errors.Is(err, errConflict) {
				current = comment
			} else {
				updated = comment
			}
			return err
		}
		index := slices.IndexFunc(initiative.Comments, func(comment domain.Comment) bool { return comment.ID == commentID })
		if index < 0 {
			return errNotFound
		}
		comment := &initiative.Comments[index]
		if !ownComment(data, *comment) && !s.authDisabled {
			return store.ErrAuthForbidden
		}
		if input.ExpectedVersion != nil && comment.Version != *input.ExpectedVersion {
			current = *comment
			return errConflict
		}
		if err := refuseNewFormerMemberMentions(data, comment.BodyData, input.BodyData); err != nil {
			return err
		}
		changed := applyCommentPatch(comment, domain.CommentUpdateInput{Body: input.Body, BodyData: input.BodyData}, nil, false)
		updated = *comment
		if !changed {
			return store.ErrNoMutation
		}
		initiative.UpdatedAt = time.Now().UTC()
		return nil
	})
	if errors.Is(err, errConflict) {
		writeVersionConflict(w, current)
		return
	}
	respondMutation(w, err, http.StatusOK, updated)
}

// deleteInitiativeComment removes a comment and its replies (deleting a
// thread's first comment deletes the thread). The author or a workspace admin
// may delete it.
func (s *server) deleteInitiativeComment(w http.ResponseWriter, r *http.Request) {
	id, commentID := r.PathValue("id"), r.PathValue("commentId")
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "initiative", "comment", id, nil), workspaceKey(r), "initiative.comment_deleted", id, map[string]string{"commentId": commentID}, func(data *domain.Bootstrap) error {
		initiative, err := initiativeByID(data, id)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(initiative.Comments, func(comment domain.Comment) bool { return comment.ID == commentID })
		if index < 0 {
			return errNotFound
		}
		if !canModerateComment(data, initiative.Comments[index]) && !s.authDisabled {
			return store.ErrAuthForbidden
		}
		deleteCommentThread(&initiative.Comments, commentID)
		removeInitiativeThreadSubscriptions(data, initiative.ID, commentID)
		initiative.UpdatedAt = time.Now().UTC()
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) toggleInitiativeCommentReaction(w http.ResponseWriter, r *http.Request) {
	var input domain.ReactionInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Emoji) == "" {
		writeError(w, http.StatusBadRequest, "emoji is required")
		return
	}
	id, commentID := r.PathValue("id"), r.PathValue("commentId")
	var updated domain.Comment
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "initiative", "comment", id, input), workspaceKey(r), "initiative.comment_reaction_toggled", id, input, func(data *domain.Bootstrap) error {
		initiative, err := initiativeByID(data, id)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(initiative.Comments, func(comment domain.Comment) bool { return comment.ID == commentID })
		if index < 0 {
			return errNotFound
		}
		comment := &initiative.Comments[index]
		if comment.Reactions == nil {
			comment.Reactions = map[string][]string{}
		}
		users := comment.Reactions[input.Emoji]
		if slices.Contains(users, data.Viewer.ID) {
			users = removeString(users, data.Viewer.ID)
		} else {
			users = append(users, data.Viewer.ID)
		}
		if len(users) == 0 {
			delete(comment.Reactions, input.Emoji)
		} else {
			comment.Reactions[input.Emoji] = users
		}
		comment.Version++
		updated = *comment
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) createInitiativeUpdate(w http.ResponseWriter, r *http.Request) {
	var input domain.InitiativeUpdateCreateInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Body) == "" {
		writeError(w, http.StatusBadRequest, "update body is required")
		return
	}
	if input.Health != "" && !slices.Contains([]string{"onTrack", "atRisk", "offTrack", "noUpdate"}, input.Health) {
		writeError(w, http.StatusBadRequest, "invalid health")
		return
	}
	id := r.PathValue("id")
	var created domain.InitiativeUpdate
	payload := pulseUpdateEventPayload(&input.Body, input.BodyData, &input.Health)
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "initiative", "update-create", id, input), workspaceKey(r), "initiative.update_created", id, &payload, func(data *domain.Bootstrap) error {
		initiative, err := initiativeByID(data, id)
		if err != nil {
			return err
		}
		health := input.Health
		if health == "" {
			health = initiative.Health
		}
		if health == "noUpdate" {
			health = "onTrack"
		}
		if err := refuseNewFormerMemberMentions(data, nil, input.BodyData); err != nil {
			return err
		}
		created = domain.InitiativeUpdate{ID: idgen.New("initiative_update_"), InitiativeID: id, Body: strings.TrimSpace(input.Body), BodyData: input.BodyData, Health: health, CreatedAt: time.Now().UTC(), User: data.Viewer, Comments: []domain.Comment{}, Reactions: map[string][]string{}, Attachments: []domain.Attachment{}}
		created.Snapshot = initiativePulseSnapshot(data, *initiative, created.CreatedAt)
		created.Diff = pulseDiffBetween(latestInitiativeSnapshot(data.InitiativeUpdates[id]), created.Snapshot)
		if data.InitiativeUpdates == nil {
			data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
		}
		data.InitiativeUpdates[id] = append([]domain.InitiativeUpdate{created}, data.InitiativeUpdates[id]...)
		payload.Child = &webhookChild{ID: created.ID}
		initiative.Health = health
		initiative.UpdatedAt = created.CreatedAt
		return nil
	})
	created.Snapshot = nil // stored for diffs only
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateInitiativeUpdate(w http.ResponseWriter, r *http.Request) {
	var input domain.ProjectUpdateMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id, updateID := r.PathValue("id"), r.PathValue("updateId")
	var updated domain.InitiativeUpdate
	payload := pulseUpdateEventPayload(input.Body, input.BodyData, input.Health)
	payload.Child = &webhookChild{ID: updateID}
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "initiative", "update", id, input), workspaceKey(r), "initiative.update_updated", id, &payload, func(data *domain.Bootstrap) error {
		initiative, err := initiativeByID(data, id)
		if err != nil {
			return err
		}
		updates := data.InitiativeUpdates[id]
		index := slices.IndexFunc(updates, func(item domain.InitiativeUpdate) bool { return item.ID == updateID })
		if index < 0 {
			return errNotFound
		}
		if !canEditPulseUpdate(data, updates[index].User) {
			return store.ErrAuthForbidden
		}
		before, healthBefore := updates[index], initiative.Health
		if input.Body != nil {
			if strings.TrimSpace(*input.Body) == "" {
				return errInvalid
			}
			updates[index].Body = strings.TrimSpace(*input.Body)
		}
		if input.BodyData != nil {
			if err := refuseNewFormerMemberMentions(data, updates[index].BodyData, input.BodyData); err != nil {
				return err
			}
			updates[index].BodyData = input.BodyData
		}
		if input.Health != nil {
			if !slices.Contains([]string{"onTrack", "atRisk", "offTrack"}, *input.Health) {
				return errInvalid
			}
			updates[index].Health = *input.Health
			if index == 0 {
				initiative.Health = *input.Health
			}
		}
		if unchangedEdit(before, updates[index]) && initiative.Health == healthBefore {
			updated = before
			return store.ErrNoMutation
		}
		now := time.Now().UTC()
		updates[index].EditedAt = &now
		initiative.UpdatedAt = now
		data.InitiativeUpdates[id] = updates
		updated = updates[index]
		return nil
	})
	updated.Snapshot = nil // stored for diffs only
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteInitiativeUpdate(w http.ResponseWriter, r *http.Request) {
	id, updateID := r.PathValue("id"), r.PathValue("updateId")
	payload := childEventPayload{ID: &updateID, Child: &webhookChild{ID: updateID}}
	ctx, postCommit := store.WithPostCommitPlan(projectRecordScope(r.Context(), "initiative", "update", id, nil), "initiative.update_deleted")
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "initiative.update_deleted", id, &payload, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		initiative, err := initiativeByID(data, id)
		if err != nil {
			return err
		}
		updates := data.InitiativeUpdates[id]
		index := slices.IndexFunc(updates, func(item domain.InitiativeUpdate) bool { return item.ID == updateID })
		if index < 0 {
			return errNotFound
		}
		if !canEditPulseUpdate(data, updates[index].User) {
			return store.ErrAuthForbidden
		}
		source := pulseHealthSource(initiative.UpdatedAt, updates[0].EditedAt, len(updates), func(i int) time.Time { return updates[i].CreatedAt })
		suppliedHealth := source == index && updates[index].Health == initiative.Health
		stageFileCleanup(postCommit, data.Workspace.URLKey, attachmentUploadNames(updates[index].Attachments))
		removed := updates[index]
		removed.Snapshot = nil
		payload.Child.Entity = removed
		updates = slices.Delete(updates, index, index+1)
		data.InitiativeUpdates[id] = updates
		if !suppliedHealth {
			return nil
		}
		if len(updates) > 0 {
			sortInitiativeUpdates(updates)
			initiative.Health = updates[0].Health
			initiative.UpdatedAt = updates[0].CreatedAt
			return nil
		}
		initiative.Health = "noUpdate"
		initiative.UpdatedAt = time.Now().UTC()
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) createInitiativeUpdateComment(w http.ResponseWriter, r *http.Request) {
	var input domain.CommentCreateInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Body) == "" {
		writeError(w, http.StatusBadRequest, "comment body is required")
		return
	}
	initiativeID, updateID := r.PathValue("id"), r.PathValue("updateId")
	var updated domain.InitiativeUpdate
	ctx := store.WithMutationScope(r.Context(), pulseUpdateScope(updateID))
	err := s.store.MutateWorkspace(projectRecordScope(ctx, "initiative", "update", initiativeID, input), workspaceKey(r), "initiative.update_commented", initiativeID, input, func(data *domain.Bootstrap) error {
		initiative, err := initiativeByID(data, initiativeID)
		if err != nil {
			return err
		}
		updates := data.InitiativeUpdates[initiativeID]
		index := slices.IndexFunc(updates, func(update domain.InitiativeUpdate) bool { return update.ID == updateID })
		if index < 0 {
			return errNotFound
		}
		now := time.Now().UTC()
		if err := refuseNewFormerMemberMentions(data, nil, input.BodyData); err != nil {
			return err
		}
		comment := domain.Comment{ID: idgen.New("initiative_update_comment_"), Body: strings.TrimSpace(input.Body), BodyData: input.BodyData, ParentID: input.ParentID, Reactions: map[string][]string{}, CreatedAt: now, User: data.Viewer, BotActor: viewerBotActor(data, data.Viewer)}
		updates[index].Comments = append(updates[index].Comments, comment)
		data.InitiativeUpdates[initiativeID] = updates
		updated = updates[index]
		notifyUpdateAuthor(data, "initiative", initiativeID, initiative.Name, updateID, updates[index].User, notificationUpdateComment, comment.ID, "", now)
		return nil
	})
	updated.Snapshot = nil // stored for diffs only
	respondMutation(w, err, http.StatusCreated, updated)
}

func (s *server) toggleInitiativeUpdateReaction(w http.ResponseWriter, r *http.Request) {
	var input domain.ReactionInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Emoji) == "" {
		writeError(w, http.StatusBadRequest, "emoji is required")
		return
	}
	initiativeID, updateID := r.PathValue("id"), r.PathValue("updateId")
	var updated domain.InitiativeUpdate
	ctx := store.WithMutationScope(r.Context(), pulseUpdateScope(updateID))
	err := s.store.MutateWorkspace(projectRecordScope(ctx, "initiative", "update", initiativeID, input), workspaceKey(r), "initiative.update_reaction_toggled", initiativeID, input, func(data *domain.Bootstrap) error {
		initiative, err := initiativeByID(data, initiativeID)
		if err != nil {
			return err
		}
		updates := data.InitiativeUpdates[initiativeID]
		index := slices.IndexFunc(updates, func(update domain.InitiativeUpdate) bool { return update.ID == updateID })
		if index < 0 {
			return errNotFound
		}
		if updates[index].Reactions == nil {
			updates[index].Reactions = map[string][]string{}
		}
		users := updates[index].Reactions[input.Emoji]
		viewerIndex := slices.Index(users, data.Viewer.ID)
		if viewerIndex >= 0 {
			users = slices.Delete(users, viewerIndex, viewerIndex+1)
		} else {
			users = append(users, data.Viewer.ID)
			notifyUpdateAuthor(data, "initiative", initiativeID, initiative.Name, updateID, updates[index].User, notificationUpdateReaction, "", input.Emoji, time.Now().UTC())
		}
		if len(users) == 0 {
			delete(updates[index].Reactions, input.Emoji)
		} else {
			updates[index].Reactions[input.Emoji] = users
		}
		data.InitiativeUpdates[initiativeID] = updates
		updated = updates[index]
		return nil
	})
	updated.Snapshot = nil // stored for diffs only
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) createProjectResource(w http.ResponseWriter, r *http.Request) {
	var input domain.ProjectResourceMutationInput
	if !decodeJSON(w, r, &input) || input.URL == nil || strings.TrimSpace(*input.URL) == "" {
		writeError(w, http.StatusBadRequest, "resource URL is required")
		return
	}
	projectID := r.PathValue("id")
	actor := requestActor(s, r)
	var created domain.ProjectResource
	err := s.store.AddProjectResource(projectRecordScope(r.Context(), "project", "resource", projectID, input), workspaceKey(r), projectID, input, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		resourceType := "link"
		if input.Type != nil && strings.TrimSpace(*input.Type) != "" {
			resourceType = strings.TrimSpace(*input.Type)
		}
		if !slices.Contains([]string{"link", "document"}, resourceType) {
			return errInvalid
		}
		title := strings.TrimSpace(*input.URL)
		if resourceType == "link" {
			title = resourceLinkName(title)
		}
		if input.Title != nil && strings.TrimSpace(*input.Title) != "" {
			title = strings.TrimSpace(*input.Title)
		}
		created = domain.ProjectResource{ID: idgen.New("project_resource_"), ProjectID: projectID, Type: resourceType, Title: title, URL: strings.TrimSpace(*input.URL), PinnedTeamIDs: []string{}, CreatorID: actor.ID, CreatedAt: time.Now().UTC()}
		project.Resources = append(project.Resources, created)
		project.UpdatedAt = created.CreatedAt
		return nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateProjectResource(w http.ResponseWriter, r *http.Request) {
	var input domain.ProjectResourceMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	projectID, resourceID := r.PathValue("id"), r.PathValue("resourceId")
	var updated domain.ProjectResource
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "project", "resource", projectID, input), workspaceKey(r), "project.resource_updated", projectID, input, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(project.Resources, func(resource domain.ProjectResource) bool { return resource.ID == resourceID })
		if index < 0 {
			return errNotFound
		}
		resource := &project.Resources[index]
		before := *resource
		if input.Type != nil {
			if !slices.Contains([]string{"link", "document"}, *input.Type) {
				return errInvalid
			}
			resource.Type = *input.Type
		}
		if input.Title != nil {
			resource.Title = strings.TrimSpace(*input.Title)
		}
		if input.URL != nil {
			if strings.TrimSpace(*input.URL) == "" {
				return errInvalid
			}
			resource.URL = strings.TrimSpace(*input.URL)
		}
		if input.PinnedTeamIDs != nil {
			teamIDs := normalizedStrings(*input.PinnedTeamIDs)
			if slices.ContainsFunc(teamIDs, func(id string) bool {
				return !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == id })
			}) {
				return errInvalid
			}
			resource.PinnedTeamIDs = teamIDs
		}
		updated = *resource
		if unchangedEdit(before, updated) {
			return store.ErrNoMutation
		}
		project.UpdatedAt = time.Now().UTC()
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteProjectResource(w http.ResponseWriter, r *http.Request) {
	projectID, resourceID := r.PathValue("id"), r.PathValue("resourceId")
	err := s.store.RemoveProjectResource(projectRecordScope(r.Context(), "project", "resource", projectID, nil), workspaceKey(r), projectID, resourceID, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		before := len(project.Resources)
		project.Resources = slices.DeleteFunc(project.Resources, func(resource domain.ProjectResource) bool { return resource.ID == resourceID })
		if len(project.Resources) == before {
			return errNotFound
		}
		project.UpdatedAt = time.Now().UTC()
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) createProjectMilestone(w http.ResponseWriter, r *http.Request) {
	var input domain.ProjectMilestoneMutationInput
	if !decodeJSON(w, r, &input) || input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "milestone name is required")
		return
	}
	projectID := r.PathValue("id")
	var created domain.ProjectMilestone
	payload := milestoneEventPayload(input)
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "project", "milestone", projectID, input), workspaceKey(r), "project.milestone_created", projectID, &payload, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		if !toolAccess(r.Context()).project(*project) {
			return store.ErrAuthForbidden
		}
		now := time.Now().UTC()
		created = domain.ProjectMilestone{ID: idgen.New("project_milestone_"), ProjectID: projectID, Name: strings.TrimSpace(*input.Name), CreatedAt: now, UpdatedAt: now}
		if input.Description != nil {
			created.Description = strings.TrimSpace(*input.Description)
		}
		if input.TargetDate != nil {
			created.TargetDate = optionalString(*input.TargetDate)
		}
		store.ChildrenOf(project).AddMilestone(created)
		project.UpdatedAt = now
		payload.Child = &webhookChild{ID: created.ID}
		appendAudit(data, "milestone_created", "project", projectID, map[string]any{"milestoneId": created.ID, "milestoneName": created.Name})
		return nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateProjectMilestone(w http.ResponseWriter, r *http.Request) {
	var input domain.ProjectMilestoneMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	projectID, milestoneID := r.PathValue("id"), r.PathValue("milestoneId")
	var updated domain.ProjectMilestone
	payload := milestoneEventPayload(input)
	payload.Child = &webhookChild{ID: milestoneID}
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "project", "milestone", projectID, input), workspaceKey(r), "project.milestone_updated", projectID, &payload, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		if !toolAccess(r.Context()).project(*project) {
			return store.ErrAuthForbidden
		}
		milestone := store.ChildrenOf(project).Milestone(milestoneID)
		if milestone == nil {
			return errNotFound
		}
		before := *milestone
		if input.Name != nil {
			if strings.TrimSpace(*input.Name) == "" {
				return errInvalid
			}
			milestone.Name = strings.TrimSpace(*input.Name)
		}
		if input.TargetDate != nil {
			milestone.TargetDate = optionalString(*input.TargetDate)
		}
		if input.Description != nil {
			if next := strings.TrimSpace(*input.Description); next != milestone.Description {
				store.AddMilestoneRevision(milestone, domain.ProjectDescriptionRevision{ID: idgen.New("milestone_description_revision_"), ProjectID: projectID, Description: milestone.Description, Author: data.Viewer, CreatedAt: time.Now().UTC()})
				milestone.Description = next
			}
		}
		if unchangedEdit(before, *milestone) {
			updated = before
			return store.ErrNoMutation
		}
		milestone.UpdatedAt = time.Now().UTC()
		project.UpdatedAt = milestone.UpdatedAt
		updated = *milestone
		appendAudit(data, "milestone_updated", "project", projectID, map[string]any{"milestoneId": milestone.ID, "milestoneName": milestone.Name})
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) reorderProjectMilestones(w http.ResponseWriter, r *http.Request) {
	var input publicapi.ProjectMilestoneReorderInput
	if !decodeJSON(w, r, &input) {
		return
	}
	projectID := r.PathValue("id")
	var updated []domain.ProjectMilestone
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "project", "milestone", projectID, input), workspaceKey(r), "project.milestones_reordered", projectID, input, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		children := store.ChildrenOf(project)
		if !children.ReorderMilestones(input.IDs) {
			return errInvalid
		}
		project.UpdatedAt = time.Now().UTC()
		updated = slices.Clone(children.Milestones())
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteProjectMilestone(w http.ResponseWriter, r *http.Request) {
	projectID, milestoneID := r.PathValue("id"), r.PathValue("milestoneId")
	// Only issues carrying the milestone (a sparse indexed attribute) change.
	ctx := store.WithMutationScope(r.Context(), store.MutationScope{Retires: retiredRecords("projects", projectID), IssueAttributes: []store.IssueColumnScope{{Column: "projectMilestoneId", Values: []string{milestoneID}}}, IssueFilter: func(issue domain.Issue) bool {
		return issue.ProjectMilestoneID != nil && *issue.ProjectMilestoneID == milestoneID
	}})
	payload := childEventPayload{ID: &milestoneID, Child: &webhookChild{ID: milestoneID}}
	err := s.store.MutateWorkspace(projectRecordScope(ctx, "project", "milestone", projectID, nil), workspaceKey(r), "project.milestone_deleted", projectID, &payload, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		removed, index := store.ChildrenOf(project).DeleteMilestone(milestoneID)
		if index < 0 {
			return errNotFound
		}
		removed.DescriptionRevisions = nil
		payload.Child.Entity = struct {
			domain.ProjectMilestone
			SortOrder int `json:"sortOrder"`
		}{removed, index}
		appendAudit(data, "milestone_deleted", "project", projectID, map[string]any{"milestoneName": removed.Name})
		for index := range data.Issues {
			if data.Issues[index].ProjectMilestoneID != nil && *data.Issues[index].ProjectMilestoneID == milestoneID {
				data.Issues[index].ProjectMilestoneID = nil
				data.Issues[index].UpdatedAt = time.Now().UTC()
				data.Issues[index].Version++
			}
		}
		project.UpdatedAt = time.Now().UTC()
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) createProjectComment(w http.ResponseWriter, r *http.Request) {
	var input domain.CommentCreateInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Body) == "" {
		writeError(w, http.StatusBadRequest, "comment body is required")
		return
	}
	if err := normalizeCommentAnchor(&input); err != nil {
		writeCommentCreateError(w, err)
		return
	}
	projectID := r.PathValue("id")
	var created domain.Comment
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "project", "comment", projectID, input), workspaceKey(r), "project.commented", projectID, input, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		children := store.ChildrenOf(project)
		parentID := input.ParentID
		if parentID != nil {
			parent := children.Comment(*parentID)
			if parent == nil {
				return errNotFound
			}
			// A retry must resolve the original parent in its own snapshot.
			if parent.ParentID != nil {
				parentID = parent.ParentID
			}
		}
		// An inline description thread's anchor is unique within the project.
		if commentAnchorTaken(children.Comments(), input.AnchorID) {
			return errConflict
		}
		if err := refuseNewFormerMemberMentions(data, nil, input.BodyData); err != nil {
			return err
		}
		created = domain.Comment{ID: idgen.New("project_comment_"), Version: 1, Body: strings.TrimSpace(input.Body), BodyData: input.BodyData, ParentID: parentID, Reactions: map[string][]string{}, CreatedAt: time.Now().UTC(), User: data.Viewer, BotActor: viewerBotActor(data, data.Viewer), AnchorID: input.AnchorID, QuotedText: input.QuotedText}
		children.AddComment(created)
		project.UpdatedAt = created.CreatedAt
		return nil
	})
	if writeCommentCreateError(w, err) {
		return
	}
	respondMutation(w, err, http.StatusCreated, created)
}

// updateProjectComment edits a project comment's body. Only the comment's
// author may edit it (matching the reference app, where admins can delete but never
// rewrite another member's words). A body-less {"resolved": bool} patch
// resolves or re-opens the comment's thread, which any member may do.
func (s *server) updateProjectComment(w http.ResponseWriter, r *http.Request) {
	var input domain.CommentUpdateInput
	if !decodeJSON(w, r, &input) {
		return
	}
	resolveOnly := commentUpdateIsResolveOnly(input)
	if !resolveOnly && strings.TrimSpace(input.Body) == "" {
		writeError(w, http.StatusBadRequest, "comment body is required")
		return
	}
	projectID, commentID := r.PathValue("id"), r.PathValue("commentId")
	var updated, current domain.Comment
	eventType := "project.comment_updated"
	if resolveOnly {
		eventType = "project.comment_resolved"
		if !*input.Resolved {
			eventType = "project.comment_unresolved"
		}
	}
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "project", "comment", projectID, input), workspaceKey(r), eventType, projectID, input, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		if resolveOnly {
			comment, err := resolveProjectComment(data, project, commentID, input)
			if errors.Is(err, errConflict) {
				current = comment
			} else {
				updated = comment
			}
			return err
		}
		comment := store.ChildrenOf(project).Comment(commentID)
		if comment == nil {
			return errNotFound
		}
		if !ownComment(data, *comment) {
			return store.ErrAuthForbidden
		}
		if input.ExpectedVersion != nil && comment.Version != *input.ExpectedVersion {
			current = *comment
			return errConflict
		}
		if err := refuseNewFormerMemberMentions(data, comment.BodyData, input.BodyData); err != nil {
			return err
		}
		changed := applyCommentPatch(comment, domain.CommentUpdateInput{Body: input.Body, BodyData: input.BodyData}, nil, false)
		updated = *comment
		if !changed {
			return store.ErrNoMutation
		}
		project.UpdatedAt = time.Now().UTC()
		return nil
	})
	if errors.Is(err, errConflict) {
		writeVersionConflict(w, current)
		return
	}
	respondMutation(w, err, http.StatusOK, updated)
}

// deleteProjectComment removes a comment and its replies. The author or a
// workspace admin may delete it.
func (s *server) deleteProjectComment(w http.ResponseWriter, r *http.Request) {
	projectID, commentID := r.PathValue("id"), r.PathValue("commentId")
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "project", "comment", projectID, nil), workspaceKey(r), "project.comment_deleted", projectID, map[string]string{"commentId": commentID}, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		children := store.ChildrenOf(project)
		comment := children.Comment(commentID)
		if comment == nil {
			return errNotFound
		}
		if !canModerateComment(data, *comment) && !s.authDisabled {
			return store.ErrAuthForbidden
		}
		children.DeleteComment(commentID)
		removeProjectThreadSubscriptions(data, projectID, commentID)
		project.UpdatedAt = time.Now().UTC()
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) toggleProjectCommentReaction(w http.ResponseWriter, r *http.Request) {
	var input domain.ReactionInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Emoji) == "" {
		writeError(w, http.StatusBadRequest, "emoji is required")
		return
	}
	projectID, commentID := r.PathValue("id"), r.PathValue("commentId")
	var updated domain.Comment
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "project", "comment", projectID, input), workspaceKey(r), "project.comment_reaction_toggled", projectID, input, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		comment := store.ChildrenOf(project).Comment(commentID)
		if comment == nil {
			return errNotFound
		}
		if comment.Reactions == nil {
			comment.Reactions = map[string][]string{}
		}
		users := comment.Reactions[input.Emoji]
		if slices.Contains(users, data.Viewer.ID) {
			users = removeString(users, data.Viewer.ID)
		} else {
			users = append(users, data.Viewer.ID)
		}
		if len(users) == 0 {
			delete(comment.Reactions, input.Emoji)
		} else {
			comment.Reactions[input.Emoji] = users
		}
		comment.Version++
		updated = *comment
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) createProjectUpdate(w http.ResponseWriter, r *http.Request) {
	var input domain.ProjectUpdateCreateInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Body) == "" {
		writeError(w, http.StatusBadRequest, "update body is required")
		return
	}
	if input.Health != "" && !slices.Contains([]string{"onTrack", "atRisk", "offTrack", "noUpdate"}, input.Health) {
		writeError(w, http.StatusBadRequest, "invalid health")
		return
	}
	id := r.PathValue("id")
	var created domain.ProjectUpdate
	var snapshot *domain.PulseSnapshot
	if s.store.BoundedMetadataEnabled() {
		read, found, err := s.store.BeginPulseRead(r.Context(), workspaceKey(r), false)
		if err != nil {
			markCreateReceiptRefused(w)
			if r.Context().Err() != nil {
				respondMutation(w, err, http.StatusCreated, nil)
			} else {
				issueRecordsError(w, err)
			}
			return
		}
		if found {
			defer read.Close()
			if project := pulseProjectIn(read.Snapshot, id); project != nil {
				snapshot = s.projectPulseSnapshot(r.Context(), read.Snapshot.Workspace.URLKey, *project, time.Now().UTC())
			}
		}
	} else if feed, ok := s.store.PulseFeed(workspaceKey(r)); ok {
		if project := pulseProjectIn(feed, id); project != nil {
			snapshot = s.projectPulseSnapshot(r.Context(), feed.Workspace.URLKey, *project, time.Now().UTC())
		}
	}
	// Posting an update archives the project's pending update reminders,
	// which are notifications owned by the project.
	ctx := projectContentScope(r.Context(), id)
	payload := pulseUpdateEventPayload(&input.Body, input.BodyData, &input.Health)
	err := s.store.MutateWorkspaceWithAggregate(projectRecordScope(ctx, "project", "update-create", id, input), workspaceKey(r), "project.update_created", &payload, func(data *domain.Bootstrap) (string, error) {
		project, err := fullProjectByID(data, id)
		if err != nil {
			return "", err
		}
		now := time.Now().UTC()
		health := input.Health
		if health == "" {
			health = project.Health
			if health == "noUpdate" {
				health = "onTrack"
			}
		}
		if err := refuseNewFormerMemberMentions(data, nil, input.BodyData); err != nil {
			return "", err
		}
		created = domain.ProjectUpdate{ID: idgen.New("project_update_"), ProjectID: id, Body: strings.TrimSpace(input.Body), BodyData: input.BodyData, Health: health, CreatedAt: now, User: data.Viewer, Comments: []domain.Comment{}, Reactions: map[string][]string{}, Attachments: []domain.Attachment{}}
		if snapshot != nil {
			// Status, lead, priority and dates are read again under the lock;
			// milestone progress comes from the pre-read issue counts.
			current := *snapshot
			priority := project.Priority
			current.CapturedAt, current.StatusID, current.Status, current.Priority, current.PriorityLabel = now, project.Status.ID, project.Status.Name, &priority, project.PriorityLabel
			current.StartDate, current.TargetDate = optionalDate(project.StartDate), optionalDate(project.TargetDate)
			current.LeadID, current.Lead = userName(project.Lead)
			created.Snapshot = &current
			created.Diff = pulseDiffBetween(latestProjectSnapshot(data.ProjectUpdates[id]), created.Snapshot)
		}
		settings, _ := data.Settings["projectUpdates"].(map[string]any)
		if cadence := projectScheduleDays(*project, intFromAny(settings["cadenceDays"])); cadence > 0 {
			dueAt := projectNextUpdateDue(*project, now, cadence)
			created.DueAt = &dueAt
		}
		if data.ProjectUpdates == nil {
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
		}
		data.ProjectUpdates[id] = append([]domain.ProjectUpdate{created}, data.ProjectUpdates[id]...)
		payload.Child = &webhookChild{ID: created.ID}
		project.Health = health
		project.UpdatedAt = now
		for index := range data.Notifications {
			notification := &data.Notifications[index]
			if notification.ProjectID == id && strings.HasPrefix(notification.Type, "projectUpdate") && notification.ArchivedAt == nil {
				notification.ArchivedAt = &now
				notification.ReadAt = &now
				notification.UpdatedAt = now
			}
		}
		return id, nil
	})
	created.Snapshot = nil // stored for diffs only
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) deleteProjectUpdate(w http.ResponseWriter, r *http.Request) {
	projectID, updateID := r.PathValue("id"), r.PathValue("updateId")
	payload := childEventPayload{ID: &updateID, Child: &webhookChild{ID: updateID}}
	ctx, postCommit := store.WithPostCommitPlan(projectRecordScope(r.Context(), "project", "update", projectID, nil), "project.update_deleted")
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "project.update_deleted", projectID, &payload, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		updates := data.ProjectUpdates[projectID]
		index := slices.IndexFunc(updates, func(update domain.ProjectUpdate) bool { return update.ID == updateID })
		if index < 0 {
			return errNotFound
		}
		if !canEditPulseUpdate(data, updates[index].User) {
			return store.ErrAuthForbidden
		}
		source := pulseHealthSource(project.UpdatedAt, updates[0].EditedAt, len(updates), func(i int) time.Time { return updates[i].CreatedAt })
		suppliedHealth := source == index && updates[index].Health == project.Health
		stageFileCleanup(postCommit, data.Workspace.URLKey, attachmentUploadNames(updates[index].Attachments))
		removed := updates[index]
		removed.Snapshot = nil // stored for diffs only
		payload.Child.Entity = removed
		remaining := slices.Delete(updates, index, index+1)
		data.ProjectUpdates[projectID] = remaining
		if suppliedHealth {
			if len(remaining) > 0 {
				sortProjectUpdates(remaining)
				project.Health = remaining[0].Health
				project.UpdatedAt = remaining[0].CreatedAt
			} else {
				project.Health = "noUpdate"
				project.UpdatedAt = time.Now().UTC()
			}
		}
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) updateProjectUpdate(w http.ResponseWriter, r *http.Request) {
	var input domain.ProjectUpdateMutationInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Body != nil && strings.TrimSpace(*input.Body) == "" {
		writeError(w, http.StatusBadRequest, "update body is required")
		return
	}
	if input.Health != nil && !slices.Contains([]string{"onTrack", "atRisk", "offTrack", "noUpdate"}, *input.Health) {
		writeError(w, http.StatusBadRequest, "invalid health")
		return
	}
	projectID, updateID := r.PathValue("id"), r.PathValue("updateId")
	var updated domain.ProjectUpdate
	payload := pulseUpdateEventPayload(input.Body, input.BodyData, input.Health)
	payload.Child = &webhookChild{ID: updateID}
	err := s.store.MutateWorkspace(projectRecordScope(r.Context(), "project", "update", projectID, input), workspaceKey(r), "project.update_updated", projectID, &payload, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		updates := data.ProjectUpdates[projectID]
		index := slices.IndexFunc(updates, func(update domain.ProjectUpdate) bool { return update.ID == updateID })
		if index < 0 {
			return errNotFound
		}
		if !canEditPulseUpdate(data, updates[index].User) {
			return store.ErrAuthForbidden
		}
		before, healthBefore := updates[index], project.Health
		if input.Body != nil {
			updates[index].Body = strings.TrimSpace(*input.Body)
		}
		if input.BodyData != nil {
			if err := refuseNewFormerMemberMentions(data, updates[index].BodyData, input.BodyData); err != nil {
				return err
			}
			updates[index].BodyData = input.BodyData
		}
		if input.Health != nil {
			updates[index].Health = *input.Health
			if index == 0 {
				project.Health = *input.Health
			}
		}
		if unchangedEdit(before, updates[index]) && project.Health == healthBefore {
			updated = before
			return store.ErrNoMutation
		}
		now := time.Now().UTC()
		updates[index].EditedAt = &now
		project.UpdatedAt = now
		data.ProjectUpdates[projectID] = updates
		updated = updates[index]
		return nil
	})
	updated.Snapshot = nil // stored for diffs only
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) createProjectUpdateComment(w http.ResponseWriter, r *http.Request) {
	var input domain.CommentCreateInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Body) == "" {
		writeError(w, http.StatusBadRequest, "comment body is required")
		return
	}
	projectID, updateID := r.PathValue("id"), r.PathValue("updateId")
	var updated domain.ProjectUpdate
	ctx := store.WithMutationScope(r.Context(), pulseUpdateScope(updateID))
	err := s.store.MutateWorkspace(projectRecordScope(ctx, "project", "update", projectID, input), workspaceKey(r), "project.update_commented", projectID, input, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		updates := data.ProjectUpdates[projectID]
		index := slices.IndexFunc(updates, func(update domain.ProjectUpdate) bool { return update.ID == updateID })
		if index < 0 {
			return errNotFound
		}
		now := time.Now().UTC()
		if err := refuseNewFormerMemberMentions(data, nil, input.BodyData); err != nil {
			return err
		}
		comment := domain.Comment{ID: idgen.New("project_update_comment_"), Body: strings.TrimSpace(input.Body), BodyData: input.BodyData, ParentID: input.ParentID, Reactions: map[string][]string{}, CreatedAt: now, User: data.Viewer, BotActor: viewerBotActor(data, data.Viewer)}
		updates[index].Comments = append(updates[index].Comments, comment)
		data.ProjectUpdates[projectID] = updates
		updated = updates[index]
		notifyUpdateAuthor(data, "project", projectID, project.Name, updateID, updates[index].User, notificationUpdateComment, comment.ID, "", now)
		return nil
	})
	updated.Snapshot = nil // stored for diffs only
	respondMutation(w, err, http.StatusCreated, updated)
}

func (s *server) toggleProjectUpdateReaction(w http.ResponseWriter, r *http.Request) {
	var input domain.ReactionInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Emoji) == "" {
		writeError(w, http.StatusBadRequest, "emoji is required")
		return
	}
	projectID, updateID := r.PathValue("id"), r.PathValue("updateId")
	var updated domain.ProjectUpdate
	ctx := store.WithMutationScope(r.Context(), pulseUpdateScope(updateID))
	err := s.store.MutateWorkspace(projectRecordScope(ctx, "project", "update", projectID, input), workspaceKey(r), "project.update_reaction_toggled", projectID, input, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, projectID)
		if err != nil {
			return err
		}
		updates := data.ProjectUpdates[projectID]
		index := slices.IndexFunc(updates, func(update domain.ProjectUpdate) bool { return update.ID == updateID })
		if index < 0 {
			return errNotFound
		}
		if updates[index].Reactions == nil {
			updates[index].Reactions = map[string][]string{}
		}
		viewerID := data.Viewer.ID
		users := updates[index].Reactions[input.Emoji]
		viewerIndex := slices.Index(users, viewerID)
		if viewerIndex >= 0 {
			users = slices.Delete(users, viewerIndex, viewerIndex+1)
		} else {
			users = append(users, viewerID)
			notifyUpdateAuthor(data, "project", projectID, project.Name, updateID, updates[index].User, notificationUpdateReaction, "", input.Emoji, time.Now().UTC())
		}
		if len(users) == 0 {
			delete(updates[index].Reactions, input.Emoji)
		} else {
			updates[index].Reactions[input.Emoji] = users
		}
		data.ProjectUpdates[projectID] = updates
		updated = updates[index]
		return nil
	})
	updated.Snapshot = nil // stored for diffs only
	respondMutation(w, err, http.StatusOK, updated)
}

// Validate only named edits. The ordinary path keeps its one cached strict decode.
func checkIssueSetEdit(w http.ResponseWriter, r *http.Request, u *domain.IssueUpdateInput) bool {
	if !u.EditsSet() {
		return true
	}
	kind := "label"
	addRaw, removeRaw, clear := u.AddedLabelsRaw, u.RemovedLabelsRaw, u.ClearLabels
	add, remove := &u.AddedLabelIDs, &u.RemovedLabelIDs
	if u.EditsSubscribers() {
		kind = "subscriber"
		addRaw, removeRaw, clear = u.AddedSubscribersRaw, u.RemovedSubscribersRaw, u.ClearSubscribers
		add, remove = &u.AddedSubscriberIDs, &u.RemovedSubscriberIDs
	}
	raw := bufferedAuthorizationJSON(r).raw
	var fields map[string]json.RawMessage
	var batch struct{ Update map[string]json.RawMessage }
	var err error
	if r.Method == http.MethodPost {
		err = json.Unmarshal(raw, &batch)
		fields = batch.Update
	} else {
		err = json.Unmarshal(raw, &fields)
	}
	bad := err != nil || fields == nil || u.EditsLabels() && u.EditsSubscribers()
	allowed := []string{"added" + kind + "ids", "removed" + kind + "ids", "clear" + kind + "s", "expectedversion"}
	_, replay := r.Context().Value(agentLabelReplayKey{}).(*agentLabelReplay)
	for name, value := range fields {
		bad = bad || string(value) == "null" || !replay && !slices.Contains(allowed, strings.ToLower(name))
	}
	bad = bad || addRaw != nil && json.Unmarshal(addRaw, add) != nil || removeRaw != nil && json.Unmarshal(removeRaw, remove) != nil
	bad = bad || clear != nil && (string(clear) != "true" || *add != nil || *remove != nil)
	seen := map[string]bool{}
	for _, id := range slices.Concat(*add, *remove) {
		bad = bad || strings.TrimSpace(id) == "" || seen[id]
		seen[id] = true
	}
	if bad {
		writeError(w, 400, "Expected a "+kind+"-only edit with distinct IDs")
	}
	return !bad
}

func (s *server) updateIssue(w http.ResponseWriter, r *http.Request) {
	var input domain.IssueUpdateInput
	if !peekStrictRequestJSON(r, &input) || !checkIssueSetEdit(w, r, &input) {
		writeAuthorizationBodyError(w, r)
		return
	}
	if len(input.DocumentUpdateIDs) > 10_000 || slices.ContainsFunc(input.DocumentUpdateIDs, func(id string) bool { return len(id) > 191 }) {
		writeError(w, http.StatusBadRequest, "Too many document updates")
		return
	}
	if input.Title != nil {
		if err := checkIssueTitle(strings.TrimSpace(*input.Title)); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	id := r.PathValue("id")
	workspace := workspaceKey(r)
	if workspace == "" {
		// Only with authentication disabled: an authenticated request names
		// its workspace. Bounded, the key is resident; the legacy accessor
		// would decode the whole workspace for it.
		if s.store.BoundedMetadataEnabled() {
			metadata, _ := s.store.WorkspaceSettingsMetadata("")
			workspace = metadata.Workspace.URLKey
		} else {
			workspace = s.store.Bootstrap().Workspace.URLKey
		}
	}
	var updated, current domain.Issue
	payload := struct {
		Changes domain.IssueUpdateInput `json:"changes"`
		Issue   domain.Issue            `json:"issue"`
	}{Changes: input}
	ctx := r.Context()
	if input.TeamID != nil {
		ctx = store.WithIssueRenumbering(ctx)
	}
	ctx, postCommit := store.WithPostCommitPlan(ctx, "issue.updated")
	err := s.store.MutateWorkspace(ctx, workspace, "issue.updated", id, &payload, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		issue, err := issueByID(data, id)
		if err != nil {
			return err
		}
		previousDocumentID := "document_content_" + issue.ID
		if issue.DocumentContent != nil && issue.DocumentContent.ID != "" {
			previousDocumentID = issue.DocumentContent.ID
		}
		if input.ExpectedDocumentVersion != nil {
			documentVersion := int64(0)
			if issue.DocumentContent != nil {
				documentVersion = issue.DocumentContent.Version
			}
			if documentVersion != *input.ExpectedDocumentVersion {
				current = *issue
				return errConflict
			}
		}
		if err := refuseNewFormerMemberDescriptionMentions(data, issue, input); err != nil {
			return err
		}
		changes, err := applyUpdate(data, issue, input)
		if err != nil {
			return err
		}
		if len(changes) == 0 && len(input.DocumentUpdateIDs) == 0 {
			updated = *issue
			payload.Issue = updated
			return store.ErrNoMutation
		}
		issue.UpdatedAt = time.Now().UTC()
		applySLARules(data, issue, issue.UpdatedAt)
		issue.Version++
		updated = *issue
		payload.Issue = updated
		if input.EditsSubscribers() {
			payload.Changes = input.ResolvedSubscribers(updated)
		}
		activity := appendIssueUpdateActivity(data, id, changes)
		appendIssueNotifications(data, *issue, activity, nil, postCommit)
		s.stageTriageWork(postCommit, r, data, []domain.Issue{updated})
		stageIssueCollaborationWork(postCommit, workspace, updated, previousDocumentID, input.DocumentUpdateIDs)
		return nil
	})
	if errors.Is(err, errConflict) {
		items := []domain.Issue{current}
		if err := s.store.HideDeletedIssueLabels(ctx, workspace, items); err != nil {
			respondMutation(w, err, http.StatusOK, nil)
			return
		}
		writeVersionConflict(w, items[0])
		return
	}
	if err == nil {
		items := []domain.Issue{updated}
		err = s.store.HideDeletedIssueLabels(ctx, workspace, items)
		updated = items[0]
	}
	respondMutation(w, err, http.StatusOK, updated)
	if err == nil {
		s.queueNotificationEmails(workspace)
	}
}

func (s *server) batchUpdate(w http.ResponseWriter, r *http.Request) {
	if writeRequestCanceled(w, r.Context().Err()) {
		return
	}
	var input domain.BatchIssueUpdateInput
	if !peekStrictRequestJSON(r, &input) || !checkIssueSetEdit(w, r, &input.Update) {
		writeAuthorizationBodyError(w, r)
		return
	}
	if len(input.IssueIDs) == 0 {
		writeError(w, http.StatusBadRequest, "issueIds are required")
		return
	}
	if len(input.IssueIDs) > 1000 {
		writeError(w, http.StatusBadRequest, "batch updates are limited to 1000 issues")
		return
	}
	if input.Update.Title != nil {
		if err := checkIssueTitle(strings.TrimSpace(*input.Update.Title)); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	seenIDs := make(map[string]bool, len(input.IssueIDs))
	input.IssueIDs = slices.DeleteFunc(input.IssueIDs, func(id string) bool {
		if seenIDs[id] {
			return true
		}
		seenIDs[id] = true
		return false
	})
	var updated []domain.Issue
	ctx := r.Context()
	editSet := input.Update.EditsSet()
	var editors issueEditors
	var editQuery store.IssueRecordQuery
	if editSet {
		if version := input.Update.ExpectedVersion; version != nil {
			if input.ExpectedVersions != nil {
				writeError(w, 400, "Use only one version precondition")
				return
			}
			input.ExpectedVersions = domain.IssueVersions{}
			for _, id := range input.IssueIDs {
				input.ExpectedVersions[id] = *version
			}
		}
		var err error
		editors, err = s.issueEditors(r)
		if err == nil {
			ctx, err = editors.bind(r)
		}
		if err == nil && !s.authDisabled {
			view := editors.views[0]
			policy, _, scopeErr := s.store.ProjectDirectoryScope(view)
			err = scopeErr
			editQuery.Access, editQuery.AllowedTeamIDs = s.issueRecordAccess(r, view.IssueRolePolicy(), policy)
		}
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
	}
	if input.ExpectedVersions != nil {
		if !store.UsesIssueRecordMutations(ctx) || len(input.ExpectedVersions) != len(seenIDs) ||
			slices.ContainsFunc(input.IssueIDs, func(id string) bool { return input.ExpectedVersions[id] < 1 }) {
			writeError(w, http.StatusBadRequest, "expectedVersions requires one positive version per selected issue")
			return
		}
		ctx = store.WithIssueBatchVersions(ctx, input)
		input.ExpectedVersions = nil
	}
	bounded := s.store.BoundedMetadataEnabled()
	if input.Update.TeamID != nil {
		if !s.authDisabled && bounded {
			// The same projection over one installed generation; the batch
			// has no destination checks of its own.
			metadata, release, ok := s.boundedIssueUpdateTargets(w, r, workspaceKey(r), domain.IssueUpdateInput{})
			if !ok {
				return
			}
			message := issueTeamMoveForbidden(s, metadata, *input.Update.TeamID)
			release()
			if message != "" {
				writeError(w, http.StatusForbidden, message)
				return
			}
		} else if !s.authDisabled {
			metadata, err := s.store.LegacyIssueViewerPolicy(ctx, workspaceKey(r), authUser(r).ID)
			if err != nil {
				issueRecordsError(w, err)
				return
			}
			filterBootstrapForAPIKey(&metadata, r)
			if message := issueTeamMoveForbidden(s, metadata, *input.Update.TeamID); message != "" {
				writeError(w, http.StatusForbidden, message)
				return
			}
		}
		ctx = store.WithIssueRenumbering(ctx)
	}
	releaseResults := func() {}
	var err error
	defer func() { releaseResults() }()
	if bounded {
		// The record alias has finished authorization. The batch reads
		// its own locked rows and keeps the installed generation pinned.
		if cached, _ := ctx.Value(issueRecordAuthorizationKey{}).(*issueRecordAuthorization); cached != nil {
			cached.data = domain.Bootstrap{}
			cached.taken.Store(true)
		}
		read, _ := ctx.Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead)
		read.ReleaseHeaders()
		// The callback's result owner admits work under the same lock as the batch.
		var report func(string, string, error)
		ctx, report = store.StartMutationTrace(ctx, requestArrival(r))
		defer func() { report(workspaceKey(r), "issue.batch_updated", err) }()
		r = r.WithContext(ctx)
		// The dedicated bounded writer owns the batch's selected inputs
		// until the write is published.
		owned, closeOwned := beginIndependentMetadataOutputReads(ctx)
		defer closeOwned()
		ctx = store.ContextWithIssueBatchUpdate(owned, input.Update)
	}
	var affected []domain.IssueVersion
	keepResults := func() error {
		kept, closeKept := beginIndependentMetadataOutputReads(r.Context())
		if err := s.store.KeepIssueResults(kept, updated, affected); err != nil {
			closeKept()
			return err
		}
		releaseResults = closeKept
		return nil
	}
	var inherited *store.InheritedIssueGrants
	if input.Update.ParentID != nil {
		// A new parent takes the grants of the old one away.
		ctx, inherited = store.ContextWithInheritedIssueGrants(ctx, *input.Update.ParentID)
	}
	payload := &issueBatchPayload{BatchIssueUpdateInput: input}
	ctx, postCommit := store.WithPostCommitPlan(ctx, "issue.batch_updated")
	err = s.store.MutateWorkspace(ctx, workspaceKey(r), "issue.batch_updated", idgen.New("issue_batch_"), payload, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		postCommit.BatchTargets, postCommit.BatchChanges, postCommit.BatchRemaining = make(map[string]bool), nil, store.MaxBulkTriggerBytes
		payload.reset()
		var grantsBefore map[string][]domain.IssuePermission
		if inherited != nil {
			if inherited.ParentDescendsFrom(input.IssueIDs) {
				return fmt.Errorf("%w: issue parent would create a cycle", errInvalid)
			}
			grantsBefore = inherited.Of(data, input.IssueIDs)
		}
		changed := false
		updated, affected = nil, nil
		if bounded {
			// Only the latest callback's result reaches this HTTP response.
			// Earlier attempts remain owned by the batch scope itself.
			releaseResults()
		}
		versionsBefore := make(map[string]int64, len(data.Issues))
		for _, issue := range data.Issues {
			versionsBefore[issue.ID] = issue.Version
		}
		var replacement []domain.IssueLabel
		if bounded && input.Update.LabelIDs != nil && !editSet {
			replacement = labelsByID(data, *input.Update.LabelIDs)
		}
		for _, id := range input.IssueIDs {
			issue, err := issueByID(data, id)
			if err != nil {
				return err
			}
			if editSet && !editors.familyEdit(s)(*data, *issue) {
				return store.ErrAuthForbidden
			}
			storedLabels := issue.Labels
			before, _ := store.MarshalIssueComparisonJSON(issue)
			teamBefore, parentBefore := issue.Team.ID, issue.ParentID
			if err := refuseNewFormerMemberDescriptionMentions(data, issue, input.Update); err != nil {
				return err
			}
			changes, err := applyUpdateWithLabels(data, issue, input.Update, replacement, &editQuery)
			if err != nil {
				return err
			}
			if issue.Team.ID != teamBefore || !sameOptionalID(issue.ParentID, parentBefore) {
				payload.add(id, teamBefore, issueGrantSubjects(grantsBefore[id]))
			}
			after, _ := store.MarshalIssueComparisonJSON(issue)
			if editSet && len(changes) == 0 || bytes.Equal(before, after) {
				updated = append(updated, *issue)
				issue.Labels = storedLabels
				continue
			}
			changed = true
			issue.UpdatedAt = time.Now().UTC()
			applySLARules(data, issue, issue.UpdatedAt)
			issue.Version++
			updated = append(updated, *issue)
			activity := appendIssueUpdateActivity(data, id, changes)
			appendIssueNotifications(data, *issue, activity, nil, postCommit)
		}
		if editSet && (!bounded || !store.UsesIssueRecordMutations(ctx)) {
			return store.ErrSeparateIssueEdits
		}
		if !changed {
			if bounded {
				if err := keepResults(); err != nil {
					return err
				}
			}
			return store.ErrNoMutation
		}
		// A later edit of the batch can change an earlier one (an auto-closed
		// parent) and an edit can change an issue outside the batch.
		for index := range updated {
			if current, err := issueByID(data, updated[index].ID); err == nil {
				postCommit.BatchTargets[current.ID] = current.Version > versionsBefore[current.ID]
				if !editSet || postCommit.BatchTargets[current.ID] {
					updated[index] = *current
					if replacement != nil {
						updated[index].Labels = replacement
					}
				}
			}
		}
		for _, issue := range data.Issues {
			if !seenIDs[issue.ID] && issue.Version != versionsBefore[issue.ID] {
				affected = append(affected, domain.IssueVersion{ID: issue.ID, Version: issue.Version})
			}
		}
		if input.Update.EditsSubscribers() {
			// Only a common result can be represented by one replacement.
			payload.Update = input.Update
			if !slices.ContainsFunc(updated[1:], func(row domain.Issue) bool { return !slices.Equal(row.SubscriberIDs, updated[0].SubscriberIDs) }) {
				payload.Update = input.Update.ResolvedSubscribers(updated[0])
			}
		}
		triage := updated
		if editSet {
			triage = slices.DeleteFunc(slices.Clone(updated), func(row domain.Issue) bool { return !postCommit.BatchTargets[row.ID] })
		}
		s.stageTriageWork(postCommit, r, data, triage)
		if bounded {
			return keepResults()
		}
		return nil
	})
	if errors.Is(err, store.ErrSeparateIssueEdits) {
		writeAPIError(w, http.StatusConflict, "SEPARATE_EDITS_REQUIRED", "Edit these issues separately")
		return
	}
	var conflict *store.IssueBatchConflict
	if errors.As(err, &conflict) {
		metadata := conflict.Access.IssueRolePolicy()
		policy, _, readErr := s.store.ProjectDirectoryScope(conflict.Access)
		query := store.IssueRecordQuery{Workspace: workspaceKey(r)}
		query.Access, query.AllowedTeamIDs = s.issueRecordAccess(r, metadata, policy)
		if s.authDisabled {
			metadata, query, readErr = s.issueRecordsQuery(r)
		}
		if readErr == nil {
			if visible, err := s.store.VisibleIssueRecordIDs(ctx, query, conflict.StaleIDs); err != nil {
				issueRecordsErrorFor(w, r, err)
				return
			} else if len(visible) != len(conflict.StaleIDs) {
				writeError(w, http.StatusForbidden, "Cannot read the selected issues")
				return
			}
			readErr = conflict.ResolveReferences(ctx, s.store, query.Workspace)
		}
		if readErr == nil {
			conflict.Current, readErr = s.projectIssueRecordReferences(r, metadata, query, conflict.Current)
		}
		if readErr == nil && !s.authDisabled {
			readErr = s.validateResourceReadAccess(r, conflict.Access)
		}
		if readErr != nil {
			issueRecordsErrorFor(w, r, readErr)
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": "This item changed in another session", "code": "VERSION_CONFLICT", "current": conflict.Current, "staleIds": conflict.StaleIDs})
		return
	}
	saved := err == nil
	if saved {
		s.queueNotificationEmails(workspaceKey(r))
		// The response is the list of the batch's issues; the other issues the
		// batch changed ride on its first one.
		if len(updated) > 0 {
			updated[0].AffectedIssues = affected
		}
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
		defer cancel()
		if err = s.store.HideDeletedIssueLabels(readCtx, workspaceKey(r), updated); err == nil && editSet {
			r = r.WithContext(readCtx)
			editQuery.Workspace = workspaceKey(r)
			updated, err = s.projectIssueRecordReferences(r, domain.Bootstrap{}, editQuery, updated)
			if err == nil && !s.authDisabled {
				err = s.validateResourceReadAccess(r, editors.views[0])
			}
		}
	}
	if saved && err != nil {
		writeUnconfirmed(w, err)
	} else {
		respondMutation(w, err, http.StatusOK, updated)
	}
	if postCommit.BatchID != "" {
		event := domain.DomainEvent{ID: postCommit.BatchID, Type: map[bool]string{true: "issue.updated", false: "issue.batch_updated"}[postCommit.BatchLoops], AggregateID: postCommit.BatchID, ActorID: authUser(r).ID}
		batch := &routedEvent{workspace: workspaceKey(r), workspaceID: postCommit.BatchWorkspace, event: event, step: 3, bulk: postCommit.BatchChanges, bulkBytes: store.MaxBulkTriggerBytes - postCommit.BatchRemaining}
		if postCommit.BatchChannel {
			batch.step, batch.bulkLocale = 2, chatDMLanguage(tutorialLocale("", r.Header.Get("Accept-Language")) == tutorialLocaleChinese)
		}
		if postCommit.BatchRemaining < 0 || len(batch.bulk) > 0 && !s.waitForRoom(batch) {
			log.Printf("Bulk loop dispatch unavailable for event %s at the memory limit", event.ID)
		}
	}
}

func (s *server) createComment(w http.ResponseWriter, r *http.Request) {
	var input domain.CommentCreateInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Body) == "" {
		writeError(w, http.StatusBadRequest, "body is required")
		return
	}
	id := r.PathValue("id")
	var comment domain.Comment
	// The event names the created comment beside the input (comment_events.go).
	payload := &commentCreatedPayload{CommentCreateInput: &input}
	ctx := r.Context()
	credential, _ := ctx.Value(authenticatedCredentialKey{}).(authenticatedCredential)
	read, _ := ctx.Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead)
	chat, _ := ctx.Value(chatCommentContextKey{}).(bool)
	deferredNotifications := false
	if read != nil && !chat && !s.authDisabled && credential.apiKey == nil && credential.userID == authUser(r).ID && r.Header.Get("Authorization") == "" {
		ctx, deferredNotifications = read.WithNativeCommentNotifications(ctx, credential.sessionToken, id, input, func(data *domain.Bootstrap) {
			comment = data.Comments[id][len(data.Comments[id])-1]
			activity := data.Activities[id][len(data.Activities[id])-1]
			appendIssueNotifications(data, data.Issues[0], activity, &comment)
		})
	}
	state := commentRetryFrom(r)
	if state != nil && state.retry != nil {
		if !deferredNotifications || !state.sameSession(r) || state.workspaceID != read.Data.Workspace.ID || state.issue != id {
			respondMutation(w, store.ErrAuthForbidden, http.StatusCreated, comment)
			return
		}
		ctx = state.retry.Context(ctx)
	}
	if read == nil {
		ctx = discussionContext(r, "", "", nil)
	}
	// Internal callers can add a comment after committing an issue change.
	if r.Pattern == "POST /api/issue-records/{id}/comments" || r.Pattern == "POST /api/issues/{id}/comments" {
		ctx = store.WithRetryableEpochRead(ctx)
	}
	err := s.store.MutateIssueCommentCreation(ctx, workspaceKey(r), id, input, payload, func(data *domain.Bootstrap) error {
		issue, err := issueByID(data, id)
		if err != nil {
			return err
		}
		if key := store.CommentCreationKey(r.Context()); key != "" {
			for _, existing := range data.Comments[id] {
				if existing.ID == key {
					comment = existing
					return store.ErrNoMutation
				}
			}
		}
		if input.ParentID != nil {
			if slices.IndexFunc(data.Comments[id], func(comment domain.Comment) bool { return comment.ID == *input.ParentID }) < 0 {
				return errNotFound
			}
		}
		if chatReply, _ := r.Context().Value(chatCommentContextKey{}).(bool); chatReply {
			input.BodyData = formerMemberMentionsAsText(data, input.BodyData)
		}
		if err := refuseNewFormerMemberMentions(data, nil, input.BodyData); err != nil {
			return err
		}
		comment = domain.Comment{ID: idgen.New("comment_"), Version: 1, Body: strings.TrimSpace(input.Body), BodyData: input.BodyData, ParentID: input.ParentID, Reactions: map[string][]string{}, CreatedAt: time.Now().UTC(), User: data.Viewer, BotActor: viewerBotActor(data, data.Viewer)}
		if key := store.CommentCreationKey(r.Context()); key != "" {
			comment.ID = key
		}
		data.Comments[id] = append(data.Comments[id], comment)
		payload.CommentID = comment.ID
		activity := appendActivity(data, id, "comment.created", data.Viewer, map[string]string{"commentId": comment.ID})
		if !deferredNotifications {
			appendIssueNotifications(data, *issue, activity, &comment)
		}
		return nil
	})
	if deferredNotifications && state.restart(r, err, read.Data.Workspace.ID, id) {
		return
	}
	if read != nil && store.CommentEpochChanged(err) {
		markCreateReceiptRefused(w)
		err = store.ErrDatabaseWriteBusy
	}
	err, moved := s.settleDiscussion(r, err)
	if moved {
		return
	}
	// A canceled request does not tell us whether a commit succeeded.
	// Preserve success and specific storage errors. Never replay a cancellation.
	if err == context.Canceled && r.Context().Err() == context.Canceled && (deferredNotifications && state != nil || writeAdmissionFrom(r.Context()) != nil) {
		writeRequestCanceled(w, err)
		return
	}
	if err == nil {
		s.queueNotificationEmails(workspaceKey(r))
	}
	respondMutation(w, err, http.StatusCreated, comment)
	if err == nil {
		s.startCommentActions(r, id, comment)
	}
}

func (s *server) updateComment(w http.ResponseWriter, r *http.Request) {
	var input domain.CommentUpdateInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if !commentUpdateHasBody(input) && input.Resolved == nil && input.ThreadSummary == nil {
		writeError(w, http.StatusBadRequest, "body or resolved is required")
		return
	}
	issueID, commentID := r.PathValue("id"), r.PathValue("commentId")
	var updated, current domain.Comment
	eventType := "comment.updated"
	if input.Resolved != nil && !commentUpdateHasBody(input) {
		if *input.Resolved {
			eventType = "comment.resolved"
		} else {
			eventType = "comment.unresolved"
		}
	}
	buildSummary := input.Resolved != nil && *input.Resolved && input.ThreadSummary == nil
	plain := commentUpdateHasBody(input) && !strings.Contains(input.Body, "@") &&
		len(input.BodyData) == 0 && input.Resolved == nil && input.ThreadSummary == nil
	if attempt, _ := r.Context().Value(discussionAttemptKey{}).(*discussionAttempt); attempt != nil {
		attempt.buildSummary, attempt.plain = buildSummary, plain
	}
	ctx := discussionContext(r, commentID, input.Body, input.BodyData)
	if eventType == "comment.updated" {
		ctx = store.WithIssueCommentEdit(ctx, store.DiscussionWrite{
			Text: input.Body, BodyData: input.BodyData, PlainEdit: plain, MentionsOnly: true, BuildSummary: buildSummary,
		})
	}
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), eventType, issueID, commentUpdatedPayload{CommentUpdateInput: input, CommentID: commentID}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.Comments[issueID], func(comment domain.Comment) bool { return comment.ID == commentID })
		if index < 0 {
			return errNotFound
		}
		// Whoever may edit the issue resolves a thread; the text is its author's.
		if commentUpdateHasBody(input) && !ownComment(data, data.Comments[issueID][index]) && !s.authDisabled {
			return store.ErrAuthForbidden
		}
		if input.ExpectedVersion != nil && data.Comments[issueID][index].Version != *input.ExpectedVersion {
			current = data.Comments[issueID][index]
			return errConflict
		}
		issue, issueErr := issueByID(data, issueID)
		if issueErr != nil {
			return issueErr
		}
		if err := refuseNewFormerMemberMentions(data, data.Comments[issueID][index].BodyData, input.BodyData); err != nil {
			return err
		}
		changed := applyCommentPatch(&data.Comments[issueID][index], input, data.Comments[issueID], teamResolvedThreadSummaries(data, issue.Team.ID))
		updated = data.Comments[issueID][index]
		if !changed {
			return store.ErrNoMutation
		}
		activity := appendActivity(data, issueID, eventType, data.Viewer, map[string]string{"commentId": commentID})
		appendIssueNotifications(data, *issue, activity, &updated)
		return nil
	})
	err, moved := s.settleDiscussion(r, err)
	if moved {
		return
	}
	if errors.Is(err, errConflict) {
		writeVersionConflict(w, current)
		return
	}
	if err == nil {
		s.queueNotificationEmails(workspaceKey(r))
	}
	respondMutation(w, err, http.StatusOK, updated)
}

// deleteComment removes a comment and its replies. The author or a workspace
// admin may delete it.
func (s *server) deleteComment(w http.ResponseWriter, r *http.Request) {
	issueID, commentID := r.PathValue("id"), r.PathValue("commentId")
	err := s.store.MutateWorkspace(discussionContext(r, commentID, "", nil), workspaceKey(r), "comment.deleted", issueID, map[string]string{"commentId": commentID}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.Comments[issueID], func(comment domain.Comment) bool { return comment.ID == commentID })
		if index < 0 {
			return errNotFound
		}
		if !canModerateComment(data, data.Comments[issueID][index]) && !s.authDisabled {
			return store.ErrAuthForbidden
		}
		data.Comments[issueID] = slices.DeleteFunc(data.Comments[issueID], func(comment domain.Comment) bool {
			return comment.ID == commentID || (comment.ParentID != nil && *comment.ParentID == commentID)
		})
		data.ThreadSubscriptions = slices.DeleteFunc(data.ThreadSubscriptions, func(item domain.ThreadSubscription) bool {
			return item.IssueID == issueID && item.CommentID == commentID
		})
		appendActivity(data, issueID, "comment.deleted", data.Viewer, map[string]string{"commentId": commentID})
		return nil
	})
	err, moved := s.settleDiscussion(r, err)
	if moved {
		return
	}
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) toggleCommentReaction(w http.ResponseWriter, r *http.Request) {
	var input domain.ReactionInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Emoji) == "" {
		writeError(w, http.StatusBadRequest, "emoji is required")
		return
	}
	issueID, commentID := r.PathValue("id"), r.PathValue("commentId")
	var updated domain.Comment
	// The event payload records the comment and whether the reaction was
	// added (webhooks send it as a Reaction create or remove).
	input.CommentID, input.Added = commentID, nil
	err := s.store.MutateWorkspace(discussionContext(r, commentID, "", nil), workspaceKey(r), "comment.reaction_toggled", issueID, &input, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.Comments[issueID], func(comment domain.Comment) bool { return comment.ID == commentID })
		if index < 0 {
			return errNotFound
		}
		comment := &data.Comments[issueID][index]
		if comment.Reactions == nil {
			comment.Reactions = map[string][]string{}
		}
		users := comment.Reactions[input.Emoji]
		added := !slices.Contains(users, data.Viewer.ID)
		input.Added = &added
		if !added {
			users = removeString(users, data.Viewer.ID)
		} else {
			users = append(users, data.Viewer.ID)
		}
		if len(users) == 0 {
			delete(comment.Reactions, input.Emoji)
		} else {
			comment.Reactions[input.Emoji] = users
		}
		updated = *comment
		return nil
	})
	err, moved := s.settleDiscussion(r, err)
	if moved {
		return
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) toggleIssueReaction(w http.ResponseWriter, r *http.Request) {
	var input domain.ReactionInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Emoji) == "" {
		writeError(w, http.StatusBadRequest, "emoji is required")
		return
	}
	id := r.PathValue("id")
	var updated domain.Issue
	input.CommentID, input.Added = "", nil
	err := s.store.MutateWorkspace(discussionContext(r, "", "", nil), workspaceKey(r), "issue.reaction_toggled", id, &input, func(data *domain.Bootstrap) error {
		issue, err := issueByID(data, id)
		if err != nil {
			return err
		}
		if issue.Reactions == nil {
			issue.Reactions = map[string][]string{}
		}
		users := issue.Reactions[input.Emoji]
		added := !slices.Contains(users, data.Viewer.ID)
		input.Added = &added
		if !added {
			users = removeString(users, data.Viewer.ID)
		} else {
			users = append(users, data.Viewer.ID)
		}
		if len(users) == 0 {
			delete(issue.Reactions, input.Emoji)
		} else {
			issue.Reactions[input.Emoji] = users
		}
		issue.Version++
		issue.UpdatedAt = time.Now().UTC()
		updated = *issue
		return nil
	})
	err, moved := s.settleDiscussion(r, err)
	if moved {
		return
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) createRelation(w http.ResponseWriter, r *http.Request) {
	if writeRequestCanceled(w, r.Context().Err()) {
		return
	}
	var input domain.RelationCreateInput
	if !decodeJSON(w, r, &input) || !validRelation(input.Type) {
		writeError(w, http.StatusBadRequest, "invalid relation")
		return
	}
	id := r.PathValue("id")
	parent := input.Type == "parent_of" || input.Type == "sub_issue_of"
	var relation domain.IssueRelation
	ctx := store.WithIssueRecordMutations(r.Context(), id)
	if s.store.BoundedMetadataEnabled() {
		ctx = store.ContextWithIssueRelationMutation(ctx)
	}
	markCreateReceiptRefused(w)
	err := s.writeIssueFamily(r.WithContext(ctx), func(ctx context.Context, editors issueEditors) error {
		setCreateReceiptRefused(w, false)
		return s.store.MutateWorkspace(ctx, workspaceKey(r), "issue.relation_added", id, input, func(data *domain.Bootstrap) error {
			issue, err := issueByID(data, id)
			if err != nil {
				return err
			}
			target, err := issueByID(data, input.RelatedIssueID)
			if err != nil {
				return err
			}
			if access := toolAccess(ctx); !access.issue(s, *issue, "editor") || !access.issue(s, *target, "viewer") {
				return store.ErrAuthForbidden
			}
			if id == input.RelatedIssueID {
				return errInvalid
			}
			if parent {
				child, parentID := issue, target.ID
				if input.Type == "parent_of" {
					child, parentID = target, issue.ID
				}
				// The parent belongs to the sub-issue, whichever issue the route names.
				if !editors.allow(s, *child, data.Issues, "editor") {
					return issueParentForbidden
				}
				if issueParentCreatesCycle(data, child.ID, parentID) {
					return fmt.Errorf("%w: issue relation would create a parent cycle", errInvalid)
				}
			}
			relation = domain.IssueRelation{ID: idgen.New("relation_"), Type: input.Type, IssueID: id, RelatedIssueID: input.RelatedIssueID}
			issue.Relations = append(issue.Relations, relation)
			inverse := domain.IssueRelation{ID: relation.ID, Type: inverseRelation(input.Type), IssueID: input.RelatedIssueID, RelatedIssueID: id}
			target.Relations = append(target.Relations, inverse)
			if input.Type == "parent_of" {
				setParent(data, target, id)
			} else if input.Type == "sub_issue_of" {
				setParent(data, issue, input.RelatedIssueID)
			}
			appendRelationActivities(data, relation, "issue.relation_added")
			return nil
		})
	})
	respondMutation(w, err, http.StatusCreated, relation)
}

func (s *server) deleteRelation(w http.ResponseWriter, r *http.Request) {
	id, relationID := r.PathValue("id"), r.PathValue("relationId")
	input := map[string]string{"relationId": relationID}
	// Only the stored relation tells whether it is the one to the parent.
	var editors issueEditors
	mutate := func(data *domain.Bootstrap) error {
		issue, err := issueByID(data, id)
		if err != nil {
			return err
		}
		if !toolAccess(r.Context()).issue(s, *issue, "editor") || !editors.familyEdit(s)(*data, *issue) {
			return store.ErrAuthForbidden
		}
		before := len(issue.Relations)
		var removed domain.IssueRelation
		for _, relation := range issue.Relations {
			if relation.ID == relationID {
				removed = relation
				break
			}
		}
		issue.Relations = slices.DeleteFunc(issue.Relations, func(rel domain.IssueRelation) bool { return rel.ID == relationID })
		if before == len(issue.Relations) {
			return errNotFound
		}
		input["relatedIssueId"] = removed.RelatedIssueID
		if target, err := issueByID(data, removed.RelatedIssueID); err == nil {
			if !toolAccess(r.Context()).issue(s, *target, "viewer") {
				return store.ErrAuthForbidden
			}
			if !editors.allow(s, *target, data.Issues, "viewer") {
				return errNotFound
			}
			target.Relations = slices.DeleteFunc(target.Relations, func(rel domain.IssueRelation) bool { return rel.ID == relationID })
			if removed.Type == "parent_of" || removed.Type == "sub_issue_of" {
				child, parent := issue, target
				if removed.Type == "parent_of" {
					child, parent = target, issue
				}
				if !editors.allow(s, *child, data.Issues, "editor") {
					return issueParentForbidden
				}
				if optionalID(child.ParentID) == parent.ID {
					setParent(data, child, "")
				}
			}
		}
		appendRelationActivities(data, removed, "issue.relation_removed")
		return nil
	}
	err := s.writeIssueFamily(r, func(ctx context.Context, current issueEditors) error {
		editors = current
		return s.store.MutateWorkspace(store.WithIssueRecordMutations(ctx, id), workspaceKey(r), "issue.relation_removed", id, input, mutate)
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) createAttachment(w http.ResponseWriter, r *http.Request) {
	limit := uploadLimit()
	form, err := openUploadForm(w, r, limit)
	if err != nil {
		writeAttachmentUploadError(w, err, limit)
		return
	}
	file, err := form.File()
	if err != nil {
		writeAttachmentUploadError(w, err, limit)
		return
	}
	defer file.Close()
	filename, contentType := file.FileName(), file.Header.Get("Content-Type")
	id := r.PathValue("id")
	attachmentID := idgen.New("attachment_")
	safeName := attachmentID + "_" + filepath.Base(filename)
	storage, err := s.storage()
	if err != nil {
		markCreateReceiptRefused(w)
		writeError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	upload, policyErr := s.checkUploadPolicy(workspaceKey(r), filename, file)
	if policyErr != nil {
		writeError(w, http.StatusForbidden, policyErr.Error())
		return
	}
	size, err := form.Store(r.Context(), storage, safeName, upload, contentType, limit)
	if err != nil {
		writeAttachmentUploadError(w, err, limit)
		return
	}
	embed := uploadEmbedEnabled(form.Value("embed"))
	var attachment domain.Attachment
	err = s.store.MutateWorkspace(store.WithIssueRecordMutations(s.issueAttachmentContext(r.Context()), id), workspaceKey(r), "attachment.created", id, map[string]string{"name": filename}, func(data *domain.Bootstrap) error {
		issue, err := issueByID(data, id)
		if err != nil {
			return err
		}
		attachment = domain.Attachment{ID: attachmentID, IssueID: id, Title: filename, URL: "/uploads/" + safeName, ContentType: contentType, Size: size, CreatedAt: time.Now().UTC(), Creator: data.Viewer, BotActor: viewerBotActor(data, data.Viewer)}
		issue.Attachments = append(issue.Attachments, attachment)
		appendActivity(data, id, "attachment.created", data.Viewer, issueLinkActivityMetadata(attachment))
		if embed {
			return applyIssueAttachmentEmbed(data, issue, attachment)
		}
		return nil
	})
	if err != nil {
		discardFailedUpload(r.Context(), storage, workspaceKey(r), safeName, err)
	}
	respondMutation(w, err, http.StatusCreated, attachment)
}

func (s *server) createIssueLink(w http.ResponseWriter, r *http.Request) {
	var input domain.IssueLinkInput
	if !decodeJSON(w, r, &input) {
		return
	}
	parsed, err := url.ParseRequestURI(strings.TrimSpace(input.URL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		writeError(w, http.StatusBadRequest, "a valid http or https URL is required")
		return
	}
	id := r.PathValue("id")
	title := strings.TrimSpace(input.Title)
	if title == "" {
		title = defaultLinkTitle(parsed)
	}
	var attachment domain.Attachment
	ctx := store.WithIssueRecordMutations(s.issueAttachmentContext(r.Context()), id)
	err = s.store.MutateWorkspace(ctx, workspaceKey(r), "issue.link_created", id, input, func(data *domain.Bootstrap) error {
		issue, issueErr := issueByID(data, id)
		if issueErr != nil {
			return issueErr
		}
		if !toolAccess(ctx).issue(s, *issue, "editor") {
			return store.ErrAuthForbidden
		}
		attachment = appendIssueLink(data, issue, domain.IssueLinkInput{Title: title, URL: parsed.String()})
		return nil
	})
	respondMutation(w, err, http.StatusCreated, attachment)
}

func (s *server) createIssueReminder(w http.ResponseWriter, r *http.Request) {
	var input domain.IssueReminderInput
	if !decodeJSON(w, r, &input) {
		return
	}
	remindAt, err := time.Parse(time.RFC3339, strings.TrimSpace(input.RemindAt))
	if err != nil || !remindAt.After(time.Now()) {
		writeError(w, http.StatusBadRequest, "remindAt must be a future RFC3339 timestamp")
		return
	}
	id := r.PathValue("id")
	var reminder domain.Notification
	err = s.store.MutateWorkspace(r.Context(), workspaceKey(r), "issue.reminder_created", id, input, func(data *domain.Bootstrap) error {
		if _, issueErr := issueByID(data, id); issueErr != nil {
			return issueErr
		}
		now := time.Now().UTC()
		remindAt = remindAt.UTC()
		reminder = domain.Notification{
			ID: idgen.New("notification_"), RecipientID: data.Viewer.ID,
			Type: "issueReminder", SourceType: "issue", SourceID: id, IssueID: id,
			Actor: data.Viewer, Category: "reminders", GroupKey: "issue-reminder:" + id,
			OccurrenceCount: 1, LatestActorIDs: []string{data.Viewer.ID}, SnoozedUntil: &remindAt,
			CreatedAt: now, UpdatedAt: now,
		}
		data.Notifications = append([]domain.Notification{reminder}, data.Notifications...)
		appendActivity(data, id, "issue.reminder_created", data.Viewer, map[string]string{"remindAt": remindAt.Format(time.RFC3339)})
		return nil
	})
	respondMutation(w, err, http.StatusCreated, reminder)
}

func (s *server) createProjectReminder(w http.ResponseWriter, r *http.Request) {
	var input struct {
		RemindAt string `json:"remindAt"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	remindAt, err := time.Parse(time.RFC3339, input.RemindAt)
	if err != nil || !remindAt.After(time.Now().UTC()) {
		writeError(w, http.StatusBadRequest, "remindAt must be a future RFC3339 timestamp")
		return
	}
	id := r.PathValue("id")
	var reminder domain.Notification
	ctx := projectContentScope(r.Context(), id)
	err = s.store.MutateWorkspace(projectRecordScope(ctx, "project", "reminder", id, input), workspaceKey(r), "project.reminder_created", id, input, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, id)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		reminder = domain.Notification{ID: idgen.New("notification_project_reminder_"), RecipientID: data.Viewer.ID, Type: "projectReminder", SourceType: "project", SourceID: id, ProjectID: id, Actor: data.Viewer, Category: "reminders", GroupKey: "project-reminder:" + id + ":" + strconv.FormatInt(remindAt.Unix(), 10), OccurrenceCount: 1, LatestActorIDs: []string{data.Viewer.ID}, SnoozedUntil: &remindAt, CreatedAt: now, UpdatedAt: now}
		data.Notifications = append([]domain.Notification{reminder}, data.Notifications...)
		appendActivity(data, id, "project.reminder_created", data.Viewer, map[string]string{"projectName": project.Name, "remindAt": remindAt.Format(time.RFC3339)})
		return nil
	})
	respondMutation(w, err, http.StatusCreated, reminder)
}

func (s *server) createIssueLoopRun(w http.ResponseWriter, r *http.Request) {
	var input domain.IssueLoopRunInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	var run domain.Ask
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "issue.loop_run_created", id, input, func(data *domain.Bootstrap) error {
		issue, issueErr := issueByID(data, id)
		if issueErr != nil {
			return issueErr
		}
		now := time.Now().UTC()
		prompt := strings.TrimSpace(input.Prompt)
		if prompt == "" {
			prompt = issue.Description
		}
		run = domain.Ask{
			ID: idgen.New("loop_run_"), Title: "Run loop on " + issue.Identifier,
			Body: prompt, Source: "loop", Requester: data.Viewer, TeamID: issue.Team.ID,
			Status: "approved", IssueID: issue.ID, Approvals: []domain.AskApproval{}, CreatedAt: now, UpdatedAt: now,
		}
		data.Asks = append([]domain.Ask{run}, data.Asks...)
		appendActivity(data, id, "issue.loop_run_created", data.Viewer, map[string]string{"runId": run.ID})
		appendAudit(data, "loop_run_created", "issue", issue.ID, map[string]any{"runId": run.ID})
		return nil
	})
	respondMutation(w, err, http.StatusCreated, run)
}

func (s *server) deleteAttachment(w http.ResponseWriter, r *http.Request) {
	id, attachmentID := r.PathValue("id"), r.PathValue("attachmentId")
	ctx, postCommit := store.WithPostCommitPlan(r.Context(), "attachment.deleted")
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "attachment.deleted", id, map[string]string{"attachmentId": attachmentID}, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		issue, err := issueByID(data, id)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(issue.Attachments, func(a domain.Attachment) bool { return a.ID == attachmentID })
		if index < 0 {
			return errNotFound
		}
		stageFileCleanup(postCommit, data.Workspace.URLKey, attachmentUploadNames(issue.Attachments[index:index+1]))
		metadata := issueLinkActivityMetadata(issue.Attachments[index])
		issue.Attachments = slices.Delete(issue.Attachments, index, index+1)
		appendActivity(data, id, "attachment.deleted", data.Viewer, metadata)
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) serveUpload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" || filepath.Base(name) != name {
		http.NotFound(w, r)
		return
	}
	if !s.authDisabled {
		user := authUser(r)
		account, err := s.store.AccountForUser(r.Context(), user.ID)
		if writeStoreReadUnavailable(w, err) {
			return
		}
		ctx, refused := withUploadVisibilityRefusal(r.Context())
		visible := err == nil && s.attachmentVisible(ctx, account, user.ID, "/uploads/"+name)
		if writeStoreReadUnavailable(w, refused()) {
			return
		}
		if !visible {
			if errors.Is(refused(), store.ErrAccessChanged) {
				setRetryAfter(w, busyDeadlineRetryAfter)
				writeError(w, http.StatusServiceUnavailable, metadataWorkRefusedMessage)
				return
			}
			if readLeafBusy(w, refused()) {
				return
			}
			http.NotFound(w, r)
			return
		}
	}
	storage, err := s.storage()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	reader, contentType, size, err := storage.Open(r.Context(), name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer reader.Close()
	if contentType == "" {
		contentType = mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	if !safeInlineUploadType(contentType) {
		w.Header().Set("Content-Disposition", `attachment; filename="download"`)
	}
	if size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	_, _ = io.Copy(w, reader)
}

// inlineUploadTypes are the media types a browser may show in place from the
// upload routes: raster images, audio, video and PDF. Matching is exact on the
// media type, so a type that only starts with one of these (image/png-x) is a
// download like every other type. SVG is always a download here: sanitized
// SVGs (application icons, workspace logos) are served by serveOwnedImage.
var inlineUploadTypes = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true, "image/avif": true, "application/pdf": true,
}

func safeInlineUploadType(value string) bool {
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(value, ";")[0]))
	return inlineUploadTypes[mediaType] || strings.HasPrefix(mediaType, "audio/") || strings.HasPrefix(mediaType, "video/")
}

func (s *server) attachmentVisible(ctx context.Context, account domain.AccountBootstrap, userID, url string) bool {
	if s.store.BoundedMetadataEnabled() {
		return s.boundedAttachmentVisible(ctx, account, userID, url)
	}
	if agentUploadVisible(userID, url) {
		return true
	}
	for _, membership := range account.Workspaces {
		if !workspacePolicyAllows(ctx, membership.Workspace.URLKey, membership.Role) || !apiKeyWorkspaceMatches(ctx, membership.Workspace.URLKey) {
			continue
		}
		data, access, err := s.store.IssueQueryAccess(ctx, membership.Workspace.URLKey, userID)
		if err != nil {
			recordUploadVisibilityRefusal(ctx, err)
			continue
		}
		visible, err := s.store.IssueAttachmentVisible(ctx, attachmentIssueQuery(ctx, data.Workspace.URLKey, &access), url)
		if databaseReadUnavailable(err) {
			recordUploadVisibilityRefusal(ctx, err)
			return false
		}
		if err == nil && visible {
			return true
		}
		if metadata, ok := s.store.WorkspaceMetadata(data.Workspace.URLKey); ok && loopAttachmentVisible(metadata, userID, url, attachmentLoopReadable(ctx, access)) {
			return true
		}
		data, err = s.store.PagedWorkspaceMetadata(ctx, data.Workspace.URLKey, userID)
		if err != nil {
			recordUploadVisibilityRefusal(ctx, err)
			continue
		}
		if key, ok := ctx.Value(apiKeyContextKey{}).(domain.APIKey); ok {
			applyAPIKeyProjection(&data, key)
		}
		for _, request := range data.CustomerRequests {
			if slices.ContainsFunc(request.Attachments, func(attachment domain.Attachment) bool { return attachment.URL == url }) {
				return true
			}
		}
		for _, updates := range data.ProjectUpdates {
			for _, update := range updates {
				if slices.ContainsFunc(update.Attachments, func(attachment domain.Attachment) bool { return attachment.URL == url }) {
					return true
				}
			}
		}
		if documentAttachmentVisible(s, data, url) {
			return true
		}
		// Files sent with an agent chat are visible to the chat's owner only.
		for _, session := range data.AgentSessions {
			if session.UserID == userID && session.DeletedAt == nil && slices.ContainsFunc(messageAttachments(session.Messages), func(attachment domain.AgentMessageAttachment) bool { return attachment.URL == url }) {
				return true
			}
		}
		for _, project := range data.Projects {
			if slices.ContainsFunc(project.CommentAttachments, func(attachment domain.Attachment) bool { return attachment.URL == url }) {
				return true
			}
		}
		for _, initiative := range data.Initiatives {
			if slices.ContainsFunc(initiative.CommentAttachments, func(attachment domain.Attachment) bool { return attachment.URL == url }) {
				return true
			}
		}
		for _, review := range data.Reviews {
			if slices.ContainsFunc(review.CommentAttachments, func(attachment domain.Attachment) bool { return attachment.URL == url }) {
				return true
			}
		}
		for _, updates := range data.InitiativeUpdates {
			for _, update := range updates {
				if slices.ContainsFunc(update.Attachments, func(attachment domain.Attachment) bool { return attachment.URL == url }) {
					return true
				}
			}
		}
	}
	return false
}

func hasNotificationMutation(input domain.NotificationMutationInput) bool {
	return input.Read != nil || input.Favorite != nil || input.Archived != nil || input.Deleted != nil || len(input.SnoozedUntil) > 0
}

func parseSnoozedUntil(raw json.RawMessage) (bool, *time.Time, error) {
	if len(raw) == 0 {
		return false, nil, nil
	}
	value := bytes.TrimSpace(raw)
	if bytes.Equal(value, []byte("null")) || bytes.Equal(value, []byte(`""`)) {
		return true, nil, nil
	}
	var encoded string
	if err := json.Unmarshal(value, &encoded); err != nil {
		return false, nil, err
	}
	parsed, err := time.Parse(time.RFC3339, encoded)
	if err != nil {
		return false, nil, err
	}
	parsed = parsed.UTC()
	return true, &parsed, nil
}

func notificationEventType(input domain.NotificationMutationInput) string {
	changes := 0
	eventType := "notification.updated"
	if input.Read != nil {
		changes++
		if *input.Read {
			eventType = "notification.read"
		} else {
			eventType = "notification.unread"
		}
	}
	if input.Favorite != nil {
		changes++
		if *input.Favorite {
			eventType = "notification.favorited"
		} else {
			eventType = "notification.unfavorited"
		}
	}
	if input.Archived != nil {
		changes++
		if *input.Archived {
			eventType = "notification.archived"
		} else {
			eventType = "notification.unarchived"
		}
	}
	if input.Deleted != nil {
		changes++
		if *input.Deleted {
			eventType = "notification.deleted"
		} else {
			eventType = "notification.restored"
		}
	}
	if len(input.SnoozedUntil) > 0 {
		changes++
		if bytes.Equal(bytes.TrimSpace(input.SnoozedUntil), []byte("null")) || bytes.Equal(bytes.TrimSpace(input.SnoozedUntil), []byte(`""`)) {
			eventType = "notification.unsnoozed"
		} else {
			eventType = "notification.snoozed"
		}
	}
	if changes != 1 {
		return "notification.updated"
	}
	return eventType
}

func applyNotificationUpdate(notification *domain.Notification, input domain.NotificationMutationInput, snoozeProvided bool, snoozedUntil *time.Time) {
	now := time.Now().UTC()
	if input.Read != nil {
		if *input.Read {
			if notification.ReadAt == nil {
				notification.ReadAt = &now
			}
		} else {
			notification.ReadAt = nil
		}
	}
	if input.Favorite != nil {
		notification.Favorite = *input.Favorite
		if *input.Favorite {
			if notification.FavoritedAt == nil {
				notification.FavoritedAt = &now
			}
		} else {
			notification.FavoritedAt = nil
		}
	}
	if input.Archived != nil {
		notification.ScheduleArchive = false
		if *input.Archived {
			if notification.ArchivedAt == nil {
				notification.ArchivedAt = &now
			}
		} else {
			notification.ArchivedAt = nil
		}
	}
	if input.Deleted != nil {
		if *input.Deleted {
			if notification.DeletedAt == nil {
				notification.DeletedAt = &now
			}
		} else {
			notification.DeletedAt = nil
		}
	}
	if snoozeProvided {
		notification.SnoozedUntil = snoozedUntil
	}
	notification.UpdatedAt = now
}

func applyUpdate(data *domain.Bootstrap, issue *domain.Issue, input domain.IssueUpdateInput, views ...*store.IssueRecordQuery) (map[string]string, error) {
	return applyUpdateWithLabels(data, issue, input, nil, views...)
}

func applyUpdateWithLabels(data *domain.Bootstrap, issue *domain.Issue, input domain.IssueUpdateInput, replacement []domain.IssueLabel, views ...*store.IssueRecordQuery) (map[string]string, error) {
	if input.Estimate != nil && *input.Estimate < 0 && *input.Estimate != -1 {
		return nil, fmt.Errorf("%w: invalid estimate", errInvalid)
	}
	normalizeZeroEstimate(data.TeamSettings, issue, &input)
	// A label or subscriber choice can be a no-op once resolved against the locked issue.
	// Undo can combine it with other fields, which stay refused here.
	archiveErr := checkArchivedIssueUpdate(*issue, input)
	if err := checkArchivedIssueUpdate(*issue, input.WithoutSetEdits()); err != nil {
		return nil, err
	}
	before := *issue
	// Cycle graphs replay membership history, so every cycle change records its previous cycle.
	cycleBeforeUpdate := optionalID(issue.CycleID)
	triageSettings := teamSettings(data, issue.Team.ID)
	checkTriagePriority := func() error {
		if input.StateID == nil || issue.State.Type != "backlog" || issue.TriagedAt != nil || !triageSettings.TriageEnabled || !triageSettings.TriageRequirePriority || !slices.ContainsFunc(data.Issues, func(existing domain.Issue) bool { return existing.ID == issue.ID }) {
			return nil
		}
		priority := issue.Priority
		if input.Priority != nil {
			priority = *input.Priority
		}
		if next := stateForTeam(data, issue.Team.ID, *input.StateID); next != nil && next.Type != "backlog" && priority == 0 {
			return fmt.Errorf("%w: set a priority before leaving triage", errInvalid)
		}
		return nil
	}
	if err := checkTriagePriority(); err != nil {
		return nil, err
	}
	if index := slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == issue.Team.ID }); index >= 0 && data.Teams[index].RetiredAt != nil {
		return nil, fmt.Errorf("%w: team is retired", errInvalid)
	}
	changes := map[string]string{}
	dueBefore, teamBefore := optionalID(issue.DueDate), issue.Team.ID
	if input.TeamID != nil && *input.TeamID != issue.Team.ID {
		teamIndex := slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == *input.TeamID })
		if teamIndex < 0 {
			return nil, fmt.Errorf("%w: unknown team", errInvalid)
		}
		nextTeam := data.Teams[teamIndex]
		if nextTeam.ArchivedAt != nil {
			return nil, fmt.Errorf("%w: unknown team", errInvalid)
		}
		if nextTeam.RetiredAt != nil {
			return nil, fmt.Errorf("%w: team is retired", errInvalid)
		}
		scale := moveIssueToTeam(data, issue, nextTeam, nil, changes)
		if scale.EstimateType == "notUsed" {
			input.Estimate = nil // The move already recorded the original estimate.
		} else if input.Estimate != nil && *input.Estimate == 0 && !sameEstimate(issue.Estimate, 0) && !scale.EstimateAllowZero {
			input.Estimate = new(-1.0)
		}
	}
	if input.Title != nil && strings.TrimSpace(*input.Title) != issue.Title {
		changes["title"] = *input.Title
		issue.Title = strings.TrimSpace(*input.Title)
	}
	if input.Description != nil && *input.Description != issue.Description {
		changes["description"] = "updated"
		changes["descriptionBefore"] = issue.Description
		changes["descriptionStateBefore"] = issue.DescriptionState
		issue.Description = *input.Description
		// Markdown writes (including MCP) replace the rich-text projection. An
		// old ProseMirror/Yjs snapshot must never take precedence over this text.
		issue.DescriptionState = ""
	}
	if input.DescriptionState != nil {
		issue.DescriptionState = *input.DescriptionState
	}
	if input.Description != nil || input.DescriptionData != nil || input.DescriptionState != nil || input.ContentState != nil {
		content := issue.Description
		if input.Description != nil {
			content = *input.Description
		}
		contentState := ""
		if input.ContentState != nil {
			contentState = *input.ContentState
		}
		now := time.Now().UTC()
		if issue.DocumentContent == nil {
			issue.DocumentContent = &domain.DocumentContent{ID: "document_content_" + issue.ID}
		}
		if contentState == "" {
			// A replacement has no shared CRDT ancestry. Give it a new generation
			// so delayed/offline updates cannot resurrect the previous document.
			issue.DocumentContent.ID = "document_content_" + newCollaborationID()
		}
		issue.DocumentContent.Version++
		issue.DocumentContent.Content = content
		issue.DocumentContent.ContentData = input.DescriptionData
		issue.DocumentContent.ContentState = contentState
		issue.DocumentContent.UpdatedAt = now
		changes["documentContent"] = issue.DocumentContent.ID
	}
	startedByDelegate := ""
	if stateID, agentID := delegationStartedState(data, *issue, input); stateID != nil {
		input.StateID = stateID
		startedByDelegate = agentID
	}
	addedFromBacklog := false
	if input.StateID == nil && issue.State.Type == "backlog" && input.CycleID != nil && *input.CycleID != "" && *input.CycleID != optionalID(issue.CycleID) {
		if state := stateForTeamByType(data, issue.Team.ID, "unstarted"); state != nil {
			input.StateID = &state.ID
			addedFromBacklog = true
			triageSettings = teamSettings(data, issue.Team.ID)
			if err := checkTriagePriority(); err != nil {
				return nil, err
			}
		}
	}
	if input.StateID != nil {
		value := stateForTeam(data, issue.Team.ID, *input.StateID)
		if value == nil {
			return nil, fmt.Errorf("%w: unknown state", errInvalid)
		}
		if value.ID != issue.State.ID {
			now := time.Now().UTC()
			previousState := issue.State
			if value.Type == "backlog" && triageSettings.TriageEnabled {
				issue.TriagedAt = nil
				issue.SuggestionsGeneratedAt = nil
				data.IssueSuggestions = slices.DeleteFunc(data.IssueSuggestions, func(item domain.IssueSuggestion) bool {
					return item.IssueID == issue.ID
				})
				syncIssueSuggestionTargets(data, issue)
			} else if previousState.Type == "backlog" && value.Type != "backlog" && triageSettings.TriageEnabled && issue.TriagedAt == nil {
				issue.TriagedAt = &now
				data.IssueSuggestions = slices.DeleteFunc(data.IssueSuggestions, func(item domain.IssueSuggestion) bool {
					return item.IssueID == issue.ID
				})
				syncIssueSuggestionTargets(data, issue)
			}
			changes["stateBefore"] = issue.State.Name
			changes["stateBeforeId"] = issue.State.ID
			changes["stateBeforeType"] = issue.State.Type
			changes["state"] = value.Name
			changes["stateId"] = value.ID
			changes["stateType"] = value.Type
			issue.StatusChangedAt = &now
			if value.Type == "started" && issue.StartedAt == nil {
				issue.StartedAt = &now
			}
			if value.Type == "completed" {
				issue.CompletedAt = &now
				issue.CanceledAt = nil
			} else if value.Type == "canceled" {
				issue.CanceledAt = &now
				issue.CompletedAt = nil
			} else {
				issue.CompletedAt = nil
				issue.CanceledAt = nil
			}
			issue.State = *value
			// Cycle assignment preserves rank and only promotes to an unstarted state.
			if !addedFromBacklog {
				applyStatusWorkflow(data, issue, previousState, now)
			}
			if startedByDelegate != "" {
				changes[delegationStatusActorChange] = startedByDelegate
			}
		}
		if value.Type == "started" && issue.Assignee == nil && data.UserSettings[data.Viewer.ID].AssignStarted {
			issue.Assignee = &data.Viewer
			changes["assignee"] = data.Viewer.ID
		}
	}
	if input.Priority != nil && issue.Priority != *input.Priority {
		issue.Priority = *input.Priority
		issue.PriorityLabel = priorityLabel(*input.Priority)
		changes["priority"] = issue.PriorityLabel
	}
	if input.Estimate != nil && !sameEstimate(issue.Estimate, *input.Estimate) {
		if issue.Estimate != nil {
			changes["estimateBefore"] = strconv.FormatFloat(*issue.Estimate, 'f', -1, 64)
		} else {
			changes["estimateBefore"] = ""
		}
		if *input.Estimate < 0 {
			issue.Estimate = nil
		} else {
			estimate := *input.Estimate
			issue.Estimate = &estimate
		}
		changes["estimate"] = ""
		if issue.Estimate != nil {
			changes["estimate"] = strconv.FormatFloat(*issue.Estimate, 'f', -1, 64)
		}
	}
	if input.AssigneeID != nil {
		if candidate := userByID(data, *input.AssigneeID); candidate != nil && candidate.App {
			input.DelegateID = input.AssigneeID
			input.AssigneeID = nil
		}
	}
	if input.AssigneeID != nil {
		current := ""
		if issue.Assignee != nil {
			current = issue.Assignee.ID
		}
		if current != *input.AssigneeID {
			if issue.Assignee != nil {
				changes["previousAssignee"] = issue.Assignee.ID
			}
			if err := refuseNewFormerMembers(data, nil, *input.AssigneeID); err != nil {
				return nil, err
			}
			issue.Assignee = userByID(data, *input.AssigneeID)
			if *input.AssigneeID != "" && issue.Assignee == nil {
				return nil, fmt.Errorf("%w: unknown assignee", errInvalid)
			}
			changes["assignee"] = *input.AssigneeID
		}
	}
	if input.DelegateID != nil {
		if data.Viewer.App && *input.DelegateID != data.Viewer.ID && *input.DelegateID != "" {
			return nil, fmt.Errorf("%w: applications cannot invoke other agents", errInvalid)
		}
		if data.ViewerRole == "guest" && data.WorkspaceSettings.PreventGuestAgents {
			return nil, fmt.Errorf("%w: guests cannot invoke agents", errInvalid)
		}
		previousDelegate := ""
		if issue.Delegate != nil {
			previousDelegate = issue.Delegate.ID
		}
		if err := refuseNewFormerMembers(data, []string{previousDelegate}, *input.DelegateID); err != nil {
			return nil, err
		}
		issue.Delegate = userByID(data, *input.DelegateID)
		if *input.DelegateID != "" && issue.Delegate == nil {
			return nil, fmt.Errorf("%w: unknown delegate", errInvalid)
		}
		if issue.Delegate != nil && !issue.Delegate.CanDelegateToTeam(issue.Team, data.Teams, data.TeamSettings) {
			return nil, fmt.Errorf("%w: %s", errInvalid, store.DelegationRefusal)
		}
		if previousDelegate != *input.DelegateID {
			issue.AgentSessionID = ""
			if issue.Delegate != nil {
				issue.AgentSessionID = idgen.New("agent_task_")
				if issue.Assignee == nil && !data.Viewer.App {
					viewer := data.Viewer
					issue.Assignee = &viewer
				}
			}
		}
		changes["delegate"] = *input.DelegateID
		if issue.AgentSessionID != "" && previousDelegate != *input.DelegateID {
			// The session the delegation started: its card in the activity stands in for this row.
			changes["agentSessionId"] = issue.AgentSessionID
		}
	}
	if input.ProjectID != nil {
		current := ""
		if issue.Project != nil {
			current = issue.Project.ID
		}
		if current != *input.ProjectID {
			issue.Project = projectByID(data, *input.ProjectID)
			if *input.ProjectID != "" && issue.Project == nil {
				return nil, fmt.Errorf("%w: unknown project", errInvalid)
			}
			changes["project"] = *input.ProjectID
			if issue.ProjectMilestoneID != nil {
				project, err := fullProjectByID(data, *input.ProjectID)
				if err != nil || store.ChildrenOf(project).Milestone(*issue.ProjectMilestoneID) == nil {
					issue.ProjectMilestoneID = nil
				}
			}
		}
	}
	if input.ProjectMilestoneID != nil && *input.ProjectMilestoneID != optionalID(issue.ProjectMilestoneID) {
		if *input.ProjectMilestoneID == "" {
			issue.ProjectMilestoneID = nil
		} else {
			if issue.Project == nil {
				return nil, fmt.Errorf("%w: a project milestone requires a project", errInvalid)
			}
			project, err := fullProjectByID(data, issue.Project.ID)
			if err != nil || store.ChildrenOf(project).Milestone(*input.ProjectMilestoneID) == nil {
				return nil, fmt.Errorf("%w: unknown project milestone", errInvalid)
			}
			issue.ProjectMilestoneID = stringPointer(*input.ProjectMilestoneID)
		}
		changes["projectMilestone"] = *input.ProjectMilestoneID
	}
	if input.CycleID != nil && *input.CycleID != optionalID(issue.CycleID) {
		if *input.CycleID != "" && !data.CycleSettings[issue.Team.ID].Enabled {
			return nil, fmt.Errorf("%w: cycles are disabled for this team", errInvalid)
		}
		if *input.CycleID == "" {
			issue.CycleID = nil
		} else {
			cycle, err := cycleByID(data, *input.CycleID)
			if err != nil || cycle.TeamID != issue.Team.ID {
				return nil, fmt.Errorf("%w: unknown cycle", errInvalid)
			}
			issue.CycleID = stringPointer(*input.CycleID)
		}
		changes["cycle"] = *input.CycleID
	}
	if input.DueDate != nil && *input.DueDate != optionalID(issue.DueDate) {
		if *input.DueDate == "" {
			issue.DueDate = nil
		} else {
			issue.DueDate = input.DueDate
		}
		changes["dueDate"] = *input.DueDate
	}
	if input.SLABreachesAt != nil {
		if *input.SLABreachesAt == "" {
			issue.SLABreachesAt = nil
		} else {
			value, err := time.Parse(time.RFC3339, *input.SLABreachesAt)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid SLA breach time", errInvalid)
			}
			value = value.UTC()
			issue.SLABreachesAt = &value
		}
	}
	if input.SLAType != nil {
		if *input.SLAType != "" && !slices.Contains([]string{"all", "onlyBusinessDays"}, *input.SLAType) {
			return nil, fmt.Errorf("%w: invalid SLA type", errInvalid)
		}
		issue.SLAType = *input.SLAType
	}
	if input.Icon != nil && strings.TrimSpace(*input.Icon) != issue.Icon {
		icon := strings.TrimSpace(*input.Icon)
		if err := checkIssueIcon(icon); err != nil {
			return nil, err
		}
		issue.Icon = icon
		changes["icon"] = icon
	}
	retime := optionalID(issue.DueDate) != dueBefore || issue.Team.ID != teamBefore
	if err := applyRecurrenceUpdate(data, issue, input.Recurrence, input.NextOccurrenceAt, dueBefore, retime, time.Now().UTC(), changes); err != nil {
		return nil, err
	}
	if input.SnoozedUntil != nil {
		if strings.TrimSpace(*input.SnoozedUntil) == "" {
			issue.SnoozedUntil = nil
		} else {
			parsed, err := time.Parse(time.RFC3339, *input.SnoozedUntil)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid snooze time", errInvalid)
			}
			parsed = parsed.UTC()
			issue.SnoozedUntil = &parsed
		}
		changes["snoozedUntil"] = *input.SnoozedUntil
	}
	if input.EditsLabels() {
		next := []domain.IssueLabel{}
		added := labelsByID(data, input.AddedLabelIDs)
		if len(added) != len(input.AddedLabelIDs) || !validLabelGroupSelection(data, added) {
			return nil, fmt.Errorf("%w: invalid label selection", errInvalid)
		}
		for _, id := range *input.SetReferences().LabelIDs {
			label := labelByID(data, id)
			if label == nil || labelResourceType(*label) != "issue" || !labelsAvailableToTeam(data, []domain.IssueLabel{*label}, issue.Team.ID) || slices.ContainsFunc(views, func(q *store.IssueRecordQuery) bool {
				return !labelScopeIsWorkspace(label.Scope) && (q.Access != nil && !q.Access.Admin && !slices.Contains(q.Access.VisibleTeamIDs, label.Scope) || q.AllowedTeamIDs != nil && !slices.Contains(q.AllowedTeamIDs, label.Scope))
			}) {
				return nil, fmt.Errorf("%w: invalid label selection", errInvalid)
			}
		}
		live := domain.Issue{Labels: issue.Labels}
		restoreCurrentIssueLabels(data, &live)
		for i, old := range live.Labels {
			live.Labels[i].IssueCount = 0
			if input.ClearLabels != nil || slices.Contains(input.RemovedLabelIDs, old.ID) || slices.Contains(input.AddedLabelIDs, old.ID) ||
				old.GroupID != "" && !labelGroupMultiSelect(data, old.GroupID) && slices.ContainsFunc(added, func(label domain.IssueLabel) bool { return label.GroupID == old.GroupID }) {
				continue
			}
			next = append(next, live.Labels[i])
		}
		before.Labels, issue.Labels = live.Labels, live.Labels
		next = append(next, added...)
		if !sameStringSet(issueLabelIDs(next), issueLabelIDs(issue.Labels)) {
			if archiveErr != nil {
				return nil, archiveErr
			}
			issue.Labels = next
			changes["labels"] = strings.Join(issueLabelIDs(next), ",")
		}
	} else if input.LabelIDs != nil {
		if replacement == nil {
			issue.Labels = labelsByIDForResource(data, *input.LabelIDs, "issue")
		} else {
			issue.Labels = replacement
		}
		if len(issue.Labels) != len(*input.LabelIDs) {
			return nil, fmt.Errorf("%w: unknown label", errInvalid)
		}
		if !labelsAvailableToTeam(data, issue.Labels, issue.Team.ID) {
			return nil, fmt.Errorf("%w: label is not available to this team", errInvalid)
		}
		if !validLabelGroupSelection(data, issue.Labels) {
			return nil, fmt.Errorf("%w: only one label from each group can be selected", errInvalid)
		}
		changes["labels"] = strings.Join(*input.LabelIDs, ",")
	}
	if input.EditsSubscribers() {
		removed := make(map[string]bool, len(input.RemovedSubscriberIDs))
		for _, id := range input.RemovedSubscriberIDs {
			if userByID(data, id) == nil {
				return nil, fmt.Errorf("%w: unknown subscriber", errInvalid)
			}
			removed[id] = true
		}
		next := make([]string, 0, len(issue.SubscriberIDs)+len(input.AddedSubscriberIDs))
		if input.ClearSubscribers == nil {
			for _, id := range issue.SubscriberIDs {
				if !removed[id] {
					next = append(next, id)
				}
			}
			for _, id := range input.AddedSubscriberIDs {
				if !slices.Contains(issue.SubscriberIDs, id) {
					next = append(next, id)
				}
			}
		}
		input.SubscriberIDs = &next
	}
	if input.SubscriberIDs != nil {
		for _, id := range *input.SubscriberIDs {
			if userByID(data, id) == nil {
				return nil, fmt.Errorf("%w: unknown subscriber", errInvalid)
			}
		}
		if err := refuseNewFormerMembers(data, issue.SubscriberIDs, *input.SubscriberIDs...); err != nil {
			return nil, err
		}
		if input.EditsSubscribers() && slices.Equal(issue.SubscriberIDs, *input.SubscriberIDs) {
			return changes, nil
		}
		if archiveErr != nil {
			return nil, archiveErr
		}
		issue.SubscriberIDs = slices.Clone(*input.SubscriberIDs)
		changes["subscribers"] = strings.Join(*input.SubscriberIDs, ",")
	}
	if input.Archived != nil {
		if *input.Archived {
			now := time.Now().UTC()
			issue.ArchivedAt = &now
		} else {
			issue.ArchivedAt = nil
		}
		changes["archived"] = strconv.FormatBool(*input.Archived)
	}
	if input.ParentID != nil {
		if *input.ParentID == issue.ID {
			return nil, fmt.Errorf("%w: issue cannot parent itself", errInvalid)
		}
		if *input.ParentID != "" {
			if _, err := issueByID(data, *input.ParentID); err != nil {
				return nil, fmt.Errorf("%w: unknown parent", errInvalid)
			}
			if issueParentCreatesCycle(data, issue.ID, *input.ParentID) {
				return nil, fmt.Errorf("%w: issue parent would create a cycle", errInvalid)
			}
		}
		setParent(data, issue, *input.ParentID)
		changes["parent"] = *input.ParentID
	}
	if input.SortOrder != nil {
		issue.SortOrder = *input.SortOrder
		changes["sortOrder"] = strconv.FormatFloat(*input.SortOrder, 'f', -1, 64)
	}
	if len(changes) > 0 {
		applyCycleAutomation(data, issue)
	}
	if cycle := optionalID(issue.CycleID); cycle != cycleBeforeUpdate {
		changes["cycle"] = cycle
		changes["cycleBefore"] = cycleBeforeUpdate
	}
	addIssueActivityBeforeValues(before, *issue, changes)
	return changes, nil
}

func applyStatusWorkflow(data *domain.Bootstrap, issue *domain.Issue, previous domain.WorkflowState, now time.Time) {
	settings := teamSettings(data, issue.Team.ID)
	if workflowStateRank(issue.State) > workflowStateRank(previous) && settings.ProgressOrder != "noAction" {
		reorderIssueForStatus(data, issue, settings.ProgressOrder)
	}
	closed := issue.State.Type == "completed" || issue.State.Type == "canceled"
	if closed && settings.AutoCloseSubIssues {
		for index := range data.Issues {
			child := &data.Issues[index]
			if child.ParentID == nil || *child.ParentID != issue.ID || child.State.Type == "completed" || child.State.Type == "canceled" {
				continue
			}
			if target := firstStateOfType(data, child.Team.ID, issue.State.Type); target != nil {
				transitionRelatedIssue(data, child, *target, now, "parent status")
			}
		}
	}
	if closed && settings.AutoCloseParents && issue.ParentID != nil {
		parent, err := issueByID(data, *issue.ParentID)
		if err != nil || parent.State.Type == "completed" || parent.State.Type == "canceled" {
			return
		}
		allClosed := true
		for index := range data.Issues {
			child := &data.Issues[index]
			if child.ParentID != nil && *child.ParentID == parent.ID && child.ID != issue.ID && child.State.Type != "completed" && child.State.Type != "canceled" {
				allClosed = false
				break
			}
		}
		if allClosed {
			if target := firstStateOfType(data, parent.Team.ID, "completed"); target != nil {
				transitionRelatedIssue(data, parent, *target, now, "sub-issues completed")
			}
		}
	}
}

func reorderIssueForStatus(data *domain.Bootstrap, issue *domain.Issue, placement string) {
	found := false
	value := issue.SortOrder
	for index := range data.Issues {
		other := &data.Issues[index]
		if other.ID == issue.ID || other.Team.ID != issue.Team.ID || other.State.ID != issue.State.ID {
			continue
		}
		if !found {
			value = other.SortOrder
			found = true
		} else if placement == "last" && other.SortOrder > value || placement != "last" && other.SortOrder < value {
			value = other.SortOrder
		}
	}
	if found {
		if placement == "last" {
			issue.SortOrder = value + 1
		} else {
			issue.SortOrder = value - 1
		}
	}
}

// sharedDefaultStateID is the default status of the workspace's shared
// statuses, the ones a new team starts with: Backlog in a workspace with the
// built-in statuses, or the default of the statuses the config file gave it.
func sharedDefaultStateID(data *domain.Bootstrap) string {
	fallback := ""
	for _, state := range data.States {
		if state.TeamID != "" || state.Reserved {
			continue
		}
		if state.Default {
			return state.ID
		}
		if fallback == "" && state.Type == "backlog" {
			fallback = state.ID
		}
	}
	if fallback == "" {
		return "state_backlog"
	}
	return fallback
}

func firstStateOfType(data *domain.Bootstrap, teamID, stateType string) *domain.WorkflowState {
	for _, state := range statesForTeam(data, teamID) {
		if state.Type == stateType && !state.Reserved {
			copy := state
			return &copy
		}
	}
	return nil
}

func transitionRelatedIssue(data *domain.Bootstrap, issue *domain.Issue, state domain.WorkflowState, now time.Time, reason string) {
	previous := issue.State
	issue.State = state
	issue.StatusChangedAt = &now
	if state.Type == "started" && issue.StartedAt == nil {
		issue.StartedAt = &now
	}
	if state.Type == "completed" {
		issue.CompletedAt, issue.CanceledAt = &now, nil
	} else if state.Type == "canceled" {
		issue.CanceledAt, issue.CompletedAt = &now, nil
	} else {
		issue.CompletedAt, issue.CanceledAt = nil, nil
	}
	issue.UpdatedAt = now
	issue.Version++
	activity := appendActivity(data, issue.ID, "issue.updated", data.Viewer, map[string]string{"stateBefore": previous.Name, "stateBeforeId": previous.ID, "stateBeforeType": previous.Type, "state": state.Name, "stateId": state.ID, "stateType": state.Type, "automation": reason})
	appendIssueNotifications(data, *issue, activity, nil)
}

func applySavedViewUpdate(data *domain.Bootstrap, view *domain.SavedView, input domain.SavedViewMutationInput) error {
	if input.Name != nil {
		if strings.TrimSpace(*input.Name) == "" {
			return errInvalid
		}
		view.Name = strings.TrimSpace(*input.Name)
	}
	if input.Description != nil {
		view.Description = strings.TrimSpace(*input.Description)
	}
	if input.Icon != nil {
		icon := strings.TrimSpace(*input.Icon)
		if icon == "" || len(icon) > 64 {
			return errInvalid
		}
		view.Icon = icon
	}
	if input.Color != nil {
		color := strings.TrimSpace(*input.Color)
		if !validHexColor(color) {
			return errInvalid
		}
		view.Color = color
	}
	if input.Resource != nil {
		if !slices.Contains([]string{"issues", "projects", "initiativeProjects", "pulse"}, *input.Resource) {
			return errInvalid
		}
		view.Resource = *input.Resource
	}
	if input.ProjectID != nil {
		if *input.ProjectID != "" && !slices.ContainsFunc(data.Projects, func(project domain.Project) bool { return project.ID == *input.ProjectID }) {
			return errInvalid
		}
		view.ProjectID = *input.ProjectID
	}
	if input.Scope != nil {
		if !slices.Contains([]string{"personal", "team", "workspace"}, *input.Scope) {
			return errInvalid
		}
		view.Scope = *input.Scope
	}
	if input.TeamID != nil {
		if *input.TeamID != "" && !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == *input.TeamID }) {
			return errInvalid
		}
		view.TeamID = *input.TeamID
	}
	if input.OwnerID != nil {
		if *input.OwnerID != "" && !slices.ContainsFunc(data.Users, func(user domain.User) bool { return user.ID == *input.OwnerID }) {
			return errInvalid
		}
		view.OwnerID = *input.OwnerID
	}
	if input.Favorite != nil {
		view.Favorite = *input.Favorite
		setFavoriteRecord(data, "view", view.ID, *input.Favorite)
	}
	if input.Subscribed != nil {
		view.Subscribed = *input.Subscribed
	}
	if input.View != nil {
		if !slices.Contains([]string{"active", "backlog", "all"}, *input.View) {
			return errInvalid
		}
		view.View = *input.View
	}
	if input.Filters != nil {
		if !validSavedViewFilters(input.Filters) {
			return errInvalid
		}
		view.Filters = slices.Clone(input.Filters)
	}
	if input.Display != nil {
		view.Display = slices.Clone(input.Display)
	}
	if input.Insights != nil {
		normalized, ok := normalizeInsightsConfig(input.Insights)
		if !ok {
			return errInvalid
		}
		view.Insights = normalized
	}
	if view.Scope == "" {
		view.Scope = "workspace"
	}
	if view.OwnerID == "" {
		view.OwnerID = data.Viewer.ID
	}
	if view.Scope != "team" {
		view.TeamID = ""
	}
	if view.Resource == "" {
		view.Resource = "issues"
	}
	if view.ProjectID != "" && view.Resource != "issues" {
		return errInvalid
	}
	if view.Icon == "" {
		view.Icon = "CustomView"
	}
	if view.Color == "" {
		view.Color = "#bec2c8"
	}
	if view.View == "" {
		view.View = "all"
	}
	if view.Filters == nil {
		view.Filters = json.RawMessage("[]")
	}
	if view.Display == nil {
		view.Display = json.RawMessage("{}")
	}
	if view.Insights == nil {
		view.Insights = json.RawMessage("{}")
	}
	return nil
}

func validHexColor(value string) bool {
	if len(value) != 7 || value[0] != '#' {
		return false
	}
	for _, character := range value[1:] {
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') || (character >= 'A' && character <= 'F')) {
			return false
		}
	}
	return true
}

func savedViewByID(data *domain.Bootstrap, id string) (*domain.SavedView, error) {
	for i := range data.SavedViews {
		if data.SavedViews[i].ID == id || data.SavedViews[i].SlugID == id {
			return &data.SavedViews[i], nil
		}
	}
	return nil, errNotFound
}

func savedViewSlugID(name, id string) string {
	base := slug(name)
	if base == "" {
		base = "view"
	}
	suffix := slug(id)
	if suffix == "" {
		return base
	}
	return base + "-" + suffix
}

func setParent(data *domain.Bootstrap, issue *domain.Issue, parentID string) {
	if issue.ParentID != nil {
		if oldParent, err := issueByID(data, *issue.ParentID); err == nil {
			oldParent.SubIssueIDs = removeString(oldParent.SubIssueIDs, issue.ID)
		}
	}
	if parentID == "" {
		issue.ParentID = nil
		return
	}
	issue.ParentID = &parentID
	if parent, err := issueByID(data, parentID); err == nil {
		parent.SubIssueIDs = appendUnique(parent.SubIssueIDs, issue.ID)
	}
}

func issueParentCreatesCycle(data *domain.Bootstrap, issueID, parentID string) bool {
	seen := map[string]bool{}
	for parentID != "" && !seen[parentID] {
		if parentID == issueID {
			return true
		}
		seen[parentID] = true
		parent, err := issueByID(data, parentID)
		if err != nil || parent.ParentID == nil {
			return false
		}
		parentID = *parent.ParentID
	}
	return parentID != ""
}

func issueByID(data *domain.Bootstrap, id string) (*domain.Issue, error) {
	for i := range data.Issues {
		if data.Issues[i].ID == id {
			return &data.Issues[i], nil
		}
	}
	return nil, errNotFound
}
func userByID(data *domain.Bootstrap, id string) *domain.User {
	if id == "" {
		return nil
	}
	for i := range data.Users {
		if data.Users[i].ID == id {
			user := data.Users[i]
			return &user
		}
	}
	return nil
}
func projectByID(data *domain.Bootstrap, id string) *domain.ProjectSummary {
	if id == "" {
		return nil
	}
	for _, project := range data.Projects {
		if project.ID == id {
			return &domain.ProjectSummary{ID: project.ID, Name: project.Name, Icon: project.Icon, Color: project.Color}
		}
	}
	return nil
}
func fullProjectByID(data *domain.Bootstrap, id string) (*domain.Project, error) {
	for i := range data.Projects {
		if data.Projects[i].ID == id {
			return &data.Projects[i], nil
		}
	}
	return nil, errNotFound
}
func initiativeByID(data *domain.Bootstrap, id string) (*domain.Initiative, error) {
	for i := range data.Initiatives {
		if data.Initiatives[i].ID == id {
			return &data.Initiatives[i], nil
		}
	}
	return nil, errNotFound
}
func nextProjectPosition(projects []domain.Project) float64 {
	position := float64(0)
	for _, project := range projects {
		if project.Position >= position {
			position = project.Position + 1
		}
	}
	return position
}
func nextInitiativePosition(initiatives []domain.Initiative) float64 {
	position := float64(0)
	for _, initiative := range initiatives {
		if initiative.Position >= position {
			position = initiative.Position + 1
		}
	}
	return position
}
func defaultProjectStatus(data *domain.Bootstrap) domain.ProjectStatus {
	if len(data.ProjectStatuses) > 0 {
		return data.ProjectStatuses[0]
	}
	if len(data.Projects) > 0 {
		return data.Projects[0].Status
	}
	return domain.ProjectStatus{ID: "project_status_backlog", Name: "Backlog", Color: "#6b6f76", Type: "backlog"}
}
func applyProjectUpdate(data *domain.Bootstrap, project *domain.Project, input domain.ProjectMutationInput) error {
	if enabled, configured := data.WorkspaceSettings.FeatureFlags["initiatives"]; configured && !enabled && len(input.Initiatives) > 0 {
		return fmt.Errorf("%w: initiatives are disabled", errInvalid)
	}
	if enabled, configured := data.WorkspaceSettings.FeatureFlags["customer-requests"]; configured && !enabled && len(input.Customers) > 0 {
		return fmt.Errorf("%w: customer requests are disabled", errInvalid)
	}
	if input.Name != nil {
		if strings.TrimSpace(*input.Name) == "" {
			return errInvalid
		}
		project.Name = strings.TrimSpace(*input.Name)
		// The slug's hex suffix stays, so links made before the rename keep
		// resolving; the old slug is kept for exact lookups too.
		project.SlugID, project.PreviousSlugIDs = domain.RenamedSlug(project.SlugID, project.PreviousSlugIDs, project.Name)
	}
	if input.Summary != nil {
		project.Summary = *input.Summary
	}
	if input.Description != nil {
		project.Description = *input.Description
	}
	if input.UpdateCadence != nil {
		if !slices.Contains([]string{"none", "weekly", "biweekly", "monthly"}, *input.UpdateCadence) {
			return errInvalid
		}
		project.UpdateCadence = *input.UpdateCadence
		project.UpdateSchedule = nil
	}
	if input.UpdateSchedule != nil {
		if !validProjectUpdateSchedule(*input.UpdateSchedule) {
			return errInvalid
		}
		schedule := *input.UpdateSchedule
		project.UpdateSchedule = &schedule
		if schedule.Mode == "never" {
			now := time.Now().UTC()
			archiveProjectUpdateReminders(data, project.ID, "", now)
			updates := data.ProjectUpdates[project.ID]
			for index := range updates {
				updates[index].DueAt, updates[index].Missing = nil, false
			}
			if data.ProjectUpdates != nil {
				data.ProjectUpdates[project.ID] = updates
			}
		}
	}
	if input.Archived != nil && *input.Archived != (project.ArchivedAt != nil) {
		if *input.Archived {
			now := time.Now().UTC()
			project.ArchivedAt = &now
		} else {
			project.ArchivedAt = nil
		}
	}
	if input.Icon != nil {
		project.Icon = *input.Icon
	}
	if input.Color != nil {
		project.Color = *input.Color
	}
	if input.StatusID != nil {
		index := slices.IndexFunc(data.ProjectStatuses, func(candidate domain.ProjectStatus) bool { return candidate.ID == *input.StatusID })
		if index < 0 {
			return errInvalid
		}
		project.Status = data.ProjectStatuses[index]
	}
	if input.Priority != nil {
		if *input.Priority < 0 || *input.Priority > 4 {
			return errInvalid
		}
		project.Priority = *input.Priority
		project.PriorityLabel = priorityLabel(*input.Priority)
	}
	if input.Position != nil {
		project.Position = *input.Position
	}
	if input.Health != nil {
		if !slices.Contains([]string{"onTrack", "atRisk", "offTrack", "noUpdate"}, *input.Health) {
			return errInvalid
		}
		project.Health = *input.Health
	}
	if input.LeadID != nil {
		lead := ""
		if project.Lead != nil {
			lead = project.Lead.ID
		}
		if err := refuseNewFormerMembers(data, []string{lead}, *input.LeadID); err != nil {
			return err
		}
		project.Lead = userByID(data, *input.LeadID)
		if *input.LeadID != "" && project.Lead == nil {
			return errInvalid
		}
	}
	if input.MemberIDs != nil {
		for _, id := range input.MemberIDs {
			if userByID(data, id) == nil {
				return errInvalid
			}
		}
		if err := refuseNewFormerMembers(data, project.MemberIDs, input.MemberIDs...); err != nil {
			return err
		}
		project.MemberIDs = slices.Clone(input.MemberIDs)
	}
	if input.LabelIDs != nil {
		selectedLabels := []domain.IssueLabel{}
		for _, label := range data.Labels {
			if slices.Contains(input.LabelIDs, label.ID) && labelResourceType(label) == "project" && (labelAvailableForResource(data, label, "project") || slices.Contains(project.LabelIDs, label.ID)) {
				selectedLabels = append(selectedLabels, label)
			}
		}
		if len(selectedLabels) != len(input.LabelIDs) || !validLabelGroupSelection(data, selectedLabels) {
			return errInvalid
		}
		teamIDs := project.TeamIDs
		if input.TeamIDs != nil {
			teamIDs = input.TeamIDs
		}
		for _, label := range selectedLabels {
			if !labelScopeIsWorkspace(label.Scope) && !slices.ContainsFunc(teamIDs, func(teamID string) bool {
				return label.Scope == teamID || slices.Contains(teamAncestorIDs(data, teamID), label.Scope)
			}) {
				return errInvalid
			}
		}
		project.LabelIDs = slices.Clone(input.LabelIDs)
	}
	if input.TeamIDs != nil {
		for _, id := range input.TeamIDs {
			if !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == id }) {
				return errInvalid
			}
		}
		project.TeamIDs = slices.Clone(input.TeamIDs)
		// Documents attached to the project follow its teams' scope.
		refreshProjectDocuments(data, project.ID)
	}
	if input.DependencyIDs != nil || input.DependencyRelations != nil {
		if err := applyProjectDependencyUpdate(data, project, input.DependencyIDs, input.DependencyRelations); err != nil {
			return err
		}
	}
	if input.Initiatives != nil {
		project.Initiatives = normalizedStrings(input.Initiatives)
	}
	if input.Customers != nil {
		project.Customers = normalizedStrings(input.Customers)
	}
	if input.StartDate != nil {
		project.StartDate = optionalString(*input.StartDate)
		if project.StartDate == nil {
			project.StartDateResolution = ""
		}
	}
	if input.StartDateResolution != nil {
		if *input.StartDateResolution != "" && !slices.Contains([]string{"halfYear", "month", "quarter", "year"}, *input.StartDateResolution) {
			return errInvalid
		}
		project.StartDateResolution = *input.StartDateResolution
	}
	if input.TargetDate != nil {
		project.TargetDate = optionalString(*input.TargetDate)
		if project.TargetDate == nil {
			project.TargetDateResolution = ""
		}
	}
	if input.TargetDateResolution != nil {
		if *input.TargetDateResolution != "" && !slices.Contains([]string{"halfYear", "month", "quarter", "year"}, *input.TargetDateResolution) {
			return errInvalid
		}
		project.TargetDateResolution = *input.TargetDateResolution
	}
	if input.SlackChannelID != nil {
		project.SlackChannelID = strings.TrimSpace(*input.SlackChannelID)
	}
	if input.SlackChannelName != nil {
		project.SlackChannelName = strings.TrimSpace(*input.SlackChannelName)
	}
	return nil
}

func applyProjectDependencyUpdate(data *domain.Bootstrap, project *domain.Project, dependencyIDs []string, relationInputs []domain.ProjectDependencyRelationInput) error {
	authoritative := relationInputs != nil
	requested := make([]domain.ProjectDependencyRelationInput, 0, len(dependencyIDs)+len(relationInputs))
	for _, projectID := range dependencyIDs {
		requested = append(requested, domain.ProjectDependencyRelationInput{ProjectID: projectID, Type: "blocked_by"})
	}
	if authoritative {
		requested = append(requested, relationInputs...)
	}

	seen := make(map[string]string, len(requested))
	normalized := requested[:0]
	for _, relation := range requested {
		relation.ProjectID = strings.TrimSpace(relation.ProjectID)
		if relation.ProjectID == "" || relation.ProjectID == project.ID || !slices.Contains([]string{"blocked_by", "blocks"}, relation.Type) || !slices.ContainsFunc(data.Projects, func(candidate domain.Project) bool { return candidate.ID == relation.ProjectID }) {
			return errInvalid
		}
		if existingType, ok := seen[relation.ProjectID]; ok {
			if existingType != relation.Type {
				return errInvalid
			}
			continue
		}
		seen[relation.ProjectID] = relation.Type
		normalized = append(normalized, relation)
	}

	existing := make(map[string]domain.ProjectRelation)
	for _, relation := range data.ProjectRelations {
		if relation.ProjectID == project.ID && (relation.Type == "blocked_by" || relation.Type == "dependency" || authoritative && relation.Type == "blocks") {
			relationType := relation.Type
			if relationType == "dependency" {
				relationType = "blocked_by"
			}
			existing[relationType+"\x00"+relation.RelatedProjectID] = relation
		}
	}
	data.ProjectRelations = slices.DeleteFunc(data.ProjectRelations, func(relation domain.ProjectRelation) bool {
		return relation.ProjectID == project.ID && (relation.Type == "blocked_by" || relation.Type == "dependency" || authoritative && relation.Type == "blocks")
	})

	blockedBy := make([]string, 0, len(normalized))
	now := time.Now().UTC()
	for index, relationInput := range normalized {
		if relationInput.Type == "blocked_by" {
			blockedBy = append(blockedBy, relationInput.ProjectID)
		}
		key := relationInput.Type + "\x00" + relationInput.ProjectID
		if relation, ok := existing[key]; ok {
			data.ProjectRelations = append(data.ProjectRelations, relation)
			continue
		}
		data.ProjectRelations = append(data.ProjectRelations, domain.ProjectRelation{
			ID:               fmt.Sprintf("project_relation_%s_%d", idgen.Stamp(), index),
			ProjectID:        project.ID,
			RelatedProjectID: relationInput.ProjectID,
			Type:             relationInput.Type,
			CreatedAt:        now,
			UpdatedAt:        now,
		})
	}
	project.DependencyIDs = blockedBy
	return nil
}
func applyInitiativeUpdate(data *domain.Bootstrap, initiative *domain.Initiative, input domain.InitiativeMutationInput) error {
	if input.Name != nil {
		if strings.TrimSpace(*input.Name) == "" {
			return errInvalid
		}
		initiative.Name = strings.TrimSpace(*input.Name)
		initiative.SlugID, initiative.PreviousSlugIDs = domain.RenamedSlug(initiative.SlugID, initiative.PreviousSlugIDs, initiative.Name)
	}
	if input.Summary != nil {
		initiative.Summary = *input.Summary
	}
	if input.Description != nil {
		if *input.Description != initiative.Description {
			now := time.Now().UTC()
			initiative.DescriptionHistory = append([]domain.InitiativeDescriptionRevision{{ID: idgen.New("initiative_description_revision_"), Description: initiative.Description, EditedAt: now, Editor: data.Viewer}}, initiative.DescriptionHistory...)
		}
		initiative.Description = *input.Description
	}
	if input.Icon != nil {
		initiative.Icon = strings.TrimSpace(*input.Icon)
	}
	if input.Color != nil {
		if !validHexColor(*input.Color) {
			return errInvalid
		}
		initiative.Color = *input.Color
	}
	if input.Status != nil {
		if !slices.Contains([]string{"proposed", "planned", "active", "completed", "canceled"}, *input.Status) {
			return errInvalid
		}
		initiative.Status = *input.Status
	}
	if input.Priority != nil {
		if *input.Priority < 0 || *input.Priority > 4 {
			return errInvalid
		}
		initiative.Priority = *input.Priority
		initiative.PriorityLabel = priorityLabel(*input.Priority)
	}
	if input.Position != nil {
		initiative.Position = *input.Position
	}
	if input.Health != nil {
		if !slices.Contains([]string{"onTrack", "atRisk", "offTrack", "noUpdate"}, *input.Health) {
			return errInvalid
		}
		initiative.Health = *input.Health
	}
	if input.OwnerID != nil {
		owner := ""
		if initiative.Owner != nil {
			owner = initiative.Owner.ID
		}
		if err := refuseNewFormerMembers(data, []string{owner}, *input.OwnerID); err != nil {
			return err
		}
		initiative.Owner = userByID(data, *input.OwnerID)
		if *input.OwnerID != "" && initiative.Owner == nil {
			return errInvalid
		}
	}
	if input.LeadTeamID != nil {
		if *input.LeadTeamID != "" && !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == *input.LeadTeamID }) {
			return errInvalid
		}
		initiative.LeadTeamID = *input.LeadTeamID
	}
	if input.ContributingTeamIDs != nil {
		for _, id := range *input.ContributingTeamIDs {
			if !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == id }) {
				return errInvalid
			}
		}
		initiative.ContributingTeamIDs = normalizedStrings(*input.ContributingTeamIDs)
	}
	if input.LabelIDs != nil {
		for _, id := range *input.LabelIDs {
			if !slices.ContainsFunc(data.Labels, func(label domain.IssueLabel) bool {
				return label.ID == id && labelResourceType(label) == "initiative" && label.ArchivedAt == nil
			}) {
				return errInvalid
			}
		}
		initiative.LabelIDs = slices.Clone(*input.LabelIDs)
	}
	if input.ParentInitiativeIDs != nil {
		parents := domain.InitiativeParents(data)
		added := slices.DeleteFunc(slices.Clone(*input.ParentInitiativeIDs), func(id string) bool { return slices.Contains(parents[initiative.ID], id) })
		// A new cycle needs an added parent, so the stored ones are not checked.
		if domain.InitiativeParentCycle(parents, initiative.ID, added) {
			return fmt.Errorf("%w: initiative hierarchy cannot contain a cycle", errInvalid)
		}
		if domain.InitiativeNestingTooDeep(parents, initiative.ID, added) {
			return errInitiativeNesting
		}
		for _, id := range *input.ParentInitiativeIDs {
			if id == initiative.ID || !slices.ContainsFunc(data.Initiatives, func(item domain.Initiative) bool { return item.ID == id }) {
				return errInvalid
			}
		}
		initiative.ParentInitiativeIDs = normalizedStrings(*input.ParentInitiativeIDs)
		existing := map[string]domain.InitiativeRelation{}
		for _, relation := range data.InitiativeRelations {
			if relation.InitiativeID == initiative.ID && relation.Type == "parent" {
				existing[relation.RelatedInitiativeID] = relation
			}
		}
		data.InitiativeRelations = slices.DeleteFunc(data.InitiativeRelations, func(relation domain.InitiativeRelation) bool {
			return relation.InitiativeID == initiative.ID && relation.Type == "parent"
		})
		for index, parentID := range initiative.ParentInitiativeIDs {
			if relation, ok := existing[parentID]; ok {
				relation.SortOrder = float64(index)
				relation.UpdatedAt = time.Now().UTC()
				data.InitiativeRelations = append(data.InitiativeRelations, relation)
			} else {
				now := time.Now().UTC()
				data.InitiativeRelations = append(data.InitiativeRelations, domain.InitiativeRelation{ID: idgen.New("initiative_relation_"), InitiativeID: initiative.ID, RelatedInitiativeID: parentID, Type: "parent", SortOrder: float64(index), CreatedAt: now, UpdatedAt: now})
			}
		}
	}
	if input.ProjectIDs != nil {
		for _, id := range *input.ProjectIDs {
			if _, err := fullProjectByID(data, id); err != nil {
				return errInvalid
			}
		}
		initiative.ProjectIDs = normalizedStrings(*input.ProjectIDs)
	}
	if input.TargetDate != nil {
		initiative.TargetDate = optionalString(*input.TargetDate)
		if initiative.TargetDate == nil {
			initiative.TargetDateResolution = ""
		}
	}
	if input.TargetDateResolution != nil {
		if *input.TargetDateResolution != "" && !slices.Contains([]string{"halfYear", "month", "quarter", "year"}, *input.TargetDateResolution) {
			return errInvalid
		}
		initiative.TargetDateResolution = *input.TargetDateResolution
	}
	if input.Favorite != nil {
		initiative.Favorite = *input.Favorite
		setFavoriteRecord(data, "initiative", initiative.ID, *input.Favorite)
	}
	if input.Subscribed != nil {
		initiative.Subscribed = *input.Subscribed
	}
	if input.NotificationRules != nil {
		initiative.NotificationRules = *input.NotificationRules
	}
	if input.UpdateSchedule != nil {
		if !slices.Contains([]string{"none", "weekly", "biweekly", "monthly", "custom", "never"}, input.UpdateSchedule.Cadence) || input.UpdateSchedule.Weekday < 0 || input.UpdateSchedule.Weekday > 6 || strings.TrimSpace(input.UpdateSchedule.TimeRange) == "" {
			return errInvalid
		}
		initiative.UpdateSchedule = *input.UpdateSchedule
	}
	return nil
}
func syncInitiativeProjects(data *domain.Bootstrap, initiativeID string, previous, next []string) {
	for i := range data.Projects {
		project := &data.Projects[i]
		if slices.Contains(next, project.ID) {
			project.Initiatives = appendUnique(project.Initiatives, initiativeID)
		} else if slices.Contains(previous, project.ID) || slices.Contains(project.Initiatives, initiativeID) {
			project.Initiatives = removeString(project.Initiatives, initiativeID)
		}
	}
}
func normalizedStrings(values []string) []string {
	result := []string{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" && !slices.Contains(result, value) {
			result = append(result, value)
		}
	}
	return result
}
func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
func slug(value string) string {
	return domain.Slugify(value)
}
func labelsByID(data *domain.Bootstrap, ids []string) []domain.IssueLabel {
	return labelsByIDForResource(data, ids, "issue")
}
func labelsByIDForResource(data *domain.Bootstrap, ids []string, resourceType string) []domain.IssueLabel {
	result := []domain.IssueLabel{}
	for _, label := range data.Labels {
		if slices.Contains(ids, label.ID) && labelAvailableForResource(data, label, resourceType) {
			label.IssueCount = 0
			result = append(result, label)
		}
	}
	return result
}
func labelExistsForResource(data *domain.Bootstrap, id string, resourceType string) bool {
	return slices.ContainsFunc(data.Labels, func(label domain.IssueLabel) bool {
		return label.ID == id && labelAvailableForResource(data, label, resourceType)
	})
}
func labelAvailableForResource(data *domain.Bootstrap, label domain.IssueLabel, resourceType string) bool {
	if labelResourceType(label) != resourceType || label.ArchivedAt != nil {
		return false
	}
	if label.GroupID == "" {
		return true
	}
	groupIndex := slices.IndexFunc(data.LabelGroups, func(group domain.LabelGroup) bool { return group.ID == label.GroupID })
	return groupIndex >= 0 && data.LabelGroups[groupIndex].ArchivedAt == nil
}
func labelResourceType(label domain.IssueLabel) string {
	if label.ResourceType == "project" || label.ResourceType == "initiative" {
		return label.ResourceType
	}
	return "issue"
}

// validLabelGroupSelection reports whether labels hold at most one label of
// each single-select group; a multi-select group allows several.
func validLabelGroupSelection(data *domain.Bootstrap, labels []domain.IssueLabel) bool {
	groups := map[string]struct{}{}
	for _, label := range labels {
		if label.GroupID == "" || labelGroupMultiSelect(data, label.GroupID) {
			continue
		}
		if _, exists := groups[label.GroupID]; exists {
			return false
		}
		groups[label.GroupID] = struct{}{}
	}
	return true
}

// labelGroupMultiSelect reports whether the group lets an item carry several
// of its labels. An unknown group counts as single-select.
func labelGroupMultiSelect(data *domain.Bootstrap, groupID string) bool {
	index := slices.IndexFunc(data.LabelGroups, func(group domain.LabelGroup) bool { return group.ID == groupID })
	return index >= 0 && data.LabelGroups[index].MultiSelect
}
func appendActivity(data *domain.Bootstrap, issueID, eventType string, actor domain.User, metadata map[string]string) domain.ActivityEvent {
	activity := domain.ActivityEvent{ID: idgen.New("activity_"), Type: eventType, CreatedAt: time.Now().UTC(), Actor: actor, BotActor: viewerBotActor(data, actor), Metadata: metadata}
	return store.RecordIssueActivity(data, issueID, activity)
}
func validRelation(value string) bool {
	return slices.Contains([]string{"related", "blocks", "blocked_by", "duplicate", "parent_of", "sub_issue_of"}, value)
}
func inverseRelation(value string) string {
	switch value {
	case "blocks":
		return "blocked_by"
	case "blocked_by":
		return "blocks"
	case "parent_of":
		return "sub_issue_of"
	case "sub_issue_of":
		return "parent_of"
	default:
		return value
	}
}
func appendUnique(values []string, value string) []string {
	if slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}
func removeString(values []string, value string) []string {
	return slices.DeleteFunc(values, func(item string) bool { return item == value })
}
func nextIssueNumber(issues []domain.Issue) int {
	next := 1
	for _, issue := range issues {
		if issue.Number >= next {
			next = issue.Number + 1
		}
	}
	return next
}
func priorityLabel(priority int) string {
	switch priority {
	case 1:
		return "Urgent"
	case 2:
		return "High"
	case 3:
		return "Medium"
	case 4:
		return "Low"
	default:
		return "No priority"
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	if body := bufferedAuthorizationJSON(r); body != nil {
		if err := body.decode(target, false); err != nil {
			requestDecodeError(w, err)
			return false
		}
		return true
	}
	r.Body = http.MaxBytesReader(w, r.Body, jsonRequestLimit())
	stripRequestJSONNUL(r)
	if err := json.NewDecoder(r.Body).Decode(target); err != nil {
		requestDecodeError(w, err)
		return false
	}
	return true
}

// decodeStrictJSON is decodeJSON for update inputs: a field the endpoint does
// not support is rejected with 400 instead of being silently ignored, so a
// client never sees success for a change that was not made.
func decodeStrictJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	var err error
	if body := bufferedAuthorizationJSON(r); body != nil {
		err = body.decode(target, true)
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, jsonRequestLimit())
		stripRequestJSONNUL(r)
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		err = decoder.Decode(target)
	}
	if err != nil {
		requestDecodeError(w, err)
		return false
	}
	return true
}
func queryBool(w http.ResponseWriter, r *http.Request, key string) (bool, bool) {
	value := r.URL.Query().Get(key)
	if value == "" {
		return false, true
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		writeError(w, http.StatusBadRequest, key+" must be a boolean")
		return false, false
	}
	return parsed, true
}
func optionalQueryBool(w http.ResponseWriter, r *http.Request, key string) (*bool, bool) {
	if !r.URL.Query().Has(key) {
		return nil, true
	}
	parsed, ok := queryBool(w, r, key)
	if !ok {
		return nil, false
	}
	return &parsed, true
}
func respondMutation(w http.ResponseWriter, err error, success int, value any) {
	respondMutationWithFallback(w, err, success, value, "")
}

func respondMutationWithFallback(w http.ResponseWriter, err error, success int, value any, fallback string) {
	if writeStoreBusy(w, err) || writeMetadataWorkRefused(w, err) {
		return
	}
	if errors.Is(err, store.ErrAuthForbidden) {
		writeError(w, http.StatusForbidden, "You don't have permission to perform this action")
		return
	}
	var refusal teamMembershipRefusal
	if errors.As(err, &refusal) {
		writeError(w, http.StatusForbidden, refusal.Error())
		return
	}
	var refused issueEditRefusal
	if errors.As(err, &refused) {
		writeError(w, http.StatusForbidden, refused.Error())
		return
	}
	if writeStoreConflict(w, err) {
		return
	}
	if errors.Is(err, errManualCustomerEditsDisabled) {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if errors.Is(err, store.ErrAuthExpired) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, store.ErrLastAdmin) || errors.Is(err, store.ErrInvitationChanged) || errors.Is(err, store.ErrMemberStatusChanged) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, store.ErrLastTeamOwner) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, store.ErrErasedFromWorkspace) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, store.ErrManagedTeamMembership) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, store.ErrTeamHasSubteamMembership) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, store.ErrWorkspaceKeyTaken) || errors.Is(err, store.ErrWorkspacePurging) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, store.ErrDocumentSaveWorkspaceMissing) {
		if writeMayHaveCommitted(w) {
			writeUnconfirmed(w, err)
		} else {
			writeError(w, http.StatusNotFound, "workspace not found")
		}
		return
	}
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "resource not found")
		return
	}
	if errors.Is(err, errConflict) || errors.Is(err, errProviderChanged) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, errInvalid) || errors.Is(err, store.ErrInvalidValue) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, store.ErrSecretKeyMissing) {
		writeError(w, http.StatusServiceUnavailable, signingSecretKeyMissing)
		return
	}
	if err != nil {
		if recorder, ok := w.(*toolRecorder); ok {
			recorder.failure = err
		}
		if fallback == "" {
			fallback = err.Error()
		}
		writeError(w, http.StatusInternalServerError, fallback)
		return
	}
	if value != nil {
		writeJSON(w, success, value)
		return
	}
	w.WriteHeader(success)
}

type invalidField string

func (e invalidField) Error() string { return string(e) }
func (invalidField) Unwrap() error   { return errInvalid }

// errTeamKeyTaken stays a 400 (errInvalid) but says what is wrong.
var errTeamKeyTaken error = teamKeyTakenError{}

type teamKeyTakenError struct{}

func (teamKeyTakenError) Error() string { return "A team with this key already exists" }
func (teamKeyTakenError) Unwrap() error { return errInvalid }

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
func writeVersionConflict(w http.ResponseWriter, current any) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": "This item changed in another session", "code": "VERSION_CONFLICT", "current": current})
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	if err := prepareJSONOutput(w, value); err != nil {
		return
	}
	if writeHydratedSignedJSON(w, status, value) {
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("encode response: %v", err)
	}
}
func (s *server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := s.allowedOrigin
		if origin == "" {
			origin = "http://localhost:5173"
		}
		w.Header().Set("Access-Control-Allow-Origin", strings.TrimRight(origin, "/"))
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Workspace-Key, X-Client-ID, Idempotency-Key, Mcp-Session-Id, MCP-Protocol-Version")
		w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, MCP-Protocol-Version, Retry-After")
		w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PUT,PATCH,DELETE,OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// attachmentIssueQuery is the issue access a file read runs under: the user's
// own, narrowed to the teams of a team-restricted API key.
func attachmentIssueQuery(ctx context.Context, workspace string, access *store.IssueRecordAccess) store.IssueRecordQuery {
	query := store.IssueRecordQuery{Workspace: workspace, Access: access}
	if key, ok := ctx.Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) {
		query.AllowedTeamIDs = append([]string{}, key.TeamIDs...)
	}
	return query
}

// attachmentLoopReadable is loopTeamReadableBy narrowed to a restricted key's teams.
func attachmentLoopReadable(ctx context.Context, access store.IssueRecordAccess) func(string) bool {
	readable := loopTeamReadableBy(access)
	if key, ok := ctx.Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) {
		return func(teamID string) bool { return readable(teamID) && slices.Contains(key.TeamIDs, teamID) }
	}
	return readable
}
