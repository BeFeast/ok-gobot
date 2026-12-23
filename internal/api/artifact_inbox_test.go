package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ok-gobot/internal/storage"
)

func newInboxTestServer(t *testing.T) *APIServer {
	t.Helper()
	store, err := storage.New(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := newTestServer(nil)
	srv.inbox = store
	return srv
}

func postArtifact(srv *APIServer, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/mission/artifacts", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.handleMissionArtifacts(w, req)
	return w
}

func getArtifactURIs(t *testing.T, srv *APIServer, query string) []string {
	t.Helper()
	w := httptest.NewRecorder()
	srv.handleMissionArtifacts(w, httptest.NewRequest(http.MethodGet, "/api/mission/artifacts"+query, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %q = %d: %s", query, w.Code, w.Body)
	}
	var items []storage.InboxArtifact
	if err := json.Unmarshal(w.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	if items == nil {
		t.Fatalf("GET %q returned null, want an array", query)
	}
	uris := []string{}
	for _, item := range items {
		uris = append(uris, item.URI)
	}
	return uris
}

func TestMissionArtifactsSaveAndFilter(t *testing.T) {
	srv := newInboxTestServer(t)
	const link, file = "https://www.reddit.com/r/golang", "inbox/1-report.pdf"
	for _, body := range []string{
		`{"chat_id":1,"uri":"` + link + `","note":"weekly thread","tags":["go"]}`,
		`{"chat_id":2,"kind":"file","uri":"` + file + `","title":"report.pdf"}`,
	} {
		if w := postArtifact(srv, body); w.Code != http.StatusOK {
			t.Fatalf("POST %s = %d: %s", body, w.Code, w.Body)
		}
	}

	for query, want := range map[string][]string{
		"":                    {file, link},
		"?limit=1":            {file},
		"?q=weekly":           {link},
		"?kind=file":          {file},
		"?source=reddit.com":  {link},
		"?tag=go":             {link},
		"?chat_id=2":          {file},
		"?chat_id=2&q=weekly": {},
	} {
		if got := getArtifactURIs(t, srv, query); !slices.Equal(got, want) {
			t.Errorf("GET %q = %v, want %v", query, got, want)
		}
	}

	// Posting the same URI again tags the saved item.
	w := postArtifact(srv, `{"chat_id":1,"uri":"`+link+`","tags":["later"]}`)
	var saved storage.InboxArtifact
	if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Note != "weekly thread" || !slices.Contains(saved.Tags, "go") || !slices.Contains(saved.Tags, "later") {
		t.Fatalf("tagged item = %+v", saved)
	}
	if got := getArtifactURIs(t, srv, ""); !slices.Equal(got, []string{link, file}) {
		t.Fatalf("after tagging = %v", got)
	}
}

func TestMissionArtifactsRejectsBadRequests(t *testing.T) {
	srv := newInboxTestServer(t)
	for _, body := range []string{
		`{`,
		`{"uri":"https://example.com"}`,
		`{"chat_id":1}`,
		`{"chat_id":1,"kind":"other","uri":"https://example.com"}`,
		`{"chat_id":1,"uri":"javascript:alert(1)"}`,
		`{"chat_id":1,"note":"` + strings.Repeat("a", maxArtifactRequestBytes) + `"}`,
	} {
		if w := postArtifact(srv, body); w.Code != http.StatusBadRequest {
			t.Errorf("POST %.60s = %d, want 400", body, w.Code)
		}
	}

	w := httptest.NewRecorder()
	srv.handleMissionArtifacts(w, httptest.NewRequest(http.MethodPost, "/api/mission/artifacts", strings.NewReader(`{}`)))
	if w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("POST without a JSON content type = %d", w.Code)
	}
	for _, query := range []string{"?kind=other", "?chat_id=0", "?chat_id=x"} {
		w := httptest.NewRecorder()
		srv.handleMissionArtifacts(w, httptest.NewRequest(http.MethodGet, "/api/mission/artifacts"+query, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400", query, w.Code)
		}
	}
	w = httptest.NewRecorder()
	srv.handleMissionArtifacts(w, httptest.NewRequest(http.MethodDelete, "/api/mission/artifacts", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("DELETE = %d", w.Code)
	}
	w = httptest.NewRecorder()
	newTestServer(nil).handleMissionArtifacts(w, httptest.NewRequest(http.MethodGet, "/api/mission/artifacts", nil))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("GET without a store = %d", w.Code)
	}
}
