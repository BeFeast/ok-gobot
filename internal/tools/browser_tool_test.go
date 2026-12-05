package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"ok-gobot/internal/browser"
)

func TestBrowserToolName(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	if bt.Name() != "browser" {
		t.Fatalf("expected name 'browser', got %q", bt.Name())
	}
}

func TestBrowserToolDescription(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	desc := bt.Description()
	for _, keyword := range []string{"open", "navigate", "screenshot", "tabs", "focus", "close"} {
		if !strings.Contains(desc, keyword) {
			t.Errorf("description missing keyword %q", keyword)
		}
	}
}

func TestBrowserToolSchema(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	schema := bt.GetSchema()

	props, ok := schema["properties"].(map[string]interface{})
	if !ok {
		t.Fatal("schema missing 'properties'")
	}

	for _, field := range []string{"command", "url", "snapshot_id", "ref", "selector", "value", "target_id", "account"} {
		if _, ok := props[field]; !ok {
			t.Errorf("schema missing property %q", field)
		}
	}

	cmdProp, ok := props["command"].(map[string]interface{})
	if !ok {
		t.Fatal("command property not a map")
	}
	enumRaw, ok := cmdProp["enum"].([]string)
	if !ok {
		t.Fatal("command enum not []string")
	}
	enumSet := make(map[string]bool, len(enumRaw))
	for _, e := range enumRaw {
		enumSet[e] = true
	}
	for _, cmd := range []string{"open", "navigate", "tabs", "focus", "close", "screenshot", "stop"} {
		if !enumSet[cmd] {
			t.Errorf("schema command enum missing %q", cmd)
		}
	}
}

func TestBrowserToolExecuteNoArgs(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	_, err := bt.Execute(context.Background())
	if err == nil {
		t.Fatal("expected error with no args")
	}
}

func TestBrowserToolExecuteUnknownCommand(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	_, err := bt.Execute(context.Background(), "bogus")
	if err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("expected 'unknown command' error, got %v", err)
	}
}

func TestBrowserToolExecuteJSONMissingCommand(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	_, err := bt.ExecuteJSON(context.Background(), map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "command is required") {
		t.Fatalf("expected 'command is required' error, got %v", err)
	}
}

func TestBrowserToolStopWhenNotRunning(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	result, err := bt.Execute(context.Background(), "stop")
	if err != nil {
		t.Fatalf("stop failed: %v", err)
	}
	if result != "Browser stopped" {
		t.Fatalf("unexpected result: %q", result)
	}
}

func TestBrowserToolTabsWhenNotRunning(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	_, err := bt.Execute(context.Background(), "tabs")
	if err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("expected 'not running' error, got %v", err)
	}
}

func TestBrowserToolFocusWhenNotRunning(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	_, err := bt.Execute(context.Background(), "focus", "some-id")
	if err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("expected 'not running' error, got %v", err)
	}
}

func TestBrowserToolCloseWhenNotRunning(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	_, err := bt.Execute(context.Background(), "close", "some-id")
	if err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("expected 'not running' error, got %v", err)
	}
}

func TestBrowserToolExecuteJSONNavigateMissingURL(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	_, err := bt.ExecuteJSON(context.Background(), map[string]string{"command": "navigate"})
	if err == nil || !strings.Contains(err.Error(), "url is required") {
		t.Fatalf("expected 'url is required' error, got %v", err)
	}
}

func TestBrowserToolExecuteJSONClickMissingParams(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	_, err := bt.ExecuteJSON(context.Background(), map[string]string{"command": "click"})
	if err == nil || !strings.Contains(err.Error(), "requires") {
		t.Fatalf("expected requirement error, got %v", err)
	}
}

func TestBrowserToolExecuteJSONTypeMissingValue(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	_, err := bt.ExecuteJSON(context.Background(), map[string]string{
		"command":  "type",
		"selector": "input",
	})
	if err == nil || !strings.Contains(err.Error(), "value is required") {
		t.Fatalf("expected 'value is required' error, got %v", err)
	}
}

func TestBrowserToolExecuteJSONFocusMissingTargetID(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	_, err := bt.ExecuteJSON(context.Background(), map[string]string{"command": "focus"})
	if err == nil || !strings.Contains(err.Error(), "target_id is required") {
		t.Fatalf("expected 'target_id is required' error, got %v", err)
	}
}

func TestBrowserToolIsRunningFalseByDefault(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	if bt.IsRunning() {
		t.Fatal("expected IsRunning to be false before start")
	}
}

func TestBrowserToolEnsureRunningPreflightsCachedTab(t *testing.T) {
	chromePath, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	bt := NewBrowserTool(t.TempDir(), chromePath, "")
	s := bt.defaultSession()
	cachedCtx := context.Background()
	s.tabs["cached"] = &tabEntry{ctx: cachedCtx, cancel: func() {}}
	s.active = "cached"

	var calls int
	s.startContext = func(context.Context) error {
		calls++
		return nil
	}

	got, err := s.ensureRunning(context.Background())
	if err != nil {
		t.Fatalf("ensureRunning failed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("manager preflight calls = %d, want one before cached-tab reuse", calls)
	}
	if got != cachedCtx {
		t.Fatal("ensureRunning did not reuse the cached tab after successful preflight")
	}
}

func TestBrowserToolExecuteNavigateMissingURL(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	_, err := bt.Execute(context.Background(), "navigate")
	if err == nil || !strings.Contains(err.Error(), "URL required") {
		t.Fatalf("expected 'URL required' error, got %v", err)
	}
}

func TestBrowserToolExecuteFocusMissingID(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	_, err := bt.Execute(context.Background(), "focus")
	if err == nil || !strings.Contains(err.Error(), "target_id required") {
		t.Fatalf("expected 'target_id required' error, got %v", err)
	}
}

func TestBrowserToolOpenCancelsRemoteDiscovery(t *testing.T) {
	requestStarted := make(chan struct{}, 1)
	releaseRequest := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case requestStarted <- struct{}{}:
		default:
		}
		select {
		case <-req.Context().Done():
		case <-releaseRequest:
		}
	}))
	defer server.Close()
	defer close(releaseRequest)

	chromePath, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	bt := NewBrowserTool(t.TempDir(), chromePath, server.URL)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := bt.Execute(ctx, "open")
		done <- err
	}()

	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("remote discovery request did not start")
	}
	cancel()

	select {
	case openErr := <-done:
		if !errors.Is(openErr, context.Canceled) {
			t.Fatalf("browser open error = %v, want context.Canceled", openErr)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("browser open did not return promptly after caller cancellation")
	}
}

// ---------------------------------------------------------------------------
// validateBrowserURL
// ---------------------------------------------------------------------------

func TestValidateBrowserURL_Schemes(t *testing.T) {
	t.Parallel()

	if err := validateBrowserURL("http://example.com", false); err != nil {
		t.Errorf("http should be allowed: %v", err)
	}
	if err := validateBrowserURL("https://example.com", false); err != nil {
		t.Errorf("https should be allowed: %v", err)
	}
	if err := validateBrowserURL("file:///etc/passwd", false); err == nil {
		t.Error("file:// should be blocked")
	}
	if err := validateBrowserURL("file:///etc/passwd", true); err == nil {
		t.Error("file:// should be blocked even with allowInternal")
	}
	if err := validateBrowserURL("ftp://example.com", false); err == nil {
		t.Error("ftp should be blocked")
	}
}

func TestValidateBrowserURL_InternalHosts(t *testing.T) {
	t.Parallel()

	internalURLs := []string{
		"http://localhost:8080",
		"http://127.0.0.1/admin",
		"http://0.0.0.0/",
		"http://10.0.0.1/admin",
		"http://192.168.1.1/admin",
		"http://169.254.1.1/meta",
		"http://[::1]/",
		"http://[fe80::1]/",
		"http://secret.internal/api",
		"http://myhost.local/",
	}

	for _, u := range internalURLs {
		if err := validateBrowserURL(u, false); err == nil {
			t.Errorf("expected %q to be blocked without allowInternal", u)
		}
		if err := validateBrowserURL(u, true); err != nil {
			t.Errorf("expected %q to be allowed with allowInternal: %v", u, err)
		}
	}
}

func TestValidateBrowserURL_RequiresFullHTTPURL(t *testing.T) {
	t.Parallel()

	for _, u := range []string{"example.com", "/relative/path", "http://"} {
		if err := validateBrowserURL(u, false); err == nil {
			t.Errorf("expected %q to be rejected as an unsafe browser target", u)
		}
	}
}

func TestBrowserTool_ContextPolicyBlocksDeniedHostBeforeStart(t *testing.T) {
	t.Parallel()

	bt := NewBrowserTool(t.TempDir(), "", "")
	ctx := ContextWithNetworkPolicy(context.Background(), &CapabilityPolicy{
		Network:          true,
		NetworkAllowlist: []string{"github.com"},
	})

	_, err := bt.Execute(ctx, "navigate", "https://evil.com")
	if err == nil {
		t.Fatal("expected navigation to denied host to fail")
	}
	denial, ok := IsToolDenial(err)
	if !ok {
		t.Fatalf("expected ToolDenial, got %v", err)
	}
	if denial.ToolName != "browser" {
		t.Fatalf("denial.ToolName = %q, want browser", denial.ToolName)
	}
	if bt.IsRunning() {
		t.Fatal("browser should not start before policy denial")
	}
}

func TestNavigateTimeoutIsBelowBrowserOpTimeout(t *testing.T) {
	if navigateTimeout >= browserOpTimeout {
		t.Fatalf("navigateTimeout = %s must be below browserOpTimeout = %s", navigateTimeout, browserOpTimeout)
	}
	if navigateTimeout > 15*time.Second {
		t.Fatalf("navigateTimeout = %s, want well under the 60s load-event hang", navigateTimeout)
	}
}

func TestNavigateOutcomeKeepsPageWhenLoadEventHangs(t *testing.T) {
	got, err := navigateOutcome("https://ksp.co.il/web/", context.DeadlineExceeded, "https://ksp.co.il/web/", 8400, nil)
	if err != nil {
		t.Fatalf("deadline with a live document should not fail: %v", err)
	}
	if !strings.Contains(got, "load event missing") || !strings.Contains(got, "8400") {
		t.Fatalf("outcome = %q", got)
	}

	_, err = navigateOutcome("https://blocked.example/", context.DeadlineExceeded, "about:blank", 0, nil)
	if err == nil || !strings.Contains(err.Error(), "do not retry this URL") {
		t.Fatalf("empty timeout error = %v", err)
	}

	navErr := errors.New("net::ERR_NAME_NOT_RESOLVED")
	_, err = navigateOutcome("https://blocked.example/", navErr, "chrome-error://chromewebdata/", 100, nil)
	if !errors.Is(err, navErr) {
		t.Fatalf("hard navigate error = %v", err)
	}
}

func TestAXSnapshotTimeoutIsBelowBrowserOpTimeout(t *testing.T) {
	if axSnapshotTimeout >= browserOpTimeout {
		t.Fatalf("axSnapshotTimeout = %s must be below browserOpTimeout = %s", axSnapshotTimeout, browserOpTimeout)
	}
	if axSnapshotTimeout > 10*time.Second {
		t.Fatalf("axSnapshotTimeout = %s, want well under the 60s hang", axSnapshotTimeout)
	}
}

func TestEncodeBrowserSnapshotKeepsTextWhenAXFails(t *testing.T) {
	raw, err := encodeBrowserSnapshot("", []browser.AXNode{}, "Order number\n954061237", context.DeadlineExceeded)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("json: %v", err)
	}
	if payload["text"] != "Order number\n954061237" {
		t.Fatalf("text = %#v", payload["text"])
	}
	axErr, _ := payload["ax_error"].(string)
	if axErr == "" {
		t.Fatalf("expected ax_error, payload=%s", raw)
	}
	if _, ok := payload["nodes"]; !ok {
		t.Fatal("nodes missing")
	}
}

func TestReadPageTextFailsFastOnExample(t *testing.T) {
	tabCtx, cancel := newTestChromeTab(t)
	defer cancel()
	if err := chromedp.Run(tabCtx, chromedp.Navigate("https://example.com")); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	start := time.Now()
	text, err := readPageText(tabCtx)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("readPageText: %v", err)
	}
	if !strings.Contains(strings.ToLower(text), "example") {
		t.Fatalf("page text %q does not look like example.com", text)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("readPageText took %s, want fail-fast page extract", elapsed)
	}
}

func TestCSSProbeTimeoutIsFailFast(t *testing.T) {
	if cssProbeTimeout >= 5*time.Second {
		t.Fatalf("cssProbeTimeout = %s, want well under a 60s WaitVisible hang", cssProbeTimeout)
	}
	if cssProbeTimeout >= browserOpTimeout {
		t.Fatalf("cssProbeTimeout = %s must be below browserOpTimeout = %s", cssProbeTimeout, browserOpTimeout)
	}
}

func TestCSSSelectorUnavailableErrorCoachesRetry(t *testing.T) {
	missing := cssSelectorUnavailableError("click", "#nope", cssProbeResult{})
	if missing == nil || !strings.Contains(missing.Error(), `selector "#nope" not found`) {
		t.Fatalf("missing error = %v", missing)
	}
	if !strings.Contains(missing.Error(), "do not retry this CSS selector") {
		t.Fatalf("missing error should tell the worker not to retry: %v", missing)
	}

	hidden := cssSelectorUnavailableError("click", "#ghost", cssProbeResult{Found: true})
	if hidden == nil || !strings.Contains(hidden.Error(), `selector "#ghost" is not visible`) {
		t.Fatalf("hidden error = %v", hidden)
	}
}

func TestRequireVisibleCSSSelectorRejectsEmpty(t *testing.T) {
	err := requireVisibleCSSSelector(context.Background(), "click", "  ")
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty selector error = %v", err)
	}
}

func TestClickCSSOnTabMissingSelectorFailsFast(t *testing.T) {
	tabCtx, cancel := newTestChromeTab(t)
	defer cancel()

	if err := chromedp.Run(tabCtx, chromedp.Navigate("https://example.com")); err != nil {
		t.Fatalf("navigate: %v", err)
	}

	start := time.Now()
	err := clickCSSOnTab(tabCtx, "#okgobot-missing-selector-9f3c")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected missing selector to fail")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("error = %v, want not found", err)
	}
	if !strings.Contains(err.Error(), "do not retry this CSS selector") {
		t.Fatalf("error = %v, want retry coaching", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("missing selector took %s, want fail-fast under 5s (old WaitVisible burned 60s)", elapsed)
	}
}

func newTestChromeTab(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	if debugURL := strings.TrimSpace(os.Getenv("OKGOBOT_TEST_CDP")); debugURL != "" {
		return newRemoteTestTabAt(t, debugURL)
	}
	return newLocalHeadlessTab(t)
}

func newLocalHeadlessTab(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), append(
		chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Flag("headless", true),
		chromedp.Flag("disable-gpu", true),
		chromedp.NoFirstRun,
		chromedp.NoDefaultBrowserCheck,
	)...)
	tabCtx, tabCancel := chromedp.NewContext(allocCtx)
	if err := chromedp.Run(tabCtx); err != nil {
		tabCancel()
		allocCancel()
		t.Skipf("chrome not available: %v", err)
	}
	return tabCtx, func() {
		tabCancel()
		allocCancel()
	}
}

func newRemoteTestTabAt(t *testing.T, debugURL string) (context.Context, context.CancelFunc) {
	t.Helper()
	versionURL := strings.TrimRight(debugURL, "/") + "/json/version"
	req, err := http.NewRequest(http.MethodGet, versionURL, nil)
	if err != nil {
		t.Fatalf("version request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("discover CDP at %s: %v", versionURL, err)
	}
	defer resp.Body.Close()
	var payload struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode CDP version: %v", err)
	}
	if payload.WebSocketDebuggerURL == "" {
		t.Fatalf("CDP at %s returned empty webSocketDebuggerUrl", versionURL)
	}
	allocCtx, allocCancel := chromedp.NewRemoteAllocator(context.Background(), payload.WebSocketDebuggerURL)
	tabCtx, tabCancel := chromedp.NewContext(allocCtx)
	if err := chromedp.Run(tabCtx); err != nil {
		tabCancel()
		allocCancel()
		t.Fatalf("open isolated CDP tab: %v", err)
	}
	return tabCtx, func() {
		tabCancel()
		allocCancel()
	}
}

func TestBrowserToolSchemaCommandEnumIsValid(t *testing.T) {
	bt := NewBrowserTool(t.TempDir(), "", "")
	schemaBytes, err := json.Marshal(bt.GetSchema())
	if err != nil {
		t.Fatalf("failed to marshal schema: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(schemaBytes, &parsed); err != nil {
		t.Fatalf("failed to unmarshal schema JSON: %v", err)
	}

	// Verify it's valid JSON by round-tripping.
	if _, ok := parsed["properties"]; !ok {
		t.Fatal("schema missing properties after round-trip")
	}
}

func twoAccountProfiles(t *testing.T) *browser.AccountProfiles {
	t.Helper()
	profiles, err := browser.NewAccountProfiles([]browser.AccountProfile{
		{Name: "personal", Account: "me@personal.example", DebugURL: "http://cdp.example:9221"},
		{Name: "work", Account: "me@example.com", DebugURL: "http://cdp.example:9224"},
	}, "work")
	if err != nil {
		t.Fatalf("NewAccountProfiles: %v", err)
	}
	return profiles
}

func TestBrowserToolUnknownAccountFailsBeforeTouchingBrowser(t *testing.T) {
	bt := NewBrowserToolWithProfiles(t.TempDir(), "", twoAccountProfiles(t))
	_, err := bt.ExecuteJSON(context.Background(), map[string]string{"command": "open", "account": "nobody@example.com"})
	var unknown *browser.UnknownAccountError
	if !errors.As(err, &unknown) {
		t.Fatalf("error = %v, want *browser.UnknownAccountError", err)
	}
	for _, want := range []string{"personal (me@personal.example)", "work (me@example.com)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
	if len(bt.snapshotSessions()) != 0 {
		t.Fatal("unknown account created a browser session")
	}
}

func TestBrowserToolSessionsAreKeyedByProfile(t *testing.T) {
	bt := NewBrowserToolWithProfiles(t.TempDir(), "", twoAccountProfiles(t))

	def, err := bt.session("")
	if err != nil {
		t.Fatalf("session(\"\"): %v", err)
	}
	if def.account.Name != "work" || def.manager.RemoteDebugURL != "http://cdp.example:9224" {
		t.Fatalf("default session = %+v (endpoint %q)", def.account, def.manager.RemoteDebugURL)
	}

	byEmail, err := bt.session("ME@PERSONAL.EXAMPLE")
	if err != nil {
		t.Fatalf("session(email): %v", err)
	}
	byName, err := bt.session("personal")
	if err != nil {
		t.Fatalf("session(name): %v", err)
	}
	if byEmail != byName {
		t.Fatal("email and name resolved to different sessions")
	}
	if byEmail == def {
		t.Fatal("personal account shares the default session")
	}
	if byEmail.manager == def.manager || byEmail.manager.RemoteDebugURL != "http://cdp.example:9221" {
		t.Fatalf("personal session manager endpoint = %q", byEmail.manager.RemoteDebugURL)
	}
	if !byEmail.manager.UsesRemoteCDP() || !def.manager.UsesRemoteCDP() {
		t.Fatal("remote profiles produced local managers")
	}
	if len(bt.snapshotSessions()) != 2 {
		t.Fatalf("sessions = %d, want 2", len(bt.snapshotSessions()))
	}
}
