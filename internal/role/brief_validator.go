package role

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Fields that every opportunity entry must contain.
const (
	BriefFieldProblem  = "problem"
	BriefFieldSources  = "sources"
	BriefFieldFitScore = "fit_score"
	BriefFieldNextStep = "next_step"
)

// briefFieldOther marks a recognised label that is not validated. It still ends
// the previous field, so a link under "Handoff" never counts as a source.
const briefFieldOther = "other"

var requiredBriefFields = []string{
	BriefFieldProblem,
	BriefFieldSources,
	BriefFieldFitScore,
	BriefFieldNextStep,
}

// briefFieldLabels maps lower-case labels to fields. Unknown labels are treated
// as continuation text, so "Forum thread: https://..." stays inside Sources.
var briefFieldLabels = map[string]string{
	"problem":            BriefFieldProblem,
	"problem statement":  BriefFieldProblem,
	"source":             BriefFieldSources,
	"sources":            BriefFieldSources,
	"source url":         BriefFieldSources,
	"source urls":        BriefFieldSources,
	"evidence":           BriefFieldSources,
	"fit":                BriefFieldFitScore,
	"fit score":          BriefFieldFitScore,
	"next step":          BriefFieldNextStep,
	"concrete next step": BriefFieldNextStep,
	"score breakdown":    briefFieldOther,
	"scoring breakdown":  briefFieldOther,
	"handoff":            briefFieldOther,
	"handoff criteria":   briefFieldOther,
	"assets":             briefFieldOther,
	"risks":              briefFieldOther,
}

// BriefIssue describes one reason a brief was rejected.
type BriefIssue struct {
	// Opportunity is the entry's title, or empty for a brief-level issue.
	Opportunity string
	// Field is one of the BriefField constants, or empty for a brief-level issue.
	Field   string
	Message string
}

func (i BriefIssue) String() string {
	if i.Opportunity == "" {
		return i.Message
	}
	return fmt.Sprintf("%s: %s", i.Opportunity, i.Message)
}

// BriefValidationResult is the outcome of ValidateOpportunityBrief.
type BriefValidationResult struct {
	// Valid is true when there is at least one opportunity and no issues.
	Valid bool
	// OpportunityCount is the number of opportunity entries found.
	OpportunityCount int
	// SourcedCount is how many of them have at least one concrete source link.
	SourcedCount int
	Issues       []BriefIssue
}

type briefEntry struct {
	title  string
	fields map[string][]string
	// repeated lists fields that were declared more than once.
	repeated []string
}

var (
	briefHeadingRx = regexp.MustCompile(`^ {0,3}(#{1,6})\s+(.+)$`)
	// briefEntryRx matches an entry title such as "Opportunity 2: ..." or
	// "Opportunity: ...", but not "Opportunity Brief" or "Opportunities".
	briefEntryRx = regexp.MustCompile(`(?i)^opportunity\s*(?:#?\d+\b|[:–—-])`)
	// briefBoldEntryRx matches an entry title written in bold, optionally as a
	// list item, instead of as a heading.
	briefBoldEntryRx = regexp.MustCompile(`(?i)^\s*(?:(?:[-*+]|\d+[.)])\s+)?[*_]+(opportunity\s*(?:#?\d+\b|[:–—-]).*)$`)
	briefFieldRx     = regexp.MustCompile(`^\s*(?:(?:[-*+]|\d+[.)])\s+)?[*_]*([A-Za-z][A-Za-z ]*?)[*_]*\s*:[*_]*\s*(.*)$`)
	briefURLRx       = regexp.MustCompile("(?i)https?://[^\\s<>\"'`\\[\\]]+")
	briefScoreRx     = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*/\s*(\d+)`)
	briefLetterRx    = regexp.MustCompile(`\p{L}`)
)

// briefBoldLevel is the section level of a bold entry title. It is deeper than
// any heading, so every following section heading ends the entry.
const briefBoldLevel = 7

// ValidateOpportunityBrief checks the output of the opportunity-scout role.
// Each opportunity must state a problem, link at least one concrete source, give
// a fit score that names the matching asset, and propose a next step.
//
// The check is offline and deterministic. It proves that a source is cited, not
// that the page exists or supports the claim. A brief without opportunities is
// not valid; callers can recognise that case by OpportunityCount == 0.
func ValidateOpportunityBrief(markdown string) BriefValidationResult {
	entries := parseBriefEntries(markdown)
	result := BriefValidationResult{OpportunityCount: len(entries)}
	if len(entries) == 0 {
		result.Issues = append(result.Issues, BriefIssue{Message: "brief contains no opportunity entries"})
		return result
	}

	for _, entry := range entries {
		add := func(field, message string) {
			result.Issues = append(result.Issues, BriefIssue{Opportunity: entry.title, Field: field, Message: message})
		}
		for _, field := range requiredBriefFields {
			value := strings.Join(entry.fields[field], "\n")
			if field == BriefFieldSources {
				if hasConcreteSource(value) {
					result.SourcedCount++
				} else {
					add(field, "no concrete http(s) source link")
				}
				continue
			}
			if isPlaceholderText(value) {
				add(field, "missing "+strings.ReplaceAll(field, "_", " "))
				continue
			}
			if field == BriefFieldFitScore {
				if message := checkFitScore(value); message != "" {
					add(field, message)
				}
			}
		}
		for _, field := range entry.repeated {
			add(field, fmt.Sprintf("repeated %s; use one entry per opportunity", strings.ReplaceAll(field, "_", " ")))
		}
	}

	result.Valid = len(result.Issues) == 0
	return result
}

// parseBriefEntries splits a brief into opportunity entries. A section counts as
// an entry when its title says so, or when it states a problem or a fit score,
// so renaming a heading does not hide an opportunity from validation.
func parseBriefEntries(markdown string) []briefEntry {
	var entries []briefEntry
	current := briefEntry{fields: map[string][]string{}}
	level := 0
	field := ""
	explicit := false

	finish := func() {
		_, hasProblem := current.fields[BriefFieldProblem]
		_, hasScore := current.fields[BriefFieldFitScore]
		if explicit || hasProblem || hasScore {
			if current.title == "" {
				current.title = "Untitled opportunity"
			}
			entries = append(entries, current)
		}
	}
	start := func(title string, newLevel int, isEntry bool) {
		finish()
		current = briefEntry{title: cleanBriefText(title), fields: map[string][]string{}}
		level, field, explicit = newLevel, "", isEntry
	}
	open := func(name, value string) {
		if _, seen := current.fields[name]; seen && (name != BriefFieldSources && name != briefFieldOther) {
			current.repeated = append(current.repeated, name)
		}
		field = name
		current.fields[name] = append(current.fields[name], value)
	}

	for _, line := range strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			continue
		}
		if m := briefHeadingRx.FindStringSubmatch(line); m != nil {
			headingLevel, title := len(m[1]), cleanBriefText(m[2])
			if briefEntryRx.MatchString(title) {
				start(title, headingLevel, true)
				continue
			}
			nested := level > 0 && headingLevel > level
			if name, value, ok := matchBriefField(title); ok && nested {
				open(name, value)
				continue
			}
			if nested && explicit {
				field = "" // A subsection that is not a known field.
				continue
			}
			start(title, headingLevel, false)
			continue
		}
		if m := briefBoldEntryRx.FindStringSubmatch(line); m != nil {
			start(m[1], briefBoldLevel, true)
			continue
		}
		if m := briefFieldRx.FindStringSubmatch(line); m != nil {
			if name, ok := briefFieldLabels[strings.ToLower(strings.TrimSpace(m[1]))]; ok {
				open(name, m[2])
				continue
			}
		}
		if field != "" {
			current.fields[field] = append(current.fields[field], line)
		}
	}
	finish()
	return entries
}

// matchBriefField reads a heading as a field label, with or without a value.
func matchBriefField(title string) (name, value string, ok bool) {
	label, value, _ := strings.Cut(title, ":")
	name, ok = briefFieldLabels[strings.ToLower(strings.TrimSpace(label))]
	return name, strings.TrimSpace(value), ok
}

func cleanBriefText(s string) string {
	return strings.Trim(s, " \t*_#")
}

// isPlaceholderText reports whether s has no content beyond filler.
func isPlaceholderText(s string) bool {
	s = strings.ToLower(strings.Trim(strings.TrimSpace(s), " \t\n*_-–—.…`"))
	if strings.HasPrefix(s, "<") && strings.HasSuffix(s, ">") {
		return true
	}
	switch s {
	case "", "tbd", "todo", "n/a", "na", "none", "unknown":
		return true
	}
	return false
}

// checkFitScore returns a problem with the score, or "" when it is usable.
func checkFitScore(value string) string {
	loc := briefScoreRx.FindStringSubmatchIndex(value)
	if loc == nil {
		return "fit score is not a number out of a maximum, such as 7/10"
	}
	score, scoreErr := strconv.ParseFloat(value[loc[2]:loc[3]], 64)
	limit, limitErr := strconv.ParseFloat(value[loc[4]:loc[5]], 64)
	if scoreErr != nil || limitErr != nil || limit <= 0 || score > limit {
		return "fit score is out of range"
	}
	reason := value[:loc[0]] + value[loc[1]:]
	if isPlaceholderText(reason) || !briefLetterRx.MatchString(reason) {
		return "fit score does not name a matching user asset"
	}
	return ""
}

func hasConcreteSource(text string) bool {
	for _, raw := range briefURLRx.FindAllString(text, -1) {
		// Checked before trimming, which would hide a trailing ellipsis.
		if strings.Contains(raw, "...") || strings.Contains(raw, "…") {
			continue
		}
		if isConcreteSourceURL(strings.TrimRight(raw, ".,;:!?)}*_|")) {
			return true
		}
	}
	return false
}

// isConcreteSourceURL accepts links to a specific public page. It rejects home
// pages, reserved example domains and local or literal-IP hosts.
func isConcreteSourceURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if !strings.Contains(host, ".") || net.ParseIP(host) != nil {
		return false
	}
	for _, reserved := range []string{"example.com", "example.org", "example.net", "example", "invalid", "test", "localhost", "local"} {
		if host == reserved || strings.HasSuffix(host, "."+reserved) {
			return false
		}
	}
	return strings.Trim(u.Path, "/") != "" || u.RawQuery != ""
}
