package gateway

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

// Risk is the capability tier of a tool call. Higher tiers include lower ones.
type Risk int

const (
	// RiskUnset in ToolPolicy.MaxRisk means "no ceiling".
	RiskUnset Risk = iota
	// RiskReadOnly covers calls that only inspect local state.
	RiskReadOnly
	// RiskMutating covers calls that change state or contact people.
	RiskMutating
	// RiskPrivileged covers shell, network and unknown tools.
	RiskPrivileged
)

func (r Risk) String() string {
	switch r {
	case RiskReadOnly:
		return "read_only"
	case RiskMutating:
		return "mutating"
	case RiskPrivileged:
		return "shell_network"
	default:
		return "unset"
	}
}

// ToolPolicy restricts tool calls. The zero value allows everything.
// Allow and Deny hold case-insensitive tool names or path.Match patterns
// ("tessera_*", "*"). Deny wins over Allow; an empty Allow permits every tool.
type ToolPolicy struct {
	Allow   []string
	Deny    []string
	MaxRisk Risk
}

func (p ToolPolicy) validate() error {
	for _, pattern := range append(append([]string(nil), p.Allow...), p.Deny...) {
		if strings.TrimSpace(pattern) == "" {
			return fmt.Errorf("empty tool pattern")
		}
		if _, err := path.Match(normalizeTool(pattern), ""); err != nil {
			return fmt.Errorf("invalid tool pattern %q: %w", pattern, err)
		}
	}
	if p.MaxRisk < RiskUnset || p.MaxRisk > RiskPrivileged {
		return fmt.Errorf("invalid max risk %d", p.MaxRisk)
	}
	return nil
}

// clone detaches the policy from slices the caller may still modify.
func (p ToolPolicy) clone() ToolPolicy {
	p.Allow = append([]string(nil), p.Allow...)
	p.Deny = append([]string(nil), p.Deny...)
	return p
}

// deny returns why the policy blocks the call, or "" when it is allowed.
func (p ToolPolicy) deny(tool string, risk Risk) string {
	if matchesTool(p.Deny, tool) {
		return "tool is on the deny list"
	}
	if len(p.Allow) > 0 && !matchesTool(p.Allow, tool) {
		return "tool is not on the allow list"
	}
	if p.MaxRisk != RiskUnset && risk > p.MaxRisk {
		return fmt.Sprintf("risk tier %s exceeds the allowed tier %s", risk, p.MaxRisk)
	}
	return ""
}

func matchesTool(patterns []string, tool string) bool {
	for _, pattern := range patterns {
		if ok, err := path.Match(normalizeTool(pattern), tool); err == nil && ok {
			return true
		}
	}
	return false
}

func normalizeTool(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

type toolRisk struct {
	base    Risk
	readOps []string // operations that lower the call to RiskReadOnly
}

var toolRisks = map[string]toolRisk{
	"grep":            {base: RiskReadOnly},
	"memory_search":   {base: RiskReadOnly},
	"memory_get":      {base: RiskReadOnly},
	"session_search":  {base: RiskReadOnly},
	"session_get":     {base: RiskReadOnly},
	"recommend_roles": {base: RiskReadOnly},

	"tessera_inbox_list":     {base: RiskReadOnly},
	"tessera_inbox_get":      {base: RiskReadOnly},
	"tessera_attention_list": {base: RiskReadOnly},
	"tessera_attention_get":  {base: RiskReadOnly},

	"file":     {base: RiskMutating, readOps: []string{"read"}},
	"obsidian": {base: RiskMutating, readOps: []string{"read", "list", "search"}},
	"patch":    {base: RiskMutating},
	"message":  {base: RiskMutating},

	"tessera_inbox_capture":   {base: RiskMutating},
	"tessera_attention_reply": {base: RiskMutating},
	"tessera_attention_ack":   {base: RiskMutating},

	// A cron job may run shell commands and outlives the current run.
	"cron": {base: RiskPrivileged, readOps: []string{"list", "help"}},
}

// ClassifyTool returns the risk tier of a call. arguments is the raw JSON the
// model produced. Tools missing from the table, including every shell and
// network tool, are RiskPrivileged. A call counts as a read only when its
// operation is unambiguous, because tools differ in which field they honour.
func ClassifyTool(tool, arguments string) Risk {
	entry, ok := toolRisks[normalizeTool(tool)]
	if !ok {
		return RiskPrivileged
	}
	if len(entry.readOps) == 0 {
		return entry.base
	}

	var args map[string]any
	if json.Unmarshal([]byte(arguments), &args) != nil {
		return entry.base
	}
	operation, found := "", 0
	for _, key := range []string{"input", "to", "command", "operation", "action"} {
		if value, ok := args[key]; ok {
			found++
			operation, _ = value.(string)
		}
	}
	if found == 1 {
		for _, op := range entry.readOps {
			if operation == op {
				return RiskReadOnly
			}
		}
	}
	return entry.base
}
