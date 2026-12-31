package evolution

import "strings"

// BenchmarkTask is a parsed benchmark task file.
type BenchmarkTask struct {
	Name        string
	Description string
	Expected    string
	Rubric      string
	Path        string
}

// parseBenchmarkTask extracts fields from a benchmark markdown file.
// Expected format:
//
//	# Task Name
//	## Description
//	...
//	## Expected Output
//	...
//	## Scoring Rubric
//	...
func parseBenchmarkTask(name, content, path string) BenchmarkTask {
	task := BenchmarkTask{
		Name: strings.TrimSuffix(name, ".md"),
		Path: path,
	}

	sections := strings.Split(content, "\n## ")
	for i, section := range sections {
		if i == 0 {
			// First section: may contain the task name as H1
			lines := strings.SplitN(section, "\n", 2)
			if len(lines) > 0 {
				task.Name = strings.TrimPrefix(strings.TrimSpace(lines[0]), "# ")
			}
			if len(lines) > 1 {
				task.Description = strings.TrimSpace(lines[1])
			}
			continue
		}
		lower := strings.ToLower(section)
		switch {
		case strings.HasPrefix(lower, "description"):
			task.Description = strings.TrimSpace(section[len("description"):])
		case strings.HasPrefix(lower, "expected output"):
			task.Expected = strings.TrimSpace(section[len("expected output"):])
		case strings.HasPrefix(lower, "scoring rubric"):
			task.Rubric = strings.TrimSpace(section[len("scoring rubric"):])
		}
	}
	return task
}
