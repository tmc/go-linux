package kernel_test

import (
	"context"
	"runtime"
	"sync"
	"testing"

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
