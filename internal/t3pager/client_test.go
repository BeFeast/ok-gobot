package t3pager

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// fakeServer imitates the T3 HTTP and WebSocket surface.
type fakeServer struct {
	t        *testing.T
	mu       sync.Mutex
	commands []map[string]any
	bounded  func() string
	exit     func(map[string]any) string
	reject   bool
	resync   bool
	acks     int
}

// waitAck reads client messages until an Ack for id arrives.
func waitAck(conn net.Conn, id string) bool {
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	defer conn.SetReadDeadline(time.Time{})
	for {
		data, err := wsutil.ReadClientText(conn)
		if err != nil {
			return false
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["_tag"] == "Ack" && m["requestId"] == id {
			return true
		}
	}
}

func (f *fakeServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/orchestration/threads/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get(protocolHeader) != "2" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.bounded != nil {
			f.mu.Lock()
			data := f.bounded()
			f.mu.Unlock()
			_, _ = w.Write([]byte(data))
			return
		}
		data, err := os.ReadFile(filepath.Join("testdata", "bounded.json"))
		if err != nil {
			f.t.Fatal(err)
		}
		_, _ = w.Write(data)
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Query().Get("orchestrationProtocol") != "2" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		conn, _, _, err := ws.UpgradeHTTP(r, w)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			data, err := wsutil.ReadClientText(conn)
			if err != nil {
				return
			}
			var req map[string]any
			_ = json.Unmarshal(data, &req)
			id, _ := req["id"].(string)
			switch req["tag"] {
			case "orchestration.subscribeShell":
				name := "shell_chunks.json"
				if f.resync {
					name = "shell_resync.json"
				}
				snap, _ := os.ReadFile(filepath.Join("testdata", name))
				var chunks []json.RawMessage
				_ = json.Unmarshal(snap, &chunks)
				_ = wsutil.WriteServerText(conn, []byte(`{"_tag":"Ping"}`))
				for _, c := range chunks {
					msg := strings.ReplaceAll(string(c), "REQ", id)
					_ = wsutil.WriteServerText(conn, []byte(msg))
					// Like T3, hold the next chunk until this one is acknowledged.
					if strings.Contains(msg, id) && !waitAck(conn, id) {
						return
					}
				}
				_ = wsutil.WriteServerText(conn, []byte(`[{"_tag":"Exit","requestId":"`+id+`","exit":{"_tag":"Success","value":null}}]`))
			case "orchestration.dispatchCommand":
				f.mu.Lock()
				payload, _ := req["payload"].(map[string]any)
				f.commands = append(f.commands, payload)
				exit := `{"_tag":"Success","value":{"sequence":7}}`
				if f.reject {
					exit = `{"_tag":"Failure","cause":{"_tag":"Fail"}}`
				}
				if f.exit != nil {
					exit = f.exit(payload)
				}
				f.mu.Unlock()
				if exit == "" { // connection lost after dispatch
					return
				}
				_ = wsutil.WriteServerText(conn, []byte(`{"_tag":"Chunk","requestId":"other","values":[]}`))
				_ = wsutil.WriteServerText(conn, []byte(`{"_tag":"Exit","requestId":"`+id+`","exit":`+exit+`}`))
			case nil:
				// Pong or Ping from the client.
			}
		}
	})
	return mux
}

func TestClientSubscribeShell(t *testing.T) {
	f := &fakeServer{t: t}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c := NewClient(srv.URL, "tok")
	var events []ShellEvent
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := c.SubscribeShell(ctx, func(ev ShellEvent) { events = append(events, ev) })
	if err == nil || !strings.Contains(err.Error(), "closed the shell stream") {
		t.Fatalf("want stream end, got %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events: %+v", events)
	}
	snap := events[0]
	if snap.Kind != "snapshot" || len(snap.Snapshot.Threads) != 2 || snap.Snapshot.Projects[0].Title != "Okilum" {
		t.Fatalf("snapshot %+v", snap)
	}
	th := snap.Snapshot.Threads[1]
	if th.Pending == nil || th.Pending.Kind != KindUserInput || th.Pending.CreatedAt.IsZero() || th.Child() {
		t.Fatalf("pending thread %+v", th)
	}
	if !snap.Snapshot.Threads[0].Child() {
		t.Fatal("child lineage not parsed")
	}
	if events[1].Kind != "thread.updated" || events[1].Thread == nil || events[1].Thread.Pending != nil {
		t.Fatalf("update %+v", events[1])
	}
}

func TestClientResyncOnSnapshotRequired(t *testing.T) {
	f := &fakeServer{t: t, resync: true}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	var kinds []string
	err := NewClient(srv.URL, "tok").SubscribeShell(context.Background(), func(ev ShellEvent) { kinds = append(kinds, ev.Kind) })
	if !errors.Is(err, ErrResync) || len(kinds) != 1 || kinds[0] != "thread.updated" {
		t.Fatalf("err=%v kinds=%v", err, kinds)
	}
}

func TestClientRequestRespondAndMessage(t *testing.T) {
	f := &fakeServer{t: t}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c := NewClient(srv.URL, "tok")
	ctx := context.Background()
	d, err := c.Request(ctx, "thread-1", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	if d.Capability != CapabilityLive || d.Status != "pending" || len(d.Questions) != 1 || len(d.Questions[0].Options) != 2 || d.Questions[0].Header != "Роль бота" {
		t.Fatalf("detail %+v", d)
	}
	if _, err := c.Request(ctx, "other-thread", "req-1"); err == nil {
		t.Fatal("snapshot of another thread accepted")
	}
	if err := c.Respond(ctx, "thread-1", "req-1", map[string]any{"q": "A"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Message(ctx, "thread-1", "hello", "k1"); err != nil {
		t.Fatal(err)
	}
	if err := c.Message(ctx, "thread-1", "hello", "k1"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	cmds := f.commands
	f.mu.Unlock()
	if len(cmds) != 3 || cmds[0]["type"] != "runtime-request.respond" || cmds[0]["requestId"] != "req-1" {
		t.Fatalf("commands %+v", cmds)
	}
	if cmds[1]["dispatchMode"].(map[string]any)["type"] != "queue_after_active" || cmds[1]["type"] != "message.dispatch" || cmds[1]["commandId"] != cmds[2]["commandId"] || cmds[1]["messageId"] != cmds[2]["messageId"] {
		t.Fatalf("message not idempotent: %+v", cmds[1:])
	}
	f.mu.Lock()
	f.reject = true
	f.mu.Unlock()
	if err := c.Respond(ctx, "thread-1", "req-1", nil); err != ErrRejected {
		t.Fatalf("want ErrRejected, got %v", err)
	}
}

func TestClientRejectsBadToken(t *testing.T) {
	f := &fakeServer{t: t}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c := NewClient(srv.URL, "wrong")
	if _, err := c.Request(context.Background(), "thread-1", "req-1"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("want 401, got %v", err)
	}
	if err := c.SubscribeShell(context.Background(), func(ShellEvent) {}); err == nil {
		t.Fatal("subscribe with a bad token succeeded")
	}
}

func TestReadSecretFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "t")
	_ = os.WriteFile(good, []byte("abc\n"), 0o600)
	if v, err := ReadSecretFile(good); err != nil || v != "abc" {
		t.Fatalf("%q %v", v, err)
	}
	bad := filepath.Join(dir, "b")
	_ = os.WriteFile(bad, []byte("a\nb\n"), 0o600)
	if _, err := ReadSecretFile(bad); err == nil {
		t.Fatal("two-line token accepted")
	}
}

func TestParseRequestDetailUrgencyAndPaging(t *testing.T) {
	raw := []byte(`{
		"projection": {
			"thread": {"id": "thread-1"},
			"runtimeRequests": [
				{
					"id": "req-1",
					"kind": "user_input",
					"status": "pending",
					"urgency": "urgent",
					"paging": "page",
					"responseCapability": {"type": "live"}
				}
			],
			"visibleTurnItems": [
				{
					"type": "user_input_request",
					"requestId": "req-1",
					"questions": [
						{
							"id": "approve",
							"header": "Approval",
							"question": "Approve rollback?",
							"options": [{"label": "Approve", "description": "Run rollback"}],
							"urgency": "urgent",
							"paging": "page"
						},
						{
							"id": "followup",
							"header": "Follow-up",
							"question": "Schedule post-mortem?",
							"options": [{"label": "Tomorrow", "description": "Next business day"}],
							"required": true,
							"urgency": "deferrable",
							"paging": "silent"
						}
					]
				}
			]
		}
	}`)
	d, err := parseRequestDetail(raw, "thread-1", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	if d.Urgency != UrgencyUrgent || d.Paging != PagingPage || d.Deferrable() {
		t.Fatalf("request signal: %+v", d)
	}
	if len(d.Questions) != 2 {
		t.Fatalf("questions: %+v", d.Questions)
	}
	if d.Questions[0].Urgency != UrgencyUrgent || d.Questions[0].Paging != PagingPage || d.Questions[0].Deferrable() {
		t.Fatalf("q0 signal: %+v", d.Questions[0])
	}
	q1 := d.Questions[1]
	if q1.Urgency != UrgencyDeferrable || q1.Paging != PagingSilent || !q1.Deferrable() || q1.Required == nil || !*q1.Required {
		t.Fatalf("q1 signal: %+v", q1)
	}

	var th Thread
	if err := json.Unmarshal([]byte(`{"id":"t1","pendingRuntimeRequest":{"id":"r1","kind":"user_input","urgency":"deferrable","paging":"silent"}}`), &th); err != nil {
		t.Fatal(err)
	}
	if th.Pending == nil || th.Pending.Urgency != UrgencyDeferrable || th.Pending.Paging != PagingSilent || !th.Pending.Deferrable() {
		t.Fatalf("shell pending signal: %+v", th.Pending)
	}
}
