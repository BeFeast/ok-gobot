package t3pager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
	"github.com/google/uuid"
)

const (
	httpTimeout       = 20 * time.Second
	dispatchTimeout   = 15 * time.Second
	writeTimeout      = 10 * time.Second
	maxMessageBytes   = 64 << 20 // the initial shell snapshot is ~6 MB on a busy server
	streamIdleTimeout = 90 * time.Second
	pingInterval      = 30 * time.Second
	protocolHeader    = "x-t3-orchestration-protocol"
)

// ErrResync means T3 asked the subscriber to start over with a new snapshot.
var ErrResync = errors.New("T3 requires a new shell snapshot")

// ErrRejected means T3 refused the command, typically because the request
// is no longer pending.
var ErrRejected = errors.New("T3 rejected the command")

// T3 is the T3 server surface the pager uses.
type T3 interface {
	// SubscribeShell streams shell events until ctx ends or the stream breaks.
	SubscribeShell(ctx context.Context, onEvent func(ShellEvent)) error
	// Request reads the questions and state of one runtime request.
	Request(ctx context.Context, threadID, requestID string) (RequestDetail, error)
	// Respond answers a pending user-input request.
	Respond(ctx context.Context, threadID, requestID string, answers map[string]any) error
	// Message queues a message into a thread (it never interrupts a run).
	// key makes retries idempotent.
	Message(ctx context.Context, threadID, text, key string) error
	// Action delivers a manual page choice without interrupting active work.
	Action(ctx context.Context, threadID, text, key string) error
	// RunMessages returns the assistant messages of one run, oldest first.
	RunMessages(ctx context.Context, threadID, runID string) ([]string, error)
}

// Client talks to a T3 server over HTTP and its WebSocket RPC.
type Client struct {
	base  string
	token string
	http  *http.Client
}

// NewClient builds a client. The token is sent only as a bearer header.
func NewClient(base, token string) *Client {
	return &Client{
		base:  strings.TrimRight(base, "/"),
		token: token,
		http: &http.Client{
			Timeout: httpTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("unexpected redirect from T3")
			},
		},
	}
}

func (c *Client) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set(protocolHeader, "2")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("T3 GET failed: %w", scrub(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("T3 GET %s: HTTP %d", strings.SplitN(path, "?", 2)[0], resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxMessageBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxMessageBytes {
		return nil, errors.New("T3 response too large")
	}
	return data, nil
}

// Request implements T3.
func (c *Client) Request(ctx context.Context, threadID, requestID string) (RequestDetail, error) {
	data, err := c.get(ctx, "/api/orchestration/threads/"+url.PathEscape(threadID)+"/bounded")
	if err != nil {
		return RequestDetail{}, err
	}
	return parseRequestDetail(data, threadID, requestID)
}

// RunMessages implements T3.
func (c *Client) RunMessages(ctx context.Context, threadID, runID string) ([]string, error) {
	data, err := c.get(ctx, "/api/orchestration/threads/"+url.PathEscape(threadID)+"/bounded")
	if err != nil {
		return nil, err
	}
	return parseRunMessages(data, threadID, runID)
}

func (c *Client) wsURL() (string, error) {
	u, err := url.Parse(c.base)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", errors.New("T3 URL must be http(s)")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws"
	u.RawQuery = "orchestrationProtocol=2"
	return u.String(), nil
}

// wsConn serializes writes (RPC messages and control-frame replies) and
// reads whole messages with a size limit.
type wsConn struct {
	conn net.Conn
	src  io.Reader
	wmu  sync.Mutex
}

func (c *Client) dial(ctx context.Context) (*wsConn, error) {
	target, err := c.wsURL()
	if err != nil {
		return nil, err
	}
	d := ws.Dialer{
		Header:  ws.HandshakeHeaderHTTP(http.Header{"Authorization": {"Bearer " + c.token}}),
		Timeout: httpTimeout,
	}
	conn, br, _, err := d.Dial(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("T3 WebSocket connect failed: %w", scrub(err))
	}
	w := &wsConn{conn: conn, src: conn}
	if br != nil {
		// Frames that arrived together with the upgrade response sit in br:
		// copy them out before the reader goes back to the pool.
		pending, _ := br.Peek(br.Buffered())
		buffered := append([]byte(nil), pending...)
		ws.PutReader(br)
		w.src = io.MultiReader(bytes.NewReader(buffered), conn)
	}
	return w, nil
}

func (w *wsConn) write(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.wmu.Lock()
	defer w.wmu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return wsutil.WriteClientText(w.conn, data)
}

func (w *wsConn) control(h ws.Header, r io.Reader) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return wsutil.ControlFrameHandler(w.conn, ws.StateClientSide)(h, r)
}

// read returns the next text or binary message, answering control frames.
func (w *wsConn) read() ([]byte, error) {
	rd := &wsutil.Reader{Source: w.src, State: ws.StateClientSide, CheckUTF8: true, OnIntermediate: w.control}
	for {
		hdr, err := rd.NextFrame()
		if err != nil {
			return nil, err
		}
		if hdr.OpCode.IsControl() {
			if err := w.control(hdr, rd); err != nil {
				return nil, err
			}
			continue
		}
		if hdr.OpCode&(ws.OpText|ws.OpBinary) == 0 {
			if err := rd.Discard(); err != nil {
				return nil, err
			}
			continue
		}
		data, err := io.ReadAll(io.LimitReader(rd, maxMessageBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxMessageBytes {
			return nil, errors.New("T3 message too large")
		}
		return data, nil
	}
}

func rpcRequest(id, tag string, payload any) map[string]any {
	return map[string]any{"_tag": "Request", "id": id, "tag": tag, "headers": []any{}, "payload": payload}
}

// SubscribeShell implements T3. Every Chunk is acknowledged: T3 keeps at
// most eight unacknowledged chunks in flight and stalls the stream otherwise.
func (c *Client) SubscribeShell(ctx context.Context, onEvent func(ShellEvent)) error {
	w, err := c.dial(ctx)
	if err != nil {
		return err
	}
	defer w.conn.Close()
	stop := context.AfterFunc(ctx, func() { w.conn.Close() })
	defer stop()

	id := uuid.NewString()
	if err := w.write(rpcRequest(id, "orchestration.subscribeShell", map[string]any{})); err != nil {
		return err
	}
	pingErr := make(chan error, 1)
	pingCtx, cancelPing := context.WithCancel(ctx)
	defer cancelPing()
	go func() {
		t := time.NewTicker(pingInterval)
		defer t.Stop()
		for {
			select {
			case <-pingCtx.Done():
				return
			case <-t.C:
				if err := w.write(map[string]string{"_tag": "Ping"}); err != nil {
					pingErr <- err
					w.conn.Close()
					return
				}
			}
		}
	}()
	for {
		_ = w.conn.SetReadDeadline(time.Now().Add(streamIdleTimeout))
		data, err := w.read()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			select {
			case perr := <-pingErr:
				return fmt.Errorf("T3 stream ping: %w", perr)
			default:
			}
			return fmt.Errorf("T3 stream read: %w", scrub(err))
		}
		envs, err := decodeEnvelopes(data)
		if err != nil {
			return fmt.Errorf("T3 stream decode: %w", err)
		}
		for _, env := range envs {
			switch env.Tag {
			case "Ping":
				if err := w.write(map[string]string{"_tag": "Pong"}); err != nil {
					return err
				}
			case "Chunk":
				if env.RequestID != id {
					continue
				}
				resync := false
				for _, raw := range env.Values {
					var ev ShellEvent
					if err := json.Unmarshal(raw, &ev); err != nil {
						continue // unknown event shape: skip, keep the stream
					}
					if ev.Kind == "snapshot-required" {
						resync = true
						continue
					}
					onEvent(ev)
				}
				if err := w.write(map[string]string{"_tag": "Ack", "requestId": id}); err != nil {
					return err
				}
				if resync {
					return ErrResync
				}
			case "Exit":
				if env.RequestID == id {
					return errors.New("T3 closed the shell stream")
				}
			}
		}
	}
}

// dispatch sends one orchestration command and waits for its receipt.
func (c *Client) dispatch(ctx context.Context, payload map[string]any) error {
	return c.dispatchChecked(ctx, payload, nil)
}

func (c *Client) dispatchChecked(ctx context.Context, payload map[string]any, check func(rpcEnvelope) error) error {
	ctx, cancel := context.WithTimeout(ctx, dispatchTimeout)
	defer cancel()
	w, err := c.dial(ctx)
	if err != nil {
		return err
	}
	defer w.conn.Close()
	stop := context.AfterFunc(ctx, func() { w.conn.Close() })
	defer stop()
	id, _ := payload["commandId"].(string)
	if err := w.write(rpcRequest(id, "orchestration.dispatchCommand", payload)); err != nil {
		return err
	}
	for {
		data, err := w.read()
		if err != nil {
			if ctx.Err() != nil {
				return errors.New("T3 dispatch receipt timed out")
			}
			return fmt.Errorf("T3 dispatch read: %w", scrub(err))
		}
		envs, err := decodeEnvelopes(data)
		if err != nil {
			return err
		}
		for _, env := range envs {
			if env.Tag == "Ping" {
				_ = w.write(map[string]string{"_tag": "Pong"})
				continue
			}
			if env.Tag != "Exit" || env.RequestID != id {
				continue
			}
			if check != nil {
				return check(env)
			}
			if env.Exit == nil || env.Exit.Tag != "Success" {
				return ErrRejected
			}
			return nil
		}
	}
}

// Respond implements T3.
func (c *Client) Respond(ctx context.Context, threadID, requestID string, answers map[string]any) error {
	return c.dispatch(ctx, map[string]any{
		"type":      "runtime-request.respond",
		"commandId": uuid.NewString(),
		"threadId":  threadID,
		"requestId": requestID,
		"answers":   answers,
	})
}

var messageNamespace = uuid.MustParse("0b1e0f6c-6f1c-4d0e-9a59-6b1a3c2f7d10")

// Message implements T3. The same key always yields the same command and
// message IDs, so T3 deduplicates a retried relay.
func (c *Client) Message(ctx context.Context, threadID, text, key string) error {
	if key == "" {
		key = uuid.NewString()
	}
	return c.dispatch(ctx, messageCommand(threadID, text, key, map[string]string{"type": "queue_after_active"}))
}

func messageCommand(threadID, text, key string, mode map[string]string) map[string]any {
	return map[string]any{
		"type":           "message.dispatch",
		"createdBy":      "agent",
		"creationSource": "provider",
		"senderThreadId": threadID,
		"threadId":       threadID,
		"commandId":      uuid.NewSHA1(messageNamespace, []byte("t3pager:command:"+key)).String(),
		"messageId":      uuid.NewSHA1(messageNamespace, []byte("t3pager:message:"+key)).String(),
		"text":           text,
		"attachments":    []any{},
		"dispatchMode":   mode,
	}
}

// scrub drops URL details (which never carry the token, but may carry hosts)
// from transport errors.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
