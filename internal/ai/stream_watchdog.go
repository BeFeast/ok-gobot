package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"ok-gobot/internal/logger"
)

const (
	DefaultStreamHeaderTimeout = 3 * time.Minute
	DefaultStreamIdleTimeout   = 5 * time.Minute
	maxMalformedStreamEvents   = 5
)

type StreamTimeouts struct {
	Header time.Duration
	Idle   time.Duration
}

var streamHTTPClients sync.Map

func streamHTTPClient(timeouts StreamTimeouts) *http.Client {
	timeout := timeouts.Header
	if timeout <= 0 {
		timeout = DefaultStreamHeaderTimeout
	}
	if client, ok := streamHTTPClients.Load(timeout); ok {
		return client.(*http.Client)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = timeout
	client, _ := streamHTTPClients.LoadOrStore(timeout, &http.Client{Transport: streamTransport{transport}})
	return client.(*http.Client)
}

type streamTransport struct{ transport *http.Transport }

func (transport streamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := transport.transport.RoundTrip(req)
	if err != nil && req.Context().Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("stream request timed out before response headers (%v): %w", err, io.ErrUnexpectedEOF)
	}
	return resp, err
}

type streamIdleError struct{ timeout time.Duration }

func (err *streamIdleError) Error() string {
	return fmt.Sprintf("model stream idle for %s without a parsed event", err.timeout)
}

func (err *streamIdleError) Unwrap() error { return io.ErrUnexpectedEOF }

type streamWatchdog struct {
	ctx       context.Context
	cancel    context.CancelCauseFunc
	provider  string
	idle      time.Duration
	malformed int

	mu      sync.Mutex
	timer   *time.Timer
	expires time.Time
	closed  bool
}

func newStreamWatchdog(ctx context.Context, cfg ProviderConfig) *streamWatchdog {
	streamCtx, cancel := context.WithCancelCause(ctx)
	idle := cfg.StreamTimeouts.Idle
	if idle <= 0 {
		idle = DefaultStreamIdleTimeout
	}
	return &streamWatchdog{ctx: streamCtx, cancel: cancel, provider: cfg.Name, idle: idle}
}

func (stream *streamWatchdog) start() {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	stream.expires = time.Now().Add(stream.idle)
	stream.timer = time.AfterFunc(stream.idle, stream.checkIdle)
}

func (stream *streamWatchdog) checkIdle() {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if stream.closed || stream.ctx.Err() != nil {
		return
	}
	if remaining := time.Until(stream.expires); remaining > 0 {
		stream.timer.Reset(remaining)
		return
	}
	stream.cancel(&streamIdleError{timeout: stream.idle})
}

func (stream *streamWatchdog) close() {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	stream.closed = true
	if stream.timer != nil {
		stream.timer.Stop()
	}
	stream.cancel(nil)
}

func (stream *streamWatchdog) parse(data string, target any) (bool, error) {
	err := json.Unmarshal([]byte(data), target)
	if err != nil || data == "null" {
		stream.malformed++
		logger.Warnf("%s stream: malformed data event (%d/%d)", stream.provider, stream.malformed, maxMalformedStreamEvents)
		if stream.malformed >= maxMalformedStreamEvents {
			return false, fmt.Errorf("%s stream sent %d consecutive malformed data events: %w", stream.provider, stream.malformed, io.ErrUnexpectedEOF)
		}
		return false, nil
	}
	stream.malformed = 0
	stream.mu.Lock()
	stream.expires = time.Now().Add(stream.idle)
	stream.mu.Unlock()
	return true, nil
}

func (stream *streamWatchdog) readError(err error) error {
	if cause := context.Cause(stream.ctx); cause != nil {
		return cause
	}
	return err
}

func streamData(line string) (string, bool) {
	data, ok := strings.CutPrefix(line, "data:")
	return strings.TrimSpace(data), ok
}
