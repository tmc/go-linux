package linux

import (
	"github.com/goccy/go-linux/internal/jit"
	"github.com/goccy/go-linux/internal/kernel"
)

// BlockHook receives the stable 64-bit identifier of each JIT-compiled
// guest block before it executes. Implementations should use pointer
// receivers so CPUConfig remains comparable.
type BlockHook = kernel.BlockHook

// JITCache is a thread-safe, reference-counted cache of compiled guest
// CPU native code shared across machines (including Restore) via
// CPUConfig.JITCache.
type JITCache struct {
	cache *jit.Cache
}

// JITCacheStats reports JITCache activity and current residency.
type JITCacheStats struct {
	Hits      int
	Misses    int
	Entries   int
	Evictions int
	CodeBytes int
}

// NewJITCache creates a JITCache. Close it when no longer needed.
func NewJITCache() *JITCache {
	return &JITCache{cache: jit.NewCache(0)}
}

// Stats returns a snapshot of the cache's counters.
func (c *JITCache) Stats() JITCacheStats {
	if c == nil || c.cache == nil {
		return JITCacheStats{}
	}
	s := c.cache.Stats()
	return JITCacheStats{
		Hits:      s.Hits,
		Misses:    s.Misses,
		Entries:   s.Entries,
		Evictions: s.Evictions,
		CodeBytes: s.CodeBytes,
	}
}

// Close evicts all entries from the cache and frees compiled code not
// currently held by a running machine. Code still in use is freed when
// its machine closes.
func (c *JITCache) Close() error {
	if c == nil || c.cache == nil {
		return nil
	}
	return c.cache.Close()
}
