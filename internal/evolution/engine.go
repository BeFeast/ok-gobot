// Package evolution implements the self-evolution loop for ok-gobot.
//
// The loop follows the A-Evolve cycle:
//
//	Solve → Observe → Evolve → Gate → Reload
//
// After every N completed tasks (configurable), the engine:
//  1. Analyzes failure patterns in the collected metrics.
//  2. Reviews staged harnesses with a passing split benchmark report.
//  3. Applies approved harnesses, persists versioned snapshots, and logs evidence.
//
// Safety constraints:
//   - At most 1 evolution cycle per 24 hours.
//   - Rollback if the new version accumulates 3 production failures.
//   - Every promotion requires approval, subject to a hard diff cap.
package evolution

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/config"
	"ok-gobot/internal/evidence"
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
	GetRecentTaskMetrics(limit int) ([]storage.EvolutionMetric, error)
	SummarizeRecentMetrics(limit int) (*storage.EvolutionMetricsSummary, error)
	CommitEvolution(storage.EvolutionChange, func(storage.EvolutionFlags) error, func() error) error
	EvolutionManifestHash(int) (string, error)
	GetLatestEvolutionVersion() (*storage.EvolutionVersion, error)
	ListEvolutionVersions(limit int) ([]storage.EvolutionVersion, error)
	GetEvolutionVersion(version int) (*storage.EvolutionVersion, error)
	GetLastEvolutionTime() (time.Time, error)
	CountTaskMetricsSince(since time.Time) (int, error)
}

// Config holds evolution engine configuration.
type Config struct {
	Enabled              bool
	TasksPerCycle        int
	PassThreshold        float64
	MaxDiffPercent       float64
	ApprovalTimeoutHours int
	BenchmarksDir        string
	EvolutionDir         string
	SoulPath             string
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
	e := &Engine{cfg: cfg, store: store}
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

	// Check if we have enough tasks since the last cycle.
	since := lastEvolution
	if since.IsZero() {
		since = time.Time{} // count all tasks
	}
	count, err := e.store.CountTaskMetricsSince(since)
	if err != nil {
		log.Printf("[evolution] failed to count metrics: %v", err)
		return
	}
	if count < e.cfg.TasksPerCycle {
		return
	}

	log.Printf("[evolution] %d tasks since last cycle — starting evolution", count)
	e.runCycle()
}

// runCycle executes one full Evolve→Gate→Reload cycle.
func (e *Engine) runCycle() {
	if !e.allowed("mine") {
		return
	}
	log.Printf("[evolution] cycle start")

	// A split-gated candidate is ready for review. Never substitute the
	// legacy heuristic score for a missing or rejecting split report.
	dir := filepath.Join(e.cfg.EvolutionDir, "candidate")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		if err := e.proposeHarness(dir); err != nil {
			log.Printf("[evolution] candidate: %v", err)
		}
		return
	}

	// 1. Analyze failure patterns.
	summary, err := e.store.SummarizeRecentMetrics(e.cfg.TasksPerCycle)
	if err != nil {
		log.Printf("[evolution] summarize failed: %v", err)
		return
	}
	log.Printf("[evolution] metrics summary: total=%d success_rate=%.2f avg_tokens=%.0f avg_duration_ms=%.0f",
		summary.Total, summary.SuccessRate, summary.AvgTokens, summary.AvgDurationMS)

	patterns := analyzeFailurePatterns(summary)
	if store, ok := e.store.(MiningStore); ok {
		e.mu.Lock()
		client := e.miningClient
		e.mu.Unlock()
		until := time.Now()
		clusters, err := MineWeaknesses(context.Background(), store, client, until.Add(-DefaultMiningWindow), until)
		if err != nil {
			log.Printf("[evolution] weakness mining failed: %v", err)
			return
		}
		for _, cluster := range clusters {
			if cluster.Signature.Mechanism != "unclassified" {
				patterns = append(patterns, fmt.Sprintf("%s (support=%d)", cluster.Symptoms, cluster.Support))
			}
		}
	}
	if len(patterns) == 0 {
		log.Printf("[evolution] no actionable failure patterns — skipping cycle")
		return
	}

	log.Printf("[evolution] advisory analysis:\n%s", buildMutationNotes(patterns, summary))
}

// analyzeFailurePatterns identifies recurring failure modes from the summary.
func analyzeFailurePatterns(summary *storage.EvolutionMetricsSummary) []string {
	var patterns []string

	if summary.SuccessRate < 0.6 {
		patterns = append(patterns, fmt.Sprintf("high_failure_rate:%.2f", summary.SuccessRate))
	}

	if summary.AvgTokens > 50000 {
		patterns = append(patterns, fmt.Sprintf("high_token_usage:%.0f", summary.AvgTokens))
	}

	if summary.AvgDurationMS > 120000 { // 2 minutes
		patterns = append(patterns, fmt.Sprintf("slow_completion:%.0fms", summary.AvgDurationMS))
	}

	// Flag tools that appear in failed tasks disproportionately.
	for tool, count := range summary.TopToolCalls {
		if count > summary.Total/3 {
			patterns = append(patterns, fmt.Sprintf("overused_tool:%s:%d", tool, count))
		}
	}

	return patterns
}

// CandidateMutation describes a proposed agent configuration change.
type CandidateMutation struct {
	Directory         string
	Patterns          []string
	Notes             string
	PromptDiff        string
	PromptDiffPercent float64
	Files             map[string]string // relative path → new content
	ConfigHash        string
}

// buildMutationNotes generates a human-readable description of the proposed mutation.
func buildMutationNotes(patterns []string, summary *storage.EvolutionMetricsSummary) string {
	var sb strings.Builder
	sb.WriteString("## Proposed Adjustments\n\n")
	for _, p := range patterns {
		switch {
		case strings.HasPrefix(p, "high_failure_rate:"):
			sb.WriteString("- Strengthen task verification steps and error handling prompts.\n")
		case strings.HasPrefix(p, "high_token_usage:"):
			sb.WriteString("- Reduce verbosity: prefer concise tool calls over lengthy reasoning.\n")
		case strings.HasPrefix(p, "slow_completion:"):
			sb.WriteString("- Encourage parallel tool execution to reduce wall-clock time.\n")
		case strings.HasPrefix(p, "overused_tool:"):
			parts := strings.SplitN(p, ":", 3)
			if len(parts) == 3 {
				sb.WriteString(fmt.Sprintf("- Review usage of tool '%s' — consider alternative approaches.\n", parts[1]))
			}
		}
	}
	if summary.Failures > 0 {
		topFail := summary.Failures
		sb.WriteString(fmt.Sprintf("\n%d failure(s) observed in the last %d tasks.\n", topFail, summary.Total))
	}
	return sb.String()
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

// BenchmarkTask is a parsed benchmark task file.
type BenchmarkTask struct {
	Name        string
	Description string
	Expected    string
	Rubric      string
	Path        string
}

// parseBenchmarkTask extracts fields from a benchmark markdown file.
// Expected format:
//
//	# Task Name
//	## Description
//	...
//	## Expected Output
//	...
//	## Scoring Rubric
//	...
func parseBenchmarkTask(name, content, path string) BenchmarkTask {
	task := BenchmarkTask{
		Name: strings.TrimSuffix(name, ".md"),
		Path: path,
	}

	sections := strings.Split(content, "\n## ")
	for i, section := range sections {
		if i == 0 {
			// First section: may contain the task name as H1
			lines := strings.SplitN(section, "\n", 2)
			if len(lines) > 0 {
				task.Name = strings.TrimPrefix(strings.TrimSpace(lines[0]), "# ")
			}
			if len(lines) > 1 {
				task.Description = strings.TrimSpace(lines[1])
			}
			continue
		}
		lower := strings.ToLower(section)
		switch {
		case strings.HasPrefix(lower, "description"):
			task.Description = strings.TrimSpace(section[len("description"):])
		case strings.HasPrefix(lower, "expected output"):
			task.Expected = strings.TrimSpace(section[len("expected output"):])
		case strings.HasPrefix(lower, "scoring rubric"):
			task.Rubric = strings.TrimSpace(section[len("scoring rubric"):])
		}
	}
	return task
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
	return New(Config{
		SoulPath: bootstrap.ExpandPath(soul), Enabled: cfg.Enabled, TasksPerCycle: cfg.TasksPerCycle,
		PassThreshold: cfg.PassThreshold, MaxDiffPercent: cfg.MaxDiffPercent,
		ApprovalTimeoutHours: cfg.ApprovalTimeoutHours,
		BenchmarksDir:        cfg.BenchmarksDir, EvolutionDir: cfg.EvolutionDir,
	}, store)
}
