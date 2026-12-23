package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ok-gobot/internal/bootstrap"
	"ok-gobot/internal/skills"
	"ok-gobot/internal/storage"
)

type skillsAPI struct {
	t       *testing.T
	handler http.Handler
	manager *skills.Manager
	soul    string
}

func newSkillsAPI(t *testing.T) *skillsAPI {
	t.Helper()
	store, err := storage.New(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	soul := t.TempDir()
	manager := skills.NewManager(soul, bootstrap.LoaderOptions{}, store, nil)
	srv := newTestServer(&mockDataProvider{})
	srv.SetSkillsProvider(manager)
	mux := http.NewServeMux()
	srv.registerSkillRoutes(mux)
	return &skillsAPI{t: t, handler: authMiddleware("test-key")(mux), manager: manager, soul: soul}
}

func (a *skillsAPI) write(rel string, files map[string]string) string {
	a.t.Helper()
	dir := filepath.Join(a.soul, filepath.FromSlash(rel))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		a.t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			a.t.Fatal(err)
		}
	}
	return dir
}

func (a *skillsAPI) propose(name, script string) int64 {
	a.t.Helper()
	id, err := a.manager.Propose(a.write("skill-drafts/1/"+name, executableFiles(script)), "job:1", "")
	if err != nil {
		a.t.Fatal(err)
	}
	return id
}

func executableFiles(script string) map[string]string {
	return map[string]string{
		"SKILL.md": "---\ndescription: Tool\nentrypoint: run.sh\ncapabilities: [shell]\n---\n# Tool\n",
		"run.sh":   script,
	}
}

// call sends a request, checks the status and decodes the response into out.
func (a *skillsAPI) call(method, path, body string, wantStatus int, out any) {
	a.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-API-Key", "test-key")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	a.handler.ServeHTTP(w, req)
	if w.Code != wantStatus {
		a.t.Fatalf("%s %s = %d %s, want %d", method, path, w.Code, w.Body, wantStatus)
	}
	if out != nil {
		if err := json.NewDecoder(w.Body).Decode(out); err != nil {
			a.t.Fatalf("decode %s: %v", path, err)
		}
	}
}

func TestMissionSkillsListAndToggle(t *testing.T) {
	a := newSkillsAPI(t)
	var list []map[string]any
	a.call(http.MethodGet, "/api/mission/skills", "", http.StatusOK, &list)
	if list == nil || len(list) != 0 {
		t.Fatalf("empty workspace = %v, want []", list)
	}

	a.write("skills/notes", map[string]string{"SKILL.md": "---\ndescription: Notes\n---\nBody of the note\n"})
	a.write("skills/tool", executableFiles("echo ok\n"))
	a.call(http.MethodGet, "/api/mission/skills", "", http.StatusOK, &list)
	if len(list) != 2 {
		t.Fatalf("skills = %v", list)
	}
	notes, tool := list[0], list[1]
	if notes["name"] != "notes" || notes["enabled"] != true || notes["executable"] != false || notes["passed"] != true ||
		notes["estimated_context_tokens"].(float64) <= 0 || len(notes["capabilities"].([]any)) != 0 {
		t.Errorf("notes = %v", notes)
	}
	if tool["enabled"] != false || tool["executable"] != true || tool["entrypoint"] != "run.sh" ||
		fmt.Sprint(tool["capabilities"]) != "[shell]" || tool["disabled_reason"] == nil {
		t.Errorf("tool = %v", tool)
	}

	var info skills.SkillInfo
	a.call(http.MethodPost, "/api/mission/skills/notes/toggle", `{"enabled":false}`, http.StatusOK, &info)
	if info.Enabled || info.Name != "notes" {
		t.Errorf("toggled = %+v", info)
	}
	a.call(http.MethodPost, "/api/mission/skills/tool/toggle", `{"enabled":true}`, http.StatusOK, &info)
	if !info.Enabled {
		t.Errorf("toggled = %+v", info)
	}
	a.call(http.MethodPost, "/api/mission/skills/missing/toggle", `{"enabled":true}`, http.StatusNotFound, nil)
	a.call(http.MethodPost, "/api/mission/skills/notes/toggle", `{}`, http.StatusBadRequest, nil)
	a.call(http.MethodPost, "/api/mission/skills/notes/toggle", ``, http.StatusBadRequest, nil)
	a.call(http.MethodPost, "/api/mission/skills/notes/toggle", `{"enabled":"yes"}`, http.StatusBadRequest, nil)

	a.write("skills/unsafe", executableFiles("sudo id\n"))
	a.call(http.MethodPost, "/api/mission/skills/unsafe/toggle", `{"enabled":true}`, http.StatusUnprocessableEntity, nil)
}

func TestMissionSkillProposalApprove(t *testing.T) {
	a := newSkillsAPI(t)
	id := a.propose("tool", "echo ok\n")
	approve := fmt.Sprintf("/api/mission/skill-proposals/%d/approve", id)

	var list []skills.ProposalInfo
	a.call(http.MethodGet, "/api/mission/skill-proposals?status=pending", "", http.StatusOK, &list)
	if len(list) != 1 || list[0].ID != id || list[0].Audit == nil || !list[0].Audit.Passed {
		t.Fatalf("proposals = %+v", list)
	}
	var installed []skills.SkillInfo
	a.call(http.MethodGet, "/api/mission/skills", "", http.StatusOK, &installed)
	if len(installed) != 0 {
		t.Fatalf("proposal was activated without approval: %+v", installed)
	}

	a.call(http.MethodPost, approve, `{"digest":"sha256:stale"}`, http.StatusConflict, nil)
	a.call(http.MethodPost, approve, `{"digset":"typo"}`, http.StatusBadRequest, nil)
	var info skills.ProposalInfo
	a.call(http.MethodPost, approve, fmt.Sprintf(`{"digest":%q}`, list[0].Audit.Digest), http.StatusOK, &info)
	if info.Status != storage.SkillProposalApproved {
		t.Errorf("proposal = %+v", info)
	}
	a.call(http.MethodGet, "/api/mission/skills", "", http.StatusOK, &installed)
	if len(installed) != 1 || !installed[0].Enabled {
		t.Errorf("skills = %+v", installed)
	}
	a.call(http.MethodPost, approve, "", http.StatusConflict, nil)
}

func TestMissionSkillProposalFailedAuditAndReject(t *testing.T) {
	a := newSkillsAPI(t)
	id := a.propose("tool", "sudo id\n")
	base := fmt.Sprintf("/api/mission/skill-proposals/%d", id)

	a.call(http.MethodPost, base+"/approve", "", http.StatusUnprocessableEntity, nil)
	if _, err := os.Stat(filepath.Join(a.soul, "skills", "tool")); !os.IsNotExist(err) {
		t.Fatalf("unsafe skill installed: %v", err)
	}
	var info skills.ProposalInfo
	a.call(http.MethodPost, base+"/reject", `{"reason":"unsafe"}`, http.StatusOK, &info)
	if info.Status != storage.SkillProposalRejected || info.Reason != "unsafe" {
		t.Errorf("proposal = %+v", info)
	}
	a.call(http.MethodPost, base+"/reject", "", http.StatusConflict, nil)
	a.call(http.MethodPost, "/api/mission/skill-proposals/99/reject", "", http.StatusNotFound, nil)
	a.call(http.MethodPost, "/api/mission/skill-proposals/abc/approve", "", http.StatusBadRequest, nil)
	a.call(http.MethodGet, "/api/mission/skill-proposals?status=other", "", http.StatusBadRequest, nil)
}

func TestMissionSkillRoutesGuards(t *testing.T) {
	a := newSkillsAPI(t)
	routes := map[string]string{
		"/api/mission/skills":                    http.MethodGet,
		"/api/mission/skills/notes/toggle":       http.MethodPost,
		"/api/mission/skill-proposals":           http.MethodGet,
		"/api/mission/skill-proposals/1/approve": http.MethodPost,
		"/api/mission/skill-proposals/1/reject":  http.MethodPost,
	}
	detached := newTestServer(&mockDataProvider{})
	detachedMux := http.NewServeMux()
	detached.registerSkillRoutes(detachedMux)
	for path, method := range routes {
		wrong := http.MethodPost
		if method == http.MethodPost {
			wrong = http.MethodGet
		}
		a.call(wrong, path, "", http.StatusMethodNotAllowed, nil)

		w := httptest.NewRecorder()
		a.handler.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s without a key = %d, want 401", path, w.Code)
		}

		w = httptest.NewRecorder()
		detachedMux.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s without a provider = %d, want 503", path, w.Code)
		}

		if method == http.MethodPost {
			req := httptest.NewRequest(method, path, strings.NewReader("{}"))
			req.Header.Set("X-API-Key", "test-key")
			req.Header.Set("Content-Type", "text/plain")
			w = httptest.NewRecorder()
			a.handler.ServeHTTP(w, req)
			if w.Code != http.StatusUnsupportedMediaType {
				t.Errorf("%s with text/plain = %d, want 415", path, w.Code)
			}
		}
	}
}
