package linux_test

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/internal/jit"
	"github.com/goccy/go-linux/internal/translate"
)

// guestWorkloads are programs whose output depends only on themselves:
// a machine with either JIT must print exactly what one without prints.
var guestWorkloads = []struct{ name, script string }{
	{"shell arithmetic", `i=0; s=0; while [ $i -lt 20000 ]; do s=$(( (s * 31 + i) % 1000003 )); i=$((i+1)); done; echo $s`},
	{"sort", `seq 1 30000 | awk '{ print ($1 * 7919) % 100003 }' | sort -n | md5sum`},
	{"sha256", `dd if=/dev/zero bs=64k count=64 2>/dev/null | tr '\0' 'a' | sha256sum`},
	{"awk", `awk 'BEGIN { s = 0; for (i = 0; i < 100000; i++) { s = (s + i * i) % 2147483647; if (i % 10 == 0) x = x i % 10 } print s, length(x) }'`},
	{"gzip", `seq 1 50000 | gzip -c | gzip -dc | md5sum; seq 1 50000 | gzip -c | wc -c`},
	{"text", `seq 1 20000 | sed 's/1/one/g' | grep -c one; seq 1 5000 | tr '0-9' 'a-j' | sort -r | head -3 | od -c | md5sum`},
	{"files", `mkdir -p /tmp/d && i=0; while [ $i -lt 200 ]; do echo $i > /tmp/d/f$i; i=$((i+1)); done; cat /tmp/d/* | sort -n | tail -1; ls /tmp/d | wc -l; rm -r /tmp/d`},
}

// nativeCode skips a test of a JIT on a platform it has no code
// generator for, and fails it where it has one (arm64 on Linux and
// macOS) and does not run: there a JIT that broke is no skip.
func nativeCode(t testing.TB, kind linux.JIT) {
	t.Helper()
	var err error
	switch kind {
	case linux.RegionJIT:
		err = jit.Available()
	case linux.BasicBlockJIT:
		err = translate.Available()
	default:
		t.Fatalf("nativeCode of %v", kind)
	}
	if err == nil {
		return
	}
	if runtime.GOARCH != "arm64" || (runtime.GOOS != "linux" && runtime.GOOS != "darwin") {
		t.Skipf("no native code on %s/%s: %v", runtime.GOOS, runtime.GOARCH, err)
	}
	t.Fatalf("%v does not run on %s/%s, which it is built for: %v", kind, runtime.GOOS, runtime.GOARCH, err)
}

// TestGuestJITMatchesInterpreter runs the workloads on a machine
// without a JIT and on one with each JIT, and compares what they print.
func TestGuestJITMatchesInterpreter(t *testing.T) {
	run := func(t *testing.T, kind linux.JIT) []linux.Result {
		vm, err := linux.New(linux.Config{CPU: linux.CPUConfig{JIT: kind}})
		if err != nil {
			t.Fatal(err)
		}
		defer closeNow(t, vm)
		var out []linux.Result
		for _, w := range guestWorkloads {
			start := time.Now()
			res, err := vm.Exec(context.Background(), "sh", "-c", w.script)
			if err != nil {
				t.Fatalf("%s: %v", w.name, err)
			}
			t.Logf("%s (%v): %v", w.name, kind, time.Since(start))
			out = append(out, res)
		}
		return out
	}
	want := run(t, linux.NoJIT)
	for i, w := range guestWorkloads {
		if want[i].ExitCode != 0 || want[i].Stdout == "" {
			t.Errorf("%s: %+v", w.name, want[i])
		}
	}
	for _, kind := range []linux.JIT{linux.RegionJIT, linux.BasicBlockJIT} {
		t.Run(kind.String(), func(t *testing.T) {
			nativeCode(t, kind)
			got := run(t, kind)
			for i, w := range guestWorkloads {
				if want[i] != got[i] {
					t.Errorf("%s: without a JIT %+v, with %v %+v", w.name, want[i], kind, got[i])
				}
			}
		})
	}
}

// An unknown JIT is refused.
func TestUnknownJITIsRefused(t *testing.T) {
	if vm, err := linux.New(linux.Config{CPU: linux.CPUConfig{JIT: linux.BasicBlockJIT + 1}}); err == nil {
		closeNow(t, vm)
		t.Fatal("New accepted JIT(3)")
	}
}

func TestGuestJITCacheAcrossRestores(t *testing.T) {
	nativeCode(t, linux.RegionJIT)
	cache := linux.NewJITCache()
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Errorf("cache close: %v", err)
		}
	})

	base := boot(t, linux.Config{CPU: linux.CPUConfig{JIT: linux.RegionJIT, JITCache: cache}})
	snap := snapshot(t, base)

	const script = `dd if=/dev/zero bs=64k count=16 2>/dev/null | sha256sum`
	var want string
	const restores = 20
	for i := range restores {
		vm, err := linux.Restore(snap, linux.Config{
			CPU: linux.CPUConfig{JIT: linux.RegionJIT, JITCache: cache},
		})
		if err != nil {
			t.Fatalf("restore %d: %v", i, err)
		}
		res, err := vm.Exec(context.Background(), "sh", "-c", script)
		closeErr := vm.Close()
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("restore %d exec: %+v, %v", i, res, err)
		}
		if closeErr != nil {
			t.Fatalf("restore %d close: %v", i, closeErr)
		}
		if i == 0 {
			want = res.Stdout
		} else if res.Stdout != want {
			t.Fatalf("restore %d stdout = %q, want %q", i, res.Stdout, want)
		}
	}

	st := cache.Stats()
	total := st.Hits + st.Misses
	hitRate := 0.0
	if total > 0 {
		hitRate = 100 * float64(st.Hits) / float64(total)
	}
	t.Logf("JITCache across %d restores: hits=%d misses=%d hit_rate=%.1f%% entries=%d code_bytes=%d",
		restores, st.Hits, st.Misses, hitRate, st.Entries, st.CodeBytes)
	if st.Hits == 0 {
		t.Fatalf("expected JITCache hits > 0 across %d restores; stats=%+v", restores, st)
	}
}

func TestGuestJITCacheConcurrentRestores(t *testing.T) {
	nativeCode(t, linux.RegionJIT)
	cache := linux.NewJITCache()
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Errorf("cache close: %v", err)
		}
	})

	base := boot(t, linux.Config{CPU: linux.CPUConfig{JIT: linux.RegionJIT, JITCache: cache}})
	snap := snapshot(t, base)

	const script = `dd if=/dev/zero bs=64k count=8 2>/dev/null | sha256sum`
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 3 {
				vm, err := linux.Restore(snap, linux.Config{
					CPU: linux.CPUConfig{JIT: linux.RegionJIT, JITCache: cache},
				})
				if err != nil {
					t.Errorf("g%d/%d restore: %v", g, i, err)
					return
				}
				res, err := vm.Exec(context.Background(), "sh", "-c", script)
				if err != nil || res.ExitCode != 0 {
					t.Errorf("g%d/%d exec: %+v, %v", g, i, res, err)
				}
				if err := vm.Close(); err != nil {
					t.Errorf("g%d/%d close: %v", g, i, err)
				}
			}
		}()
	}
	wg.Wait()
	if st := cache.Stats(); st.Hits == 0 {
		t.Fatalf("expected JITCache hits > 0 under concurrent restores; stats=%+v", st)
	}
}

func TestGuestJITCacheRestoreTiming(t *testing.T) {
	nativeCode(t, linux.RegionJIT)
	base := boot(t, linux.Config{CPU: linux.CPUConfig{JIT: linux.RegionJIT}})
	snap := snapshot(t, base)

	const (
		restores = 20
		script   = `dd if=/dev/zero bs=64k count=16 2>/dev/null | sha256sum`
	)

	runArm := func(name string, cache *linux.JITCache) time.Duration {
		start := time.Now()
		for i := range restores {
			vm, err := linux.Restore(snap, linux.Config{
				CPU: linux.CPUConfig{JIT: linux.RegionJIT, JITCache: cache},
			})
			if err != nil {
				t.Fatalf("%s restore %d: %v", name, i, err)
			}
			res, err := vm.Exec(context.Background(), "sh", "-c", script)
			if err != nil || res.ExitCode != 0 {
				if cerr := vm.Close(); cerr != nil {
					t.Errorf("%s close after exec error %d: %v", name, i, cerr)
				}
				t.Fatalf("%s exec %d: %+v, %v", name, i, res, err)
			}
			if err := vm.Close(); err != nil {
				t.Fatalf("%s close %d: %v", name, i, err)
			}
		}
		return time.Since(start)
	}

	coldDur := runArm("cold", nil)
	cache := linux.NewJITCache()
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Errorf("cache close: %v", err)
		}
	})
	cachedDur := runArm("cached", cache)
	st := cache.Stats()
	hitRate := 0.0
	if st.Hits+st.Misses > 0 {
		hitRate = 100 * float64(st.Hits) / float64(st.Hits+st.Misses)
	}
	t.Logf("20-restore sha256sum: cold=%v (%.2fms/restore) cached=%v (%.2fms/restore) speedup=%.2fx hits=%d misses=%d hit_rate=%.1f%% entries=%d code_bytes=%d",
		coldDur, float64(coldDur.Microseconds())/1000/restores,
		cachedDur, float64(cachedDur.Microseconds())/1000/restores,
		float64(coldDur)/float64(cachedDur),
		st.Hits, st.Misses, hitRate, st.Entries, st.CodeBytes)
}

func TestGuestJITCacheAcrossResets(t *testing.T) {
	nativeCode(t, linux.RegionJIT)
	cache := linux.NewJITCache()
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Errorf("cache close: %v", err)
		}
	})

	cfg := linux.Config{CPU: linux.CPUConfig{JIT: linux.RegionJIT, JITCache: cache}}
	base := boot(t, cfg)
	snap := snapshot(t, base)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	vm := restore(t, snap, cfg)
	const script = `dd if=/dev/zero bs=64k count=16 2>/dev/null | sha256sum`
	var want string
	for i := range 5 {
		if i > 0 {
			if err := vm.Reset(snap); err != nil {
				t.Fatalf("reset %d: %v", i, err)
			}
		}
		res, err := vm.Exec(context.Background(), "sh", "-c", script)
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("reset %d exec: %+v, %v", i, res, err)
		}
		if i == 0 {
			want = res.Stdout
		} else if res.Stdout != want {
			t.Fatalf("reset %d stdout = %q, want %q", i, res.Stdout, want)
		}
	}
	if st := cache.Stats(); st.Hits == 0 {
		t.Fatalf("expected JITCache hits > 0 across resets; stats=%+v", st)
	}
}

type blockCollector struct {
	mu     sync.Mutex
	counts map[uint64]int
	total  int
}

func newBlockCollector() *blockCollector {
	return &blockCollector{counts: make(map[uint64]int)}
}

func (c *blockCollector) Block(id uint64) {
	c.mu.Lock()
	c.counts[id]++
	c.total++
	c.mu.Unlock()
}

func (c *blockCollector) snapshot() (total int, unique map[uint64]int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	unique = make(map[uint64]int, len(c.counts))
	for k, v := range c.counts {
		unique[k] = v
	}
	return c.total, unique
}

func TestCPUConfigComparable(t *testing.T) {
	a := newBlockCollector()
	b := newBlockCollector()
	if (linux.CPUConfig{}) != (linux.CPUConfig{}) {
		t.Fatal("zero CPUConfig != zero CPUConfig")
	}
	if (linux.CPUConfig{JIT: linux.RegionJIT, Blocks: a}) != (linux.CPUConfig{JIT: linux.RegionJIT, Blocks: a}) {
		t.Fatal("identical CPUConfig with pointer BlockHook did not compare equal")
	}
	if (linux.CPUConfig{JIT: linux.RegionJIT, Blocks: a}) == (linux.CPUConfig{JIT: linux.RegionJIT, Blocks: b}) {
		t.Fatal("distinct pointer BlockHooks compared equal")
	}
}

func TestGuestJITBlockHook(t *testing.T) {
	nativeCode(t, linux.RegionJIT)

	// JIT: false must never fire Blocks.
	offHook := newBlockCollector()
	vmOff := boot(t, linux.Config{CPU: linux.CPUConfig{JIT: linux.NoJIT, Blocks: offHook}})
	res, err := vmOff.Exec(context.Background(), "sh", "-c", `dd if=/dev/zero bs=64k count=8 2>/dev/null | sha256sum`)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("JIT=false exec: %+v, %v", res, err)
	}
	if total, _ := offHook.snapshot(); total != 0 {
		t.Fatalf("Blocks fired %d times with JIT: false, want 0", total)
	}

	// Shared JITCache with distinct workloads and concurrent restores.
	cache := linux.NewJITCache()
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Errorf("cache close: %v", err)
		}
	})

	base := boot(t, linux.Config{CPU: linux.CPUConfig{JIT: linux.RegionJIT, JITCache: cache}})
	snap := snapshot(t, base)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	runWorkload := func(script string) (int, map[uint64]int) {
		hook := newBlockCollector()
		vm, err := linux.Restore(snap, linux.Config{
			CPU: linux.CPUConfig{JIT: linux.RegionJIT, JITCache: cache, Blocks: hook},
		})
		if err != nil {
			t.Fatalf("restore: %v", err)
		}
		defer closeNow(t, vm)
		res, err := vm.Exec(context.Background(), "sh", "-c", script)
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("exec %q: %+v, %v", script, res, err)
		}
		return hook.snapshot()
	}

	shaTotal, shaBlocks := runWorkload(`dd if=/dev/zero bs=64k count=16 2>/dev/null | sha256sum`)
	gzipTotal, gzipBlocks := runWorkload(`seq 1 20000 | gzip -c | wc -c`)
	if shaTotal == 0 || len(shaBlocks) == 0 {
		t.Fatalf("sha256 workload observed no JIT blocks: total=%d unique=%d", shaTotal, len(shaBlocks))
	}
	if gzipTotal == 0 || len(gzipBlocks) == 0 {
		t.Fatalf("gzip workload observed no JIT blocks: total=%d unique=%d", gzipTotal, len(gzipBlocks))
	}
	diff := false
	for id := range gzipBlocks {
		if _, ok := shaBlocks[id]; !ok {
			diff = true
			break
		}
	}
	if !diff {
		t.Fatalf("expected distinct JIT block sets for sha256 (%d) and gzip (%d)", len(shaBlocks), len(gzipBlocks))
	}

	// Concurrent restores sharing JITCache with independent hooks + nil hook.
	const shaScript = `dd if=/dev/zero bs=64k count=16 2>/dev/null | sha256sum`
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var hook *blockCollector
			cfg := linux.Config{CPU: linux.CPUConfig{JIT: linux.RegionJIT, JITCache: cache}}
			if id != 0 {
				hook = newBlockCollector()
				cfg.CPU.Blocks = hook
			}
			vm, err := linux.Restore(snap, cfg)
			if err != nil {
				t.Errorf("g%d restore: %v", id, err)
				return
			}
			res, err := vm.Exec(context.Background(), "sh", "-c", shaScript)
			if err != nil || res.ExitCode != 0 {
				t.Errorf("g%d exec: %+v, %v", id, res, err)
			}
			if err := vm.Close(); err != nil {
				t.Errorf("g%d close: %v", id, err)
			}
			if hook != nil {
				if total, uniq := hook.snapshot(); total == 0 || len(uniq) == 0 {
					t.Errorf("g%d observed no blocks: total=%d unique=%d", id, total, len(uniq))
				}
			}
		}(g)
	}
	wg.Wait()

	// Machine.Reset propagates CPU.Blocks.
	resetHook := newBlockCollector()
	vmReset := restore(t, snap, linux.Config{
		CPU: linux.CPUConfig{JIT: linux.RegionJIT, JITCache: cache, Blocks: resetHook},
	})
	if res, err := vmReset.Exec(context.Background(), "sh", "-c", shaScript); err != nil || res.ExitCode != 0 {
		t.Fatalf("pre-reset exec: %+v, %v", res, err)
	}
	beforeReset, _ := resetHook.snapshot()
	if err := vmReset.Reset(snap); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if res, err := vmReset.Exec(context.Background(), "sh", "-c", shaScript); err != nil || res.ExitCode != 0 {
		t.Fatalf("post-reset exec: %+v, %v", res, err)
	}
	afterReset, _ := resetHook.snapshot()
	if afterReset <= beforeReset {
		t.Fatalf("Blocks did not fire after Reset: before=%d after=%d", beforeReset, afterReset)
	}

	if st := cache.Stats(); st.Hits == 0 {
		t.Fatalf("expected JITCache hits > 0, stats=%+v", st)
	}
}
