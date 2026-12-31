package proposer

import (
	"fmt"
	"strings"
)

// unifiedDiff emits one zero-context hunk bounded by the common prefix and suffix.
func unifiedDiff(base, candidate string) string {
	oldLines, newLines := lines(base), lines(candidate)
	start := 0
	for start < min(len(oldLines), len(newLines)) && oldLines[start] == newLines[start] {
		start++
	}
	oldEnd, newEnd := len(oldLines), len(newLines)
	for oldEnd > start && newEnd > start && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}
	var out strings.Builder
	out.WriteString("--- a/HARNESS.md\n+++ b/HARNESS.md\n")
	fmt.Fprintf(&out, "@@ -%s +%s @@\n", hunkRange(start, oldEnd), hunkRange(start, newEnd))
	writeLines := func(prefix byte, lines []string) {
		for _, line := range lines {
			out.WriteByte(prefix)
			out.WriteString(line)
			if !strings.HasSuffix(line, "\n") {
				out.WriteString("\n\\ No newline at end of file\n")
			}
		}
	}
	writeLines('-', oldLines[start:oldEnd])
	writeLines('+', newLines[start:newEnd])
	return out.String()
}

func lines(text string) []string {
	parts := strings.SplitAfter(text, "\n")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

func hunkRange(start, end int) string {
	switch end - start {
	case 0:
		return fmt.Sprintf("%d,0", start)
	case 1:
		return fmt.Sprint(start + 1)
	default:
		return fmt.Sprintf("%d,%d", start+1, end-start)
	}
}
