package kernel_test

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/goccy/go-linux/internal/jit"
	"github.com/goccy/go-linux/internal/kernel"
)

func TestCoWSnapshotIsolationAndConcurrency(t *testing.T) {
	k := start(t, kernel.Config{})
	root(t, k, "echo original > /tmp/base")
	snap := snapshot(t, k)

	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}
	if (runtime.GOOS == "linux" || runtime.GOOS == "darwin") && (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64") {
		if !snap.HasCoW() {
			t.Fatal("HasCoW() = false after PrepareCoW()")
		}
	}
	// Idempotent second call.
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("second PrepareCoW: %v", err)
	}

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rk := restore(t, kernel.Config{}, snap)
			if got := root(t, rk, "cat /tmp/base"); got != "original\n" {
				t.Errorf("worker %d: /tmp/base = %q, want original", id, got)
			}
			root(t, rk, "echo secret > /tmp/secret && echo mutated > /tmp/base")
			if got := root(t, rk, "cat /tmp/secret"); got != "secret\n" {
				t.Errorf("worker %d: /tmp/secret = %q, want secret", id, got)
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	// Fresh restore after concurrent mutations must see untouched snapshot.
	clean := restore(t, kernel.Config{}, snap)
	if got := root(t, clean, "cat /tmp/base; test -e /tmp/secret && echo LEAK || echo CLEAN"); got != "original\nCLEAN\n" {
		t.Fatalf("clean restore saw %q, want original/CLEAN", got)
	}
}
func resetAndRun(t *testing.T, prev *kernel.Kernel, cfg kernel.Config, snap *kernel.Snapshot) *kernel.Kernel {
	t.Helper()
	rk, err := kernel.Reset(prev, cfg, snap)
	if err != nil {
		t.Fatalf("kernel.Reset: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := rk.Run(context.Background()); err != nil {
			t.Errorf("rk.Run: %v", err)
		}
	}()
	t.Cleanup(func() {
		if err := rk.Close(); err != nil {
			t.Errorf("rk.Close: %v", err)
		}
		<-done
	})
	return rk
}

func TestResetReusesT0CleansJITSlots(t *testing.T) {
	k := start(t, kernel.Config{})
	root(t, k, "true")
	snap := snapshot(t, k)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	const workload = `i=0; s=0; while [ $i -lt 2000 ]; do s=$((s + i*i % 7)); i=$((i+1)); done; echo sum=$s`

	// Restore with JIT and compile hot blocks.
	rk1, err := kernel.Restore(kernel.Config{JIT: true}, snap)
	if err != nil {
		t.Fatalf("Restore JIT: %v", err)
	}
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		if _, err := rk1.Run(context.Background()); err != nil {
			t.Errorf("rk1.Run: %v", err)
		}
	}()
	want := root(t, rk1, workload)
	stats1 := rk1.JITStats()
	if stats1.Enabled && stats1.Live == 0 {
		t.Fatalf("expected JIT Live > 0 after hot workload, got %+v", stats1)
	}

	// Reset in place to JIT: false — dirty jitSlots in m.T0 must be restored to stubs.
	rk2 := resetAndRun(t, rk1, kernel.Config{JIT: false}, snap)
	<-done1
	if got := root(t, rk2, workload); got != want {
		t.Fatalf("after Reset(JIT=false): got %q, want %q", got, want)
	}
	if st := rk2.JITStats(); st.Compiled != 0 || st.Live != 0 || st.Refused != 0 {
		t.Fatalf("after Reset(JIT=false): unexpected JITStats %+v", st)
	}

	// Reset in place back to JIT: true — slots should compile cleanly again.
	rk3 := resetAndRun(t, rk2, kernel.Config{JIT: true}, snap)
	if got := root(t, rk3, workload); got != want {
		t.Fatalf("after Reset(JIT=true): got %q, want %q", got, want)
	}
	st3 := rk3.JITStats()
	if st3.Refused != 0 {
		t.Fatalf("after Reset(JIT=true): Refused = %d, want 0", st3.Refused)
	}
	if st3.Enabled && st3.Live == 0 {
		t.Fatalf("after Reset(JIT=true): expected JIT Live > 0, got %+v", st3)
	}
}

type countSyscallHook struct {
	enters atomic.Int64
	exits  atomic.Int64
}

func (h *countSyscallHook) Enter(*kernel.Syscall) bool {
	h.enters.Add(1)
	return false
}

func (h *countSyscallHook) Exit(*kernel.Syscall) {
	h.exits.Add(1)
}

func TestResetReusesT0CleansSyscallHook(t *testing.T) {
	k := start(t, kernel.Config{})
	root(t, k, "true")
	snap := snapshot(t, k)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	hook1 := &countSyscallHook{}
	rk1, err := kernel.Restore(kernel.Config{Syscalls: hook1}, snap)
	if err != nil {
		t.Fatalf("Restore Syscalls: %v", err)
	}
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		if _, err := rk1.Run(context.Background()); err != nil {
			t.Errorf("rk1.Run: %v", err)
		}
	}()
	if got := root(t, rk1, "echo one"); got != "one\n" {
		t.Fatalf("rk1: got %q, want one", got)
	}
	if hook1.enters.Load() == 0 {
		t.Fatal("hook1 saw 0 syscalls before Reset")
	}

	// Reset in place with Syscalls: nil — wrapped syscall entries in m.T0
	// must be restored to their originals so hook1 is no longer called.
	rk2 := resetAndRun(t, rk1, kernel.Config{Syscalls: nil}, snap)
	<-done1
	afterStop := hook1.enters.Load()
	if got := root(t, rk2, "echo two"); got != "two\n" {
		t.Fatalf("rk2: got %q, want two", got)
	}
	if got := hook1.enters.Load(); got != afterStop {
		t.Fatalf("hook1 still called after Reset(Syscalls=nil): before=%d after=%d", afterStop, got)
	}

	// Reset in place to hook2 — hook2 must fire while hook1 stays silent.
	hook2 := &countSyscallHook{}
	rk3 := resetAndRun(t, rk2, kernel.Config{Syscalls: hook2}, snap)
	if got := root(t, rk3, "echo three"); got != "three\n" {
		t.Fatalf("rk3: got %q, want three", got)
	}
	if hook2.enters.Load() == 0 {
		t.Fatal("hook2 saw 0 syscalls after Reset(Syscalls=hook2)")
	}
	if got := hook1.enters.Load(); got != afterStop {
		t.Fatalf("hook1 called after Reset(Syscalls=hook2): before=%d after=%d", afterStop, got)
	}
}

type countBlockHook struct {
	calls atomic.Int64
}

func (h *countBlockHook) Block(uint64) {
	h.calls.Add(1)
}

func TestResetReusesT0CleansBlockHook(t *testing.T) {
	k := start(t, kernel.Config{})
	root(t, k, "true")
	snap := snapshot(t, k)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	cache := jit.NewCache(0)
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Errorf("cache.Close: %v", err)
		}
	})
	const workload = `i=0; s=0; while [ $i -lt 2000 ]; do s=$((s + i*i % 7)); i=$((i+1)); done; echo sum=$s`

	hook1 := &countBlockHook{}
	rk1, err := kernel.Restore(kernel.Config{JIT: true, JITCache: cache, Blocks: hook1}, snap)
	if err != nil {
		t.Fatalf("Restore Blocks: %v", err)
	}
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		if _, err := rk1.Run(context.Background()); err != nil {
			t.Errorf("rk1.Run: %v", err)
		}
	}()
	want := root(t, rk1, workload)
	jitEnabled := rk1.JITStats().Enabled
	if jitEnabled && hook1.calls.Load() == 0 {
		t.Fatal("hook1 saw 0 block calls with JIT enabled")
	}

	// Reset in place with Blocks: nil — JIT slots in m.T0 must be cleaned
	// so hook1 is no longer invoked.
	rk2 := resetAndRun(t, rk1, kernel.Config{JIT: true, JITCache: cache, Blocks: nil}, snap)
	<-done1
	afterStop := hook1.calls.Load()
	if got := root(t, rk2, workload); got != want {
		t.Fatalf("rk2: got %q, want %q", got, want)
	}
	if got := hook1.calls.Load(); got != afterStop {
		t.Fatalf("hook1 still called after Reset(Blocks=nil): before=%d after=%d", afterStop, got)
	}

	// Reset in place to hook2 — hook2 must fire while hook1 stays silent.
	hook2 := &countBlockHook{}
	rk3 := resetAndRun(t, rk2, kernel.Config{JIT: true, JITCache: cache, Blocks: hook2}, snap)
	if got := root(t, rk3, workload); got != want {
		t.Fatalf("rk3: got %q, want %q", got, want)
	}
	if jitEnabled && hook2.calls.Load() == 0 {
		t.Fatal("hook2 saw 0 block calls after Reset(Blocks=hook2)")
	}
	if got := hook1.calls.Load(); got != afterStop {
		t.Fatalf("hook1 called after Reset(Blocks=hook2): before=%d after=%d", afterStop, got)
	}
}
