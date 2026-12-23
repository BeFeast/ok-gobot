package cron

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"

	"ok-gobot/internal/delegation"
	"ok-gobot/internal/redact"
	"ok-gobot/internal/role"
	"ok-gobot/internal/rolejob"
	"ok-gobot/internal/runtime"
	"ok-gobot/internal/shellcmd"
	"ok-gobot/internal/storage"
)

const defaultJobTimeout = 15 * time.Minute

// ErrNoFutureRun is returned when a cron expression yields no future run time.
var ErrNoFutureRun = errors.New("cron expression has no future run time")

// JobExecutor is called when an LLM-type cron job fires.
// budget is non-nil when the cron job originates from a role manifest with
// budget fields; the executor should pass it through to the agent runtime.
//
// A nil error means the run finished and its output reached the chat. When the
// run finished but its output did not, the executor returns an
// *OutputDeliveryError, or ErrNoOutput if there was nothing to send. Both count
// as a successful run in the durable job; any other error is a failed run.
type JobExecutor func(ctx context.Context, job storage.CronJob, budget *delegation.Job) error

// ExecResultNotifier is called after an exec-type job finishes to deliver results.
// Retained for legacy mode when no JobService is configured. It returns an error
// when the message did not reach the chat.
type ExecResultNotifier func(chatID int64, message string) error

// ReportDeliverer sends a standardized report to a chat after a job completes.
// It returns an error when the report did not reach the chat.
type ReportDeliverer func(chatID int64, report JobReport) error

// Scheduler manages cron jobs.
type Scheduler struct {
	cron               *cron.Cron
	store              *storage.Store
	executor           JobExecutor
	notifier           ExecResultNotifier
	deliverer          ReportDeliverer
	jobService         *runtime.JobService
	roleAgentSubmitter rolejob.AgentSubmitter
	workerSelector     *runtime.WorkerSelector // optional: cost-tier resolution for scheduled role jobs
	artifactRoots      []string
	manifests          map[string]*role.Manifest // role name → manifest (budget lookup)
	jobs               map[int64]cron.EntryID
	native             map[string][]cron.EntryID // in-memory entries by owner group
	mu                 sync.RWMutex
	running            bool
	// stopDone is closed when the latest Stop has finished waiting for
	// running jobs; concurrent Stop calls wait on it too.
	stopDone chan struct{}
	// execAllowedForChat reports whether a job of this chat may run host
	// commands: exec rows fire and role runs get host-command tools only
	// when it returns true. Nil denies. It is read without s.mu, so a job
	// firing while Stop holds the lock cannot block on it.
	execAllowedForChat atomic.Pointer[func(chatID int64) bool]
	// scheduleParser and now are optional test hooks; nil uses nativeParser.Parse and time.Now.
	scheduleParser func(string) (cron.Schedule, error)
	now            func() time.Time
	// receiptRecorded is an optional test hook called after each receipt write.
	receiptRecorded func()
}

// NewScheduler creates a new cron scheduler.
func NewScheduler(store *storage.Store, executor JobExecutor) *Scheduler {
	return &Scheduler{
		cron:     cron.New(cron.WithSeconds()),
		store:    store,
		executor: executor,
		jobs:     make(map[int64]cron.EntryID),
		native:   make(map[string][]cron.EntryID),
	}
}

// nativeParser matches the seconds-enabled parser used by cron.WithSeconds and
// accepts a CRON_TZ= prefix.
var nativeParser = cron.NewParser(cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

func (s *Scheduler) parseSchedule(expression string) (cron.Schedule, error) {
	if s.scheduleParser != nil {
		return s.scheduleParser(expression)
	}
	return nativeParser.Parse(expression)
}

func (s *Scheduler) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// ReplaceNativeJobs swaps every in-memory entry registered under group for one
// entry per spec, all running fn. Native entries are not persisted: their
// owner re-registers them at startup and whenever its schedule changes. All
// specs are validated before anything is removed, so an invalid spec leaves
// the previous schedule in place. An empty specs list clears the group.
func (s *Scheduler) ReplaceNativeJobs(group string, specs []string, fn func()) error {
	schedules := make([]cron.Schedule, 0, len(specs))
	for _, spec := range specs {
		schedule, err := nativeParser.Parse(spec)
		if err != nil {
			return fmt.Errorf("invalid cron spec %q: %w", spec, err)
		}
		schedules = append(schedules, schedule)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range s.native[group] {
		s.cron.Remove(id)
	}
	ids := make([]cron.EntryID, 0, len(schedules))
	job := cron.FuncJob(func() {
		if s.estopBlocksFire() {
			log.Print("native cron job skipped: estop active or unreadable")
			return
		}
		fn()
	})
	for _, schedule := range schedules {
		ids = append(ids, s.cron.Schedule(schedule, job))
	}
	if len(ids) == 0 {
		delete(s.native, group)
	} else {
		s.native[group] = ids
	}
	return nil
}

// NativeNextRun returns the earliest next activation among the group's
// entries, or the zero time when the group has none (or the scheduler has not
// started yet).
func (s *Scheduler) NativeNextRun(group string) time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var next time.Time
	for _, id := range s.native[group] {
		entry := s.cron.Entry(id)
		if entry.Next.IsZero() {
			continue
		}
		if next.IsZero() || entry.Next.Before(next) {
			next = entry.Next
		}
	}
	return next
}

// SetNotifier sets the callback for legacy exec-type job result delivery.
func (s *Scheduler) SetNotifier(n ExecResultNotifier) {
	s.notifier = n
}

// SetJobService enables durable job tracking for every cron fire.
func (s *Scheduler) SetJobService(js *runtime.JobService) {
	s.jobService = js
}

// SetReportDeliverer sets the callback for standardized report delivery.
func (s *Scheduler) SetReportDeliverer(d ReportDeliverer) {
	s.deliverer = d
}

// SetRoleAgentSubmitter wires the agent runtime used to execute scheduled role
// jobs. When set, role-tagged cron tasks run through the same durable role job
// runner used by manual /role_run invocations, persisting real worker output
// and artifacts instead of a stub "completed task" summary.
func (s *Scheduler) SetRoleAgentSubmitter(sub rolejob.AgentSubmitter) {
	s.mu.Lock()
	s.roleAgentSubmitter = sub
	s.mu.Unlock()
}

// SetExecAllowedForChat wires the rule that decides whether a chat's jobs may
// run host commands: exec rows fire and role runs get host-command tools only
// for chats it accepts. Nil (the default) denies everywhere.
func (s *Scheduler) SetExecAllowedForChat(fn func(chatID int64) bool) {
	if fn == nil {
		s.execAllowedForChat.Store(nil)
		return
	}
	s.execAllowedForChat.Store(&fn)
}

func (s *Scheduler) execAllowed(chatID int64) bool {
	fn := s.execAllowedForChat.Load()
	return fn != nil && (*fn)(chatID)
}

// SetWorkerSelector wires cost-tier resolution for scheduled role jobs.
// Nil keeps tiers disabled.
func (s *Scheduler) SetWorkerSelector(selector *runtime.WorkerSelector) {
	s.mu.Lock()
	s.workerSelector = selector
	s.mu.Unlock()
}

func (s *Scheduler) getWorkerSelector() *runtime.WorkerSelector {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.workerSelector
}

// SetArtifactRoots configures the allow-listed roots for role-job artifacts.
// Scheduled role runs pass these to the role runner so file:// references
// resolved from tool output get validated against the operator's policy.
func (s *Scheduler) SetArtifactRoots(roots []string) {
	s.mu.Lock()
	s.artifactRoots = append([]string(nil), roots...)
	s.mu.Unlock()
}

// Start begins the scheduler.
func (s *Scheduler) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil
	}
	s.running = true
	s.mu.Unlock()

	// Load existing jobs from database
	if err := s.loadJobs(); err != nil {
		log.Printf("Warning: failed to load cron jobs: %v", err)
	}

	// Start the cron scheduler
	s.cron.Start()

	// Wait for context cancellation
	go func() {
		<-ctx.Done()
		s.Stop()
	}()

	log.Println("Cron scheduler started")
	return nil
}

// Stop halts the scheduler and waits for running jobs to finish. It does not
// hold s.mu while it waits: a role job that is just starting takes s.mu to read
// its manifest, and holding the lock here would make shutdown wait forever.
// Concurrent calls (the context watcher from Start and an explicit Stop) all
// return only after the running jobs have finished.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if !s.running {
		done := s.stopDone
		s.mu.Unlock()
		if done != nil {
			<-done
		}
		return
	}
	s.running = false
	done := make(chan struct{})
	s.stopDone = done
	s.mu.Unlock()

	ctx := s.cron.Stop()
	<-ctx.Done()
	close(done)
	log.Println("Cron scheduler stopped")
}

// loadJobs loads all enabled jobs from the database.
func (s *Scheduler) loadJobs() error {
	jobs, err := s.store.GetCronJobs()
	if err != nil {
		return err
	}

	loaded := 0
	disabled := 0
	for _, job := range jobs {
		if err := s.scheduleJob(job); err != nil {
			if errors.Is(err, ErrNoFutureRun) {
				disabled++
				continue
			}
			log.Printf("Failed to schedule job %d: %v", job.ID, err)
			continue
		}
		loaded++
	}

	if disabled > 0 {
		log.Printf("Loaded %d cron jobs (%d expired auto-disabled)", loaded, disabled)
	} else {
		log.Printf("Loaded %d cron jobs", loaded)
	}
	return nil
}

// scheduleJob adds a job to the scheduler.
func (s *Scheduler) scheduleJob(job storage.CronJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scheduleJobLocked(job)
}

// scheduleJobLocked adds a job to the scheduler. The caller holds s.mu.
func (s *Scheduler) scheduleJobLocked(job storage.CronJob) error {
	// Remove existing entry if present
	if entryID, ok := s.jobs[job.ID]; ok {
		s.cron.Remove(entryID)
		delete(s.jobs, job.ID)
	}

	schedule, err := s.parseSchedule(job.Expression)
	if err != nil {
		return fmt.Errorf("invalid cron expression: %w", err)
	}

	next := schedule.Next(s.nowTime())
	if next.IsZero() {
		if err := s.store.ToggleCronJob(job.ID, false); err != nil {
			log.Printf("cron job %d: failed to disable expired schedule: %v", job.ID, err)
		} else {
			log.Printf("cron job %d (%q) has no future run time; auto-disabled", job.ID, job.Expression)
		}
		return ErrNoFutureRun
	}

	// Create the cron function
	jobCopy := job // Capture for closure
	timeout := defaultJobTimeout
	if jobCopy.TimeoutSeconds > 0 {
		timeout = time.Duration(jobCopy.TimeoutSeconds) * time.Second
	}

	var scheduledID cron.EntryID
	scheduledID = s.cron.Schedule(schedule, cron.FuncJob(func() {
		if s.estopBlocksFire() {
			log.Printf("cron job %d skipped: estop active or unreadable", jobCopy.ID)
			s.recordSkip(jobCopy, skipEstop)
			return
		}
		// Rows of type exec run a shell command. They may have been stored
		// before the operator-only rule existed, so check at every fire,
		// on both the durable and the legacy path.
		if jobCopy.Type == "exec" && !s.execAllowed(jobCopy.ChatID) {
			log.Printf("cron job %d (exec) skipped: exec jobs run only for the operator's chat", jobCopy.ID)
			s.recordSkip(jobCopy, skipExecDenied)
			return
		}
		logCronFire(jobCopy)

		if s.jobService != nil {
			s.fireDurable(jobCopy, timeout)
		} else {
			s.fireLegacy(jobCopy, timeout)
		}

		s.afterJobFire(jobCopy.ID, &scheduledID, schedule)
	}))

	s.jobs[job.ID] = scheduledID
	if err := s.store.UpdateCronJobNextRun(job.ID, next.UTC().Format(time.RFC3339)); err != nil {
		log.Printf("cron job %d: failed to persist next_run: %v", job.ID, err)
	}
	return nil
}

// afterJobFire updates persisted next_run after a job fires, or auto-disables
// the job when its schedule yields no future occurrence.
func (s *Scheduler) afterJobFire(jobID int64, expectedEntry *cron.EntryID, schedule cron.Schedule) {
	s.mu.Lock()
	defer s.mu.Unlock()

	currentEntry, ok := s.jobs[jobID]
	if !ok || currentEntry != *expectedEntry {
		return
	}

	entry := s.cron.Entry(currentEntry)
	next := entry.Next
	if next.IsZero() && schedule != nil {
		// When a job is invoked directly without s.cron running, entry.Next is
		// unpopulated; consult the schedule directly before disabling.
		next = schedule.Next(s.nowTime())
	}
	if next.IsZero() {
		s.cron.Remove(currentEntry)
		delete(s.jobs, jobID)
		if err := s.store.ToggleCronJob(jobID, false); err != nil {
			log.Printf("cron job %d: failed to auto-disable after final run: %v", jobID, err)
		} else {
			log.Printf("cron job %d: no future run time after firing; auto-disabled", jobID)
		}
		return
	}

	if err := s.store.UpdateCronJobNextRun(jobID, next.UTC().Format(time.RFC3339)); err != nil {
		log.Printf("cron job %d: failed to update next_run: %v", jobID, err)
	}
}

func (s *Scheduler) estopBlocksFire() bool {
	enabled, err := s.store.IsEmergencyStopEnabled()
	return enabled || err != nil
}

// fireDurable creates a durable runtime.Job for the cron fire and delivers a
// standardized report on completion.
func (s *Scheduler) fireDurable(cronJob storage.CronJob, timeout time.Duration) {
	var (
		roleName     string
		roleManifest *role.Manifest
		roleSubmit   rolejob.AgentSubmitter
		artifactDirs []string
	)
	if name := roleNameFromTask(cronJob.Task); name != "" {
		roleName = name
		s.mu.RLock()
		roleManifest = s.manifests[name]
		roleSubmit = s.roleAgentSubmitter
		artifactDirs = append([]string(nil), s.artifactRoots...)
		s.mu.RUnlock()
	}

	// Preferred path: role manifest + agent runtime available → reuse the
	// durable role job runner that powers /role_run.
	if roleManifest != nil && roleSubmit != nil {
		s.fireRoleDurable(cronJob, timeout, roleName, roleManifest, roleSubmit, artifactDirs)
		return
	}

	kind := "cron_exec"
	if cronJob.Type != "exec" {
		kind = "cron_llm"
	}

	// Look up manifest to populate budget fields for role jobs even when the
	// dedicated runner is not wired in.
	var maxToolCalls int
	if roleManifest != nil {
		maxToolCalls = roleManifest.MaxToolCalls
		if roleManifest.MaxDuration > 0 {
			timeout = roleManifest.MaxDuration
		}
	}

	// output holds the LLM executor's own delivery outcome; it stays empty for
	// exec jobs, whose output travels in the report.
	output := &outputOutcome{}
	runner := func(ctx context.Context, job *storage.Job, svc *runtime.JobService) (runtime.JobRunResult, error) {
		if cronJob.Type == "exec" {
			return s.runExec(ctx, cronJob)
		}
		return s.runLLM(ctx, cronJob, output)
	}

	start := time.Now()
	job, err := s.jobService.StartDetached(context.Background(), runtime.JobSpec{
		Kind:         kind,
		Worker:       "cron_scheduler",
		Description:  cronJobDescription(cronJob),
		Timeout:      timeout,
		MaxToolCalls: maxToolCalls,
		RoleName:     roleName,
	}, s.guardDurableFire(runner))

	if err != nil {
		log.Printf("Cron job %d: failed to create durable job: %v", cronJob.ID, err)
		// Fall back to legacy execution on job creation failure
		s.fireLegacy(cronJob, timeout)
		return
	}

	// Wait for the durable job to reach a terminal state, then deliver the report.
	go s.waitAndDeliver(cronJob, job.JobID, start, roleManifest, output)
}

// fireRoleDurable runs a scheduled role through the shared rolejob.AgentJobRunner
// so the worker output, artifacts, and budget fields match a manual /role_run.
func (s *Scheduler) fireRoleDurable(cronJob storage.CronJob, timeout time.Duration, roleName string, manifest *role.Manifest, submitter rolejob.AgentSubmitter, artifactRoots []string) {
	opts := rolejob.Options{
		SessionKey:    fmt.Sprintf("cron:role:%s:%d", roleName, cronJob.ID),
		Worker:        manifest.Worker,
		ChatID:        cronJob.ChatID,
		ArtifactRoots: artifactRoots,
		Selector:      s.getWorkerSelector(),
		ExecAllowed:   s.execAllowed(cronJob.ChatID),
	}
	// Timeout precedence lives in rolejob.JobSpec (explicit > manifest >
	// tier > fallback). The scheduler only distinguishes an explicit cron
	// timeout_seconds from its own default: the default rides FallbackTimeout
	// so it cannot shorten pre-existing schedules to JobSpec's 5m, while the
	// tier budget still applies when nothing else is set.
	if cronJob.TimeoutSeconds > 0 {
		opts.Timeout = timeout
	} else {
		opts.FallbackTimeout = timeout
	}
	spec, err := rolejob.JobSpec(manifest, opts)
	if err != nil {
		// manifest is non-nil here (guarded by the fireDurable caller); this
		// branch is defensive in case rolejob.JobSpec gains other failure modes.
		log.Printf("Cron job %d: rolejob.JobSpec failed: %v", cronJob.ID, err)
		s.fireLegacy(cronJob, timeout)
		return
	}
	spec.Kind = "cron_role"
	spec.Worker = strings.TrimSpace(spec.Worker)
	if spec.Worker == "" {
		spec.Worker = "cron_scheduler"
	}
	spec.Description = fmt.Sprintf("schedule #%d: role:%s", cronJob.ID, roleName)

	runner := rolejob.AgentJobRunner(submitter, manifest, "", opts)

	start := time.Now()
	job, err := s.jobService.StartDetached(context.Background(), spec, s.guardDurableFire(runner))
	if err != nil {
		log.Printf("Cron job %d: failed to create durable role job: %v", cronJob.ID, err)
		s.fireLegacy(cronJob, timeout)
		return
	}

	go s.waitAndDeliver(cronJob, job.JobID, start, manifest, &outputOutcome{})
}

// Recheck estop after the job has registered with JobService. A fire that
// passed the schedule guard just before estop may have missed the sweep.
func (s *Scheduler) guardDurableFire(runner runtime.JobRunner) runtime.JobRunner {
	return func(ctx context.Context, job *storage.Job, svc *runtime.JobService) (runtime.JobRunResult, error) {
		if err := ctx.Err(); err != nil {
			return runtime.JobRunResult{}, err
		}
		if s.estopBlocksFire() {
			return runtime.JobRunResult{}, fmt.Errorf("estop active or unreadable: %w", context.Canceled)
		}
		return runner(ctx, job, svc)
	}
}

// waitAndDeliver polls for the durable job to complete, delivers a report and
// records the delivery receipt.
// manifest is non-nil when the cron task originates from a role; the report
// template is then applied so scheduled role deliveries match manual runs.
func (s *Scheduler) waitAndDeliver(cronJob storage.CronJob, jobID string, start time.Time, manifest *role.Manifest, output *outputOutcome) {
	var finished *storage.Job
	for {
		j, err := s.store.GetJob(jobID)
		if err != nil {
			log.Printf("Cron job %d: failed to poll durable job %s: %v", cronJob.ID, jobID, err)
			s.recordRun(cronJob, start, time.Now(), storage.CronRun{
				Status: storage.CronRunError,
				Error:  fmt.Sprintf("result unknown: polling durable job %s failed: %v", jobID, err),
			})
			return
		}
		if j != nil && isTerminal(j.Status) {
			finished = j
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	finishedAt := time.Now()

	summary := finished.Summary
	if rendered := renderRoleReport(manifest, finished, start); rendered != "" {
		summary = rendered
	}

	report := JobReport{
		CronJobID:   cronJob.ID,
		Expression:  cronJob.Expression,
		Task:        cronJob.Task,
		JobType:     cronJob.Type,
		Status:      finished.Status,
		LimitReason: finished.LimitReason,
		Summary:     summary,
		Error:       finished.Error,
		Duration:    time.Since(start),
		JobID:       finished.JobID,
	}

	if cronJob.Type == "" {
		report.JobType = "llm"
	}
	if manifest != nil {
		report.JobType = "role"
	}

	reportErr := s.deliver(cronJob.ChatID, report)
	s.recordRun(cronJob, start, finishedAt, durableReceipt(report, output, reportErr))
}

// renderRoleReport applies the manifest's report_template to a finished role job.
// Returns "" when there is no template, no manifest, or the job did not succeed.
// Template render errors are logged but do not break delivery; the raw worker
// summary remains the fallback. start should be the job start time so that the
// {{.Date}} field reflects when the work ran, not when the report is rendered
// (matters for jobs that straddle midnight).
func renderRoleReport(manifest *role.Manifest, finished *storage.Job, start time.Time) string {
	if manifest == nil || finished == nil {
		return ""
	}
	if manifest.ReportTemplate == "" {
		return ""
	}
	if finished.Status != string(runtime.JobStatusSucceeded) {
		return ""
	}

	dateRef := start
	if dateRef.IsZero() {
		dateRef = time.Now()
	}
	summary := strings.TrimSpace(finished.Summary)
	data := map[string]string{
		"Summary": summary,
		"Body":    summary,
		"Title":   manifest.Name,
		"Date":    dateRef.UTC().Format("2006-01-02"),
		"JobID":   finished.JobID,
		"Role":    manifest.Name,
	}
	rendered, err := manifest.RenderReport(data)
	if err != nil {
		log.Printf("[roles] render report template for %q failed: %v", manifest.Name, err)
		return ""
	}
	return strings.TrimSpace(rendered)
}

// fireLegacy executes the cron job directly without durable job tracking. When
// the task originates from a registered role manifest the manifest's delegation
// budget (MaxToolCalls, MemoryPolicy, tool allowlist, etc.) is forwarded to the
// executor so role constraints are still enforced if the durable-runner path
// fails (e.g. StartDetached errors) and we fall through to here.
func (s *Scheduler) fireLegacy(cronJob storage.CronJob, timeout time.Duration) {
	if s.estopBlocksFire() {
		log.Printf("cron job %d skipped: estop active or unreadable", cronJob.ID)
		s.recordSkip(cronJob, skipEstop)
		return
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if cronJob.Type == "exec" {
		result, runErr, deliveryErr := s.executeExecJob(ctx, cronJob)
		s.recordRun(cronJob, start, time.Now(), legacyReceipt(ctx, result, runErr, deliveryErr))
		return
	}

	output := &outputOutcome{}
	result, err := s.runLLM(ctx, cronJob, output)
	if err != nil {
		log.Printf("Cron job %d failed: %v", cronJob.ID, err)
	}
	// This path sends no failure report, so only the run's own output counts.
	deliveryErr, sent := output.get()
	if !sent {
		deliveryErr = errNoFailureReport
	}
	s.recordRun(cronJob, start, time.Now(), legacyReceipt(ctx, result.Summary, err, deliveryErr))
}

// runExec wraps shell execution as a JobRunner for durable jobs.
func (s *Scheduler) runExec(ctx context.Context, cronJob storage.CronJob) (runtime.JobRunResult, error) {
	result, err := runExecCommand(ctx, cronJob.Task)

	if err != nil {
		return runtime.JobRunResult{Summary: result}, fmt.Errorf("exec failed: %w", err)
	}

	var artifacts []runtime.JobArtifactSpec
	if result != "" {
		artifacts = append(artifacts, runtime.JobArtifactSpec{
			Name:     "output.txt",
			Type:     "exec_output",
			MimeType: "text/plain",
			Content:  result,
		})
	}

	return runtime.JobRunResult{
		Summary:   result,
		Artifacts: artifacts,
	}, nil
}

// runLLM runs the LLM executor. When the run itself finished, output receives
// the delivery outcome of its message.
func (s *Scheduler) runLLM(ctx context.Context, cronJob storage.CronJob, output *outputOutcome) (runtime.JobRunResult, error) {
	if s.executor == nil {
		return runtime.JobRunResult{}, fmt.Errorf("no LLM executor configured")
	}

	// Look up manifest budget for role-originated tasks.
	var budget *delegation.Job
	if name := roleNameFromTask(cronJob.Task); name != "" {
		s.mu.RLock()
		m := s.manifests[name]
		s.mu.RUnlock()
		if m != nil {
			j := m.ToDelegationJob()
			budget = &j
		}
	}

	err := s.executor(ctx, cronJob, budget)
	var deliveryErr *OutputDeliveryError
	switch {
	case errors.As(err, &deliveryErr):
		log.Printf("Cron job %d: output not delivered: %v", cronJob.ID, redactCronText(deliveryErr.Error()))
		output.set(deliveryErr)
		return runtime.JobRunResult{
			Summary: fmt.Sprintf("ran task, but its output was not delivered: %s", cronJob.Task),
		}, nil
	case errors.Is(err, ErrNoOutput):
		output.set(ErrNoOutput)
	case err != nil:
		return runtime.JobRunResult{}, err
	default:
		output.set(nil)
	}

	return runtime.JobRunResult{
		Summary: fmt.Sprintf("completed task: %s", cronJob.Task),
	}, nil
}

// deliver sends a report through the configured deliverer, falling back to the
// legacy notifier. It returns nil only when the report reached the chat.
func (s *Scheduler) deliver(chatID int64, report JobReport) error {
	if chatID == 0 {
		return errNoTargetChat
	}

	if s.deliverer != nil {
		return s.deliverer(chatID, report)
	}

	// Fall back to legacy notifier with formatted message
	return s.notify(chatID, report.FormatTelegram())
}

func (s *Scheduler) notify(chatID int64, message string) error {
	if chatID == 0 {
		return errNoTargetChat
	}
	if s.notifier == nil {
		return errNoDeliverer
	}
	return s.notifier(chatID, message)
}

// logCronFire logs that a cron job fired. Only id and type: the task may carry
// secrets inline.
func logCronFire(job storage.CronJob) {
	log.Printf("Executing cron job %d (type=%s)", job.ID, job.Type)
}

// redactCronText masks secrets in a cron task or its output before it reaches
// the journal or the durable job description, as the exec tool does.
func redactCronText(s string) string {
	return redact.Redact(redact.Assignments(s))
}

// cronJobDescription is the durable job description for a fired cron job,
// built from the redacted task.
func cronJobDescription(cronJob storage.CronJob) string {
	return fmt.Sprintf("schedule #%d: %s", cronJob.ID, redactCronText(cronJob.Task))
}

func runExecCommand(ctx context.Context, task string) (string, error) {
	cmd := shellcmd.New(ctx, "bash", "-c", task)
	output, err := cmd.CombinedOutput()
	_ = cmd.KillGroup()
	result := strings.TrimSpace(string(output))
	if errors.Is(err, exec.ErrWaitDelay) {
		return strings.TrimSpace(result + "\n[cron] background process output stopped"), nil
	}
	return result, err
}

// executeExecJob runs a shell command directly without LLM (legacy path). It
// returns the command output, the run error and the delivery error.
func (s *Scheduler) executeExecJob(ctx context.Context, job storage.CronJob) (result string, runErr, deliveryErr error) {
	result, err := runExecCommand(ctx, job.Task)
	if err != nil {
		log.Printf("Cron exec job %d failed: %v\nOutput: %s", job.ID, err, redactCronText(result))
		msg := fmt.Sprintf("Cron job #%d failed: %v\n\n%s", job.ID, err, result)
		if len(msg) > 4000 {
			msg = msg[:4000] + "\n...(truncated)"
		}
		return result, err, s.notify(job.ChatID, msg)
	}

	log.Printf("Cron exec job %d completed. Output: %d bytes", job.ID, len(result))
	if result == "" {
		return "", nil, ErrNoOutput
	}
	msg := fmt.Sprintf("Cron job #%d completed:\n\n%s", job.ID, result)
	if len(msg) > 4000 {
		msg = msg[:4000] + "\n...(truncated)"
	}
	return result, nil, s.notify(job.ChatID, msg)
}

// AddJob creates and schedules a new job.
func (s *Scheduler) AddJob(expression, task string, chatID int64) (int64, error) {
	// Validate cron expression
	schedule, err := s.parseSchedule(expression)
	if err != nil {
		return 0, fmt.Errorf("invalid cron expression: %w", err)
	}
	if schedule.Next(s.nowTime()).IsZero() {
		return 0, ErrNoFutureRun
	}

	// Save to database
	jobID, err := s.store.SaveCronJob(expression, task, chatID)
	if err != nil {
		return 0, fmt.Errorf("failed to save job: %w", err)
	}

	// Schedule the job
	job := storage.CronJob{
		ID:         jobID,
		Expression: expression,
		Task:       task,
		ChatID:     chatID,
		Enabled:    true,
	}

	if err := s.scheduleJob(job); err != nil {
		// Clean up on failure
		s.store.DeleteCronJob(jobID)
		return 0, err
	}

	return jobID, nil
}

// AddExecJob creates and schedules a new exec-type job.
func (s *Scheduler) AddExecJob(expression, task string, chatID int64, timeoutSeconds int) (int64, error) {
	schedule, err := s.parseSchedule(expression)
	if err != nil {
		return 0, fmt.Errorf("invalid cron expression: %w", err)
	}
	if schedule.Next(s.nowTime()).IsZero() {
		return 0, ErrNoFutureRun
	}

	jobID, err := s.store.SaveCronJobFull(expression, task, chatID, "exec", timeoutSeconds)
	if err != nil {
		return 0, fmt.Errorf("failed to save job: %w", err)
	}

	job := storage.CronJob{
		ID:             jobID,
		Expression:     expression,
		Task:           task,
		ChatID:         chatID,
		Enabled:        true,
		Type:           "exec",
		TimeoutSeconds: timeoutSeconds,
	}

	if err := s.scheduleJob(job); err != nil {
		s.store.DeleteCronJob(jobID)
		return 0, err
	}

	return jobID, nil
}

// RemoveJob removes a scheduled job. The row and the cron entry go under one
// lock, so a concurrent ToggleJob cannot re-add an entry for a deleted row.
func (s *Scheduler) RemoveJob(jobID int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.store.DeleteCronJob(jobID); err != nil {
		return err
	}
	if entryID, ok := s.jobs[jobID]; ok {
		s.cron.Remove(entryID)
		delete(s.jobs, jobID)
	}
	return nil
}

// ToggleJob enables or disables a job and keeps the stored row and the
// in-memory schedule in step. It holds s.mu while it reads the row, writes it
// and updates the cron entry, so a concurrent toggle or remove cannot leave
// SQLite and the cron entries disagreeing.
func (s *Scheduler) ToggleJob(jobID int64, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	job, err := s.findJob(jobID)
	if err != nil {
		return err
	}
	if err := s.store.ToggleCronJob(jobID, enabled); err != nil {
		return err
	}

	if !enabled {
		if entryID, ok := s.jobs[jobID]; ok {
			s.cron.Remove(entryID)
			delete(s.jobs, jobID)
		}
		return nil
	}

	job.Enabled = true
	if err := s.scheduleJobLocked(job); err != nil {
		// The job has no cron entry now: store it as disabled so the row
		// does not claim a schedule that does not exist.
		if !errors.Is(err, ErrNoFutureRun) {
			if rbErr := s.store.ToggleCronJob(jobID, false); rbErr != nil {
				log.Printf("cron: job %d: restore enabled=false after failed schedule: %v", jobID, rbErr)
			}
		}
		return err
	}
	return nil
}

// findJob returns the stored job with the given id, enabled or not.
func (s *Scheduler) findJob(jobID int64) (storage.CronJob, error) {
	jobs, err := s.store.GetAllCronJobs()
	if err != nil {
		return storage.CronJob{}, err
	}
	for _, job := range jobs {
		if job.ID == jobID {
			return job, nil
		}
	}
	return storage.CronJob{}, fmt.Errorf("job %d not found", jobID)
}

// ListJobs returns the enabled jobs.
func (s *Scheduler) ListJobs() ([]storage.CronJob, error) {
	return s.store.GetCronJobs()
}

// ListAllJobs returns every stored job, paused ones included.
func (s *Scheduler) ListAllJobs() ([]storage.CronJob, error) {
	return s.store.GetAllCronJobs()
}

// GetCronRuns returns a job's delivery receipts, newest first.
func (s *Scheduler) GetCronRuns(jobID int64, limit int) ([]storage.CronRun, error) {
	return s.store.GetCronRuns(jobID, limit)
}

// GetLatestCronRunsByJob returns the newest delivery receipt of each job.
func (s *Scheduler) GetLatestCronRunsByJob() (map[int64]storage.CronRun, error) {
	return s.store.GetLatestCronRunsByJob()
}

// GetNextRun returns the next run time for a job.
func (s *Scheduler) GetNextRun(jobID int64) (time.Time, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entryID, ok := s.jobs[jobID]
	if !ok {
		return time.Time{}, fmt.Errorf("job not found")
	}

	entry := s.cron.Entry(entryID)
	if entry.Next.IsZero() {
		return time.Time{}, ErrNoFutureRun
	}
	return entry.Next, nil
}

func isTerminal(status string) bool {
	switch status {
	case "succeeded", "failed", "cancelled", "timed_out", "budget_exceeded", "preflight_failed":
		return true
	}
	return false
}
