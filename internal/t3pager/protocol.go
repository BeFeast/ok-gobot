package t3pager

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Thread is the part of a T3 shell thread the pager uses.
type Thread struct {
	ID                string          `json:"id"`
	ProjectID         string          `json:"projectId"`
	Title             string          `json:"title"`
	Status            string          `json:"status"`
	ArchivedAt        *string         `json:"archivedAt"`
	DeletedAt         *string         `json:"deletedAt"`
	Lineage           Lineage         `json:"lineage"`
	ModelSelection    ModelSelection  `json:"modelSelection"`
	LastError         *string         `json:"lastError"`
	LastErrorClass    *string         `json:"lastErrorClass"`
	UsageLimitResetAt *string         `json:"usageLimitResetAt"`
	UpdatedAt         string          `json:"updatedAt"`
	Pending           *PendingRequest `json:"pendingRuntimeRequest"`

	// Run state, used by the stall watchdog.
	LatestRunID          string            `json:"latestRunId"`
	LatestRunCompletedAt *string           `json:"latestRunCompletedAt"`
	ActiveRunID          *string           `json:"activeRunId"`
	ActivityRunStatus    *string           `json:"activityRunStatus"`
	BlockedOnThreadWait  bool              `json:"blockedOnThreadWait"`
	BackgroundTasks      []json.RawMessage `json:"pendingBackgroundTasks"`
	SettledAt            *string           `json:"settledAt"`
	SnoozedUntil         *string           `json:"snoozedUntil"`
	// LatestUserAuthoredAt is the last message the owner typed himself
	// (messages sent by agents or the pager do not count).
	LatestUserAuthoredAt *string `json:"latestUserAuthoredMessageAt"`
}

// Lineage tells top-level threads from delegated children.
type Lineage struct {
	ParentThreadID *string `json:"parentThreadId"`
}

// ModelSelection names the thread's model.
type ModelSelection struct {
	InstanceID string `json:"instanceId"`
	Model      string `json:"model"`
}

// PendingRequest summarizes the runtime request a thread waits on.
type PendingRequest struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	CreatedAt time.Time `json:"createdAt"`
	Blocking  *bool     `json:"blocking"`
	UserOnly  bool      `json:"userOnly"`
	Urgency   string    `json:"urgency,omitempty"`
	Paging    string    `json:"paging,omitempty"`
}

// Deferrable reports whether the request is marked deferrable or silent.
func (p PendingRequest) Deferrable() bool {
	return isDeferrableSignal(p.Urgency, p.Paging)
}

// Child reports whether the thread was started by another thread.
func (t Thread) Child() bool {
	return t.Lineage.ParentThreadID != nil && *t.Lineage.ParentThreadID != ""
}

// Settled reports threads the owner (or T3) settled.
func (t Thread) Settled() bool { return t.SettledAt != nil && *t.SettledAt != "" }

// RunActive reports a run in progress or a runtime request waiting.
func (t Thread) RunActive() bool {
	return (t.ActiveRunID != nil && *t.ActiveRunID != "") || t.Pending != nil || t.Status == "running"
}

// Busy reports any sign of work still going on: a run, a waiting request,
// background tasks (delegated agents), a tracked background wait or a wait
// on another thread.
func (t Thread) Busy() bool {
	return t.RunActive() || len(t.BackgroundTasks) > 0 || t.BlockedOnThreadWait ||
		(t.ActivityRunStatus != nil && *t.ActivityRunStatus == "running")
}

// RunCompletedAt is the completion time of the latest run (zero when unknown).
func (t Thread) RunCompletedAt() time.Time { return parseTime(t.LatestRunCompletedAt) }

// UserAuthoredAt is the time of the owner's last own message (zero when unknown).
func (t Thread) UserAuthoredAt() time.Time { return parseTime(t.LatestUserAuthoredAt) }

func parseTime(v *string) time.Time {
	if v == nil || *v == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, *v)
	if err != nil {
		return time.Time{}
	}
	return t
}

// Gone reports archived or deleted threads.
func (t Thread) Gone() bool {
	return (t.ArchivedAt != nil && *t.ArchivedAt != "") || (t.DeletedAt != nil && *t.DeletedAt != "")
}

// Project is a T3 project.
type Project struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// ShellEvent is one value of an orchestration.subscribeShell stream: either a
// snapshot (threads and projects to upsert) or a single thread update.
type ShellEvent struct {
	Kind     string  `json:"kind"`
	Snapshot *Shell  `json:"snapshot"`
	Thread   *Thread `json:"thread"`
	ThreadID string  `json:"threadId"`
	Location string  `json:"location"`
	Sequence int64   `json:"sequence"`
}

// Shell is a shell snapshot.
type Shell struct {
	Threads  []Thread  `json:"threads"`
	Projects []Project `json:"projects"`
}

// Question is one AskUserQuestion entry.
type Question struct {
	ID       string   `json:"id"`
	Header   string   `json:"header"`
	Question string   `json:"question"`
	Options  []Option `json:"options"`
	Multi    bool     `json:"multiSelect"`
	// AllowCustom is nil when the provider did not say; only false forbids
	// free-text answers.
	AllowCustom *bool `json:"allowCustomAnswer,omitempty"`
	// Required is nil when unspecified; true marks a question T3 requires in
	// runtime-request.respond.
	Required *bool  `json:"required,omitempty"`
	Urgency  string `json:"urgency,omitempty"`
	Paging   string `json:"paging,omitempty"`
}

// CustomAllowed reports whether a free-text answer is accepted.
func (q Question) CustomAllowed() bool { return q.AllowCustom == nil || *q.AllowCustom }

// Deferrable reports whether the question is marked deferrable or silent.
func (q Question) Deferrable() bool { return isDeferrableSignal(q.Urgency, q.Paging) }

// Option is one answer choice.
type Option struct {
	Label       string `json:"label"`
	Description string `json:"description"`
	// Value, when present (even empty), is what the provider expects back
	// instead of the label.
	Value *string `json:"value,omitempty"`
}

// Answer is the value sent back to T3 for this option.
func (o Option) Answer() string {
	if o.Value != nil {
		return *o.Value
	}
	return o.Label
}

// Capability values of a runtime request.
const (
	CapabilityLive         = "live"
	CapabilityMessage      = "message"
	CapabilityNotResumable = "not_resumable"
	KindUserInput          = "user_input"
	requestStatusPending   = "pending"

	UrgencyUrgent     = "urgent"
	UrgencyDeferrable = "deferrable"
	PagingPage        = "page"
	PagingSilent      = "silent"
)

// isDeferrableSignal reports whether an urgency/paging pair suppresses paging
// during incident escalation.
func isDeferrableSignal(urgency, paging string) bool {
	if paging == PagingSilent {
		return true
	}
	return urgency == UrgencyDeferrable && paging != PagingPage
}

// RequestDetail is what the pager needs to show and answer a request.
type RequestDetail struct {
	ThreadID   string
	RequestID  string
	Kind       string
	Status     string
	Capability string
	Urgency    string
	Paging     string
	Questions  []Question
}

// Deferrable reports whether the request itself is marked deferrable or silent.
func (d RequestDetail) Deferrable() bool {
	return isDeferrableSignal(d.Urgency, d.Paging)
}

type boundedTurnItem struct {
	Type      string     `json:"type"`
	RequestID string     `json:"requestId"`
	Questions []Question `json:"questions"`
}

// boundedSnapshot is the part of GET /api/orchestration/threads/:id/bounded the pager reads.
type boundedSnapshot struct {
	Projection struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
		RuntimeRequests []struct {
			ID                 string `json:"id"`
			Kind               string `json:"kind"`
			Status             string `json:"status"`
			Urgency            string `json:"urgency,omitempty"`
			Paging             string `json:"paging,omitempty"`
			ResponseCapability struct {
				Type string `json:"type"`
			} `json:"responseCapability"`
		} `json:"runtimeRequests"`
		TurnItems        []boundedTurnItem `json:"turnItems"`
		VisibleTurnItems []boundedTurnItem `json:"visibleTurnItems"`
	} `json:"projection"`
}

// runSnapshot is the part of a bounded thread snapshot the watchdog reads.
type runSnapshot struct {
	Projection struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
		Messages []struct {
			Role  string `json:"role"`
			RunID string `json:"runId"`
			Text  string `json:"text"`
		} `json:"messages"`
	} `json:"projection"`
}

// parseRunMessages returns the assistant messages of one run, oldest first.
func parseRunMessages(data []byte, threadID, runID string) ([]string, error) {
	var snap runSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, fmt.Errorf("decode thread snapshot: %w", err)
	}
	if snap.Projection.Thread.ID != threadID {
		return nil, fmt.Errorf("T3 returned a snapshot for another thread")
	}
	var out []string
	for _, m := range snap.Projection.Messages {
		if m.Role == "assistant" && m.RunID == runID && m.Text != "" {
			out = append(out, m.Text)
		}
	}
	return out, nil
}

// Bounded history may omit old terminal requests, but includes all pending
// runtime requests. A missing or malformed list gives no evidence of closure.
var errRequestAbsent = errors.New("request not found in thread snapshot")

// parseRequestDetail extracts one request from a bounded thread snapshot.
func parseRequestDetail(data []byte, threadID, requestID string) (RequestDetail, error) {
	var snap boundedSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return RequestDetail{}, fmt.Errorf("decode thread snapshot: %w", err)
	}
	if snap.Projection.Thread.ID != threadID {
		return RequestDetail{}, fmt.Errorf("T3 returned a snapshot for another thread")
	}
	d := RequestDetail{ThreadID: threadID, RequestID: requestID}
	found := false
	complete := snap.Projection.RuntimeRequests != nil
	for _, r := range snap.Projection.RuntimeRequests {
		if r.ID == "" || r.Status == "" {
			complete = false
		}
		if r.ID == requestID {
			d.Kind, d.Status, d.Capability = r.Kind, r.Status, r.ResponseCapability.Type
			d.Urgency, d.Paging = r.Urgency, r.Paging
			found = true
			break
		}
	}
	if !found {
		if !complete {
			return d, fmt.Errorf("T3 returned an incomplete runtime request list")
		}
		return d, errRequestAbsent
	}
	for _, it := range snap.Projection.TurnItems {
		if it.Type == "user_input_request" && it.RequestID == requestID {
			d.Questions = it.Questions
			break
		}
	}
	if len(d.Questions) == 0 {
		for _, it := range snap.Projection.VisibleTurnItems {
			if it.Type == "user_input_request" && it.RequestID == requestID {
				d.Questions = it.Questions
				break
			}
		}
	}
	return d, nil
}

// rpcEnvelope is one message of the T3 WebSocket RPC protocol.
type rpcEnvelope struct {
	Tag       string            `json:"_tag"`
	RequestID string            `json:"requestId"`
	Values    []json.RawMessage `json:"values"`
	Exit      *struct {
		Tag   string          `json:"_tag"`
		Value json.RawMessage `json:"value"`
		Cause json.RawMessage `json:"cause"`
	} `json:"exit"`
}

// decodeEnvelopes accepts one envelope or an array of them.
func decodeEnvelopes(data []byte) ([]rpcEnvelope, error) {
	if first := firstNonSpace(data); first == '[' {
		var many []rpcEnvelope
		err := json.Unmarshal(data, &many)
		return many, err
	}
	var one rpcEnvelope
	if err := json.Unmarshal(data, &one); err != nil {
		return nil, err
	}
	return []rpcEnvelope{one}, nil
}

func firstNonSpace(data []byte) byte {
	for _, c := range data {
		switch c {
		case ' ', '\n', '\r', '\t':
		default:
			return c
		}
	}
	return 0
}
