package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"ok-gobot/internal/bot"
	"ok-gobot/internal/storage"
)

func newSessionsTestServer(t *testing.T) (*APIServer, *storage.Store) {
	t.Helper()
	store, err := storage.New(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	t.Cleanup(func() { store.Close() }) //nolint:errcheck
	srv := newTestServer(&mockDataProvider{})
	srv.SetSessionDirectory(&bot.SessionDirectory{Store: store, DefaultModel: "gpt-4o"})
	return srv, store
}

func sessionsRequest(srv *APIServer, method, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/mission/sessions", strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	srv.handleMissionSessions(w, req)
	return w
}

func TestHandleMissionSessionsList(t *testing.T) {
	srv, store := newSessionsTestServer(t)
	if w := sessionsRequest(srv, http.MethodGet, ""); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("empty list = %d %s", w.Code, w.Body)
	}

	for chatID, tokens := range map[int64]int{1: 12800, -2: 5000} {
		if err := store.UpdateTokenUsage(chatID, tokens, 0, tokens); err != nil {
			t.Fatal(err)
		}
	}
	name, pinned, budget := "Team", true, 10000
	if err := store.UpdateSessionMeta("group:-2", storage.SessionMetaPatch{Name: &name, Pinned: &pinned, ContextBudget: &budget}); err != nil {
		t.Fatal(err)
	}

	w := sessionsRequest(srv, http.MethodGet, "")
	var got []map[string]any
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil || len(got) != 2 {
		t.Fatalf("sessions = %v, %v", got, err)
	}
	for i, want := range []map[string]any{
		{"session_key": "group:-2", "name": "Team", "pinned": true, "context_budget": 10000.0, "context_limit": 10000.0, "context_used": 5000.0, "context_percent": 50.0},
		{"session_key": "dm:1", "name": "", "pinned": false, "context_budget": 0.0, "context_limit": 128000.0, "context_used": 12800.0, "context_percent": 10.0, "model": "gpt-4o", "agent": "default"},
	} {
		for field, value := range want {
			if got[i][field] != value {
				t.Errorf("session %d: %s = %v, want %v", i, field, got[i][field], value)
			}
		}
		if activity, _ := got[i]["last_activity"].(string); activity == "" {
			t.Errorf("session %d has no last_activity", i)
		}
	}
}

func TestHandleMissionSessionsUpdate(t *testing.T) {
	srv, store := newSessionsTestServer(t)
	if err := store.UpdateTokenUsage(1, 500, 0, 500); err != nil {
		t.Fatal(err)
	}
	update := func(method, body string) bot.SessionInfo {
		t.Helper()
		w := sessionsRequest(srv, method, body)
		var info bot.SessionInfo
		if err := json.NewDecoder(w.Body).Decode(&info); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s %s = %d, %v", method, body, w.Code, err)
		}
		return info
	}

	info := update(http.MethodPatch, `{"session_key":"dm:1","name":" Release  work ","pinned":true,"context_budget":1000}`)
	if info.Name != "Release work" || !info.Pinned || info.ContextBudget != 1000 || info.ContextLimit != 1000 || info.ContextPercent != 50 {
		t.Fatalf("PATCH = %+v", info)
	}
	// Omitted fields stay; the sessions_v2 key addresses the same session.
	info = update(http.MethodPost, `{"session_key":"agent:default:telegram:group:1","context_budget":0}`)
	if info.SessionKey != "dm:1" || info.Name != "Release work" || !info.Pinned || info.ContextBudget != 0 || info.ContextLimit != 128000 {
		t.Fatalf("POST = %+v", info)
	}
	info = update(http.MethodPatch, `{"session_key":"dm:1","name":"","pinned":false}`)
	if info.Name != "" || info.Pinned {
		t.Fatalf("clearing = %+v", info)
	}
}

func TestHandleMissionSessionsRejectsBadRequests(t *testing.T) {
	srv, store := newSessionsTestServer(t)
	if err := store.SaveSession(1, "state"); err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]int{
		`{`:                                  http.StatusBadRequest,
		`{"pinned":true}`:                    http.StatusBadRequest,
		`{"session_key":"dm:1"}`:             http.StatusBadRequest,
		`{"session_key":"dm:1","unknown":1}`: http.StatusBadRequest,
		`{"session_key":"dm:1","context_budget":"many"}`:                  http.StatusBadRequest,
		`{"session_key":"dm:1","pinned":true,"context_budget":-1}`:        http.StatusBadRequest,
		`{"session_key":"dm:1","name":"` + strings.Repeat("x", 65) + `"}`: http.StatusBadRequest,
		`{"session_key":"dm:99","pinned":true}`:                           http.StatusNotFound,
	} {
		if w := sessionsRequest(srv, http.MethodPatch, body); w.Code != want {
			t.Errorf("%s = %d, want %d", body, w.Code, want)
		}
	}
	for _, key := range []string{"dm:1", "dm:99"} {
		if meta, err := store.GetSessionMeta(key); err != nil || meta.UpdatedAt != "" {
			t.Errorf("a rejected request stored %+v, %v", meta, err)
		}
	}

	w := httptest.NewRecorder()
	srv.handleMissionSessions(w, httptest.NewRequest(http.MethodPatch, "/api/mission/sessions", strings.NewReader(`{}`)))
	if w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("missing content type = %d", w.Code)
	}
	if w := sessionsRequest(srv, http.MethodDelete, ""); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("DELETE = %d", w.Code)
	}
	if w := sessionsRequest(newTestServer(&mockDataProvider{}), http.MethodGet, ""); w.Code != http.StatusInternalServerError {
		t.Errorf("without a store = %d", w.Code)
	}
}
