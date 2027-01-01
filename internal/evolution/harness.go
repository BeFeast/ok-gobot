package evolution

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/evidence"
	"ok-gobot/internal/storage"
)

const harness = "HARNESS.md"

type Refusal struct{ Reason string }

func (r *Refusal) Error() string { return "evolution refused: " + r.Reason }

type manifest struct {
	Version int               `json:"version"`
	Parent  int               `json:"parent_version"`
	Files   map[string]string `json:"files"`
	Absent  bool              `json:"absent,omitempty"`
	Audit   string            `json:"audit_ref"`
	Report  json.RawMessage   `json:"gate_report"`
	Applied string            `json:"applied_sha256"`
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func readHarnessProposal(dir string) (map[string]string, GateResult, error) {
	var zero GateResult
	files := map[string]string{}
	for _, name := range []string{"gate-report.json", "audit.json", "candidate.md"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, zero, err
		}
		files[name] = string(data)
	}
	// JSON leaves missing and null float fields unchanged. A sentinel
	// distinguishes these from an explicit zero rate or delta.
	missing := math.NaN()
	missingRates := Rates{HeldIn: missing, HeldOut: missing}
	r := GateResult{DeltaHeldIn: missing, DeltaHeldOut: missing, Baseline: missingRates, Candidate: missingRates}
	if err := json.Unmarshal([]byte(files["gate-report.json"]), &r); err != nil {
		return nil, zero, fmt.Errorf("gate-report.json: %w", err)
	}
	if r.Decision != Accept {
		return nil, zero, fmt.Errorf("gate-report.json: decision %q is not accept", r.Decision)
	}
	if math.IsNaN(r.DeltaHeldIn) || math.IsNaN(r.DeltaHeldOut) {
		return nil, zero, errors.New("gate-report.json: missing split deltas")
	}
	for _, rate := range []float64{r.Baseline.HeldIn, r.Baseline.HeldOut, r.Candidate.HeldIn, r.Candidate.HeldOut} {
		if math.IsNaN(rate) || rate < 0 || rate > 1 {
			return nil, zero, errors.New("gate-report.json: missing or invalid pass rate")
		}
	}
	result := compare(r.Baseline, r.Candidate)
	if result.Decision != Accept {
		return nil, zero, fmt.Errorf("gate-report.json: split rates imply %s", result.Decision)
	}
	const deltaTolerance = 1e-9
	if math.Abs(r.DeltaHeldIn-result.DeltaHeldIn) > deltaTolerance || math.Abs(r.DeltaHeldOut-result.DeltaHeldOut) > deltaTolerance {
		return nil, zero, errors.New("gate-report.json: split deltas disagree with pass rates")
	}
	if r.CandidateSHA256 == "" {
		return nil, zero, errors.New("gate-report.json: missing candidate_sha256; rerun evolution gate")
	}
	if r.CandidateSHA256 != digest([]byte(files["candidate.md"])) {
		return nil, zero, errors.New("gate-report.json: candidate_sha256 does not match candidate.md; rerun evolution gate")
	}
	result.CandidateSHA256 = r.CandidateSHA256
	if !json.Valid([]byte(files["audit.json"])) {
		return nil, zero, errors.New("invalid audit.json")
	}
	if err := bootstrap.ValidateHarnessDoc(files["candidate.md"]); err != nil {
		return nil, zero, fmt.Errorf("candidate.md: %w", err)
	}
	return files, result, nil
}

func (e *Engine) live() (string, []byte, error) {
	if e.cfg.SoulPath == "" {
		return "", nil, errors.New("missing soul workspace")
	}
	path := filepath.Join(e.cfg.SoulPath, harness)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return path, nil, nil
	}
	return path, data, err
}

// ProposeHarness pins the complete inputs for asynchronous Telegram review.
func (e *Engine) ProposeHarness(dir string) error {
	e.cycle.Lock()
	defer e.cycle.Unlock()
	return e.proposeHarness(dir)
}

func (e *Engine) proposeHarness(dir string) error {
	reason, err := CheckStage(e.cfg.Enabled, e.store, "propose")
	if reason != "" {
		return errors.Join(&Refusal{reason}, err)
	}
	if err != nil {
		return err
	}
	files, result, err := readHarnessProposal(dir)
	if err != nil {
		return err
	}
	_, live, err := e.live()
	if err != nil {
		return err
	}
	base := string(live)
	if live == nil {
		base = bootstrap.DefaultHarness()
	}
	next := files["candidate.md"]
	if base == next {
		return errors.New("candidate already active")
	}
	// Bound the change conservatively by the entire changed span.
	a, b := []rune(base), []rune(next)
	total := max(len(a), 1)
	for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	candidate := &CandidateMutation{
		Directory: dir, Files: files, ConfigHash: digest(live),
		Patterns:          []string{"HARNESS.md"},
		PromptDiff:        "- " + string(a) + "\n+ " + string(b),
		PromptDiffPercent: float64(max(len(a), len(b))) / float64(total),
	}
	outcome, err := e.promote(candidate, result)
	if err != nil {
		return err
	}
	if outcome != "hold" {
		return &Refusal{outcome}
	}
	return nil
}

func (e *Engine) applyApproved(id int64, c *CandidateMutation, score float64) error {
	reason, err := CheckStage(e.cfg.Enabled, e.store, "apply")
	if reason != "" {
		return errors.Join(&Refusal{reason}, err)
	}
	if err != nil {
		return err
	}
	files, _, err := readHarnessProposal(c.Directory)
	if err != nil {
		return err
	}
	for name, content := range files {
		if content != c.Files[name] {
			return fmt.Errorf("%s changed since review", name)
		}
	}
	path, old, err := e.live()
	if err != nil {
		return err
	}
	if digest(old) != c.ConfigHash {
		return errors.New("HARNESS.md changed since review")
	}
	parent, err := e.store.GetLatestEvolutionVersion()
	if err != nil {
		return err
	}
	n, err := e.nextVersion()
	if err != nil {
		return err
	}
	if err = e.store.DecideProposal(id, "approve", time.Now()); err != nil {
		return err
	}
	if err = os.MkdirAll(e.cfg.EvolutionDir, 0700); err != nil {
		return err
	}
	// Retain recovery snapshots from failed attempts and never overwrite them.
	var dir string
	for {
		dir = filepath.Join(e.cfg.EvolutionDir, fmt.Sprintf("v%d", n))
		err = os.Mkdir(dir, 0700)
		if !os.IsExist(err) {
			break
		}
		n++
	}
	if err != nil {
		return err
	}
	next := []byte(files["candidate.md"])
	audit := []byte(files["audit.json"])
	m := manifest{
		Version: n, Absent: old == nil, Applied: digest(next),
		Files: map[string]string{harness: digest(old), "audit.json": digest(audit)},
		Audit: "audit.json", Report: json.RawMessage(files["gate-report.json"]),
	}
	if parent != nil {
		m.Parent = parent.Version
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	for name, data := range map[string][]byte{harness: old, "audit.json": audit, "manifest.json": raw} {
		if err = os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			return fmt.Errorf("incomplete snapshot %s: %w", dir, err)
		}
	}
	v := storage.EvolutionVersion{Version: n, ConfigHash: m.Applied, BenchmarkScore: score, Notes: c.Notes}
	if err = e.change(storage.EvolutionChange{Active: m.Parent, Version: v, ProposalID: id, ManifestHash: digest(raw)}, path, old, next); err != nil {
		return fmt.Errorf("apply failed (recovery snapshot %s): %w", dir, err)
	}
	e.setActive(n)
	return nil
}

// A nil document represents an absent workspace override.
func replace(path string, data []byte) error {
	if data == nil {
		err := os.Remove(path)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".harness-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (e *Engine) change(change storage.EvolutionChange, path string, old, next []byte) error {
	publish := func(flags storage.EvolutionFlags) error {
		// A stop can arrive while snapshotting. Recheck with the same Gate
		// while SQLite excludes concurrent flag writes, up to the rename.
		if change.ProposalID != 0 {
			if reason, err := Gate(e.cfg.Enabled, flags); reason != "" {
				return errors.Join(&Refusal{reason}, err)
			}
		}
		_, now, err := e.live()
		if err != nil {
			return err
		}
		if (now == nil) != (old == nil) || !bytes.Equal(old, now) {
			return errors.New("live HARNESS.md changed during operation")
		}
		return replace(path, next)
	}
	err := e.store.CommitEvolution(change, publish, func() error { return replace(path, old) })
	var refusal *Refusal
	if errors.As(err, &refusal) {
		return errors.Join(err, e.store.AddEvidenceEvent(evidence.Event{SessionKey: "evolution", Type: evidence.EventEvolutionSkipped, Payload: map[string]any{"stage": "apply", "reason": refusal.Reason}}))
	}
	return err
}

func (e *Engine) setActive(version int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.currentVersion = version
	e.productionFailures = 0
}

// Rollback restores the pre-apply snapshot of version (zero means latest).
// Recovery is deliberately independent of Gate.
func (e *Engine) Rollback(version int) (int, error) { return e.rollbackVersion(version, false) }

func (e *Engine) rollbackVersion(version int, automatic bool) (int, error) {
	e.cycle.Lock()
	defer e.cycle.Unlock()
	active, err := e.store.GetLatestEvolutionVersion()
	if err != nil {
		return 0, err
	}
	if active == nil {
		return 0, errors.New("no active evolution version")
	}
	if version == 0 {
		version = active.Version
	}
	if automatic && version != active.Version {
		return 0, errors.New("stale automatic rollback")
	}
	v, err := e.store.GetEvolutionVersion(version)
	if err != nil {
		return 0, err
	}
	if v == nil || v.RolledBackAt != "" {
		return 0, fmt.Errorf("v%d not on active history", version)
	}
	dir := filepath.Join(e.cfg.EvolutionDir, fmt.Sprintf("v%d", version))
	hash, err := e.store.EvolutionManifestHash(version)
	if err != nil {
		return 0, fmt.Errorf("no recovery snapshot for v%d: %w", version, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	var m manifest
	if err != nil || digest(raw) != hash || json.Unmarshal(raw, &m) != nil || m.Version != version {
		return 0, fmt.Errorf("snapshot integrity error: %s/manifest.json", dir)
	}
	data, err := os.ReadFile(filepath.Join(dir, harness))
	if err != nil || digest(data) != m.Files[harness] {
		return 0, fmt.Errorf("snapshot integrity error: %s/HARNESS.md", dir)
	}
	audit, err := os.ReadFile(filepath.Join(dir, "audit.json"))
	if err != nil || digest(audit) != m.Files["audit.json"] {
		return 0, fmt.Errorf("snapshot integrity error: %s/audit.json", dir)
	}
	if m.Absent {
		data = nil
	}
	path, old, err := e.live()
	if err != nil {
		return 0, err
	}
	if err = e.change(storage.EvolutionChange{Active: active.Version, Version: *v, Parent: m.Parent}, path, old, data); err != nil {
		return 0, err
	}
	e.setActive(m.Parent)
	return m.Parent, nil
}

func (e *Engine) LiveHash() (string, error) {
	_, data, err := e.live()
	if err != nil {
		return "", err
	}
	if data == nil {
		return "absent", nil
	}
	return digest(data), nil
}
