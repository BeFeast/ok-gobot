package tools

import (
	"context"
	"errors"
	"sync"

	"ok-gobot/internal/logger"
)

type webFetchRunCacheKey struct{}

type webFetchCacheKey struct {
	url       string
	policy    *CapabilityPolicy // Redirect and transport permissions must match.
	userAgent string
}

type webFetchCacheEntry struct {
	done        chan struct{}
	result      string
	err         error
	interrupted bool
}

type webFetchRunCache struct {
	mu      sync.Mutex
	entries map[webFetchCacheKey]*webFetchCacheEntry
}

// WithWebFetchRunCache starts a fresh cache for one agent run. Call the returned
// cleanup at run end, even if a background tool still holds the context.
func WithWebFetchRunCache(ctx context.Context) (context.Context, func()) {
	cache := &webFetchRunCache{entries: make(map[webFetchCacheKey]*webFetchCacheEntry)}
	return context.WithValue(ctx, webFetchRunCacheKey{}, cache), func() {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		cache.entries = nil
	}
}

func (c *webFetchRunCache) fetch(ctx context.Context, key webFetchCacheKey, fetch func() (string, error)) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}

		c.mu.Lock()
		if c.entries == nil {
			c.mu.Unlock()
			return fetch()
		}
		if entry, ok := c.entries[key]; ok {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-entry.done:
				// A still-active caller can retry if the owner lost its context.
				if entry.interrupted {
					continue
				}
				if entry.err == nil {
					logger.Debugf("web_fetch: served from per-run cache")
				}
				return entry.result, entry.err
			}
		}
		entry := &webFetchCacheEntry{done: make(chan struct{})}
		c.entries[key] = entry
		c.mu.Unlock()

		entry.result, entry.err = fetch()
		if ctxErr := ctx.Err(); ctxErr != nil {
			entry.interrupted = errors.Is(entry.err, ctxErr)
		}

		c.mu.Lock()
		if entry.err != nil {
			delete(c.entries, key)
		}
		close(entry.done)
		c.mu.Unlock()
		return entry.result, entry.err
	}
}
