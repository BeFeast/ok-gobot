// Package evolution records task observations and runs periodic weakness mining
// and proposal cycles. Approved snapshots are handled separately.
package evolution

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/config"
	"ok-gobot/internal/evidence"
	"ok-gobot/internal/evolution/proposer"
	"ok-gobot/internal/storage"
)

const (
	defaultTasksPerCycle  = 50
	defaultPassThreshold  = 0.8
	defaultMaxDiffPercent = 0.2
	minCycleInterval      = 24 * time.Hour
	rollbackFailThreshold = 3
)

// MetricsStore is the subset of storage.Store used by the engine.
type MetricsStore interface {
	GateState
	AddEvidenceEvent(evidence.Event) error
	CreateProposal(string, float64, bool) (int64, error)
	PendingProposal() (*storage.Proposal, error)
	DecideProposal(int64, string, time.Time) error
	RecordTaskMetric(m storage.EvolutionMetric) error
	CommitEvolution(storage.EvolutionChange, func(storage.EvolutionFlags) error, func() error) error
	EvolutionManifestHash(int) (string, error)
	GetLatestEvolutionVersion() (*storage.EvolutionVersion, error)
	ListEvolutionVersions(limit int) ([]storage.EvolutionVersion, error)
	GetEvolutionVersion(version int) (*storage.EvolutionVersion, error)
	GetLastEvolutionTime() (time.Time, error)
	CountTaskMetricsSince(since time.Time) (int, error)
	ClaimAutomaticProposalCycle(time.Time, time.Duration, int) (bool, error)
}

// Config holds evolution engine configuration.
type Config struct {
	Enabled              bool
	TasksPerCycle        int
	PassThreshold        float64
	MaxDiffPercent       float64
	ApprovalTimeoutHours int
	Proposal             proposer.Request
	EvolutionDir         string
	SoulPath             string
}

// Engine drives the self-evolution loop.
type Engine struct {
	mu                sync.Mutex
	cfg               Config
	store             MetricsStore
	cycle             sync.Mutex
	notify            func(ApprovalCard) error
	miningClient      MiningClient
	writeSnapshotFile func(string, []byte, os.FileMode) error

	// productionFailures tracks post-promotion failures for the current version.
	productionFailures int
	currentVersion     int
}

// New creates a new Engine with the given config and store.
func New(cfg Config, store MetricsStore) *Engine {
	if cfg.TasksPerCycle <= 0 {
		cfg.TasksPerCycle = defaultTasksPerCycle
	}
	if cfg.PassThreshold <= 0 {
		cfg.PassThreshold = defaultPassThreshold
	}
	if cfg.MaxDiffPercent <= 0 {
		cfg.MaxDiffPercent = defaultMaxDiffPercent
	}
	if cfg.ApprovalTimeoutHours <= 0 {
		cfg.ApprovalTimeoutHours = 24
	}
	e := &Engine{cfg: cfg, store: store, writeSnapshotFile: os.WriteFile}
	if store != nil {
		if v, err := store.GetLatestEvolutionVersion(); err == nil && v != nil {
			e.currentVersion = v.Version
		}
	}
	return e
}

func (e *Engine) SetApprovalSender(send func(ApprovalCard) error) {
	e.cycle.Lock()
	defer e.cycle.Unlock()
	e.notify = send
}

// SetMiningClient optionally enables one refinement completion per mining run.
func (e *Engine) SetMiningClient(client MiningClient) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.miningClient = client
}

// ObserveTask records a single task metric and, if conditions are met, triggers
// a background evolution cycle. It is safe to call from multiple goroutines.
func (e *Engine) ObserveTask(taskID, sessionKey string, success bool, tokens int, durationMS int64, retries int, toolCalls []string) {
	if !e.cfg.Enabled {
		return
	}

	m := storage.EvolutionMetric{
		TaskID:     taskID,
		SessionKey: sessionKey,
		Success:    success,
		Tokens:     tokens,
		DurationMS: durationMS,
		Retries:    retries,
		ToolCalls:  toolCalls,
	}
	if err := e.store.RecordTaskMetric(m); err != nil {
		log.Printf("[evolution] failed to record metric for task %s: %v", taskID, err)
		return
	}

	// Track production failures for the current version (rollback guard).
	if !success {
		active, err := e.store.GetLatestEvolutionVersion()
		if err != nil {
			log.Printf("[evolution] check active version: %v", err)
			return
		}
		if active == nil {
			go e.maybeEvolve()
			return
		}
		e.mu.Lock()
		if active.Version != e.currentVersion {
			e.currentVersion = active.Version
			e.productionFailures = 0
		}
		e.productionFailures++
		failures := e.productionFailures
		version := e.currentVersion
		e.mu.Unlock()

		if version > 0 && failures >= rollbackFailThreshold {
			log.Printf("[evolution] %d production failures after v%d — initiating rollback", failures, version)
			go e.rollback(version)
			return
		}
	}

	// Check whether we should trigger a new evolution cycle.
	go e.maybeEvolve()
}

// maybeEvolve checks preconditions and runs an evolution cycle if warranted.
func (e *Engine) maybeEvolve() {
	if !e.cycle.TryLock() {
		return
	}
	defer e.cycle.Unlock()
	if !e.allowed("cycle") {
		return
	}
	pending, err := e.pending(time.Now())
	if err != nil {
		log.Printf("[evolution] sweep: %v", err)
		return
	}
	if pending != nil {
		return
	}

	// Only one cycle per day.
	lastEvolution, err := e.store.GetLastEvolutionTime()
	if err != nil {
		log.Printf("[evolution] failed to get last evolution time: %v", err)
		return
	}
	if !lastEvolution.IsZero() && time.Since(lastEvolution) < minCycleInterval {
		return
	}

	if e.reviewStagedHarness(lastEvolution) || e.cfg.Proposal.OpenClient == nil {
		return
	}
	claimed, err := e.store.ClaimAutomaticProposalCycle(time.Now(), minCycleInterval, e.cfg.TasksPerCycle)
	if err != nil {
		log.Printf("[evolution] failed to claim proposal cycle: %v", err)
		return
	}
	if claimed {
		e.runCycle()
	}
}

// reviewStagedHarness gives an explicitly staged, split-gated proposal priority.
func (e *Engine) reviewStagedHarness(since time.Time) bool {
	if e.cfg.EvolutionDir == "" {
		return false
	}
	dir := filepath.Join(e.cfg.EvolutionDir, "candidate")
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return false
	} else if err != nil {
		log.Printf("[evolution] inspect staged candidate: %v", err)
		return true
	}
	count, err := e.store.CountTaskMetricsSince(since)
	if err != nil {
		log.Printf("[evolution] count task metrics: %v", err)
		return true
	}
	if count >= e.cfg.TasksPerCycle {
		if err := e.proposeHarness(dir); err != nil {
			log.Printf("[evolution] candidate: %v", err)
		}
	}
	return true
}

func (e *Engine) runCycle() {
	if !e.allowed("mine") {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if store, ok := e.store.(MiningStore); ok {
		e.mu.Lock()
		client := e.miningClient
		e.mu.Unlock()
		until := time.Now()
		if _, err := MineWeaknesses(ctx, store, client, until.Add(-DefaultMiningWindow), until); err != nil {
			log.Printf("[evolution] weakness mining failed: %v", err)
			return
		}
	}

	store, ok := e.store.(ProposalSource)
	if !ok || e.cfg.Proposal.OpenClient == nil {
		return
	}
	result, err := Propose(ctx, store, e.cfg.Proposal)
	if err != nil {
		log.Printf("[evolution] candidate generation failed: %v", err)
		return
	}
	log.Printf("[evolution] proposal cycle finished: candidates=%d no_patterns=%t", result.Count, result.NoPatterns)
}

// CandidateMutation describes a proposed agent configuration change.
type CandidateMutation struct {
	Directory         string
	NotesOnly         bool
	Patterns          []string
	Notes             string
	PromptDiff        string
	PromptDiffPercent float64
	Files             map[string]string // relative path → new content
	ConfigHash        string
}

// nextVersion returns the next sequential version number.
func (e *Engine) nextVersion() (int, error) {
	versions, err := e.store.ListEvolutionVersions(1)
	if err != nil {
		return 0, err
	}
	if len(versions) == 0 {
		return 1, nil
	}
	return versions[0].Version + 1, nil
}

func (e *Engine) rollback(failingVersion int) {
	if _, err := e.rollbackVersion(failingVersion, true); err != nil {
		log.Printf("[evolution] automatic rollback: %v", err)
	}
}

// Status returns a snapshot of the current evolution engine state.
type Status struct {
	CurrentVersion     int
	ProductionFailures int
	Enabled            bool
	TasksPerCycle      int
	PassThreshold      float64
}

// GetStatus returns the current engine status.
func (e *Engine) GetStatus() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	return Status{
		CurrentVersion:     e.currentVersion,
		ProductionFailures: e.productionFailures,
		Enabled:            e.cfg.Enabled,
		TasksPerCycle:      e.cfg.TasksPerCycle,
		PassThreshold:      e.cfg.PassThreshold,
	}
}

// NewConfigured shares the service configuration with standalone role jobs.
func NewConfigured(app *config.Config, store MetricsStore) *Engine {
	cfg := app.Evolution
	soul := app.GetSoulPath()
	if soul == "" {
		soul = bootstrap.DefaultPath
	}
	soul = bootstrap.ExpandPath(soul)
	request := proposer.NewConfigured(app)
	request.Workspace = soul
	return New(Config{
		SoulPath: soul, Enabled: cfg.Enabled, TasksPerCycle: cfg.TasksPerCycle,
		PassThreshold: cfg.PassThreshold, MaxDiffPercent: cfg.MaxDiffPercent,
		ApprovalTimeoutHours: cfg.ApprovalTimeoutHours,
		Proposal:             request, EvolutionDir: cfg.EvolutionDir,
	}, store)
}
