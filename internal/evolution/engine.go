// Package evolution records task observations and runs periodic weakness mining
// and proposal cycles. Approved snapshots are handled separately.
package evolution

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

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
	RecordEvolutionVersion(v storage.EvolutionVersion) (int64, error)
	MarkVersionRolledBack(version int) error
	GetLatestEvolutionVersion() (*storage.EvolutionVersion, error)
	ListEvolutionVersions(limit int) ([]storage.EvolutionVersion, error)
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
}

// Engine drives the self-evolution loop.
type Engine struct {
	mu           sync.Mutex
	cfg          Config
	store        MetricsStore
	cycle        sync.Mutex
	notify       func(ApprovalCard) error
	miningClient MiningClient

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
	return &Engine{cfg: cfg, store: store}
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
		e.mu.Lock()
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
	if e.cfg.Proposal.OpenClient != nil {
		go e.maybeEvolve()
	}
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

	if e.cfg.Proposal.OpenClient == nil {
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

func (e *Engine) applyApproved(id int64, candidate *CandidateMutation, score float64) error {
	if !e.allowed("apply") {
		return fmt.Errorf("evolution frozen")
	}
	if err := e.store.DecideProposal(id, "approve", time.Now()); err != nil {
		return err
	}
	version, err := e.nextVersion()
	if err != nil {
		return fmt.Errorf("next version: %w", err)
	}

	// Write snapshot files to evolution directory.
	versionDir := filepath.Join(e.cfg.EvolutionDir, fmt.Sprintf("v%d", version))
	if err := os.MkdirAll(versionDir, 0750); err != nil {
		return fmt.Errorf("create version dir: %w", err)
	}

	for relPath, content := range candidate.Files {
		if !filepath.IsLocal(relPath) {
			return fmt.Errorf("invalid snapshot path")
		}
		dst := filepath.Join(versionDir, relPath)
		if err := os.MkdirAll(filepath.Dir(dst), 0750); err != nil {
			return fmt.Errorf("create snapshot directory for %s: %w", relPath, err)
		}
		if err := os.WriteFile(dst, []byte(content), 0640); err != nil {
			return fmt.Errorf("write %s: %w", relPath, err)
		}
	}

	// Write a machine-readable manifest.
	manifest := map[string]interface{}{
		"version":          version,
		"config_hash":      candidate.ConfigHash,
		"benchmark_score":  score,
		"promoted_at":      time.Now().UTC().Format(time.RFC3339),
		"failure_patterns": candidate.Patterns,
		"notes":            candidate.Notes,
	}
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err == nil {
		os.WriteFile(filepath.Join(versionDir, "manifest.json"), manifestJSON, 0640) //nolint:errcheck
	}

	// Write diff log.
	diffLog := fmt.Sprintf("# Evolution Diff — v%d\n\nPromoted: %s\nScore: %.2f\n\n## Mutation Notes\n\n%s\n",
		version, time.Now().UTC().Format(time.RFC3339), score, candidate.Notes)
	os.WriteFile(filepath.Join(versionDir, "diff.md"), []byte(diffLog), 0640) //nolint:errcheck

	// Persist version record.
	_, err = e.store.RecordEvolutionVersion(storage.EvolutionVersion{
		Version:        version,
		ConfigHash:     candidate.ConfigHash,
		BenchmarkScore: score,
		Notes:          candidate.Notes,
	})
	if err != nil {
		return fmt.Errorf("record version: %w", err)
	}

	e.mu.Lock()
	e.currentVersion = version
	e.productionFailures = 0
	e.mu.Unlock()

	log.Printf("[evolution] promoted v%d (score=%.2f hash=%s) to %s",
		version, score, candidate.ConfigHash, versionDir)
	return nil
}

// rollback reverts to the previous stable version.
func (e *Engine) rollback(failingVersion int) {
	log.Printf("[evolution] rolling back from v%d", failingVersion)
	if err := e.store.MarkVersionRolledBack(failingVersion); err != nil {
		log.Printf("[evolution] rollback mark failed: %v", err)
		return
	}

	// Find the previous stable version.
	versions, err := e.store.ListEvolutionVersions(10)
	if err != nil {
		log.Printf("[evolution] rollback: list versions failed: %v", err)
		return
	}

	var prev *storage.EvolutionVersion
	for i := range versions {
		v := &versions[i]
		if v.Version < failingVersion && v.RolledBackAt == "" {
			prev = v
			break
		}
	}

	e.mu.Lock()
	e.productionFailures = 0
	if prev != nil {
		e.currentVersion = prev.Version
		log.Printf("[evolution] rolled back to v%d (score=%.2f)", prev.Version, prev.BenchmarkScore)
	} else {
		e.currentVersion = 0
		log.Printf("[evolution] no previous stable version — reset to baseline")
	}
	e.mu.Unlock()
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

// NewConfigured enables proposal cycles for the long-running service.
func NewConfigured(cfg *config.Config, store MetricsStore) *Engine {
	settings := cfg.Evolution
	return New(Config{
		Enabled: settings.Enabled, TasksPerCycle: settings.TasksPerCycle,
		PassThreshold: settings.PassThreshold, MaxDiffPercent: settings.MaxDiffPercent,
		ApprovalTimeoutHours: settings.ApprovalTimeoutHours, EvolutionDir: settings.EvolutionDir,
		Proposal: proposer.NewConfigured(cfg),
	}, store)
}
