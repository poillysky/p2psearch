package api

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/p2psearch/p2psearch/internal/engine"
)

const (
	rexHubCacheTTL        = 90 * time.Second
	rexHubCacheMaxEntries = 64
	rexHubCacheGrowFetch  = 200
)

type rexHubCacheEntry struct {
	results   []engine.Result
	fetchedAt time.Time
	complete  bool
	elapsedMs int64
	errText   string
}

type rexHubSearchCache struct {
	mu      sync.Mutex
	entries map[string]*rexHubCacheEntry
}

func newRexHubSearchCache() *rexHubSearchCache {
	return &rexHubSearchCache{entries: make(map[string]*rexHubCacheEntry)}
}

func (c *rexHubSearchCache) get(key string, now time.Time) (*rexHubCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if now.Sub(entry.fetchedAt) > rexHubCacheTTL {
		delete(c.entries, key)
		return nil, false
	}
	return entry, true
}

func (c *rexHubSearchCache) put(key string, entry *rexHubCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= rexHubCacheMaxEntries {
		now := time.Now()
		for k, e := range c.entries {
			if now.Sub(e.fetchedAt) > rexHubCacheTTL {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= rexHubCacheMaxEntries {
			var oldestKey string
			var oldest time.Time
			for k, e := range c.entries {
				if oldestKey == "" || e.fetchedAt.Before(oldest) {
					oldestKey = k
					oldest = e.fetchedAt
				}
			}
			if oldestKey != "" {
				delete(c.entries, oldestKey)
			}
		}
	}
	c.entries[key] = entry
}

func rexHubCacheKey(keyword string, opts engine.SearchOpts, wait time.Duration) string {
	return fmt.Sprintf("%s|%s|%d|%d|%d|%d|%s|%s|%t|%d",
		strings.ToLower(engine.NormalizeQuery(keyword)),
		string(opts.Mode),
		opts.MinSize,
		opts.MaxSize,
		opts.MinSources,
		opts.MinCompleteSources,
		strings.ToLower(opts.FileType),
		strings.ToLower(opts.Extension),
		opts.Strict,
		wait.Milliseconds(),
	)
}
