package evolution

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ok-gobot/internal/ai"
	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/config"
	"ok-gobot/internal/evidence"
	"ok-gobot/internal/reliability"
	"ok-gobot/internal/storage"
)

const Accept = "accept"

type Executor struct {
	Store         *storage.Store
	Client        ai.Client
	Backend       string
	SoulPath      string
	BenchmarksDir string
	Attempts      int
}

type Rates struct {
	HeldIn  float64 `json:"held_in"`
	HeldOut float64 `json:"held_out"`
}

type GateResult struct {
	Decision        string  `json:"decision"`
	DeltaHeldIn     float64 `json:"delta_held_in"`
	DeltaHeldOut    float64 `json:"delta_held_out"`
	Baseline        Rates   `json:"baseline"`
	Candidate       Rates   `json:"candidate"`
	CandidateSHA256 string  `json:"candidate_sha256"`
	markdown        string
}

type splitReports struct {
	HeldIn  reliability.Report
	HeldOut reliability.Report
}

func (r splitReports) rates() Rates {
	rate := func(s reliability.Summary) float64 { return float64(s.Passed) / float64(s.Total) }
	return Rates{rate(r.HeldIn.Summary), rate(r.HeldOut.Summary)}
}

func compare(b, c Rates) GateResult {
	r := GateResult{Baseline: b, Candidate: c, DeltaHeldIn: c.HeldIn - b.HeldIn, DeltaHeldOut: c.HeldOut - b.HeldOut}
	switch {
	case r.DeltaHeldIn < 0:
		r.Decision = "regressed_held_in"
	case r.DeltaHeldOut < 0:
		r.Decision = "regressed_held_out"
	case r.DeltaHeldIn > 0 || r.DeltaHeldOut > 0:
		r.Decision = Accept
	default:
		r.Decision = "no_improvement"
	}
	return r
}

// Run publishes JSON last. A failed rerun must not leave a previous acceptance.
func (g Executor) Run(ctx context.Context, dir string) (GateResult, error) {
	var zero GateResult
	if strings.TrimSpace(dir) == "" {
		return zero, fmt.Errorf("candidate directory is required")
	}
	for _, name := range []string{"gate-report.json", "gate-report.md"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			return zero, err
		}
	}
	// Manual evaluation remains available when the automatic loop is disabled.
	reason, err := CheckStage(true, g.Store, "gate")
	if err != nil {
		return zero, fmt.Errorf("check gate state: %w", err)
	}
	if reason != "" {
		return zero, fmt.Errorf("gate skipped (%s)", reason)
	}
	data, err := readCandidate(dir)
	if err != nil {
		return zero, err
	}
	result, err := g.evaluate(ctx, data)
	if err != nil {
		return zero, err
	}
	current, err := readCandidate(dir)
	if err != nil {
		return zero, err
	}
	if current != data {
		return zero, fmt.Errorf("candidate changed during evaluation")
	}
	report, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return zero, err
	}
	if err := publish(dir, "gate-report.md", []byte(result.markdown)); err != nil {
		return zero, err
	}
	if err := publish(dir, "gate-report.json", report); err != nil {
		return zero, err
	}
	return result, nil
}

// The apply workflow consumes candidate.md. Also allow a standalone
// HARNESS.md, but never approve a different document than apply would read.
func readCandidate(dir string) (string, error) {
	candidate, err := os.ReadFile(filepath.Join(dir, "candidate.md"))
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	harness, herr := os.ReadFile(filepath.Join(dir, "HARNESS.md"))
	if err != nil {
		return string(harness), herr
	}
	if herr != nil && !os.IsNotExist(herr) {
		return "", herr
	}
	if herr == nil && string(candidate) != string(harness) {
		return "", fmt.Errorf("candidate.md and HARNESS.md differ")
	}
	return string(candidate), nil
}

func publish(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, ".gate-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}

func (g Executor) evaluate(ctx context.Context, doc string) (GateResult, error) {
	var zero GateResult
	if err := bootstrap.ValidateHarnessDoc(doc); err != nil {
		return zero, fmt.Errorf("candidate HARNESS.md: %w", err)
	}
	splits, err := LoadBenchmarkSplits(g.BenchmarksDir)
	if err != nil {
		return zero, fmt.Errorf("benchmark splits: %w", err)
	}
	if g.Attempts <= 0 {
		return zero, fmt.Errorf("evolution.gate_attempts must be positive")
	}
	active, err := bootstrap.NewLoader(g.SoulPath)
	if err != nil {
		return zero, err
	}
	baseline, err := g.baseline(ctx, active.Files["HARNESS.md"], splits)
	if err != nil {
		return zero, fmt.Errorf("baseline: %w", err)
	}
	candidate, err := g.score(ctx, "candidate", doc, splits)
	if err != nil {
		return zero, fmt.Errorf("candidate: %w", err)
	}
	result := compare(baseline.rates(), candidate.rates())
	var md strings.Builder
	fmt.Fprintf(&md, "# Evolution gate\n\ndecision: `%s`\n\n| Split | Baseline | Candidate | Δ (pp) |\n|---|---:|---:|---:|\n", result.Decision)
	fmt.Fprintf(&md, "| held_in | %.2f%% | %.2f%% | %+.2f |\n| held_out | %.2f%% | %.2f%% | %+.2f |\n\n", 100*result.Baseline.HeldIn, 100*result.Candidate.HeldIn, 100*result.DeltaHeldIn, 100*result.Baseline.HeldOut, 100*result.Candidate.HeldOut, 100*result.DeltaHeldOut)
	md.WriteString("Small splits have coarse resolution. One task changes the pass rate by 100 / split size percentage points.\n\n")
	for _, report := range []reliability.Report{baseline.HeldIn, baseline.HeldOut, candidate.HeldIn, candidate.HeldOut} {
		md.WriteString(report.Markdown() + "\n")
	}
	result.markdown = md.String()
	result.CandidateSHA256 = digest([]byte(doc))
	payload, err := evidence.PayloadMap(result)
	if err != nil {
		return zero, err
	}
	err = g.Store.AddEvidenceEvent(evidence.Event{SessionKey: "evolution:gate", Type: evidence.EventGateResult, Status: result.Decision, Summary: result.Decision, Payload: payload})
	return result, err
}

func (g Executor) baseline(ctx context.Context, doc string, splits BenchmarkSplits) (splitReports, error) {
	var reports splitReports
	version, err := g.Store.GetLatestEvolutionVersion()
	if err != nil {
		return reports, err
	}
	// Include the actual prompt and frozen inputs even for unversioned workspaces.
	hash := sha256.New()
	if err := json.NewEncoder(hash).Encode([]any{"gate-v2", version, doc, g.Backend, g.Attempts, splits}); err != nil {
		return reports, err
	}
	key := fmt.Sprintf("%x", hash.Sum(nil))
	data, err := g.Store.EvolutionBaseline(key)
	if err != nil {
		return reports, err
	}
	if data != nil {
		if err := json.Unmarshal(data, &reports); err != nil {
			return reports, err
		}
		if reports.HeldIn.Summary.Total != len(splits.HeldIn) || reports.HeldOut.Summary.Total != len(splits.HeldOut) {
			return reports, fmt.Errorf("incomplete cached baseline")
		}
		return reports, nil
	}
	reports, err = g.score(ctx, "baseline", doc, splits)
	if err != nil {
		return reports, err
	}
	data, err = json.Marshal(reports)
	if err != nil {
		return reports, err
	}
	return reports, g.Store.SaveEvolutionBaseline(key, data)
}

func (g Executor) score(ctx context.Context, label, doc string, splits BenchmarkSplits) (splitReports, error) {
	var reports splitReports
	for _, split := range []struct {
		name   string
		tasks  []CheckedBenchmarkTask
		report *reliability.Report
	}{
		{"held_in", splits.HeldIn, &reports.HeldIn}, {"held_out", splits.HeldOut, &reports.HeldOut},
	} {
		r := split.report
		r.Name = label + " " + split.name
		r.GeneratedAt = time.Now().UTC()
		for _, task := range split.tasks {
			result, err := g.runTask(ctx, doc, task)
			if err != nil {
				return reports, fmt.Errorf("%s/%s: %w", split.name, task.Name, err)
			}
			r.Results = append(r.Results, result)
		}
		r.Summary = reliability.Summarize(r.Results)
	}
	return reports, nil
}

func NewExecutor(cfg *config.Config, store *storage.Store, client ai.Client) *Executor {
	return &Executor{Store: store, Client: client, Backend: strings.Join([]string{cfg.AI.Provider, cfg.AI.Model, cfg.AI.BaseURL, cfg.AI.DefaultThinking}, "\x00"), SoulPath: cfg.GetSoulPath(), BenchmarksDir: cfg.Evolution.BenchmarksDir, Attempts: cfg.Evolution.GateAttempts}
}
