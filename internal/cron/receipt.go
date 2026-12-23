package cron

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"ok-gobot/internal/storage"
)

// ErrNoOutput is returned by a JobExecutor whose run finished without any
// output to send.
var ErrNoOutput = errors.New("run produced no output")

// OutputDeliveryError is returned by a JobExecutor whose run finished but whose
// output did not reach the chat.
type OutputDeliveryError struct{ Err error }

func (e *OutputDeliveryError) Error() string { return e.Err.Error() }
func (e *OutputDeliveryError) Unwrap() error { return e.Err }

var (
	errNoTargetChat    = errors.New("job has no target chat")
	errNoDeliverer     = errors.New("no message delivery configured")
	errNoFailureReport = errors.New("no failure report sent")
)

const (
	skipEstop      = "emergency stop active or unreadable"
	skipExecDenied = "exec jobs run only for the operator's chat"
)

// outputOutcome carries the delivery result of the executor's own message from
// the job goroutine to the one that writes the receipt.
type outputOutcome struct {
	mu   sync.Mutex
	done bool
	err  error
}

func (o *outputOutcome) set(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.done, o.err = true, err
}

// get reports the delivery error and whether the run got as far as having one.
func (o *outputOutcome) get() (err error, done bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.err, o.done
}

// durableReceipt builds the receipt of a durable job. If the executor finished
// and handled its own output, that decides Delivered: a status report that
// arrives does not make up for a lost answer. Otherwise the report is the
// message that carries the output or the failure.
func durableReceipt(report JobReport, output *outputOutcome, reportErr error) storage.CronRun {
	run := storage.CronRun{Summary: report.Summary, Error: report.Error}
	switch report.Status {
	case "succeeded":
		run.Status = storage.CronRunOK
	case "timed_out":
		run.Status = storage.CronRunTimeout
	default:
		run.Status = storage.CronRunError
		if run.Error == "" {
			run.Error = report.Status
			if report.LimitReason != "" {
				run.Error += ": " + report.LimitReason
			}
		}
	}
	deliveryErr := reportErr
	if err, done := output.get(); done {
		deliveryErr = err
	}
	return withDelivery(run, deliveryErr)
}

// legacyReceipt builds the receipt of a job that ran without a durable record.
func legacyReceipt(ctx context.Context, summary string, runErr, deliveryErr error) storage.CronRun {
	run := storage.CronRun{Status: storage.CronRunOK, Summary: summary}
	if runErr != nil {
		run.Status = storage.CronRunError
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(runErr, context.DeadlineExceeded) {
			run.Status = storage.CronRunTimeout
		}
		run.Error = runErr.Error()
	}
	return withDelivery(run, deliveryErr)
}

func withDelivery(run storage.CronRun, deliveryErr error) storage.CronRun {
	run.Delivered = deliveryErr == nil
	if deliveryErr != nil {
		if run.Error != "" {
			run.Error += "; "
		}
		run.Error += "not delivered: " + deliveryErr.Error()
	}
	return run
}

func (s *Scheduler) recordSkip(job storage.CronJob, reason string) {
	now := time.Now()
	s.recordRun(job, now, now, storage.CronRun{Status: storage.CronRunSkipped, Error: reason})
}

// recordRun persists the receipt of one fire. It must not take s.mu: ToggleJob
// and RemoveJob hold that lock during their own database writes. A failed write
// is logged and never affects the job.
func (s *Scheduler) recordRun(job storage.CronJob, start, finished time.Time, run storage.CronRun) {
	run.JobID, run.ChatID = job.ID, job.ChatID
	run.StartedAt, run.FinishedAt = start, finished
	if _, err := s.store.RecordCronRun(run); err != nil {
		log.Printf("cron job %d: failed to record delivery receipt: %v", job.ID, err)
	}
	if s.receiptRecorded != nil {
		s.receiptRecorded()
	}
}
