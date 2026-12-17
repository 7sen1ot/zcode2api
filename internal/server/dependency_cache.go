package server

import (
	"context"
	"sync"
	"time"

	"zcode2api/internal/shared"
)

// Settings can also change outside the application, e.g. a manual install.
const dependencyStatusTTL = 30 * time.Second

type dependencyStatus struct {
	ready   chan struct{}
	result  shared.M
	expires time.Time
}

type dependencyStatusCache struct {
	mu      sync.Mutex
	entries map[browserRuntimePaths]*dependencyStatus
}

// Only callers checking the same paths wait together. Results are read-only.
func (cache *dependencyStatusCache) load(ctx context.Context, key browserRuntimePaths, probe func() (shared.M, bool)) shared.M {
	for ctx.Err() == nil {
		cache.mu.Lock()
		entry := cache.entries[key]
		if entry != nil && entry.ready != nil {
			ready := entry.ready
			cache.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil
			case <-ready:
				continue
			}
		}
		if entry != nil && time.Now().Before(entry.expires) {
			cache.mu.Unlock()
			return entry.result
		}
		if cache.entries == nil {
			cache.entries = make(map[browserRuntimePaths]*dependencyStatus)
		}
		entry = &dependencyStatus{ready: make(chan struct{})}
		cache.entries[key] = entry
		cache.mu.Unlock()

		var reusable bool
		defer func() {
			cache.mu.Lock()
			defer cache.mu.Unlock()
			close(entry.ready)
			entry.ready = nil
			// Installation may have reset the cache during this probe.
			if cache.entries[key] != entry {
				return
			}
			if !reusable {
				delete(cache.entries, key)
				return
			}
			entry.expires = time.Now().Add(dependencyStatusTTL)
			if len(cache.entries) > 16 {
				for k, v := range cache.entries {
					if v != entry && v.ready == nil {
						delete(cache.entries, k)
						break
					}
				}
			}
		}()
		entry.result, reusable = probe()
		return entry.result
	}
	return nil
}

func (cache *dependencyStatusCache) reset() {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.entries = nil
}
