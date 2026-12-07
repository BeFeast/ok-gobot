package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVoiceCallTool_ExecuteJSON(t *testing.T) {
	var gotAuth string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/calls" || r.Method != http.MethodPost {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"c123","status":"pending"}`))
	}))
	defer srv.Close()

	tool := NewVoiceCallTool(srv.URL, "tok-abc", "shtrudel", 1001)
	out, err := tool.ExecuteJSON(context.Background(), map[string]string{
		"to":           "redmi",
		"text":         "Wake up, press 1",
		"max_attempts": "3",
	})
	if err != nil {
		t.Fatalf("ExecuteJSON failed: %v", err)
	}
	if gotAuth != "Bearer tok-abc" {
		t.Fatalf("unexpected auth header: %q", gotAuth)
	}
	if gotBody["target"] != "redmi" || gotBody["source_bot"] != "shtrudel" {
		t.Fatalf("unexpected body: %#v", gotBody)
	}
	if !strings.Contains(out, `"id":"c123"`) {
		t.Fatalf("unexpected output: %s", out)
	}
}

func TestVoiceCallTool_Validation(t *testing.T) {
	tool := NewVoiceCallTool("http://127.0.0.1:8095", "tok", "bot", 1)
	if _, err := tool.ExecuteJSON(context.Background(), map[string]string{"to": "redmi"}); err == nil {
		t.Fatal("expected error when text is missing")
	}
	if _, err := tool.ExecuteJSON(context.Background(), map[string]string{
		"to":           "redmi",
		"text":         "hi",
		"max_attempts": "not-a-number",
	}); err == nil {
		t.Fatal("expected error for invalid max_attempts")
	}
}
