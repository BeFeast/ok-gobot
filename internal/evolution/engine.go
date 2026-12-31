// Package evolution records task observations and runs periodic weakness mining
// and proposal cycles.
package evolution

import (
	"context"
	"log"
	"sync"
	"time"

	"ok-gobot/internal/config"
	"ok-gobot/internal/evolution/proposer"
	"ok-gobot/internal/storage"
)

const (
	defaultTasksPerCycle = 50
	minCycleInterval     = 24 * time.Hour
)

// MetricsStore records observations and coordinates automatic cycles across processes.
type MetricsStore interface {
	RecordTaskMetric(storage.EvolutionMetric) error
	ClaimAutomaticProposalCycle(time.Time, time.Duration, int) (bool, error)
}

type Config struct {
	Enabled       bool
	TasksPerCycle int
	Proposal      proposer.Request
}

type Engine struct {
	mu           sync.Mutex
	cfg          Config
	store        MetricsStore
	miningClient MiningClient
	cycleRunning bool
}

func New(cfg Config, store MetricsStore) *Engine {
	if cfg.TasksPerCycle <= 0 {
		cfg.TasksPerCycle = defaultTasksPerCycle
	}
	return &Engine{cfg: cfg, store: store}
}

// SetMiningClient optionally enables one refinement completion per mining run.
func (e *Engine) SetMiningClient(client MiningClient) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.miningClient = client
}

// ObserveTask records a metric and checks whether an automatic cycle is due.
func (e *Engine) ObserveTask(taskID, sessionKey string, success bool, tokens int, durationMS int64, retries int, toolCalls []string) {
	if !e.cfg.Enabled {
		return
	}
	if err := e.store.RecordTaskMetric(storage.EvolutionMetric{
		TaskID: taskID, SessionKey: sessionKey, Success: success, Tokens: tokens,
		DurationMS: durationMS, Retries: retries, ToolCalls: toolCalls,
	}); err != nil {
		log.Printf("[evolution] failed to record metric for task %s: %v", taskID, err)
		return
	}
	if e.cfg.Proposal.OpenClient != nil {
		go e.maybeEvolve()
	}
}

func (e *Engine) maybeEvolve() {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.cycleRunning {
		return
	}
	claimed, err := e.store.ClaimAutomaticProposalCycle(time.Now(), minCycleInterval, e.cfg.TasksPerCycle)
	if err != nil {
		log.Printf("[evolution] failed to claim proposal cycle: %v", err)
		return
	}
	if claimed {
		e.cycleRunning = true
		go e.runCycle()
	}
}

func (e *Engine) runCycle() {
	defer func() {
		e.mu.Lock()
		e.cycleRunning = false
		e.mu.Unlock()
	}()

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

	store, ok := e.store.(proposer.Store)
	if !ok || e.cfg.Proposal.OpenClient == nil {
		return
	}
	result, err := proposer.Run(ctx, store, e.cfg.Proposal)
	if err != nil {
		log.Printf("[evolution] candidate generation failed: %v", err)
		return
	}
	log.Printf("[evolution] proposal cycle finished: candidates=%d no_patterns=%t", result.Count, result.NoPatterns)
}

// NewConfigured enables proposal cycles for the long-running service.
func NewConfigured(cfg *config.Config, store MetricsStore) *Engine {
	return New(Config{
		Enabled: cfg.Evolution.Enabled, TasksPerCycle: cfg.Evolution.TasksPerCycle,
		Proposal: proposer.NewConfigured(cfg),
	}, store)
}
