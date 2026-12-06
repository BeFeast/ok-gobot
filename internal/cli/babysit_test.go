package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBabysitNotificationRetriesOnlyEntityRejections(t *testing.T) {
	const text = "Background job completed: *unmatched markup"
	for _, tc := range []struct {
		name        string
		description string
		wantCalls   int
	}{
		{"malformed markup", "Bad Request: can't parse entities", 2},
		{"invalid chat", "Bad Request: chat not found", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan map[string]any, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decode request: %v", err)
				}
				requests <- payload
				w.Header().Set("Content-Type", "application/json")
				if _, formatted := payload["parse_mode"]; formatted {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": tc.description})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			}))
			defer server.Close()

			n := &babysitNotifier{url: server.URL, chatID: 99}
			n.send(text)
			if got := len(requests); got != tc.wantCalls {
				t.Fatalf("got %d requests, want %d", got, tc.wantCalls)
			}
			if payload := <-requests; payload["parse_mode"] != "Markdown" || payload["text"] != text || payload["chat_id"] != float64(99) {
				t.Fatalf("unexpected initial payload: %v", payload)
			}
			if tc.wantCalls == 2 {
				payload := <-requests
				if _, ok := payload["parse_mode"]; ok || payload["text"] != text || payload["chat_id"] != float64(99) {
					t.Fatalf("unexpected fallback payload: %v", payload)
				}
			}
		})
	}
}
