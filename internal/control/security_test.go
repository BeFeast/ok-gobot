package control

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"ok-gobot/internal/storage"
)

type securityMissionState struct {
	missionEvidenceProvider
	missionStateStub
}

func TestControlRoutesRequireTokenAndLoopbackHost(t *testing.T) {
	server := New(Config{Port: 8787, Token: "test-control-token"}, securityMissionState{})
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", server.handleWS)
	server.registerMissionRoutes(mux)
	for _, path := range []string{
		"/ws", "/api/mission/roles", "/api/mission/schedules", "/api/mission/runs", "/api/mission/stats",
		"/api/mission/estop", "/api/mission/providers", "/api/mission/memory", "/api/mission/evidence",
		"/api/mission/supervisor", "/api/mission/hygiene", "/api/mission/artifacts/1/content",
	} {
		t.Run(path, func(t *testing.T) {
			for _, test := range []struct {
				host, token, method string
				status              int
			}{
				{"127.0.0.1:8787", "", http.MethodGet, http.StatusUnauthorized},
				{"localhost:8787", "wrong-token", http.MethodGet, http.StatusUnauthorized},
				{"attacker.example:8787", server.cfg.Token, http.MethodGet, http.StatusForbidden},
				{"127.0.0.1:8787", "", http.MethodOptions, http.StatusUnauthorized},
			} {
				req := httptest.NewRequest(test.method, path, nil)
				req.Host = test.host
				if test.token != "" {
					req.Header.Set("Authorization", "Bearer "+test.token)
				}
				recorder := httptest.NewRecorder()
				mux.ServeHTTP(recorder, req)
				if recorder.Code != test.status || recorder.Header().Get("Access-Control-Allow-Origin") != "" {
					t.Errorf("%s %s: got %d with headers %v; want %d and no CORS", test.method, test.host, recorder.Code, recorder.Header(), test.status)
				}
			}
		})
	}
	req := httptest.NewRequest(http.MethodGet, "http://localhost:8787/api/mission/memory", nil)
	req.Header.Set("Authorization", "Bearer "+server.cfg.Token)
	req.Header.Set("Origin", "https://example.org")
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK || recorder.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("authenticated request: got %d with headers %v", recorder.Code, recorder.Header())
	}
}

func TestWebSocketOrigin(t *testing.T) {
	const controlPort, webPort = 9787, 9788
	controlOrigin := fmt.Sprintf("http://localhost:%d", controlPort)
	webOrigin := fmt.Sprintf("http://localhost:%d", webPort)
	ipOrigin := fmt.Sprintf("http://127.0.0.1:%d", controlPort)
	for _, uiPort := range []int{0, webPort} {
		server := New(Config{Port: controlPort, WebUIPort: uiPort}, nil)
		for origin, allow := range map[string]bool{
			"": true, controlOrigin: true, ipOrigin: true, webOrigin: uiPort != 0,
			"http://localhost": false, "http://localhost:0": false, "http://localhost:8787": false,
			"http://localhost:9789": false, "http://example.invalid:9788": false,
			webOrigin + "/": false, "https://localhost:9788": false,
		} {
			req := httptest.NewRequest(http.MethodGet, controlOrigin+"/ws", nil)
			req.Header.Set("Origin", origin)
			if got := server.validateOrigin(req); got != allow {
				t.Errorf("web UI port %d, Origin %q allowed = %t, want %t", uiPort, origin, got, allow)
			}
		}
	}
}

func TestWebSocketRejectsUnconfiguredOriginWithValidToken(t *testing.T) {
	server := New(Config{Port: 9787, WebUIPort: 9788, Token: "test-control-token"}, nil)
	req := httptest.NewRequest(http.MethodGet, "http://localhost:9787/ws", nil)
	req.Header.Set("Authorization", "Bearer "+server.cfg.Token)
	req.Header.Set("Origin", "http://localhost:9789")
	recorder := httptest.NewRecorder()
	server.handleWS(recorder, req)
	if recorder.Code != http.StatusForbidden || recorder.Body.String() != "forbidden origin\n" {
		t.Fatalf("response = %d %q; want forbidden origin", recorder.Code, recorder.Body.String())
	}
}

func TestMissionArtifactDisposition(t *testing.T) {
	dir := t.TempDir()
	store, err := storage.New(filepath.Join(dir, "jobs.db") + "?_synchronous=OFF")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.CreateJob(storage.Job{JobID: "job-test", Kind: "task", Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	handler := missionArtifactContent(missionEvidenceProvider{store}, func() []string { return []string{dir} })
	for index, test := range []struct{ name, mime, disposition string }{
		{"page.html", "text/html", "attachment"}, {"image.svg", "image/svg+xml", "attachment"}, {"image.png", "image/png", "inline"},
	} {
		path := filepath.Join(dir, test.name)
		if err := os.WriteFile(path, []byte("sample"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := store.AddJobArtifact(storage.JobArtifact{JobID: "job-test", Name: test.name, ArtifactType: "report", URI: path, MimeType: test.mime}); err != nil {
			t.Fatal(err)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/mission/artifacts/%d/content", index+1), nil))
		if recorder.Code != http.StatusOK || recorder.Header().Get("Content-Security-Policy") != "sandbox" || recorder.Header().Get("Content-Disposition") != test.disposition {
			t.Errorf("%s: got %d with headers %v (body %q)", test.name, recorder.Code, recorder.Header(), recorder.Body.String())
		}
	}
}

func TestControlTokenFile(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if _, err := ResolveToken("", configPath, false); err == nil {
		t.Fatal("expected missing token before server startup")
	}
	token, err := ResolveToken("", configPath, true)
	if err != nil || token == "" {
		t.Fatalf("provision token: %v", err)
	}
	if read, err := ResolveToken("", configPath, false); err != nil || read != token {
		t.Fatalf("read generated token: %v", err)
	}
	tokenPath := filepath.Join(dir, "control-token")
	if err := os.Chmod(tokenPath, 0o400); err != nil {
		t.Fatal(err)
	}
	if read, err := ResolveToken("", configPath, true); err != nil || read != token {
		t.Fatalf("read owner-only token: %v", err)
	}
	for _, mode := range []os.FileMode{0o640, 0o644} {
		if err := os.Chmod(tokenPath, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveToken("", configPath, true); err == nil {
			t.Errorf("accepted a token file with mode %04o", mode)
		}
	}
}
