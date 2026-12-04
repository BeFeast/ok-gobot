package cron

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"

	"ok-gobot/internal/storage"
)

// captureLog redirects the standard logger for the duration of fn. Not
// parallel: it swaps the global logger output.
func captureLog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()
	fn()
	return buf.String()
}

const cronSecret = "s3cr3tvalue"

func TestCronFireLogOmitsTask(t *testing.T) {
	job := storage.CronJob{ID: 7, Type: "exec", Task: "API_TOKEN=" + cronSecret + " ./sync.sh"}
	out := captureLog(t, func() { logCronFire(job) })
	if strings.Contains(out, cronSecret) {
		t.Fatalf("fire log leaks the secret: %q", out)
	}
	if !strings.Contains(out, "cron job 7") || !strings.Contains(out, "type=exec") {
		t.Fatalf("fire log lacks id/type: %q", out)
	}
}

func TestCronJobDescriptionRedactsTask(t *testing.T) {
	job := storage.CronJob{ID: 7, Type: "exec", Task: "API_TOKEN=" + cronSecret + " ./sync.sh"}
	desc := cronJobDescription(job)
	if strings.Contains(desc, cronSecret) {
		t.Fatalf("job description leaks the secret: %q", desc)
	}
	if !strings.Contains(desc, "schedule #7") || !strings.Contains(desc, "sync.sh") {
		t.Fatalf("job description lost its content: %q", desc)
	}
}

func TestCronExecFailureLogRedactsOutput(t *testing.T) {
	s := &Scheduler{}
	job := storage.CronJob{ID: 9, Type: "exec", Task: "echo API_TOKEN=" + cronSecret + "; exit 3"}
	out := captureLog(t, func() { s.executeExecJob(context.Background(), job) })
	if !strings.Contains(out, "Cron exec job 9 failed") {
		t.Fatalf("expected failure log line, got %q", out)
	}
	if strings.Contains(out, cronSecret) {
		t.Fatalf("failure log leaks the secret: %q", out)
	}
}
