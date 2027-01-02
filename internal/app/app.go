package app

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/ai"
	"ok-gobot/internal/api"
	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/bot"
	"ok-gobot/internal/config"
	"ok-gobot/internal/control"
	"ok-gobot/internal/cron"
	"ok-gobot/internal/delegation"
	"ok-gobot/internal/evolution"
	"ok-gobot/internal/hygiene"
	"ok-gobot/internal/logger"
	"ok-gobot/internal/memory"
	"ok-gobot/internal/memorymcp"
	"ok-gobot/internal/role"
	"ok-gobot/internal/rolejob"
	"ok-gobot/internal/runtime"
	"ok-gobot/internal/storage"
	"ok-gobot/internal/supervisor"
	"ok-gobot/internal/tools"
)

// App orchestrates all components
type App struct {
	mu            sync.RWMutex
	config        *config.Config
	store         *storage.Store
	bot           *bot.Bot
	ai            ai.Client
	personality   *agent.Personality
	memory        *agent.Memory
	scheduler     *cron.Scheduler
	memoryManager *memory.MemoryManager
	memoryStatus  *memory.StatusReporter
	memoryMCP     *memorymcp.Server
	memoryWatcher *memory.Watcher
	apiServer     *api.APIServer
	watcher       *config.ConfigWatcher
	controlServer *control.Server
	bootstraps    []*bootstrap.Watcher
	bootstrapSeen map[string]struct{}
	// bootstrapHooks run after any bootstrap watcher reloads a personality
	// (e.g. the Telegram bot re-registers skill commands).
	bootstrapHooksMu sync.Mutex
	bootstrapHooks   []func()
}

// stateAdapter bridges bot/storage to the control.StateProvider interface.
type stateAdapter struct {
	b   *bot.Bot
	cfg *config.Config
}

func (a *stateAdapter) GetStatus() map[string]interface{} {
	return a.b.GetStatus()
}

func (a *stateAdapter) GetMemoryStatus(ctx context.Context) (memory.IndexStatus, error) {
	return a.b.GetMemoryStatus(ctx)
}

func (a *stateAdapter) GetSupervisorStatus() supervisor.Status {
	return a.b.GetSupervisorStatus()
}

func (a *stateAdapter) GetStore() *storage.Store {
	return a.b.GetStore()
}

func (a *stateAdapter) GetAgentRegistry() *agent.AgentRegistry {
	return a.b.GetAgentRegistry()
}

func (a *stateAdapter) GetScheduler() tools.CronScheduler {
	return a.b.GetScheduler()
}

func (a *stateAdapter) GetHygieneReport(ctx context.Context) (hygiene.Report, error) {
	var approvals []hygiene.Approval
	for _, pending := range a.b.PendingApprovals() {
		approvals = append(approvals, hygiene.Approval{
			ID:         pending.ID,
			SessionKey: fmt.Sprintf("telegram:%d", pending.ChatID),
			Command:    pending.Command,
			CreatedAt:  pending.CreatedAt,
		})
	}
	workers := hygieneWorkers(a.b.SubagentHub(), time.Now())
	return hygiene.BuildReport(ctx, hygiene.CollectOptions{
		Config:    a.cfg,
		Store:     a.b.GetStore(),
		Approvals: approvals,
		Workers:   workers,
	}, hygiene.Options{})
}

func hygieneWorkers(hub *runtime.Hub, seenAt time.Time) []hygiene.Worker {
	if hub == nil {
		return nil
	}
	snapshots := hub.ListWorkers()
	workers := make([]hygiene.Worker, 0, len(snapshots))
	for _, snapshot := range snapshots {
		workers = append(workers, hygiene.Worker{
			SessionKey: snapshot.SessionKey,
			Running:    snapshot.Running,
			Alive:      true,
			LastSeenAt: seenAt,
			QueueDepth: snapshot.QueueDepth,
		})
	}
	return workers
}

func (a *stateAdapter) RespondToApproval(id string, approved bool) error {
	return a.b.RespondToApproval(id, approved)
}

func (a *stateAdapter) SubmitTUIRun(ctx context.Context, req control.TUIRunRequest) <-chan agent.RunEvent {
	return a.b.SubmitTUIRun(ctx, req)
}

func (a *stateAdapter) AbortTUIRun(sessionKey string) {
	a.b.AbortTUIRun(sessionKey)
}

func (a *stateAdapter) LogTUIExchange(userText, assistantText string) {
	a.b.LogTUIExchange(userText, assistantText)
}

func (a *stateAdapter) GetStatusText(sessionID string) string {
	return a.b.GetStatusText(sessionID)
}

// dataProvider implements api.DataProvider by bridging storage and the runtime hub.
type dataProvider struct {
	store *storage.Store
	bot   *bot.Bot
}

func (d *dataProvider) ListJobs(status string, limit int) ([]storage.Job, error) {
	return d.store.ListJobsByStatus(status, limit)
}

func (d *dataProvider) GetJob(jobID string) (*storage.Job, error) {
	return d.store.GetJob(jobID)
}

func (d *dataProvider) GetJobEvents(jobID string, limit int) ([]storage.JobEvent, error) {
	return d.store.ListJobEvents(jobID, limit)
}

func (d *dataProvider) GetJobArtifacts(jobID string, limit int) ([]storage.JobArtifact, error) {
	return d.store.ListJobArtifacts(jobID, limit)
}

func (d *dataProvider) GetJobArtifact(artifactID int64) (*storage.JobArtifact, error) {
	return d.store.GetJobArtifact(artifactID)
}

func (d *dataProvider) CancelJob(jobID string) error {
	return d.store.UpdateJobCancelRequested(jobID, true)
}

func (d *dataProvider) WorkerSnapshots() []runtime.WorkerSnapshot {
	hub := d.bot.SubagentHub()
	if hub == nil {
		return nil
	}
	return hub.ListWorkers()
}

// New creates a new application instance
func New(cfg *config.Config, store *storage.Store) *App {
	return &App{
		config:        cfg,
		store:         store,
		bootstrapSeen: make(map[string]struct{}),
	}
}

// Start initializes and runs all components
func (a *App) Start(ctx context.Context) error {
	// Start config watcher if a config file path is known
	if a.config.ConfigPath != "" {
		watcher, err := config.NewConfigWatcher(a.config.ConfigPath, func(cfg *config.Config) {
			a.mu.Lock()
			a.config = cfg
			a.mu.Unlock()
			log.Printf("[config] Configuration reloaded from %s", cfg.ConfigPath)
		})
		if err != nil {
			log.Printf("[config] Failed to start config watcher: %v", err)
		} else {
			a.watcher = watcher
		}
	} else {
		log.Println("[config] No config file path set; config watcher disabled")
	}

	// Set log level from config
	logger.SetLevel(a.config.LogLevel)

	// Load personality from configured directory
	soulPath := a.config.GetSoulPath()
	loaderOptions := bootstrap.LoaderOptions{TrustWorkspaceScripts: a.config.TrustWorkspaceScripts()}
	log.Printf("🧠 Loading personality from %s...", soulPath)
	personality, err := agent.NewPersonalityWithOptions(soulPath, loaderOptions)
	if err != nil {
		log.Printf("⚠️ Failed to load personality: %v", err)
		// Continue - NewPersonality already handles missing files gracefully
		personality = &agent.Personality{}
	}
	a.personality = personality
	personality.SetScoreProvider(a.store)
	log.Printf("🦞 Personality loaded: %s %s", personality.GetName(), personality.GetEmoji())
	a.startBootstrapWatcher("default", personality)

	// Initialize agent registry
	var agentRegistry *agent.AgentRegistry
	if len(a.config.Agents) > 0 {
		log.Printf("🤖 Initializing agent registry with %d agents...", len(a.config.Agents))
		agentRegistry, err = agent.NewAgentRegistryWithOptions(a.config.Agents, a.config.AI.Model, soulPath, loaderOptions)
		if err != nil {
			return fmt.Errorf("failed to initialize agent registry: %w", err)
		}
		log.Printf("✅ Agent registry initialized with agents: %v", agentRegistry.List())
		for _, name := range agentRegistry.List() {
			profile := agentRegistry.Get(name)
			if profile == nil || profile.Personality == nil {
				continue
			}
			profile.Personality.SetScoreProvider(a.store)
			a.startBootstrapWatcher(name, profile.Personality)
		}
	} else {
		log.Println("🤖 No agents configured, using single default personality")
	}

	// Initialize memory system
	a.memory = agent.NewMemory(soulPath)
	a.memoryStatus = memory.NewStatusReporter(nil, memory.StatusOptions{
		Enabled:      a.config.Memory.Enabled,
		RootPath:     soulPath,
		BackendType:  appMemoryBackendName(a.config),
		WatcherState: memory.WatcherStateDisabled,
		ExtraPaths:   appMemoryExtraPathLabels(a.config),
		QMDStatus:    appMemoryQMDStatus(ctx, a.config),
	})

	aiAPIKey := strings.TrimSpace(a.config.AI.APIKey)
	providerName := strings.ToLower(strings.TrimSpace(a.config.AI.Provider))
	if aiAPIKey == "" && providerName == "anthropic" {
		if creds, err := ai.LoadAnthropicOAuthCredentials(""); err == nil && creds != nil {
			aiAPIKey = "oauth:" + creds.AccessToken
		}
	}

	activeAIModel := a.config.AI.Model
	var backendHealth ai.BackendHealth
	preflightDegraded := false
	var backendPreflight *ai.BackendPreflight

	// Initialize AI client if configured
	if aiAPIKey != "" || providerName == "droid" || providerName == "chatgpt" || providerName == "openai-codex" {
		log.Printf("🤖 Initializing AI client (%s)...", a.config.AI.Provider)
		primaryCfg := ai.ProviderConfig{
			StreamTimeouts: ai.StreamTimeouts{
				Header: time.Duration(a.config.AI.StreamHeaderTimeoutSeconds) * time.Second,
				Idle:   time.Duration(a.config.AI.StreamIdleTimeoutSeconds) * time.Second,
			},
			Name:               a.config.AI.Provider,
			APIKey:             aiAPIKey,
			Model:              a.config.AI.Model,
			BaseURL:            a.config.AI.BaseURL,
			ThinkLevel:         a.config.AI.DefaultThinking,
			ChatGPTAuthFile:    a.config.AI.ChatGPT.AuthFile,
			ChatGPTCodexHome:   a.config.AI.ChatGPT.CodexHome,
			ChatGPTCodexBinary: a.config.AI.ChatGPT.BinaryPath,
		}
		droidCfg := ai.DroidConfig{
			BinaryPath: a.config.AI.Droid.BinaryPath,
			AutoLevel:  a.config.AI.Droid.AutoLevel,
			WorkDir:    a.config.AI.Droid.WorkDir,
		}

		backendPreflight = ai.NewBackendPreflight(ai.BackendPreflightConfig{
			Provider:        primaryCfg,
			Droid:           droidCfg,
			FallbackModels:  a.config.AI.FallbackModels,
			FallbackEnabled: len(a.config.AI.FallbackModels) > 0,
		})
		// Preflight is a health probe, not a config check: a provider blip at
		// boot used to leave the service dead until someone noticed (audit
		// 2026-08-11..21). Retry, and if fallbacks are configured start anyway
		// — a degraded bot beats no bot, and the resolver re-checks per run.
		for attempt := 1; attempt <= 3; attempt++ {
			preflightCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			backendHealth, err = backendPreflight.Check(preflightCtx, primaryCfg.Model, "default", a.config.AI.DefaultThinking)
			cancel()
			if err == nil {
				break
			}
			if attempt < 3 {
				log.Printf("[startup] backend preflight failed (attempt %d/3): %v — retrying", attempt, err)
				time.Sleep(time.Duration(attempt*2) * time.Second)
			}
		}
		if err != nil {
			log.Printf("⚠️ [startup] %s", describeDegradedStart(err, a.config.AI.FallbackModels))
			err = nil
			preflightDegraded = true
		}
		if !preflightDegraded {
			log.Printf("✅ Backend preflight passed (%s health=%s fallback=%s)", backendHealth.Identity.String(), backendHealth.Status, backendHealth.Fallback.Action)
		}
		if backendHealth.Identity.Model != "" {
			activeAIModel = backendHealth.Identity.Model
			primaryCfg.Model = activeAIModel
		}

		fallbackModels := remainingFallbackModels(activeAIModel, a.config.AI.Model, a.config.AI.FallbackModels)
		if len(fallbackModels) > 0 {
			log.Printf("🔄 Failover enabled: %d fallback model(s) configured", len(fallbackModels))
			aiClient, err := ai.NewClientWithFailover(primaryCfg, fallbackModels)
			if err != nil {
				return fmt.Errorf("failed to initialize AI client with failover: %w", err)
			}
			a.ai = ai.TrackClient(aiClient, ai.BackendIdentity{
				Provider: providerName,
				Backend:  providerName,
				Model:    activeAIModel,
				Tier:     "default",
				Effort:   a.config.AI.DefaultThinking,
				BaseURL:  primaryCfg.BaseURL,
			}, backendPreflight.RecordRuntimeOutcome)
		} else {
			aiClient, err := ai.NewClientWithDroid(primaryCfg, droidCfg)
			if err != nil {
				return fmt.Errorf("failed to initialize AI client: %w", err)
			}
			a.ai = ai.TrackClient(aiClient, ai.BackendIdentity{
				Provider: providerName,
				Backend:  providerName,
				Model:    activeAIModel,
				Tier:     "default",
				Effort:   a.config.AI.DefaultThinking,
				BaseURL:  primaryCfg.BaseURL,
			}, backendPreflight.RecordRuntimeOutcome)
		}
		log.Printf("✅ AI client ready (model: %s)", activeAIModel)
	}

	// Initialize durable job service for background work
	jobService := runtime.NewJobService(a.store)
	jobService.SetArtifactRoots(a.config.Artifacts.Roots)

	// Initialize self-evolution engine if enabled.
	var evoEngine *evolution.Engine
	if a.config.Evolution.Enabled {
		evoCfg := a.config.Evolution
		evoEngine = evolution.NewConfigured(a.config, a.store)
		if a.ai != nil && providerName != "droid" {
			evoEngine.SetMiningClient(a.ai)
		}
		jobService.SetTaskObserver(evoEngine)
		log.Printf("🧬 Self-evolution loop enabled (tasks_per_cycle=%d proposal_width=%d gate_attempts=%d)",
			evoCfg.TasksPerCycle, evoCfg.ProposalWidth, evoCfg.GateAttempts)
	}

	go sweepToolTraces(ctx, a.store, a.config.Evolution.TraceRetentionDays)

	// Initialize cron scheduler
	a.scheduler = cron.NewScheduler(a.store, func(ctx context.Context, job storage.CronJob, budget *delegation.Job) error {
		log.Printf("📅 Executing cron job #%d: %s", job.ID, job.Task)
		if a.bot == nil {
			return fmt.Errorf("bot not initialized")
		}
		return a.bot.RunCronTask(ctx, job.ChatID, job.Task, budget)
	})
	// Scheduled exec rows and role runs may run host commands only for the
	// operator's chat, like interactive turns. Wired before Start so an
	// operator's job due at startup is not refused.
	adminID := a.config.Auth.AdminID
	a.scheduler.SetExecAllowedForChat(func(chatID int64) bool {
		return bot.ScheduledOperatorChat(adminID, chatID)
	})
	a.scheduler.SetNotifier(func(chatID int64, message string) {
		if a.bot != nil {
			a.bot.SendMessage(chatID, message) //nolint:errcheck
		}
	})
	a.scheduler.SetJobService(jobService)
	a.scheduler.SetReportDeliverer(func(chatID int64, report cron.JobReport) {
		if a.bot != nil {
			a.bot.SendMessage(chatID, report.FormatTelegram()) //nolint:errcheck
		}
	})

	// Start cron scheduler
	if err := a.scheduler.Start(ctx); err != nil {
		log.Printf("⚠️ Failed to start cron scheduler: %v", err)
	} else {
		log.Println("📅 Cron scheduler started")
	}

	// Auto-register role cron jobs from roles_path (if configured).
	if a.config.RolesPath != "" {
		manifests, loadErrs := role.LoadDirLenient(a.config.RolesPath)
		for _, e := range loadErrs {
			log.Printf("⚠️ [roles] skipping invalid manifest: %v", e)
		}
		if len(manifests) > 0 {
			if err := a.scheduler.RegisterRoleJobs(manifests, a.config.Auth.AdminID); err != nil {
				log.Printf("⚠️ [roles] failed to register role jobs: %v", err)
			} else {
				log.Printf("🎭 Loaded %d role(s) from %s", len(manifests), a.config.RolesPath)
			}
		}
	}

	// Initialize semantic memory manager if enabled
	if a.config.Memory.Enabled {
		a.memoryStatus.SetWatcherState(memory.WatcherStateStarting)
		apiKey, keyErr := memory.ResolveEmbeddingAPIKey(a.config.Memory.EmbeddingsBaseURL, a.config.Memory.EmbeddingsAPIKey, a.config.AI.APIKey)
		if keyErr != nil {
			// Lexical-only beats leaking the chat pool key to a third-party host.
			log.Printf("⚠️ [memory] embeddings disabled: %v", keyErr)
			a.memoryStatus.SetLastError("embeddings disabled", keyErr)
		}
		var embClient *memory.EmbeddingClient
		if keyErr == nil && memory.EmbeddingProviderConfigured(a.config.Memory.EmbeddingsBaseURL, apiKey) {
			embClient = memory.NewEmbeddingClient(
				a.config.Memory.EmbeddingsBaseURL,
				apiKey,
				a.config.Memory.EmbeddingsModel,
			)
		}
		// Wrap the concrete client into interfaces only when it is non-nil:
		// a nil *EmbeddingClient stored in a non-nil interface value defeats
		// every downstream `embedder == nil` guard (typed-nil trap) and
		// crashes the indexer on the first changed chunk.
		var queryEmbedder memory.EmbeddingQueryClient
		var batchEmbedder memory.EmbeddingBatchClient
		if embClient != nil {
			queryEmbedder = embClient
			batchEmbedder = embClient
		}
		memStore, err := memory.NewMemoryStore(a.store.DB())
		if err != nil {
			log.Printf("⚠️ Failed to initialize memory store: %v", err)
			a.memoryStatus.SetWatcherState(memory.WatcherStateError)
			a.memoryStatus.SetLastError("memory store initialization failed", err)
		} else {
			a.memoryStatus.SetStore(memStore)
			var options []memory.MemoryManagerOption
			builtinBackend := memory.NewBuiltinBackend(queryEmbedder, memStore)

			if a.config.Memory.MetadataExtraction {
				metadataModel := strings.TrimSpace(a.config.Memory.MetadataModel)
				if metadataModel == "" {
					metadataModel = "haiku"
				}
				if fullModel, ok := a.config.ModelAliases[metadataModel]; ok {
					metadataModel = fullModel
				} else if fullModel, ok := config.DefaultModelAliases[metadataModel]; ok {
					metadataModel = fullModel
				}

				metadataClient, err := ai.NewClient(ai.ProviderConfig{
					Name:               a.config.AI.Provider,
					APIKey:             aiAPIKey,
					BaseURL:            a.config.AI.BaseURL,
					Model:              metadataModel,
					ChatGPTAuthFile:    a.config.AI.ChatGPT.AuthFile,
					ChatGPTCodexHome:   a.config.AI.ChatGPT.CodexHome,
					ChatGPTCodexBinary: a.config.AI.ChatGPT.BinaryPath,
				})
				if err != nil {
					log.Printf("⚠️ Failed to initialize memory metadata extractor: %v", err)
				} else {
					options = append(options, memory.WithMetadataExtractor(memory.NewLLMMetadataExtractor(metadataClient)))
					log.Printf("🧠 Memory metadata extraction enabled (model: %s)", metadataModel)
				}
			}

			backendName := strings.ToLower(strings.TrimSpace(a.config.Memory.Backend))
			if backendName == "qmd" || backendName == "auto" {
				qmdBackend := memory.NewQMDBackend(appQMDConfig(a.config.Memory.QMD))
				cooldown := parseDurationOrDefault(a.config.Memory.QMD.FallbackCooldown, time.Minute)
				fallbackBackend := memory.NewFallbackBackend(qmdBackend, builtinBackend, cooldown)
				options = append(options, memory.WithBackend(fallbackBackend))
				a.memoryStatus.SetQMDStatusFunc(func(ctx context.Context) string {
					return appMemoryQMDRuntimeStatus(ctx, a.config, qmdBackend, fallbackBackend)
				})
				log.Printf("🧠 QMD memory backend configured (mode=%s, fallback=builtin)", a.config.Memory.QMD.SearchMode)
			}

			a.memoryManager = memory.NewMemoryManager(queryEmbedder, memStore, options...)
			if embClient == nil {
				log.Println("🧠 Memory initialized (lexical search only; embeddings not configured)")
			} else {
				log.Println("🧠 Hybrid memory initialized")
			}
			a.startMemoryIndexer(ctx, soulPath, memStore, batchEmbedder, a.memoryStatus)
		}
	}

	a.startMemoryMCP(ctx)

	// Initialize bot
	aiCfg := bot.AIConfig{
		StreamTimeouts: ai.StreamTimeouts{
			Header: time.Duration(a.config.AI.StreamHeaderTimeoutSeconds) * time.Second,
			Idle:   time.Duration(a.config.AI.StreamIdleTimeoutSeconds) * time.Second,
		},
		TurnTimeout:        time.Duration(a.config.Runtime.TurnTimeoutSeconds) * time.Second,
		Provider:           a.config.AI.Provider,
		Model:              activeAIModel,
		ModelTier:          "default",
		APIKey:             aiAPIKey,
		BaseURL:            a.config.AI.BaseURL,
		ChatGPTAuthFile:    a.config.AI.ChatGPT.AuthFile,
		ChatGPTCodexHome:   a.config.AI.ChatGPT.CodexHome,
		ChatGPTCodexBinary: a.config.AI.ChatGPT.BinaryPath,
		FallbackModels:     a.config.AI.FallbackModels,
		ModelAliases:       a.config.ModelAliases,
		DefaultThinking:    a.config.AI.DefaultThinking,
		BackendHealth:      backendHealth,
		BackendHealthSnapshot: func() ai.BackendHealth {
			if backendPreflight == nil {
				return ai.BackendHealth{}
			}
			return backendPreflight.Snapshot()
		},
		BackendOutcomeReporter: func(outcome ai.BackendRuntimeOutcome) {
			if backendPreflight != nil {
				backendPreflight.RecordRuntimeOutcome(outcome)
			}
		},
		Routing:             a.config.AI.Routing,
		MemoryMode:          config.NormalizeMemoryMode(a.config.Memory.Mode),
		ImageGen:            a.config.ImageGen,
		InteractionModel:    a.config.AI.InteractionModel,
		InteractionThinking: a.config.AI.InteractionThinking,
	}
	if backendPreflight != nil {
		aiCfg.BackendPreflight = backendPreflight.Check
	}
	memoryExtras, err := a.normalizedExtraPaths()
	if err != nil {
		log.Printf("⚠️ [memory] extra paths config error: %v", err)
		memoryExtras = nil
	}
	b, err := bot.New(a.config.Telegram.Token, a.store, jobService, a.ai, aiCfg, a.personality, agentRegistry, a.config.Auth, a.config.Security, a.config.Groups, a.config.TTS, a.config.Browser, a.config.Obsidian, a.config.STT, a.config.VideoSummary, a.config.YouTubeKaraoke, a.scheduler, a.memoryManager, memoryExtras, a.config.Memory.Sessions.Enabled, a.memoryStatus, a.config.Contacts)
	if err != nil {
		return fmt.Errorf("failed to create bot: %w", err)
	}
	if err := b.SetTessera(a.config.Tessera); err != nil {
		return fmt.Errorf("configure Tessera connector: %w", err)
	}
	a.bot = b
	a.bot.SetArtifactRoots(a.config.Artifacts.Roots)
	a.setupGmailTriage(b)
	b.SetVoiceCall(a.config.VoiceCall)
	a.setupT3Pager(ctx, b)
	// Installing or removing a skill changes the Telegram command menu.
	a.addBootstrapHook(b.RefreshCommands)

	// Wire cost-tier resolution (runtime.cost_tiers / runtime.roles) for
	// delegated jobs. An invalid section disables tiers instead of blocking
	// startup; an absent section yields a nil selector (feature off).
	workerSelector, err := rolejob.SelectorFromConfig(a.config.Runtime)
	if err != nil {
		log.Printf("⚠️ [tiers] runtime.cost_tiers config invalid, cost tiers disabled: %v", err)
	} else if workerSelector != nil {
		a.bot.SetWorkerSelector(workerSelector)
		log.Printf("💰 Cost tiers configured (roles: %d)", len(workerSelector.RegisteredRoles()))
	}
	// Deep-think needs the tier selector above to resolve its targets.
	a.bot.SetDeepThink(a.config.AI.DeepThink)

	// Wire the bot's agent runtime into the cron scheduler so scheduled role
	// tasks reuse the same durable role runner as manual /role_run invocations.
	if a.scheduler != nil {
		a.scheduler.SetRoleAgentSubmitter(a.bot.RoleAgentSubmitter())
		a.scheduler.SetArtifactRoots(a.config.Artifacts.Roots)
		a.scheduler.SetWorkerSelector(workerSelector)
	}

	// Wire Active Memory pre-reply recall (DM-only, opt-in).
	activeCfg := agent.ActiveMemoryConfig{
		Enabled:      a.config.Memory.Active.Enabled,
		Timeout:      time.Duration(a.config.Memory.Active.TimeoutMS) * time.Millisecond,
		MaxSnippets:  a.config.Memory.Active.MaxSnippets,
		MaxChars:     a.config.Memory.Active.MaxChars,
		HistoryTurns: a.config.Memory.Active.HistoryTurns,
	}
	b.ConfigureActiveMemory(a.memoryManager, activeCfg)
	if activeCfg.Enabled {
		if a.memoryManager == nil {
			log.Printf("⚠️  Active Memory enabled in config but memory backend is unavailable — pre-reply recall will report no_backend")
		} else {
			log.Printf("🧠 Active Memory pre-reply recall enabled (timeout=%dms max_snippets=%d max_chars=%d)",
				a.config.Memory.Active.TimeoutMS, a.config.Memory.Active.MaxSnippets, a.config.Memory.Active.MaxChars)
		}
	}

	if evoEngine != nil {
		b.RegisterEvolutionApprovals(evoEngine)
		b.SetTaskObserver(evoEngine)
	}

	// Initialize approval system
	log.Println("🔒 Setting up command approval system...")
	b.InitializeApprovalSystem()
	b.RegisterApprovalHandlers()

	// Initialize and start API server if enabled
	if a.config.API.Enabled {
		if a.config.API.APIKey == "" {
			return fmt.Errorf("API enabled but api_key not configured")
		}
		log.Printf("🌐 Initializing API server on port %d...", a.config.API.Port)
		a.apiServer = api.NewAPIServer(a.config.API, a.bot)
		a.apiServer.SetDataProvider(&dataProvider{store: a.store, bot: a.bot})
		a.apiServer.SetHygieneProvider(&stateAdapter{b: a.bot, cfg: a.config})
		a.apiServer.SetArtifactRoots(a.config.Artifacts.Roots)

		// Start API server in goroutine
		go func() {
			if err := a.apiServer.Start(ctx); err != nil {
				log.Printf("API server error: %v", err)
			}
		}()
	}

	a.startControlServer(ctx)

	// Wire up roles path so Telegram commands can load role manifests.
	if a.config.RolesPath != "" {
		a.bot.SetRolesPath(a.config.RolesPath)
	}

	// Start bot (this blocks until context is cancelled)
	// Everything is wired and the bot is about to poll: this config
	// demonstrably boots, so keep it as the fallback for the next start.
	// Never re-snapshot when we booted FROM the fallback — that would freeze
	// a stale config as "good" and hide the broken one (internal/config/lastgood.go).
	if !config.BootedFromLastGood() {
		config.SaveLastGood(a.config.ConfigPath)
	}

	return a.bot.Start(ctx)
}

func (a *App) startControlServer(ctx context.Context) {
	cfg := a.config.Control
	if !cfg.Enabled {
		return
	}
	token, err := control.ResolveToken(cfg.Token, a.config.ConfigPath, true)
	if err != nil {
		log.Printf("[control] server skipped: control token: %v", err)
		return
	}
	adapter := &stateAdapter{b: a.bot, cfg: a.config}
	a.controlServer = control.New(control.Config{
		Enabled: cfg.Enabled, Port: cfg.Port, WebUIPort: cfg.WebUIPort, Token: token,
	}, adapter)
	a.controlServer.SetStore(a.store)
	a.controlServer.SetArtifactRoots(a.config.Artifacts.Roots)
	a.bot.SetControlHub(a.controlServer.Hub())
	go func() {
		if err := a.controlServer.Start(ctx); err != nil {
			log.Printf("[control] server error: %v", err)
		}
	}()
	log.Printf("🔌 Starting control server on port %d", cfg.Port)
}

func (a *App) startMemoryMCP(ctx context.Context) {
	cfg := a.config.Memory.MCP
	if !cfg.Enabled {
		return
	}
	if cfg.Token == "" {
		log.Printf("[memory-mcp] server skipped: memory.mcp.token is required")
		return
	}
	a.memoryMCP = memorymcp.New(memorymcp.Config{
		Enabled:     cfg.Enabled,
		Token:       cfg.Token,
		Host:        cfg.Host,
		Port:        cfg.Port,
		Endpoint:    cfg.Endpoint,
		AllowWrites: cfg.AllowWrites,
	}, a.memoryManager, a.memory)
	go func() {
		if err := a.memoryMCP.Start(ctx); err != nil {
			log.Printf("[memory-mcp] server error: %v", err)
		}
	}()
}

// GetScheduler returns the cron scheduler for tool registration
func (a *App) GetScheduler() *cron.Scheduler {
	return a.scheduler
}

// Stop gracefully shuts down all components
func (a *App) Stop() error {
	if a.watcher != nil {
		a.watcher.Stop()
	}
	if a.memoryWatcher != nil {
		a.memoryWatcher.Stop()
	}
	for _, watcher := range a.bootstraps {
		watcher.Stop()
	}
	if a.scheduler != nil {
		a.scheduler.Stop()
	}
	if a.apiServer != nil {
		ctx := context.Background()
		if err := a.apiServer.Stop(ctx); err != nil {
			log.Printf("Error stopping API server: %v", err)
		}
	}
	if a.memoryMCP != nil {
		ctx := context.Background()
		if err := a.memoryMCP.Stop(ctx); err != nil {
			log.Printf("Error stopping memory MCP server: %v", err)
		}
	}
	return nil
}

func (a *App) startBootstrapWatcher(name string, personality *agent.Personality) {
	if personality == nil || personality.BasePath == "" {
		return
	}

	if _, exists := a.bootstrapSeen[personality.BasePath]; exists {
		return
	}

	watcher, err := bootstrap.NewWatcher(personality.BasePath, func() {
		if err := personality.Reload(); err != nil {
			log.Printf("[bootstrap] failed to reload %s bootstrap from %s: %v", name, personality.BasePath, err)
			return
		}
		log.Printf("system prompt reloaded (%s from %s)", name, personality.BasePath)
		a.runBootstrapHooks()
	})
	if err != nil {
		log.Printf("[bootstrap] failed to start watcher for %s bootstrap at %s: %v", name, personality.BasePath, err)
		return
	}

	a.bootstraps = append(a.bootstraps, watcher)
	a.bootstrapSeen[personality.BasePath] = struct{}{}
}

// addBootstrapHook registers fn to run after every bootstrap reload.
func (a *App) addBootstrapHook(fn func()) {
	if fn == nil {
		return
	}
	a.bootstrapHooksMu.Lock()
	a.bootstrapHooks = append(a.bootstrapHooks, fn)
	a.bootstrapHooksMu.Unlock()
}

func (a *App) runBootstrapHooks() {
	a.bootstrapHooksMu.Lock()
	hooks := append([]func(){}, a.bootstrapHooks...)
	a.bootstrapHooksMu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

func appQMDConfig(cfg config.MemoryQMDConfig) memory.QMDConfig {
	return memory.QMDConfig{
		BinaryPath: cfg.BinaryPath,
		Index:      cfg.Index,
		IndexPath:  cfg.IndexPath,
		SearchMode: cfg.SearchMode,
		Timeout:    parseDurationOrDefault(cfg.Timeout, memory.DefaultQMDTimeout),
		Collections: memory.QMDCollections{
			Workspace:          cfg.Collections.Workspace,
			DailyNotes:         cfg.Collections.DailyNotes,
			SessionTranscripts: cfg.Collections.SessionTranscripts,
			ExtraPaths:         cfg.Collections.ExtraPaths,
		},
	}
}

func appMemoryBackendName(cfg *config.Config) string {
	if cfg == nil {
		return "builtin"
	}
	name := strings.ToLower(strings.TrimSpace(cfg.Memory.Backend))
	if name == "" {
		return "builtin"
	}
	return name
}

func appMemoryQMDStatus(ctx context.Context, cfg *config.Config) string {
	return appMemoryQMDRuntimeStatus(ctx, cfg, nil, nil)
}

func appMemoryQMDRuntimeStatus(ctx context.Context, cfg *config.Config, qmdBackend *memory.QMDBackend, fallbackBackend *memory.FallbackBackend) string {
	backend := appMemoryBackendName(cfg)
	if cfg == nil || !cfg.Memory.Enabled {
		return "skipped (memory.enabled=false)"
	}
	if backend == "qmd" || backend == "auto" {
		if qmdBackend == nil {
			qmdBackend = memory.NewQMDBackend(appQMDConfig(cfg.Memory.QMD))
		}
		runtimeReason := ""
		if fallbackBackend != nil {
			runtimeReason = fallbackBackend.FallbackReason()
		}
		return qmdBackend.Diagnostics(ctx).RuntimeStatus(runtimeReason)
	}
	return fmt.Sprintf("skipped (memory.backend=%s)", backend)
}

func appMemoryExtraPathLabels(cfg *config.Config) []string {
	if cfg == nil || len(cfg.Memory.ExtraPaths) == 0 {
		return nil
	}
	labels := make([]string, 0, len(cfg.Memory.ExtraPaths))
	for _, extra := range cfg.Memory.ExtraPaths {
		name := strings.TrimSpace(extra.Name)
		path := strings.TrimSpace(extra.Path)
		switch {
		case name != "" && path != "":
			labels = append(labels, fmt.Sprintf("%s=%s", name, path))
		case name != "":
			labels = append(labels, name)
		case path != "":
			labels = append(labels, path)
		}
	}
	return labels
}

func parseDurationOrDefault(value string, fallback time.Duration) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return fallback
	}
	return duration
}

func remainingFallbackModels(activeModel, configuredPrimary string, configuredFallbacks []string) []string {
	activeModel = strings.TrimSpace(activeModel)
	configuredPrimary = strings.TrimSpace(configuredPrimary)
	order := make([]string, 0, 1+len(configuredFallbacks))
	if configuredPrimary != "" {
		order = append(order, configuredPrimary)
	}
	for _, model := range configuredFallbacks {
		model = strings.TrimSpace(model)
		if model != "" {
			order = append(order, model)
		}
	}

	remaining := []string{}
	seenActive := activeModel == ""
	seen := map[string]struct{}{}
	for _, model := range order {
		if _, ok := seen[model]; ok {
			continue
		}
		seen[model] = struct{}{}
		if !seenActive {
			seenActive = model == activeModel
			continue
		}
		if model != activeModel {
			remaining = append(remaining, model)
		}
	}
	return remaining
}

func (a *App) startMemoryIndexer(ctx context.Context, rootPath string, store *memory.MemoryStore, embedder memory.EmbeddingBatchClient, reporter *memory.StatusReporter) {
	if strings.TrimSpace(rootPath) == "" || store == nil {
		return
	}

	indexer := memory.NewIndexer(rootPath, store, embedder, memory.WithIndexerRateLimitRetry(),
		memory.WithIndexerPauseObserver(reporter.SetEmbeddingsPause))

	extras, extraErr := a.normalizedExtraPaths()
	if extraErr != nil {
		log.Printf("⚠️ [memory] extra paths config error: %v", extraErr)
		reporter.SetLastError("extra paths config error", extraErr)
	}

	// Run the startup pass in the background so indexing or a provider
	// cooldown cannot delay Telegram registration.
	go a.runInitialMemoryIndex(ctx, rootPath, extras, indexer, reporter)

	watcher, err := memory.NewWatcher(rootPath)
	if err != nil {
		log.Printf("⚠️ [memory] failed to start memory watcher: %v", err)
		reporter.SetWatcherState(memory.WatcherStateError)
		reporter.SetLastError("memory watcher failed", err)
	} else {
		a.memoryWatcher = watcher
		reporter.SetWatcherState(memory.WatcherStateActive)
		go a.runMemoryWatcher(ctx, rootPath, watcher, indexer, reporter)
		log.Printf("🧠 [memory] watcher active for %s", rootPath)
	}

	for _, extra := range extras {
		extraWatcher, err := memory.NewWatcher(extra.Path)
		if err != nil {
			log.Printf("⚠️ [memory] extra path %q watcher unavailable (%v) — index won't auto-refresh", extra.Name, err)
			reporter.SetLastError(fmt.Sprintf("extra path %q watcher unavailable", extra.Name), err)
			continue
		}
		if reporter.WatcherState() != memory.WatcherStateError {
			reporter.SetWatcherState(memory.WatcherStateActive)
		}
		go a.runExtraPathWatcher(ctx, extra, extraWatcher, indexer, reporter)
		log.Printf("🧠 [memory] watcher active for extra path %q (%s)", extra.Name, extra.Path)
	}
}

// runInitialMemoryIndex performs the startup managed + extra-path passes with
// the same logging the synchronous version had. A cancelled context (shutdown)
// ends the pass quietly.
func (a *App) runInitialMemoryIndex(ctx context.Context, rootPath string, extras []memory.ExtraPath, indexer *memory.Indexer, reporter *memory.StatusReporter) {
	// Make every source searchable by text before the first embedding request:
	// the passes below can wait for the provider for hours.
	sources, err := memory.ManagedSources(rootPath)
	if err != nil {
		log.Printf("⚠️ [memory] list managed sources: %v", err)
	}
	roots := []memory.SourceRoot{memory.ManagedRoot(rootPath)}
	for _, extra := range extras {
		roots = append(roots, extra.Root())
		// IndexExtraPaths reports unavailable paths below.
		if extraSources, err := memory.ExtraPathSources(extra); err == nil {
			sources = append(sources, extraSources...)
		}
	}
	if err := indexer.StoreSourcesText(ctx, sources); err != nil && ctx.Err() == nil {
		log.Printf("⚠️ [memory] text index: %v", err)
	}
	for _, root := range roots {
		removed, err := indexer.RemoveDeletedSources(ctx, root)
		logRemovedSources(ctx, root.Path, removed, err)
	}

	stats, err := memory.IndexManagedSources(ctx, rootPath, indexer)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		log.Printf("⚠️ [memory] initial index failed: %v", err)
		reporter.SetLastError("initial index failed", err)
	} else {
		reporter.ClearLastError()
		log.Printf("🧠 [memory] indexed %d managed source file(s)", stats.FilesIndexed)
	}

	if len(extras) == 0 {
		return
	}
	extraStats, errs := memory.IndexExtraPaths(ctx, extras, indexer)
	if ctx.Err() != nil {
		return
	}
	log.Printf("🧠 [memory] indexed %d extra source file(s) across %d collection(s)", extraStats.FilesIndexed, len(extras))
	for _, e := range errs {
		log.Printf("⚠️ [memory] extra path indexing: %v", e)
		reporter.SetLastError("extra path indexing failed", e)
	}
}

func logRemovedSources(ctx context.Context, path string, removed int, err error) {
	if removed > 0 {
		log.Printf("🧠 [memory] removed %d deleted source file(s) of %s", removed, path)
	}
	if err != nil && ctx.Err() == nil {
		log.Printf("⚠️ [memory] remove deleted sources of %s: %v", path, err)
	}
}

func (a *App) runMemoryWatcher(ctx context.Context, rootPath string, watcher *memory.Watcher, indexer *memory.Indexer, reporter *memory.StatusReporter) {
	runIndexWatcher(ctx, watcher, "memory watcher error", indexer, reporter, memory.ManagedRoot(rootPath), func(path string) (string, bool) {
		return memory.ManagedRelativePath(rootPath, path)
	})
}

func (a *App) runExtraPathWatcher(ctx context.Context, extra memory.ExtraPath, watcher *memory.Watcher, indexer *memory.Indexer, reporter *memory.StatusReporter) {
	runIndexWatcher(ctx, watcher, extraWatcherError(extra.Name), indexer, reporter, extra.Root(), func(path string) (string, bool) {
		rel, ok := memory.ExtraPathRelative(extra, path)
		if !ok {
			return "", false
		}
		return memory.SourceLabelForExtra(extra.Name, rel), true
	})
}

// Keep draining watcher events during long provider cooldowns. The worker
// reads files from disk, so a single pending entry per path covers repeated
// writes, renames and deletions while it is waiting.
func runIndexWatcher(ctx context.Context, watcher *memory.Watcher, watcherError string, indexer *memory.Indexer, reporter *memory.StatusReporter, root memory.SourceRoot, sourceLabel func(string) (string, bool)) {
	defer watcher.Stop()
	work := make(chan memory.ManagedSource)
	defer close(work)
	go func() {
		for source := range work {
			if root.Unreachable(source) {
				continue
			}
			reindexError := "reindex failed for " + source.RelativePath
			err := indexer.IndexFile(ctx, source.Path, source.RelativePath)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				log.Printf("⚠️ [memory] %s: %v", reindexError, err)
				reporter.SetLastError(reindexError, err)
				continue
			}
			if reporter.ClearLastErrorIfPrefix(watcherError, reindexError) || reporter.WatcherState() != memory.WatcherStateError {
				reporter.SetWatcherState(memory.WatcherStateActive)
				reporter.ClearLastError()
			}
			log.Printf("🧠 [memory] reindexed %s", source.RelativePath)
		}
	}()

	pending := make(map[string]string)
	var paths []string
	for {
		var next memory.ManagedSource
		var ready chan<- memory.ManagedSource
		if len(paths) > 0 {
			next = memory.ManagedSource{Path: paths[0], RelativePath: pending[paths[0]]}
			ready = work
		}

		select {
		case <-ctx.Done():
			return
		case err, ok := <-watcher.Errors():
			if !ok {
				return
			}
			log.Printf("⚠️ [memory] %s: %v", watcherError, err)
			reporter.SetWatcherState(memory.WatcherStateError)
			reporter.SetLastError(watcherError, err)
		case event, ok := <-watcher.Events():
			if !ok {
				return
			}
			if event.Dir {
				removed, err := indexer.RemoveDeletedDirectory(ctx, root, event.Path)
				logRemovedSources(ctx, event.Path, removed, err)
				continue
			}
			if label, ok := sourceLabel(event.Path); ok && !root.Unreachable(memory.ManagedSource{Path: event.Path, RelativePath: label}) {
				// The worker may be waiting for the provider; text search should not.
				if err := indexer.StoreText(ctx, event.Path, label); err != nil && ctx.Err() == nil {
					log.Printf("⚠️ [memory] text index of %s: %v", label, err)
				}
				if _, queued := pending[event.Path]; !queued {
					paths = append(paths, event.Path)
				}
				pending[event.Path] = label
			}
		case ready <- next:
			delete(pending, next.Path)
			paths[0] = ""
			paths = paths[1:]
		}
	}
}

func extraWatcherError(name string) string {
	return fmt.Sprintf("extra path %q watcher error", name)
}

func (a *App) normalizedExtraPaths() ([]memory.ExtraPath, error) {
	return ExtraPathsFromConfig(a.config)
}

// ExtraPathsFromConfig converts memory.extra_paths config entries into
// normalized ExtraPath values. It is the single translation used by the
// daemon and by `ok-gobot memory index`, so both index the same collections.
// An empty config returns no entries and no error.
func ExtraPathsFromConfig(cfg *config.Config) ([]memory.ExtraPath, error) {
	if cfg == nil || len(cfg.Memory.ExtraPaths) == 0 {
		return nil, nil
	}
	raw := make([]memory.RawExtraPath, 0, len(cfg.Memory.ExtraPaths))
	for _, e := range cfg.Memory.ExtraPaths {
		raw = append(raw, memory.RawExtraPath{
			Name:     e.Name,
			Path:     e.Path,
			Patterns: e.Patterns,
			ReadOnly: e.ReadOnly,
			Scope:    e.Scope,
		})
	}
	return memory.NormalizeExtraPaths(raw)
}

func sweepToolTraces(ctx context.Context, store *storage.Store, days int) {
	if days <= 0 {
		days = 30
	}
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		if err := store.PruneToolInvocations(time.Now().UTC().AddDate(0, 0, -days)); err != nil {
			log.Printf("[traces] prune: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
