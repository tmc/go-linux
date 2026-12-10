package kernel_test

import (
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
