package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/storage"
)

func newProfileTestServer(t *testing.T) (*APIServer, *storage.Store) {
	t.Helper()
	store, err := storage.New(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	t.Cleanup(func() { store.Close() }) //nolint:errcheck
	registry, err := agent.NewProfileRegistry(agent.RegistryOptions{
		Model:              "vendor/model",
		DefaultPersonality: &agent.Personality{},
		BlessedProfiles:    true,
	})
	if err != nil {
		t.Fatalf("NewProfileRegistry: %v", err)
	}
	srv := newTestServer(&mockDataProvider{})
	srv.SetProfileSwitcher(&agent.ProfileSwitcher{Registry: registry, Store: store})
	return srv, store
}

func getProfiles(t *testing.T, srv *APIServer, query string) map[string]profileEntry {
	t.Helper()
	w := httptest.NewRecorder()
	srv.handleMissionProfiles(w, httptest.NewRequest(http.MethodGet, "/api/mission/profiles"+query, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var entries []profileEntry
	if err := json.NewDecoder(w.Body).Decode(&entries); err != nil {
		t.Fatalf("decode: %v", err)
	}
	byName := make(map[string]profileEntry, len(entries))
	for _, entry := range entries {
		byName[entry.Name] = entry
	}
	return byName
}

func postProfile(srv *APIServer, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/mission/profiles/select", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.handleMissionProfileSelect(w, req)
	return w
}

func TestHandleMissionProfilesList(t *testing.T) {
	srv, _ := newProfileTestServer(t)
	profiles := getProfiles(t, srv, "")
	if len(profiles) != 4 {
		t.Fatalf("profiles = %v, want default and three presets", profiles)
	}
	def := profiles["default"]
	if !def.Active || def.Blessed || def.ToolsetSummary != "all tools" || def.AllowedTools == nil {
		t.Errorf("default = %+v", def)
	}
	for name, think := range map[string]string{
		agent.ProfileStrategist: "high", agent.ProfileCoder: "medium", agent.ProfileFreeLocalResearcher: "low",
	} {
		p := profiles[name]
		if !p.Blessed || p.Active || p.Think != think || p.Model != "vendor/model" ||
			p.Description == "" || p.RoleSummary == "" || len(p.AllowedTools) == 0 || p.ToolsetSummary == "" {
			t.Errorf("%s = %+v", name, p)
		}
	}
	if summary := profiles[agent.ProfileStrategist].ToolsetSummary; !strings.Contains(summary, "no shell; files read-only") {
		t.Errorf("strategist toolset summary = %q", summary)
	}
}

func TestHandleMissionProfileSelect(t *testing.T) {
	srv, store := newProfileTestServer(t)
	if err := store.SetSessionOption(42, "think_level", "off"); err != nil {
		t.Fatal(err)
	}
	w := postProfile(srv, `{"chat_id":42,"profile":"strategist"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var got struct {
		Success bool         `json:"success"`
		ChatID  int64        `json:"chat_id"`
		Profile profileEntry `json:"profile"`
	}
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !got.Success || got.ChatID != 42 || got.Profile.Name != "strategist" || !got.Profile.Active {
		t.Fatalf("response = %+v", got)
	}
	if level, _ := store.GetSessionOption(42, "think_level"); level != "" {
		t.Errorf("think override = %q, want it cleared", level)
	}

	if p := getProfiles(t, srv, "?chat_id=42"); !p["strategist"].Active || p["default"].Active {
		t.Errorf("chat 42: active flags are wrong: %+v", p)
	}
	if p := getProfiles(t, srv, "?chat_id=43"); p["strategist"].Active || !p["default"].Active {
		t.Errorf("chat 43 must stay on the default: %+v", p)
	}
}

func TestHandleMissionProfileSelectRejectsBadRequests(t *testing.T) {
	srv, store := newProfileTestServer(t)
	for body, want := range map[string]int{
		`{"chat_id":42,"profile":"missing"}`: http.StatusNotFound,
		`{"chat_id":42}`:                     http.StatusBadRequest,
		`{"profile":"coder"}`:                http.StatusBadRequest,
		`{`:                                  http.StatusBadRequest,
	} {
		if w := postProfile(srv, body); w.Code != want {
			t.Errorf("%s: status = %d, want %d", body, w.Code, want)
		}
	}
	if active, _ := store.GetActiveAgent(42); active != "default" {
		t.Errorf("rejected requests changed the active agent to %q", active)
	}

	w := httptest.NewRecorder()
	srv.handleMissionProfileSelect(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`)))
	if w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("missing content type: status = %d", w.Code)
	}
	w = httptest.NewRecorder()
	srv.handleMissionProfileSelect(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET select: status = %d", w.Code)
	}
	w = httptest.NewRecorder()
	srv.handleMissionProfiles(w, httptest.NewRequest(http.MethodGet, "/api/mission/profiles?chat_id=abc", nil))
	if w.Code != http.StatusBadRequest {
		t.Errorf("invalid chat_id: status = %d", w.Code)
	}
	w = httptest.NewRecorder()
	newTestServer(&mockDataProvider{}).handleMissionProfiles(w, httptest.NewRequest(http.MethodGet, "/api/mission/profiles", nil))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("no bot: status = %d", w.Code)
	}
}
