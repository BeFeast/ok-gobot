package tools

import (
	"context"
	"errors"
	"testing"
	"time"

	"ok-gobot/internal/delegation"
)

type hostTaskSubmitterFunc func(context.Context, int64, string, delegation.Job) (string, error)

func (f hostTaskSubmitterFunc) SubmitAndWait(ctx context.Context, chatID int64, prompt string, job delegation.Job) (string, error) {
	return f(ctx, chatID, prompt, job)
}

func TestHostTaskWorkerBudgets(t *testing.T) {
	for _, tc := range []struct {
		name       string
		parentTime time.Duration
		wantWait   time.Duration
	}{
		{"no parent deadline", 0, 15*time.Minute + time.Second},
		{"long parent deadline", 30 * time.Minute, 15*time.Minute + time.Second},
		{"reserve two minutes", 10 * time.Minute, 8 * time.Minute},
		{"reserve a quarter of a short turn", 40 * time.Second, 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := context.Background()
			if tc.parentTime > 0 {
				var cancel context.CancelFunc
				parent, cancel = context.WithTimeout(parent, tc.parentTime)
				defer cancel()
			}
			tool := NewHostTaskTool(hostTaskSubmitterFunc(func(ctx context.Context, _ int64, _ string, job delegation.Job) (string, error) {
				if job.MaxToolCalls != 20 {
					t.Errorf("MaxToolCalls = %d, want 20", job.MaxToolCalls)
				}
				deadline, ok := ctx.Deadline()
				if !ok {
					t.Fatal("worker wait has no deadline")
				}
				wait := time.Until(deadline)
				if wait > tc.wantWait || wait < tc.wantWait-time.Second {
					t.Errorf("wait = %s, want approximately %s", wait, tc.wantWait)
				}
				wantDuration := tc.wantWait - time.Second
				if job.MaxDuration > wantDuration || job.MaxDuration < wantDuration-time.Second {
					t.Errorf("MaxDuration = %s, want approximately %s", job.MaxDuration, wantDuration)
				}
				if parentDeadline, ok := parent.Deadline(); ok {
					wantReserve := tc.parentTime - tc.wantWait
					if got := parentDeadline.Sub(deadline); got < wantReserve-time.Second {
						t.Errorf("parent headroom = %s, want at least %s", got, wantReserve)
					}
				}
				return "worker report", nil
			}), 1)
			tool.probe = func() SnapshotCoverage { return SnapshotCoverage{} }
			report, err := tool.ExecuteJSON(parent, map[string]string{"task": "inspect service"})
			if err != nil || report != "worker report" {
				t.Fatalf("report = %q, err = %v", report, err)
			}
		})
	}
}

func TestHostTaskDoesNotSubmitAfterParentExpires(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	submitter := &recordingSubagentSubmitter{}
	tool := NewHostTaskTool(submitter, 1)
	tool.probe = func() SnapshotCoverage {
		cancel()
		return SnapshotCoverage{}
	}
	if _, err := tool.Execute(parent, "inspect service"); !errors.Is(err, context.Canceled) || submitter.called {
		t.Fatalf("err = %v, submitted = %v", err, submitter.called)
	}
}
