package tools

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func webFetchTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ContextWithNetworkPolicy(ctx, &CapabilityPolicy{AllowInternalNetworks: true})
}

func TestWebFetchCachesNormalizedURLForOneRun(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		io.WriteString(w, "<p>Page content</p>")
	}))
	defer server.Close()

	tool := NewWebFetchTool()
	parent := webFetchTestContext(t)
	run, clear := WithWebFetchRunCache(parent)
	defer clear()
	first, err := tool.Execute(run, server.URL)
	if err != nil || !strings.Contains(first, "Page content") {
		t.Fatalf("first fetch = %q, %v", first, err)
	}
	repeated, err := tool.ExecuteJSON(run, map[string]string{"url": server.URL + "/#section"})
	if err != nil || repeated != first {
		t.Fatalf("repeated fetch = %q, %v; want %q", repeated, err, first)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("same URL made %d requests; want 1", got)
	}

	if _, err := tool.Execute(run, server.URL+"/?page=2"); err != nil {
		t.Fatal(err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("different query made %d total requests; want 2", got)
	}

	nextRun, clearNext := WithWebFetchRunCache(parent)
	defer clearNext()
	if _, err := tool.Execute(nextRun, server.URL); err != nil {
		t.Fatal(err)
	}
	if got := requests.Load(); got != 3 {
		t.Fatalf("different run made %d total requests; want 3", got)
	}

	clear()
	if _, err := tool.Execute(run, server.URL); err != nil {
		t.Fatal(err)
	}
	if got := requests.Load(); got != 4 {
		t.Fatalf("closed run made %d total requests; want 4", got)
	}
}

func TestWebFetchRetriesFailedResponses(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "<p>Recovered</p>")
	}))
	defer server.Close()

	tool := NewWebFetchTool()
	run, clear := WithWebFetchRunCache(webFetchTestContext(t))
	defer clear()
	if _, err := tool.Execute(run, server.URL); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("first fetch error = %v; want HTTP 503", err)
	}
	for range 2 {
		result, err := tool.Execute(run, server.URL)
		if err != nil || !strings.Contains(result, "Recovered") {
			t.Fatalf("fetch after failure = %q, %v", result, err)
		}
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("got %d requests; want one failed request and one successful retry", got)
	}
}

func TestWebFetchCoalescesConcurrentRequests(t *testing.T) {
	var requests atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			io.WriteString(w, "<p>Shared response</p>")
		case <-r.Context().Done():
		}
	}))
	defer server.Close()

	tool := NewWebFetchTool()
	run, clear := WithWebFetchRunCache(webFetchTestContext(t))
	defer clear()
	type fetchResult struct {
		content string
		err     error
	}
	const callers = 12
	results := make(chan fetchResult, callers)
	fetch := func() {
		result, err := tool.Execute(run, server.URL)
		results <- fetchResult{result, err}
	}
	go fetch()
	select {
	case <-started:
	case <-run.Done():
		close(release)
		t.Fatal("first request did not reach the server")
	}
	for range callers - 1 {
		go fetch()
	}
	close(release)
	for range callers {
		result := <-results
		if result.err != nil || !strings.Contains(result.content, "Shared response") {
			t.Errorf("concurrent fetch = %q, %v", result.content, result.err)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("%d concurrent calls made %d requests; want 1", callers, got)
	}
}

type waitingFetchContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (ctx *waitingFetchContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func TestWebFetchWaiterRetriesAfterOwnerCancellation(t *testing.T) {
	var requests atomic.Int32
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
			return
		}
		io.WriteString(w, "<p>Retry succeeded</p>")
	}))
	defer server.Close()

	tool := NewWebFetchTool()
	run, clear := WithWebFetchRunCache(webFetchTestContext(t))
	defer clear()
	owner, cancelOwner := context.WithCancel(run)
	defer cancelOwner()
	ownerResult := make(chan error, 1)
	go func() {
		_, err := tool.Execute(owner, server.URL)
		ownerResult <- err
	}()
	select {
	case <-started:
	case <-run.Done():
		t.Fatal("owner did not reach the server")
	}

	waiter := &waitingFetchContext{Context: run, waiting: make(chan struct{})}
	waiterResult := make(chan error, 1)
	go func() {
		result, err := tool.Execute(waiter, server.URL)
		if err == nil && !strings.Contains(result, "Retry succeeded") {
			err = errors.New("missing retry response")
		}
		waiterResult <- err
	}()
	select {
	case <-waiter.waiting:
	case <-run.Done():
		t.Fatal("second caller did not begin waiting for the owner")
	}

	cancelOwner()
	if err := <-ownerResult; !errors.Is(err, context.Canceled) {
		t.Errorf("owner error = %v; want context cancellation", err)
	}
	if err := <-waiterResult; err != nil {
		t.Errorf("waiter failed after owner cancellation: %v", err)
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("got %d requests; want one canceled request and one successful retry", got)
	}
}
