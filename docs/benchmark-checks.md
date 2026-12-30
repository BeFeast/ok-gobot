# Evolution benchmark inputs

Add one level-two Checks heading to a benchmark Markdown file. Its body is
a single YAML list (no code fence). Each item has one key and a non-empty
string value. Quote strings that YAML could interpret as other types.

    ## Checks

    - output-contains: 'done'
    - output-regex: '^done [0-9]+$'
    - artifact-file-exists: 'result/report.txt'

The assertions describe a case-sensitive substring, a Go regular expression
on the output, and a slash-separated file path relative to the run's artifact
directory. Use single quotes to preserve regex backslashes. The loader checks
syntax only. The executor must enforce artifact containment at access time.

List each eligible filename (including .md) exactly once in benchmarks/splits.yaml.
Both held_in and held_out must be non-empty. LoadBenchmarkSplits preserves list
order and returns no tasks on error. A missing Checks section produces a warning
and excludes the task. An empty or invalid section is an error even on an
unlisted task. The legacy rubric evaluator does not consume these splits.
