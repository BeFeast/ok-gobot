package evolution

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"ok-gobot/internal/evidence"
	"ok-gobot/internal/storage"
)

type GateState interface {
	IsEmergencyStopEnabled() (bool, error)
	IsEvolutionPaused() (bool, error)
}

func Gate(enabled bool, state GateState) (string, error) {
	if state == nil {
		return "estop", errors.New("evolution gate state unavailable")
	}
	stopped, err := state.IsEmergencyStopEnabled()
	if stopped || err != nil {
		return "estop", err
	}
	if !enabled {
		return "disabled", nil
	}
	paused, err := state.IsEvolutionPaused()
	if paused || err != nil {
		return "paused", err
	}
	return "", nil
}

func (e *Engine) allowed(stage string) bool {
	reason, err := Gate(e.cfg.Enabled, e.store)
	if err != nil {
		log.Printf("[evolution] gate: %v", err)
	}
	if reason == "" {
		return true
	}
	if err := e.store.AddEvidenceEvent(evidence.Event{SessionKey: "evolution", Type: evidence.EventEvolutionSkipped,
		Payload: map[string]any{"reason": reason, "stage": stage}}); err != nil {
		log.Printf("[evolution] skip evidence: %v", err)
	}
	return false
}

type ApprovalCard struct {
	ID                           int64
	Pattern, Section, Diff, Gate string
}

func (e *Engine) promote(candidate *CandidateMutation, score float64, current *storage.EvolutionVersion) (string, error) {
	if !e.allowed("promote") {
		return "skipped", nil
	}
	data, err := json.Marshal(candidate)
	if err != nil {
		return "", err
	}
	oversized := candidate.PromptDiffPercent > e.cfg.MaxDiffPercent
	id, err := e.store.CreateProposal(string(data), score, oversized)
	if err != nil {
		return "", err
	}
	if id == 0 {
		return "hold", nil
	}
	if oversized {
		return "auto-reject", nil
	}
	if e.notify == nil {
		return "hold", errors.New("no approval sender configured")
	}
	gate := fmt.Sprintf("%.2f (threshold %.2f)", score, e.cfg.PassThreshold)
	if current != nil {
		gate += fmt.Sprintf(" delta %+.2f", score-current.BenchmarkScore)
	}
	card := ApprovalCard{ID: id, Pattern: strings.Join(candidate.Patterns, ", "), Section: "candidate.md / Proposed Adjustments", Diff: candidate.PromptDiff, Gate: gate}
	send := e.notify
	go func() {
		if err := send(card); err != nil {
			log.Printf("[evolution] proposal %d delivery failed; keeping pending", id)
		}
	}()
	return "hold", nil
}

func (e *Engine) pending(now time.Time) (*storage.Proposal, error) {
	proposal, err := e.store.PendingProposal()
	if err != nil || proposal == nil {
		return nil, err
	}
	if now.Sub(time.UnixMilli(proposal.CreatedAt)) >= time.Duration(e.cfg.ApprovalTimeoutHours)*time.Hour {
		return nil, e.store.DecideProposal(proposal.ID, "timeout", now)
	}
	return proposal, nil
}

func (e *Engine) ResolveApproval(id int64, approve bool) error {
	e.cycle.Lock()
	defer e.cycle.Unlock()
	now := time.Now()
	proposal, err := e.pending(now)
	if err != nil {
		return err
	}
	if proposal == nil || proposal.ID != id {
		return errors.New("proposal not pending")
	}
	if !approve {
		return e.store.DecideProposal(id, "reject", now)
	}
	var candidate CandidateMutation
	if err := json.Unmarshal([]byte(proposal.Candidate), &candidate); err != nil {
		return err
	}
	if candidate.PromptDiffPercent > e.cfg.MaxDiffPercent {
		if err := e.store.DecideProposal(id, "auto-reject", now); err != nil {
			return err
		}
		return errors.New("diff exceeds current cap")
	}
	return e.applyApproved(id, &candidate, proposal.Score)
}
