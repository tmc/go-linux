//go:build unix

package kernel_test

import (
	"runtime/debug"
	"testing"

	"github.com/goccy/go-linux/internal/kernel"
)

func TestCoWClosedKernelsGiveTheirAddressSpaceBack(t *testing.T) {
	if raceDetector || testing.Short() {
		t.Skip("skipping address-space release loop under -race or -short")
	}
	k := start(t, kernel.Config{})
	root(t, k, "true")
	snap := snapshot(t, k)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	before, ok := addressSpace(t)
	if !ok {
		t.Skip("no /proc/self/status VmSize on this OS")
	}
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	const count = 40
	for range count {
		rk, err := kernel.Restore(kernel.Config{}, snap)
		if err != nil {
			t.Fatal(err)
		}
		if err := rk.Close(); err != nil {
			t.Fatal(err)
		}
	}
	after, _ := addressSpace(t)
	if grown := int64(after) - int64(before); grown > count<<30 {
		t.Errorf("address space grew by %d GiB over %d CoW restore+close cycles", grown>>30, count)
	}
}
