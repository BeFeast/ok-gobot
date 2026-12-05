package tools

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// CapabilityPolicy controls which capabilities an agent is allowed to exercise.
// A nil *CapabilityPolicy is fully permissive (backward compatible with no config).
type CapabilityPolicy struct {
	Shell                 bool     // Allow shell execution tools (local, ssh). Default: true.
	Network               bool     // Allow network tools (web_fetch, search, browser). Default: true.
	NetworkAllowlist      []string // Allowed public hostnames when Network is true. Empty = all public hosts allowed.
	AllowInternalNetworks bool     // Allow loopback/private/link-local IPs even when they would normally be blocked.
	Cron                  bool     // Allow cron scheduling. Default: true.
	MemoryWrite           bool     // Allow memory write tools. Default: true. Ready for future memory_capture tools.
	Spawn                 bool     // Allow sub-agent/job spawning (browser_task). Default: true.
	FilesystemRoots       []string // Allowed absolute filesystem paths. Empty = no restriction.
	FileReadOnly          bool     // Deny file/patch write operations.
}

// capabilitiesForTool maps tool names to the capabilities that govern them.
// A tool requires ALL listed capabilities to be allowed.
var capabilitiesForTool = map[string][]string{
	"local":           {"shell"},
	"exec":            {"shell"},
	"host_task":       {"shell", "spawn"},
	"ssh":             {"shell"},
	"web_fetch":       {"network"},
	"search":          {"network"},
	"browser":         {"network"},
	"frontend_verify": {"network"},
	"browser_task":    {"network", "spawn"},
	"deep_think":      {"spawn"},
	"cron":            {"cron"},
}

// CapabilityForTool returns the capabilities governing the named tool.
// Returns nil if the tool is not governed by any capability.
func CapabilityForTool(toolName string) []string {
	caps, ok := capabilitiesForTool[toolName]
	if !ok {
		return nil
	}
	out := make([]string, len(caps))
	copy(out, caps)
	return out
}

// IsAllowed reports whether the named capability is permitted.
func (p *CapabilityPolicy) IsAllowed(capability string) bool {
	switch capability {
	case "shell":
		return p.Shell
	case "network":
		return p.Network
	case "cron":
		return p.Cron
	case "memory_write":
		return p.MemoryWrite
	case "spawn":
		return p.Spawn
	default:
		return true
	}
}

// DeniedCapability returns the first denied capability for the named tool,
// or "" if the tool is fully allowed by capability checks.
func (p *CapabilityPolicy) DeniedCapability(toolName string) string {
	caps, ok := capabilitiesForTool[toolName]
	if !ok {
		return ""
	}
	for _, cap := range caps {
		if !p.IsAllowed(cap) {
			return cap
		}
	}
	return ""
}

// ApplyPolicy returns a new registry with tools wrapped according to the
// given capability policy. Tools denied by policy return ToolDenial on
// execution. File tools are wrapped for filesystem/write-scope restrictions.
// A nil policy returns the registry unchanged.
func ApplyPolicy(registry *Registry, policy *CapabilityPolicy) *Registry {
	if policy == nil {
		return registry
	}

	result := &Registry{tools: make(map[string]Tool)}
	for _, tool := range registry.List() {
		result.tools[tool.Name()] = wrapForPolicy(tool, policy)
	}
	return result
}

func wrapForPolicy(tool Tool, policy *CapabilityPolicy) Tool {
	name := tool.Name()

	// Boolean capability denial.
	if denied := policy.DeniedCapability(name); denied != "" {
		return wrapToolWithPolicyDenial(tool, denied)
	}

	// Network-capable tools always get the policy context. Even with an empty
	// allowlist, the policy controls internal network access and denial shape.
	switch name {
	case "web_fetch", "browser", "frontend_verify", "browser_task", "search":
		tool = wrapToolWithNetworkPolicy(tool, policy)
	}

	// File-specific restrictions.
	needsWriteGuard := (name == "file" || name == "patch") && policy.FileReadOnly
	needsRootsGuard := (name == "file" || name == "patch" || name == "grep") && len(policy.FilesystemRoots) > 0
	if needsWriteGuard || needsRootsGuard {
		return wrapToolWithFilePolicy(tool, policy)
	}

	return tool
}

// ---------------------------------------------------------------------------
// Policy denial guard — blocks the tool entirely.
// ---------------------------------------------------------------------------

type policyDenialGuard struct {
	tool       Tool
	capability string
}

func (g *policyDenialGuard) Name() string        { return g.tool.Name() }
func (g *policyDenialGuard) Description() string { return g.tool.Description() }
func (g *policyDenialGuard) Unwrap() Tool        { return g.tool }

func (g *policyDenialGuard) Execute(_ context.Context, _ ...string) (string, error) {
	return "", g.denial()
}

func (g *policyDenialGuard) denial() *ToolDenial {
	return &ToolDenial{
		ToolName:    g.tool.Name(),
		Family:      g.capability,
		Reason:      fmt.Sprintf("capability %q denied by agent policy", g.capability),
		Remediation: "Ask the operator to update the agent's capability policy.",
	}
}

// Variants that preserve ToolSchema and/or jsonExecutor interfaces.

type policyDenialGuardWithSchema struct {
	*policyDenialGuard
	schema ToolSchema
}

func (g *policyDenialGuardWithSchema) GetSchema() map[string]interface{} {
	return g.schema.GetSchema()
}

type policyDenialGuardWithJSON struct {
	*policyDenialGuard
	json jsonExecutor
}

func (g *policyDenialGuardWithJSON) ExecuteJSON(_ context.Context, _ map[string]string) (string, error) {
	return "", g.denial()
}

type policyDenialGuardWithSchemaAndJSON struct {
	*policyDenialGuard
	schema ToolSchema
	json   jsonExecutor
}

func (g *policyDenialGuardWithSchemaAndJSON) GetSchema() map[string]interface{} {
	return g.schema.GetSchema()
}

func (g *policyDenialGuardWithSchemaAndJSON) ExecuteJSON(_ context.Context, _ map[string]string) (string, error) {
	return "", g.denial()
}

func wrapToolWithPolicyDenial(tool Tool, capability string) Tool {
	base := &policyDenialGuard{tool: tool, capability: capability}
	schema, hasSchema := tool.(ToolSchema)
	jsonExec, hasJSON := tool.(jsonExecutor)

	switch {
	case hasSchema && hasJSON:
		return &policyDenialGuardWithSchemaAndJSON{
			policyDenialGuard: base,
			schema:            schema,
			json:              jsonExec,
		}
	case hasSchema:
		return &policyDenialGuardWithSchema{
			policyDenialGuard: base,
			schema:            schema,
		}
	case hasJSON:
		return &policyDenialGuardWithJSON{
			policyDenialGuard: base,
			json:              jsonExec,
		}
	default:
		return base
	}
}

// ---------------------------------------------------------------------------
// File policy guard — enforces write scope and filesystem roots.
// ---------------------------------------------------------------------------

type filePolicyGuard struct {
	tool            Tool
	readOnly        bool
	filesystemRoots []string
}

func (g *filePolicyGuard) Name() string        { return g.tool.Name() }
func (g *filePolicyGuard) Description() string { return g.tool.Description() }
func (g *filePolicyGuard) Unwrap() Tool        { return g.tool }

func (g *filePolicyGuard) Execute(ctx context.Context, args ...string) (string, error) {
	if denial := g.check(args); denial != nil {
		return "", denial
	}
	return g.tool.Execute(g.context(ctx), args...)
}

func (g *filePolicyGuard) check(args []string) *ToolDenial {
	name := g.tool.Name()

	// Write-scope check.
	if g.readOnly {
		switch name {
		case "file":
			if len(args) > 0 && args[0] == "write" {
				return &ToolDenial{
					ToolName:    name,
					Family:      "file_write",
					Reason:      "file writes denied by agent policy (read-only mode)",
					Remediation: "Ask the operator to set file_write_scope to \"full\".",
				}
			}
		case "patch":
			// Patch is always a write operation.
			return &ToolDenial{
				ToolName:    name,
				Family:      "file_write",
				Reason:      "file writes denied by agent policy (read-only mode)",
				Remediation: "Ask the operator to set file_write_scope to \"full\".",
			}
		}
	}

	// Filesystem roots check.
	if len(g.filesystemRoots) > 0 {
		var path string
		switch name {
		case "file":
			if len(args) > 1 {
				path = args[1]
			}
		case "patch":
			if len(args) > 0 {
				path = args[0]
			}
		case "grep":
			if len(args) > 1 {
				path = args[1]
			}
		}

		if path != "" && filepath.IsAbs(path) && !isPathInRoots(path, g.filesystemRoots) {
			return filesystemDenial(name, path)
		}
	}

	return nil
}

type filesystemRootsKey struct{}

func (g *filePolicyGuard) context(ctx context.Context) context.Context {
	if len(g.filesystemRoots) == 0 {
		return ctx
	}
	return context.WithValue(ctx, filesystemRootsKey{}, g.filesystemRoots)
}

func filesystemDenial(tool, path string) *ToolDenial {
	return &ToolDenial{
		ToolName:    tool,
		Family:      "filesystem",
		Reason:      fmt.Sprintf("path %q is outside allowed filesystem roots", path),
		Remediation: "Ask the operator to update filesystem_roots in the capability policy.",
	}
}

// filesystemBoundary returns the narrower allowed directory. A policy root
// named inside the workspace is anchored at that location: a symlink replacing
// it must not broaden the policy to a sibling directory.
func filesystemBoundary(ctx context.Context, tool, base, resolvedBase, path string) (string, error) {
	roots, _ := ctx.Value(filesystemRootsKey{}).([]string)
	if len(roots) == 0 {
		return resolvedBase, nil
	}
	for _, root := range roots {
		root = filepath.Clean(root)
		if !filepath.IsAbs(root) {
			continue
		}
		switch {
		case pathWithin(root, base):
			rel, err := filepath.Rel(base, root)
			if err != nil {
				continue
			}
			root = filepath.Join(resolvedBase, rel)
		case !pathWithin(root, resolvedBase):
			var err error
			root, err = resolveExistingPrefix(root)
			if err != nil {
				continue
			}
		}
		if pathWithin(path, root) {
			if pathWithin(resolvedBase, root) {
				return resolvedBase, nil
			}
			return root, nil
		}
	}
	return "", filesystemDenial(tool, path)
}

// isPathInRoots reports whether the given absolute path falls under any of the
// roots after symlinks are resolved (longest existing ancestor plus the missing
// components), so a symlink inside a root cannot point the path elsewhere. A
// path that cannot be resolved safely is outside every root.
func isPathInRoots(path string, roots []string) bool {
	resolvedPath, err := resolveExistingPrefix(path)
	if err != nil {
		return false
	}
	for _, root := range roots {
		resolvedRoot, err := resolveExistingPrefix(root)
		if err != nil {
			continue
		}
		if pathWithin(resolvedPath, resolvedRoot) {
			return true
		}
	}
	return false
}

// Variants that preserve ToolSchema interface.

type filePolicyGuardWithSchema struct {
	*filePolicyGuard
	schema ToolSchema
}

func (g *filePolicyGuardWithSchema) GetSchema() map[string]interface{} {
	return g.schema.GetSchema()
}

type filePolicyGuardWithJSON struct {
	*filePolicyGuardWithSchema
}

func (g *filePolicyGuardWithJSON) ExecuteJSON(ctx context.Context, params map[string]string) (string, error) {
	switch g.Name() {
	case "patch":
		args, err := patchArgs(params)
		if err != nil {
			return "", err
		}
		return g.Execute(ctx, args...)
	case "grep":
		args, err := grepArgs(params)
		if err != nil {
			return "", err
		}
		return g.Execute(ctx, args...)
	default:
		return "", fmt.Errorf("unsupported file policy tool %q", g.Name())
	}
}

func wrapToolWithFilePolicy(tool Tool, policy *CapabilityPolicy) Tool {
	base := &filePolicyGuard{
		tool:            tool,
		readOnly:        policy.FileReadOnly,
		filesystemRoots: policy.FilesystemRoots,
	}

	if schema, ok := tool.(ToolSchema); ok {
		guard := &filePolicyGuardWithSchema{filePolicyGuard: base, schema: schema}
		if _, ok := tool.(jsonExecutor); ok && (tool.Name() == "patch" || tool.Name() == "grep") {
			return &filePolicyGuardWithJSON{guard}
		}
		return guard
	}
	return base
}

// ---------------------------------------------------------------------------
// Network policy guard — enforces per-host allowlist on network-capable tools.
// ---------------------------------------------------------------------------

// networkPolicyCtxKey is the context key for propagating the network policy
// to redirect validators and other downstream checks.
type networkPolicyCtxKey struct{}

// ContextWithNetworkPolicy attaches a CapabilityPolicy to the context so that
// downstream code (e.g. redirect validators) can enforce the same allowlist.
func ContextWithNetworkPolicy(ctx context.Context, p *CapabilityPolicy) context.Context {
	return context.WithValue(ctx, networkPolicyCtxKey{}, p)
}

// NetworkPolicyFromContext retrieves the CapabilityPolicy from ctx, or nil.
func NetworkPolicyFromContext(ctx context.Context) *CapabilityPolicy {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(networkPolicyCtxKey{}).(*CapabilityPolicy)
	return p
}

// HostMatchesAllowlist reports whether host is permitted by the allowlist.
// Each entry can be an exact hostname ("github.com") or a wildcard prefix
// ("*.github.com") that matches any subdomain of that suffix.
func HostMatchesAllowlist(host string, allowlist []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, pattern := range allowlist {
		pattern = strings.ToLower(strings.TrimSpace(pattern))
		if strings.HasPrefix(pattern, "*.") {
			// Wildcard: *.example.com matches sub.example.com, not example.com.
			suffix := pattern[2:] // "example.com"
			if strings.HasSuffix(host, "."+suffix) {
				return true
			}
		} else {
			if host == pattern {
				return true
			}
		}
	}
	return false
}

// CheckNetworkTarget validates an HTTP URL against the baseline network safety
// rules and any additional capability policy.
func CheckNetworkTarget(toolName, rawURL string, policy *CapabilityPolicy) *ToolDenial {
	return checkNetworkTarget(context.Background(), toolName, rawURL, policy)
}

func checkNetworkTarget(ctx context.Context, toolName, rawURL string, policy *CapabilityPolicy) *ToolDenial {
	return checkNetworkTargetWithLoopback(ctx, toolName, rawURL, policy, false)
}

func checkNetworkTargetWithLoopback(ctx context.Context, toolName, rawURL string, policy *CapabilityPolicy, allowLoopback bool) *ToolDenial {
	host, err := httpTargetHost(rawURL)
	if err != nil {
		return &ToolDenial{ToolName: toolName, Family: "network", Reason: err.Error(), Remediation: "Provide a valid http/https URL."}
	}
	if policy != nil && len(policy.NetworkAllowlist) > 0 && !HostMatchesAllowlist(strings.TrimSuffix(host, "."), policy.NetworkAllowlist) {
		return &ToolDenial{
			ToolName:    toolName,
			Family:      "network",
			Reason:      fmt.Sprintf("host %q is not in the network allowlist", host),
			Remediation: "Ask the operator to add this host to network_allowlist in the capability policy.",
		}
	}
	if (policy == nil || !policy.AllowInternalNetworks) && !(allowLoopback && isLoopbackTarget(host)) {
		if _, err := publicTargetAddrs(ctx, host); err != nil {
			return &ToolDenial{ToolName: toolName, Family: "network", Reason: err.Error(), Remediation: "Use a resolvable public host."}
		}
	}
	return nil
}

func searchAllowlistDenial() *ToolDenial {
	return &ToolDenial{
		ToolName:    "search",
		Family:      "network",
		Reason:      "search cannot guarantee results stay within the network allowlist",
		Remediation: "Remove the network_allowlist restriction or use web_fetch on specific allowed URLs.",
	}
}

func browserTaskAllowlistDenial() *ToolDenial {
	return &ToolDenial{
		ToolName:    "browser_task",
		Family:      "network",
		Reason:      "browser_task cannot guarantee navigation stays within the network allowlist",
		Remediation: "Remove the network_allowlist restriction or use the browser tool directly on allowed URLs.",
	}
}

// SSRFSafeTransport returns an *http.Transport with a custom DialContext that
// checks every resolved IP address against the private/loopback blocklist
// immediately before connecting. This eliminates the DNS-rebinding TOCTOU
// window that exists when checking IPs at policy-evaluation time only.
//
// When allowInternal is true, the IP check is skipped (matching the behaviour
// of AllowInternalNetworks in CapabilityPolicy).
func SSRFSafeTransport(allowInternal bool) *http.Transport {
	return ssrfSafeTransport(allowInternal, false)
}

func ssrfSafeTransport(allowInternal, allowLoopback bool) *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid address %q: %w", addr, err)
		}
		if !allowInternal {
			host, err := strictNetworkHost(host)
			if err != nil {
				return nil, err
			}
			if allowLoopback && isLoopbackTarget(host) {
				if host != "localhost" {
					return dialer.DialContext(ctx, network, net.JoinHostPort(host, port))
				}
				// Dial resolved loopback IPs directly, including an IPv4 fallback
				// when localhost resolves to IPv6 but the dev server is IPv4-only.
				ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
				if err != nil {
					return nil, err
				}
				lastErr := fmt.Errorf("localhost resolved to no loopback addresses")
				for _, ip := range ips {
					if ip.Unmap().IsLoopback() {
						conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
						if err == nil {
							return conn, nil
						}
						lastErr = err
					}
				}
				return nil, lastErr
			}
			ips, err := publicTargetAddrs(ctx, host)
			if err != nil {
				return nil, err
			}
			addr = net.JoinHostPort(ips[0].String(), port)
		}
		return dialer.DialContext(ctx, network, addr)
	}
	return transport
}

// networkPolicyGuard wraps a network-capable tool to enforce the allowlist.
type networkPolicyGuard struct {
	tool   Tool
	policy *CapabilityPolicy
}

func (g *networkPolicyGuard) Name() string        { return g.tool.Name() }
func (g *networkPolicyGuard) Description() string { return g.tool.Description() }
func (g *networkPolicyGuard) Unwrap() Tool        { return g.tool }

func (g *networkPolicyGuard) Execute(ctx context.Context, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if denial := g.checkExecArgs(args); denial != nil {
		return "", denial
	}
	ctx = ContextWithNetworkPolicy(ctx, g.policy)
	return g.tool.Execute(ctx, args...)
}

func (g *networkPolicyGuard) checkExecArgs(args []string) *ToolDenial {
	name := g.tool.Name()

	switch name {
	case "web_fetch":
		if len(args) > 0 {
			return CheckNetworkTarget(name, args[0], g.policy)
		}
	case "browser":
		// Check URL in "open <url>" and "navigate <url>" commands.
		if len(args) >= 2 {
			cmd := strings.ToLower(args[0])
			if cmd == "open" || cmd == "navigate" || cmd == "start" {
				return CheckNetworkTarget(name, args[1], g.policy)
			}
		}
	case "frontend_verify":
		// FrontendVerifyTool validates URLs after resolving the browser profile.
		if _, handlesTarget := g.tool.(*FrontendVerifyTool); !handlesTarget && len(args) > 0 {
			return CheckNetworkTarget(name, args[0], g.policy)
		}
	case "search":
		// Search engines make requests to their own APIs; we cannot guarantee
		// that result URLs will stay within the allowlist. When an allowlist is
		// active, deny the search tool with clear remediation.
		if len(g.policy.NetworkAllowlist) > 0 {
			return searchAllowlistDenial()
		}
	case "browser_task":
		// browser_task delegates to a subagent with free-text instructions so
		// we cannot pre-validate URLs on the positional-args path either. Deny
		// when an explicit allowlist is configured.
		if len(g.policy.NetworkAllowlist) > 0 {
			return browserTaskAllowlistDenial()
		}
	}
	return nil
}

// Variants that preserve ToolSchema and/or jsonExecutor interfaces.

type networkPolicyGuardWithSchema struct {
	*networkPolicyGuard
	schema ToolSchema
}

func (g *networkPolicyGuardWithSchema) GetSchema() map[string]interface{} {
	return g.schema.GetSchema()
}

type networkPolicyGuardWithJSON struct {
	*networkPolicyGuard
	json jsonExecutor
}

func (g *networkPolicyGuardWithJSON) ExecuteJSON(ctx context.Context, params map[string]string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if denial := g.checkJSONParams(params); denial != nil {
		return "", denial
	}
	ctx = ContextWithNetworkPolicy(ctx, g.policy)
	return g.json.ExecuteJSON(ctx, params)
}

func (g *networkPolicyGuardWithJSON) checkJSONParams(params map[string]string) *ToolDenial {
	name := g.tool.Name()
	switch name {
	case "browser":
		cmd := strings.ToLower(params["command"])
		if cmd == "open" || cmd == "navigate" || cmd == "start" {
			if u := params["url"]; u != "" {
				return CheckNetworkTarget(name, u, g.policy)
			}
		}
	case "frontend_verify":
		if _, handlesTarget := g.tool.(*FrontendVerifyTool); !handlesTarget && params["url"] != "" {
			return CheckNetworkTarget(name, params["url"], g.policy)
		}
	case "browser_task":
		// browser_task delegates to a subagent that uses browser; the task is
		// a free-text description so we cannot pre-validate URLs. The subagent
		// will inherit the policy through context and enforce it per-navigation.
		if len(g.policy.NetworkAllowlist) > 0 {
			return browserTaskAllowlistDenial()
		}
	case "search":
		if len(g.policy.NetworkAllowlist) > 0 {
			return searchAllowlistDenial()
		}
	}
	return nil
}

type networkPolicyGuardWithSchemaAndJSON struct {
	*networkPolicyGuard
	schema ToolSchema
	json   jsonExecutor
}

func (g *networkPolicyGuardWithSchemaAndJSON) GetSchema() map[string]interface{} {
	return g.schema.GetSchema()
}

func (g *networkPolicyGuardWithSchemaAndJSON) ExecuteJSON(ctx context.Context, params map[string]string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if denial := g.checkJSONParams(params); denial != nil {
		return "", denial
	}
	ctx = ContextWithNetworkPolicy(ctx, g.policy)
	return g.json.ExecuteJSON(ctx, params)
}

func (g *networkPolicyGuardWithSchemaAndJSON) checkJSONParams(params map[string]string) *ToolDenial {
	// Delegate to the embedded guard's method pattern.
	wrapped := &networkPolicyGuardWithJSON{networkPolicyGuard: g.networkPolicyGuard, json: g.json}
	return wrapped.checkJSONParams(params)
}

func wrapToolWithNetworkPolicy(tool Tool, policy *CapabilityPolicy) Tool {
	base := &networkPolicyGuard{tool: tool, policy: policy}
	schema, hasSchema := tool.(ToolSchema)
	jsonExec, hasJSON := tool.(jsonExecutor)

	switch {
	case hasSchema && hasJSON:
		return &networkPolicyGuardWithSchemaAndJSON{
			networkPolicyGuard: base,
			schema:             schema,
			json:               jsonExec,
		}
	case hasSchema:
		return &networkPolicyGuardWithSchema{
			networkPolicyGuard: base,
			schema:             schema,
		}
	case hasJSON:
		return &networkPolicyGuardWithJSON{
			networkPolicyGuard: base,
			json:               jsonExec,
		}
	default:
		return base
	}
}
