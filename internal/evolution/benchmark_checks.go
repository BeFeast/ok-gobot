package evolution

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

type BenchmarkCheckKind string

const (
	OutputContains     BenchmarkCheckKind = "output-contains"
	OutputRegex        BenchmarkCheckKind = "output-regex"
	ArtifactFileExists BenchmarkCheckKind = "artifact-file-exists"
)

type BenchmarkCheck struct {
	Kind  BenchmarkCheckKind
	Value string
}

type CheckedBenchmarkTask struct {
	BenchmarkTask
	Checks []BenchmarkCheck
}

type BenchmarkSplits struct {
	HeldIn  []CheckedBenchmarkTask
	HeldOut []CheckedBenchmarkTask
}

// LoadBenchmarkSplits returns the frozen task order for each split. Unlike the
// legacy rubric loader, it requires a complete, disjoint partition.
func LoadBenchmarkSplits(dir string) (BenchmarkSplits, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return BenchmarkSplits{}, err
	}
	tasks := make(map[string]CheckedBenchmarkTask)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".md") {
			continue
		}
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		if err != nil {
			return BenchmarkSplits{}, err
		}
		content := string(data)
		checks, err := parseBenchmarkChecks(content)
		if err != nil {
			return BenchmarkSplits{}, fmt.Errorf("%s: Checks: %w", path, err)
		}
		if len(checks) == 0 {
			log.Printf("[evolution] warning: skipping %s without Checks", path)
		}
		tasks[name] = CheckedBenchmarkTask{parseBenchmarkTask(name, content, path), checks}
	}

	path := filepath.Join(dir, "splits.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return BenchmarkSplits{}, err
	}
	var manifest struct {
		HeldIn  []yaml.Node `yaml:"held_in"`
		HeldOut []yaml.Node `yaml:"held_out"`
	}
	if err := decodeBenchmarkYAML(data, &manifest); err != nil {
		return BenchmarkSplits{}, fmt.Errorf("%s: %w", path, err)
	}
	assigned := make(map[string]string)
	resolve := func(split string, names []yaml.Node) ([]CheckedBenchmarkTask, error) {
		var selected []CheckedBenchmarkTask
		for _, node := range names {
			name := node.Value
			if node.ShortTag() != "!!str" {
				return nil, fmt.Errorf("%s: expected task filename at line %d", split, node.Line)
			}
			task, ok := tasks[name]
			if !ok {
				return nil, fmt.Errorf("%s: unknown task %q", split, name)
			}
			if len(task.Checks) == 0 {
				return nil, fmt.Errorf("%s: task %q has no Checks", split, name)
			}
			if prev, ok := assigned[name]; ok {
				return nil, fmt.Errorf("%s: task %q already assigned to %s", split, name, prev)
			}
			assigned[name] = split
			selected = append(selected, task)
		}
		if len(selected) == 0 {
			return nil, fmt.Errorf("%s: empty split", split)
		}
		return selected, nil
	}
	in, err := resolve("held_in", manifest.HeldIn)
	if err != nil {
		return BenchmarkSplits{}, err
	}
	out, err := resolve("held_out", manifest.HeldOut)
	if err != nil {
		return BenchmarkSplits{}, err
	}
	for name, task := range tasks {
		if len(task.Checks) > 0 && assigned[name] == "" {
			return BenchmarkSplits{}, fmt.Errorf("task %q missing from both splits", name)
		}
	}
	return BenchmarkSplits{HeldIn: in, HeldOut: out}, nil
}

func decodeBenchmarkYAML(data []byte, dst any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("expected a single YAML document")
	}
	return nil
}

func parseBenchmarkChecks(content string) ([]BenchmarkCheck, error) {
	var checks []BenchmarkCheck
	for _, section := range strings.Split("\n"+content, "\n## ")[1:] {
		title, body, _ := strings.Cut(section, "\n")
		if !strings.EqualFold(strings.TrimSpace(title), "Checks") {
			continue
		}
		if checks != nil {
			return nil, fmt.Errorf("duplicate section")
		}
		var items []yaml.Node
		if err := decodeBenchmarkYAML([]byte(body), &items); err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return nil, fmt.Errorf("expected a non-empty list")
		}
		for i, item := range items {
			if item.Kind != yaml.MappingNode || len(item.Content) != 2 {
				return nil, fmt.Errorf("check %d: expected one assertion", i+1)
			}
			key, value := item.Content[0], item.Content[1]
			if value.Kind != yaml.ScalarNode || value.ShortTag() != "!!str" || strings.TrimSpace(value.Value) == "" {
				return nil, fmt.Errorf("check %d: expected a non-empty string", i+1)
			}
			check := BenchmarkCheck{BenchmarkCheckKind(key.Value), value.Value}
			switch check.Kind {
			case OutputContains:
			case OutputRegex:
				if _, err := regexp.Compile(check.Value); err != nil {
					return nil, fmt.Errorf("check %d: %w", i+1, err)
				}
			case ArtifactFileExists:
				if !fs.ValidPath(check.Value) || check.Value == "." || strings.ContainsAny(check.Value, "\\:\x00") {
					return nil, fmt.Errorf("check %d: invalid relative artifact path %q", i+1, check.Value)
				}
			default:
				return nil, fmt.Errorf("check %d: unknown assertion %q", i+1, key.Value)
			}
			checks = append(checks, check)
		}
	}
	return checks, nil
}
