package jit

import (
	"sync"
	"testing"
)

func TestCacheHitRefcountAndEviction(t *testing.T) {
	requireNative(t)
	cache := NewCache(2)
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Errorf("cache close: %v", err)
		}
	})

	mod1 := assembleModule(nil, []byte{opI64Const, 11, opEnd}, 1, false)
	mod2 := assembleModule(nil, []byte{opI64Const, 22, opEnd}, 1, false)
	mod3 := assembleModule(nil, []byte{opI64Const, 33, opEnd}, 1, false)

	h1, hit, err := cache.GetOrCompile(mod1, genMemSize)
	if err != nil || hit {
		t.Fatalf("first GetOrCompile(mod1) = hit=%v, err=%v; want hit=false, err=nil", hit, err)
	}
	h1b, hit, err := cache.GetOrCompile(mod1, genMemSize)
	if err != nil || !hit {
		t.Fatalf("second GetOrCompile(mod1) = hit=%v, err=%v; want hit=true, err=nil", hit, err)
	}
	if h1.Code() != h1b.Code() {
		t.Fatalf("cache hit returned different *Code pointer")
	}

	// Different memSize must not alias the same cache entry.
	h1DiffMem, hit, err := cache.GetOrCompile(mod1, genMemSize*2)
	if err != nil || hit {
		t.Fatalf("GetOrCompile(mod1, 2*genMemSize) = hit=%v, err=%v; want miss", hit, err)
	}
	h1DiffMem.Release()

	// Insert mod2 and mod3 to evict mod1 (cache maxEntries == 2).
	h2, _, err := cache.GetOrCompile(mod2, genMemSize)
	if err != nil {
		t.Fatal(err)
	}
	h3, _, err := cache.GetOrCompile(mod3, genMemSize)
	if err != nil {
		t.Fatal(err)
	}
	st := cache.Stats()
	if st.Evictions == 0 || st.Entries != 2 {
		t.Fatalf("after eviction stats = %+v; want Evictions>0 and Entries=2", st)
	}

	// Even after eviction and Close, held handles must remain callable until Released.
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	mem := make([]byte, genMemSize)
	var fr Frame
	for _, tc := range []struct {
		h    *CachedCode
		want int64
	}{
		{h1, 11},
		{h1b, 11},
		{h2, 22},
		{h3, 33},
	} {
		got, err := tc.h.Code().Call(&fr, mem, [NumParams]int64{}, nil)
		if err != nil || got != tc.want {
			t.Fatalf("held handle Call = %d, %v; want %d", got, err, tc.want)
		}
		tc.h.Release()
		// Double Release must be safe.
		tc.h.Release()
	}
}

func TestCacheConcurrent(t *testing.T) {
	requireNative(t)
	cache := NewCache(8)
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Errorf("cache close: %v", err)
		}
	})

	mods := make([][]byte, 4)
	for i := range mods {
		mods[i] = assembleModule(nil, []byte{opI64Const, byte(i + 1), opEnd}, 1, false)
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mem := make([]byte, genMemSize)
			var fr Frame
			for i := range 50 {
				idx := (g + i) % len(mods)
				h, _, err := cache.GetOrCompile(mods[idx], genMemSize)
				if err != nil {
					t.Errorf("GetOrCompile: %v", err)
					return
				}
				got, err := h.Code().Call(&fr, mem, [NumParams]int64{}, nil)
				if err != nil || got != int64(idx+1) {
					t.Errorf("Call = %d, %v; want %d", got, err, idx+1)
				}
				h.Release()
			}
		}()
	}
	wg.Wait()

	st := cache.Stats()
	if st.Hits == 0 {
		t.Fatalf("expected cache hits under concurrent load; stats=%+v", st)
	}
}
