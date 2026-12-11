package jit

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"sync/atomic"
)

// DefaultCacheEntries is the default maximum number of compiled blocks
// retained in a Cache before least-recently-used entries are evicted.
const DefaultCacheEntries = 4096

// CacheStats reports Cache activity and current residency.
type CacheStats struct {
	Hits      int
	Misses    int
	Entries   int
	Evictions int
	CodeBytes int
}

type cacheKey struct {
	hash    [sha256.Size]byte
	memSize uint64
}

type cacheEntry struct {
	key       cacheKey
	elem      *list.Element
	code      *Code
	codeBytes int
	// refs counts live CachedCode handles plus 1 while resident in
	// Cache.entries. code.Free is called when refs drops to 0.
	refs int
}

// Cache is a thread-safe, reference-counted LRU cache of compiled
// native code keyed by (sha256(wasm), memSize).
type Cache struct {
	mu         sync.Mutex
	maxEntries int
	entries    map[cacheKey]*cacheEntry
	lru        *list.List
	closed     bool

	hits      int
	misses    int
	evictions int
	codeBytes int
}

// NewCache creates a Cache retaining up to maxEntries compiled blocks
// (DefaultCacheEntries if maxEntries <= 0).
func NewCache(maxEntries int) *Cache {
	if maxEntries <= 0 {
		maxEntries = DefaultCacheEntries
	}
	return &Cache{
		maxEntries: maxEntries,
		entries:    make(map[cacheKey]*cacheEntry),
		lru:        list.New(),
	}
}

// CachedCode is a reference-counted handle to a compiled Code in a
// Cache. Call Release when the slot no longer uses it.
type CachedCode struct {
	cache    *Cache
	entry    *cacheEntry
	released atomic.Bool
}

// Code returns the underlying executable Code.
func (h *CachedCode) Code() *Code { return h.entry.code }

// CodeBytes returns the machine code size in bytes.
func (h *CachedCode) CodeBytes() int { return h.entry.codeBytes }

// BlockID returns the stable 64-bit identifier of the cached block,
// matching BlockID on the wasm module it was compiled from.
func (h *CachedCode) BlockID() uint64 {
	return binary.LittleEndian.Uint64(h.entry.key.hash[:8])
}

// BlockID returns the stable 64-bit identifier of a compiled guest
// block's wasm module, derived from the first 8 bytes of its SHA-256
// digest.
func BlockID(wasm []byte) uint64 {
	sum := sha256.Sum256(wasm)
	return binary.LittleEndian.Uint64(sum[:8])
}

// Release drops this reference to the cached Code, freeing its
// executable memory once the cache and all other handles have released
// it. Safe to call more than once.
func (h *CachedCode) Release() {
	if h == nil || !h.released.CompareAndSwap(false, true) {
		return
	}
	if h.cache == nil {
		h.entry.code.Free()
		return
	}
	var toFree *Code
	h.cache.mu.Lock()
	h.entry.refs--
	if h.entry.refs == 0 {
		toFree = h.entry.code
	}
	h.cache.mu.Unlock()
	if toFree != nil {
		toFree.Free()
	}
}

// GetOrCompile returns a CachedCode for wasm compiled against memSize,
// hitting the cache when present or compiling and inserting it on a
// miss. hit reports whether the entry came from the cache.
func (c *Cache) GetOrCompile(wasm []byte, memSize uint64) (handle *CachedCode, hit bool, err error) {
	key := cacheKey{
		hash:    sha256.Sum256(wasm),
		memSize: memSize,
	}

	c.mu.Lock()
	if !c.closed {
		if e, ok := c.entries[key]; ok {
			e.refs++
			c.lru.MoveToFront(e.elem)
			c.hits++
			c.mu.Unlock()
			return &CachedCode{cache: c, entry: e}, true, nil
		}
	}
	c.mu.Unlock()

	f, err := Parse(wasm, memSize)
	if err != nil {
		return nil, false, err
	}
	p, err := Compile(f, memSize)
	if err != nil {
		return nil, false, err
	}
	code, err := Load(p)
	if err != nil {
		return nil, false, err
	}
	codeBytes := 4 * len(p.Code)

	var toFree []*Code
	c.mu.Lock()
	if c.closed {
		c.misses++
		c.mu.Unlock()
		return &CachedCode{entry: &cacheEntry{key: key, code: code, codeBytes: codeBytes, refs: 1}}, false, nil
	}
	if e, ok := c.entries[key]; ok {
		e.refs++
		c.lru.MoveToFront(e.elem)
		c.misses++
		c.mu.Unlock()
		code.Free()
		return &CachedCode{cache: c, entry: e}, false, nil
	}
	e := &cacheEntry{
		key:       key,
		code:      code,
		codeBytes: codeBytes,
		refs:      2, // 1 for cache residency + 1 for caller
	}
	e.elem = c.lru.PushFront(e)
	c.entries[key] = e
	c.misses++
	c.codeBytes += codeBytes
	for len(c.entries) > c.maxEntries {
		back := c.lru.Back()
		if back == nil {
			break
		}
		evict := back.Value.(*cacheEntry)
		c.lru.Remove(back)
		delete(c.entries, evict.key)
		c.codeBytes -= evict.codeBytes
		c.evictions++
		evict.refs--
		if evict.refs == 0 {
			toFree = append(toFree, evict.code)
		}
	}
	c.mu.Unlock()

	for _, dead := range toFree {
		dead.Free()
	}
	return &CachedCode{cache: c, entry: e}, false, nil
}

// Stats returns a snapshot of the cache's counters.
func (c *Cache) Stats() CacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CacheStats{
		Hits:      c.hits,
		Misses:    c.misses,
		Entries:   len(c.entries),
		Evictions: c.evictions,
		CodeBytes: c.codeBytes,
	}
}

// Close evicts all entries from the cache and frees every Code not
// currently held by a live CachedCode handle. Remaining codes are freed
// when their last handle calls Release.
func (c *Cache) Close() error {
	var toFree []*Code
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		for k, e := range c.entries {
			delete(c.entries, k)
			e.refs--
			if e.refs == 0 {
				toFree = append(toFree, e.code)
			}
		}
		c.lru.Init()
		c.codeBytes = 0
	}
	c.mu.Unlock()

	for _, dead := range toFree {
		dead.Free()
	}
	return nil
}
