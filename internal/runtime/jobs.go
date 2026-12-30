package runtime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	artifactview "ok-gobot/internal/artifacts"
	"ok-gobot/internal/delegation"
	"ok-gobot/internal/evidence"
	"ok-gobot/internal/storage"
)

// JobStatus is the durable lifecycle state of a background job.
type JobStatus string

const (
	JobStatusPending         JobStatus = "pending"
	JobStatusRunning         JobStatus = "running"
	JobStatusSucceeded       JobStatus = "succeeded"
	JobStatusFailed          JobStatus = "failed"
	JobStatusPreflightFailed JobStatus = "preflight_failed"
	JobStatusCancelled       JobStatus = "cancelled"
	JobStatusTimedOut        JobStatus = "timed_out"
	JobStatusBudgetExceeded  JobStatus = "budget_exceeded"
)

// JobEventType is the persisted event stream for a job.
type JobEventType string

const (
	JobEventCreated         JobEventType = "created"
	JobEventStarted         JobEventType = "started"
	JobEventProgress        JobEventType = "progress"
	JobEventSucceeded       JobEventType = "succeeded"
	JobEventFailed          JobEventType = "failed"
	JobEventPreflightFailed JobEventType = "preflight_failed"
	JobEventCancelRequested JobEventType = "cancel_requested"
	JobEventCancelled       JobEventType = "cancelled"
	JobEventTimedOut        JobEventType = "timed_out"
	JobEventRetryRequested  JobEventType = "retry_requested"
	JobEventArtifactAdded   JobEventType = "artifact_added"
	JobEventBudgetExceeded  JobEventType = "budget_exceeded"
)

// JobSpec describes a new durable background job.
type JobSpec struct {
	JobID              string
	Kind               string
	Worker             string
	SessionKey         string
	DeliverySessionKey string
	RetryOfJobID       string
	Description        string
	RoleName           string
	ModelTier          string
	Branch             string
	WorktreePath       string
	Attempt            int
	MaxAttempts        int
	Timeout            time.Duration
	MaxToolCalls       int
	ArtifactRoots      []string
	Preflight          func(context.Context) error
}

// JobArtifactSpec describes one durable artifact emitted by a job.
type JobArtifactSpec struct {
	Name     string
	Type     string
	MimeType string
	Content  string
	URI      string
	Metadata any
}

// JobRunResult is the structured outcome of a background job.
type JobRunResult struct {
	Tokens        int
	Summary       string
	Artifacts     []JobArtifactSpec
	ArtifactRoots []string
}

// JobRunner executes one durable job.
type JobRunner func(context.Context, *storage.Job, *JobService) (JobRunResult, error)

// PreflightFailure indicates that a worker was refused before any code attempt.
type PreflightFailure struct {
	Message string
	Details []string
}

func (e *PreflightFailure) Error() string {
	if e == nil || strings.TrimSpace(e.Message) == "" {
		return "preflight failed"
	}
	return e.Message
}

func (e *PreflightFailure) eventPayload() map[string]any {
	if e == nil || len(e.Details) == 0 {
		return nil
	}
	return map[string]any{"details": e.Details}
}

// NewPreflightFailure creates a classified preflight error for job runners.
func NewPreflightFailure(message string, details []string) error {
	return &PreflightFailure{Message: strings.TrimSpace(message), Details: details}
}

// JobService persists and tracks first-class background jobs.
type JobService struct {
	store         *storage.Store
	observer      storage.TaskObserver
	artifactRoots []string

	mu     sync.Mutex
	active map[string]*activeJob
}

type activeJob struct {
	cancel          context.CancelFunc
	cancelRequested bool
}

// NewJobService creates a durable job service backed by SQLite storage.
func NewJobService(store *storage.Store) *JobService {
	return &JobService{
		store:  store,
		active: make(map[string]*activeJob),
	}
}

// SetTaskObserver registers an observer before jobs are started.
func (s *JobService) SetTaskObserver(obs storage.TaskObserver) { s.observer = obs }

// SetArtifactRoots configures local roots allowed for artifact metadata reads.
func (s *JobService) SetArtifactRoots(roots []string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.artifactRoots = artifactview.ConfiguredRoots(roots)
	s.mu.Unlock()
}

// StartDetached creates a durable job record and executes it in a goroutine.
func (s *JobService) StartDetached(parentCtx context.Context, spec JobSpec, runner JobRunner) (*storage.Job, error) {
	if runner == nil {
		return nil, fmt.Errorf("job runner is required")
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if spec.Preflight != nil {
		if err := spec.Preflight(parentCtx); err != nil {
			return nil, fmt.Errorf("job preflight failed: %w", err)
		}
	}

	// Make the pending row and its cancellation handle visible together to Cancel.
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := s.createJob(spec)
	if err != nil {
		return nil, err
	}

	var ctx context.Context
	var cancel context.CancelFunc
	if spec.Timeout > 0 {
		ctx, cancel = context.WithTimeout(parentCtx, spec.Timeout)
	} else {
		ctx, cancel = context.WithCancel(parentCtx)
	}
	active := &activeJob{cancel: cancel}
	s.active[job.JobID] = active
	go s.run(ctx, job, spec, runner, active)
	return job, nil
}

// RetryDetached clones a completed job into a fresh durable retry attempt.
func (s *JobService) RetryDetached(parentCtx context.Context, jobID string, runner JobRunner) (*storage.Job, error) {
	existing, err := s.store.GetJob(jobID)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("job %q not found", jobID)
	}

	switch existing.Status {
	case string(JobStatusPending), string(JobStatusRunning):
		return nil, fmt.Errorf("job %q is not retryable while status=%s", jobID, existing.Status)
	}
	preflightRetry := existing.Status == string(JobStatusPreflightFailed)
	if !preflightRetry && existing.MaxAttempts > 0 && existing.Attempt >= existing.MaxAttempts {
		return nil, fmt.Errorf("job %q reached max attempts (%d)", jobID, existing.MaxAttempts)
	}
	nextAttempt := existing.Attempt + 1
	if preflightRetry {
		nextAttempt = existing.Attempt
		if nextAttempt <= 0 {
			nextAttempt = 1
		}
	}

	retryJob, err := s.StartDetached(parentCtx, JobSpec{
		Kind:               existing.Kind,
		Worker:             existing.Worker,
		SessionKey:         existing.SessionKey,
		DeliverySessionKey: existing.DeliverySessionKey,
		RetryOfJobID:       existing.JobID,
		Description:        existing.Description,
		RoleName:           existing.RoleName,
		ModelTier:          existing.ModelTier,
		Attempt:            nextAttempt,
		MaxAttempts:        existing.MaxAttempts,
		Timeout:            time.Duration(existing.TimeoutSeconds) * time.Second,
		MaxToolCalls:       existing.MaxToolCalls,
	}, runner)
	if err != nil {
		return nil, err
	}

	if err := s.AppendEvent(existing.JobID, JobEventRetryRequested, fmt.Sprintf("retry queued as %s", retryJob.JobID), map[string]any{
		"retry_job_id": retryJob.JobID,
	}); err != nil {
		return nil, err
	}
	return retryJob, nil
}

// Cancel requests cancellation for a durable job and cancels any active context.
func (s *JobService) Cancel(jobID string) error {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return fmt.Errorf("job ID is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if active := s.active[jobID]; active != nil {
		active.cancelRequested = true
		active.cancel()
		return s.recordCancelRequest(jobID)
	}

	job, err := s.store.GetJob(jobID)
	if err != nil {
		return err
	}
	if job == nil {
		return fmt.Errorf("job %q not found", jobID)
	}
	if job.Status != string(JobStatusPending) && job.Status != string(JobStatusRunning) {
		return nil
	}
	if err := s.recordCancelRequest(jobID); err != nil {
		return err
	}
	if job.Status == string(JobStatusPending) {
		return s.recordTerminal(jobID, JobEventCancelled, "cancelled before start", nil, func() error {
			return s.store.MarkJobCancelled(jobID, "cancelled before start")
		})
	}
	return nil
}

// CancelAll returns the number of jobs newly signalled and any persistence error.
func (s *JobService) CancelAll() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var ids []string
	for id, active := range s.active {
		if !active.cancelRequested {
			active.cancelRequested = true
			active.cancel()
			ids = append(ids, id)
		}
	}
	var err error
	for _, id := range ids {
		if recordErr := s.recordCancelRequest(id); recordErr != nil {
			err = errors.Join(err, fmt.Errorf("record cancellation for %s: %w", id, recordErr))
		}
	}
	return len(ids), err
}

func (s *JobService) recordCancelRequest(jobID string) error {
	if err := s.store.UpdateJobCancelRequested(jobID, true); err != nil {
		return err
	}
	return s.AppendEvent(jobID, JobEventCancelRequested, "cancel requested", nil)
}

// AppendEvent persists a job lifecycle event with an optional JSON payload.
func (s *JobService) AppendEvent(jobID string, eventType JobEventType, message string, payload any) error {
	payloadJSON, err := marshalPayload(payload)
	if err != nil {
		return err
	}
	return s.store.AddJobEvent(storage.JobEvent{
		JobID:     strings.TrimSpace(jobID),
		EventType: string(eventType),
		Message:   message,
		Payload:   payloadJSON,
	})
}

// AppendEvidence persists one structured evidence ledger entry for a job.
func (s *JobService) AppendEvidence(jobID, eventType, status, summary string, payload any) error {
	if s == nil || s.store == nil {
		return fmt.Errorf("job storage is required")
	}
	payloadMap, err := evidence.PayloadMap(payload)
	if err != nil {
		return err
	}
	job, err := s.store.GetJob(jobID)
	if err != nil {
		return err
	}
	if job == nil {
		return fmt.Errorf("job %q not found", jobID)
	}
	sessionKey := strings.TrimSpace(job.SessionKey)
	if sessionKey == "" {
		sessionKey = strings.TrimSpace(job.DeliverySessionKey)
	}
	return s.store.AddEvidenceEvent(evidence.Event{
		SessionKey: sessionKey,
		JobID:      job.JobID,
		Type:       eventType,
		Status:     status,
		Summary:    summary,
		Payload:    payloadMap,
	})
}

// AddArtifact persists one durable artifact and emits a matching artifact event.
func (s *JobService) AddArtifact(jobID string, artifact JobArtifactSpec) error {
	return s.addArtifact(jobID, artifact, s.configuredArtifactRoots())
}

func (s *JobService) addArtifact(jobID string, artifact JobArtifactSpec, roots []string) error {
	jobID = strings.TrimSpace(jobID)
	row := storage.JobArtifact{
		JobID:        jobID,
		Name:         artifact.Name,
		ArtifactType: artifact.Type,
		MimeType:     artifact.MimeType,
		Content:      artifact.Content,
		URI:          artifact.URI,
	}
	createdAt := time.Now().UTC()
	producer := s.artifactProducer(jobID)
	metadata, err := artifactMetadataPayload(artifact.Metadata, artifactview.BuildMetadataForRoots(row, producer, createdAt, roots))
	if err != nil {
		return err
	}
	metaJSON, err := marshalPayload(metadata)
	if err != nil {
		return err
	}
	row.Metadata = metaJSON
	if err := s.store.AddJobArtifact(row); err != nil {
		return err
	}
	return s.AppendEvent(jobID, JobEventArtifactAdded, artifact.Name, map[string]any{
		"name": artifact.Name,
		"type": artifact.Type,
		"uri":  artifact.URI,
	})
}

func (s *JobService) createJob(spec JobSpec) (*storage.Job, error) {
	if s.store == nil {
		return nil, fmt.Errorf("job storage is required")
	}

	if routeKey := strings.TrimSpace(spec.DeliverySessionKey); routeKey != "" {
		route, err := s.store.GetSessionRoute(routeKey)
		if err != nil {
			return nil, err
		}
		if route == nil {
			return nil, fmt.Errorf("delivery route %q not found", routeKey)
		}
	}

	jobID := strings.TrimSpace(spec.JobID)
	if jobID == "" {
		jobID = newJobID()
	}
	attempt := spec.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	maxAttempts := spec.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 1
	}

	timeoutSeconds := 0
	if spec.Timeout > 0 {
		timeoutSeconds = int(spec.Timeout / time.Second)
		if timeoutSeconds == 0 {
			timeoutSeconds = 1
		}
	}

	if err := s.store.CreateJob(storage.Job{
		JobID:              jobID,
		Kind:               strings.TrimSpace(spec.Kind),
		Worker:             strings.TrimSpace(spec.Worker),
		SessionKey:         strings.TrimSpace(spec.SessionKey),
		DeliverySessionKey: strings.TrimSpace(spec.DeliverySessionKey),
		RetryOfJobID:       strings.TrimSpace(spec.RetryOfJobID),
		Description:        spec.Description,
		Status:             string(JobStatusPending),
		Attempt:            attempt,
		MaxAttempts:        maxAttempts,
		TimeoutSeconds:     timeoutSeconds,
		MaxToolCalls:       spec.MaxToolCalls,
		RoleName:           strings.TrimSpace(spec.RoleName),
		ModelTier:          strings.TrimSpace(spec.ModelTier),
	}); err != nil {
		return nil, err
	}

	if err := s.AppendEvent(jobID, JobEventCreated, spec.Description, map[string]any{
		"kind":                 strings.TrimSpace(spec.Kind),
		"worker":               strings.TrimSpace(spec.Worker),
		"delivery_session_key": strings.TrimSpace(spec.DeliverySessionKey),
		"retry_of_job_id":      strings.TrimSpace(spec.RetryOfJobID),
		"role_name":            strings.TrimSpace(spec.RoleName),
		"model_tier":           strings.TrimSpace(spec.ModelTier),
		"attempt":              attempt,
		"max_attempts":         maxAttempts,
		"timeout_seconds":      timeoutSeconds,
	}); err != nil {
		return nil, err
	}

	if strings.TrimSpace(spec.Worker) != "" || strings.TrimSpace(spec.ModelTier) != "" || strings.TrimSpace(spec.RoleName) != "" {
		if err := s.AppendEvidence(jobID, evidence.EventBackendModel, "selected", "selected backend/model", map[string]any{
			"backend":    strings.TrimSpace(spec.Worker),
			"model_tier": strings.TrimSpace(spec.ModelTier),
			"role":       strings.TrimSpace(spec.RoleName),
		}); err != nil {
			log.Printf("[evidence] warning: failed to append backend/model evidence for job %s: %v", jobID, err)
		}
	}
	if strings.TrimSpace(spec.Branch) != "" || strings.TrimSpace(spec.WorktreePath) != "" {
		if err := s.AppendEvidence(jobID, evidence.EventWorkspace, "selected", "selected branch/worktree", map[string]any{
			"branch":        strings.TrimSpace(spec.Branch),
			"worktree_path": strings.TrimSpace(spec.WorktreePath),
		}); err != nil {
			log.Printf("[evidence] warning: failed to append workspace evidence for job %s: %v", jobID, err)
		}
	}

	return s.store.GetJob(jobID)
}

func (s *JobService) run(ctx context.Context, job *storage.Job, spec JobSpec, runner JobRunner, active *activeJob) {
	defer active.cancel()

	if err := s.store.MarkJobRunning(job.JobID); err != nil {
		log.Printf("[jobs] failed to mark %s running: %v", job.JobID, err)
		s.unregisterCancel(job.JobID)
		return
	}
	if err := s.AppendEvent(job.JobID, JobEventStarted, job.Description, nil); err != nil {
		log.Printf("[jobs] failed to persist start event for %s: %v", job.JobID, err)
		s.unregisterCancel(job.JobID)
		return
	}

	started := time.Now()
	result, runErr := runner(ctx, job, s)
	if runErr == nil && ctx.Err() == nil {
		artifactRoots := s.configuredArtifactRoots()
		if len(spec.ArtifactRoots) > 0 {
			artifactRoots = spec.ArtifactRoots
		}
		if len(result.ArtifactRoots) > 0 {
			artifactRoots = result.ArtifactRoots
		}
		if isRoleJob(job) {
			result.Artifacts = roleProofArtifacts(result, artifactRoots)
		}
		for _, artifact := range result.Artifacts {
			if err := s.addArtifact(job.JobID, artifact, artifactRoots); err != nil {
				runErr = fmt.Errorf("persist artifact %q: %w", artifact.Name, err)
				break
			}
		}
	}

	names := s.summarizeTrace(job.JobID)

	// Serialize the terminal transition with cancellation so a successful
	// runner cannot overwrite a cancellation that already took effect.
	s.mu.Lock()
	defer s.mu.Unlock()
	defer delete(s.active, job.JobID)
	ctxErr := ctx.Err()
	if runErr == nil {
		runErr = ctxErr
	}
	if s.observer != nil {
		durationMS := time.Since(started).Milliseconds()
		// Publish the metric after the terminal state and ledger event.
		defer s.observer.ObserveTask(job.JobID, job.SessionKey, runErr == nil, result.Tokens, durationMS, job.Attempt, names)
	}
	if runErr == nil {
		if err := s.recordTerminal(job.JobID, JobEventSucceeded, result.Summary, nil, func() error {
			return s.store.MarkJobSucceeded(job.JobID, result.Summary)
		}); err != nil {
			log.Printf("[jobs] failed to record terminal state for %s: %v", job.JobID, err)
		}
		return
	}

	cancelRequested := active.cancelRequested || errors.Is(ctxErr, context.Canceled)
	if !cancelRequested {
		if storedJob, err := s.store.GetJob(job.JobID); err == nil && storedJob != nil {
			cancelRequested = storedJob.CancelRequested
		}
	}
	timedOut := errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(runErr, context.DeadlineExceeded)

	var budgetErr *delegation.BudgetExceededError
	var preflightErr *PreflightFailure

	switch {
	case cancelRequested || (errors.Is(runErr, context.Canceled) && !timedOut):
		if timedOut {
			runErr = context.Canceled
		}
		if err := s.recordTerminal(job.JobID, JobEventCancelled, runErr.Error(), nil, func() error {
			return s.store.MarkJobCancelled(job.JobID, runErr.Error())
		}); err != nil {
			log.Printf("[jobs] failed to record terminal state for %s: %v", job.JobID, err)
		}
	case errors.As(runErr, &preflightErr):
		if err := s.recordTerminal(job.JobID, JobEventPreflightFailed, preflightErr.Error(), preflightErr.eventPayload(), func() error {
			return s.store.MarkJobPreflightFailed(job.JobID, preflightErr.Error())
		}); err != nil {
			log.Printf("[jobs] failed to record terminal state for %s: %v", job.JobID, err)
		}
	case errors.As(runErr, &budgetErr):
		summary := budgetErr.Report.Summary
		if summary == "" {
			summary = result.Summary
		}
		if err := s.recordTerminal(job.JobID, JobEventBudgetExceeded, budgetErr.Error(), map[string]any{
			"limit_reason":    string(budgetErr.Reason),
			"tool_calls_used": budgetErr.Report.ToolCallsUsed,
			"tool_call_max":   budgetErr.Report.ToolCallMax,
		}, func() error {
			return s.store.MarkJobBudgetExceeded(job.JobID, summary, string(budgetErr.Reason))
		}); err != nil {
			log.Printf("[jobs] failed to record terminal state for %s: %v", job.JobID, err)
		}
	case timedOut:
		if err := s.recordTerminal(job.JobID, JobEventTimedOut, runErr.Error(), nil, func() error {
			return s.store.MarkJobTimedOut(job.JobID, runErr.Error())
		}); err != nil {
			log.Printf("[jobs] failed to record terminal state for %s: %v", job.JobID, err)
		}
	default:
		if err := s.recordTerminal(job.JobID, JobEventFailed, runErr.Error(), nil, func() error {
			return s.store.MarkJobFailed(job.JobID, runErr.Error())
		}); err != nil {
			log.Printf("[jobs] failed to record terminal state for %s: %v", job.JobID, err)
		}
	}
}

// recordTerminal publishes a job's terminal state in the order that keeps the
// evidence trail trustworthy: the lifecycle event — and the evidence row
// mirrored from it — is written BEFORE the public status flips.
//
// The previous order marked the status first. Anything watching for a terminal
// status could therefore observe a finished job whose terminal evidence did not
// exist yet, and a crash inside that window lost the evidence permanently while
// the job still read as succeeded. CI met it as a flake (#10): on the slower
// runner the window was wide enough for the final_decision assertion to run
// first, and the late mirror write then hit an already-removed test temp
// directory, which is where the "disk I/O error" and "no such table:
// evidence_events" warnings came from. Both symptoms are this one ordering.
//
// A mark failure after a successful event write leaves the job looking unfinished
// rather than finished-without-evidence. That is the better failure: it is
// visible and recoverable, whereas a silently evidence-less terminal job
// corrupts the audit trail without anyone noticing.
func (s *JobService) recordTerminal(jobID string, eventType JobEventType, message string, payload any, mark func() error) error {
	if err := s.AppendEvent(jobID, eventType, message, payload); err != nil {
		// Keep going: the durable status matters more than the observability
		// record, and losing both is strictly worse than losing one.
		log.Printf("[jobs] failed to persist %s event for %s: %v", eventType, jobID, err)
	}
	return mark()
}

func (s *JobService) unregisterCancel(jobID string) {
	s.mu.Lock()
	delete(s.active, jobID)
	s.mu.Unlock()
}

func (s *JobService) configuredArtifactRoots() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.artifactRoots...)
}

func (s *JobService) artifactProducer(jobID string) string {
	if s != nil && s.store != nil && strings.TrimSpace(jobID) != "" {
		if job, err := s.store.GetJob(jobID); err == nil && job != nil {
			if roleName := strings.TrimSpace(job.RoleName); roleName != "" {
				return "role:" + roleName
			}
			if worker := strings.TrimSpace(job.Worker); worker != "" {
				return "worker:" + worker
			}
			if kind := strings.TrimSpace(job.Kind); kind != "" {
				return kind
			}
		}
	}
	if strings.TrimSpace(jobID) != "" {
		return "job:" + strings.TrimSpace(jobID)
	}
	return "job"
}

func artifactMetadataPayload(existing any, proof artifactview.Metadata) (map[string]any, error) {
	payload, err := metadataObject(existing)
	if err != nil {
		return nil, err
	}
	if payload == nil {
		payload = make(map[string]any)
	}
	if proof.Kind != "" {
		payload["kind"] = proof.Kind
	}
	if proof.NormalizedPath != "" {
		payload["normalized_path"] = proof.NormalizedPath
	}
	if proof.SizeBytes != nil {
		payload["size_bytes"] = *proof.SizeBytes
	}
	if proof.SHA256 != "" {
		payload["sha256"] = proof.SHA256
	}
	if proof.Producer != "" {
		payload["producer"] = proof.Producer
	}
	if proof.CreatedAt != "" {
		payload["created_at"] = proof.CreatedAt
	}
	return payload, nil
}

func metadataObject(existing any) (map[string]any, error) {
	if existing == nil {
		return nil, nil
	}
	if raw, ok := existing.(string); ok {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil, nil
		}
		var object map[string]any
		if err := json.Unmarshal([]byte(raw), &object); err == nil && object != nil {
			return object, nil
		}
		return map[string]any{"source_metadata": raw}, nil
	}
	if object, ok := existing.(map[string]any); ok {
		copy := make(map[string]any, len(object))
		for k, v := range object {
			copy[k] = v
		}
		return copy, nil
	}
	raw, err := json.Marshal(existing)
	if err != nil {
		return nil, fmt.Errorf("marshal artifact metadata: %w", err)
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err == nil && object != nil {
		return object, nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, fmt.Errorf("decode artifact metadata: %w", err)
	}
	return map[string]any{"source_metadata": value}, nil
}

func marshalPayload(payload any) (string, error) {
	if payload == nil {
		return "", nil
	}
	if s, ok := payload.(string); ok {
		return s, nil
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal payload: %w", err)
	}
	return string(b), nil
}

func newJobID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("job-%d-%x", time.Now().UnixNano(), b)
}

// summarizeTrace writes one bounded timeline entry before the final decision.
func (s *JobService) summarizeTrace(id string) []string {
	calls, err := s.store.ListToolInvocationsForJob(id)
	if err != nil {
		log.Printf("[jobs] read tool traces for %s: %v", id, err)
	}
	names := make([]string, 0, len(calls))
	failures := 0
	last := ""
	for _, c := range calls {
		names = append(names, c.ToolName)
		if c.Status == "error" {
			failures++
			last = c.ErrorText
		}
	}
	status := "ok"
	summary := fmt.Sprintf("Tool calls: %d, errors: %d", len(names), failures)
	if failures > 0 {
		status = "error"
		summary += ". Last error: " + last
	}
	if err != nil {
		status = "unavailable"
		summary = "Tool trace unavailable"
	}
	if err := s.AppendEvidence(id, evidence.EventTraceSummary, status, summary, map[string]any{"tool_calls": len(names), "errors": failures, "last_error": last}); err != nil {
		log.Printf("[jobs] write trace summary for %s: %v", id, err)
	}
	return names
}
