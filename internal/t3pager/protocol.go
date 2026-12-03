package t3pager

import (
	"encoding/json"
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
}

// Child reports whether the thread was started by another thread.
func (t Thread) Child() bool {
	return t.Lineage.ParentThreadID != nil && *t.Lineage.ParentThreadID != ""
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
}

// CustomAllowed reports whether a free-text answer is accepted.
func (q Question) CustomAllowed() bool { return q.AllowCustom == nil || *q.AllowCustom }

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
)

// RequestDetail is what the pager needs to show and answer a request.
type RequestDetail struct {
	ThreadID   string
	RequestID  string
	Kind       string
	Status     string
	Capability string
	Questions  []Question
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
			ResponseCapability struct {
				Type string `json:"type"`
			} `json:"responseCapability"`
		} `json:"runtimeRequests"`
		TurnItems []struct {
			Type      string     `json:"type"`
			RequestID string     `json:"requestId"`
			Questions []Question `json:"questions"`
		} `json:"turnItems"`
	} `json:"projection"`
}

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
	for _, r := range snap.Projection.RuntimeRequests {
		if r.ID == requestID {
			d.Kind, d.Status, d.Capability = r.Kind, r.Status, r.ResponseCapability.Type
			found = true
			break
		}
	}
	if !found {
		return d, fmt.Errorf("request not found in thread snapshot")
	}
	for _, it := range snap.Projection.TurnItems {
		if it.Type == "user_input_request" && it.RequestID == requestID {
			d.Questions = it.Questions
			break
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
