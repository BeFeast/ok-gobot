package evolution

import (
	"context"

	"ok-gobot/internal/evidence"
	"ok-gobot/internal/evolution/proposer"
)

// ProposalSource supplies stored inputs and the operator's current safety flags.
type ProposalSource interface {
	proposer.Store
	GateState
	AddEvidenceEvent(evidence.Event) error
}

// Propose checks the safety flags for manual requests and automatic cycles.
func Propose(ctx context.Context, store ProposalSource, req proposer.Request) (proposer.Result, error) {
	req.CheckStage = func() (string, error) {
		// Explicit proposals are available with automatic evolution disabled.
		return CheckStage(true, store, "propose")
	}
	return proposer.Run(ctx, store, req)
}
