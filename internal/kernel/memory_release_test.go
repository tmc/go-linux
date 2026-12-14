package kernel_test

import (
	"runtime"
	"runtime/metrics"
	"testing"

	"github.com/tmc/go-linux/internal/kernel"
)

// Each kernel reserves several gigabytes of address space for its
// memory. Where the operating system hands address space out from the
// bottom up, a hundred of them reach the addresses of the Go heap,
// where the race detector takes every address for the heap's: the
// kernels' memories must be kept out of there.
func TestManyLiveKernelsUnderTheRaceDetector(t *testing.T) {
	if !raceDetector {
		t.Skip("only the race detector cares where a kernel's memory lies")
	}
	const count = 110
	kernels := make([]*kernel.Kernel, 0, count)
	defer func() {
		for _, k := range kernels {
			if err := k.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	for range count {
		// New copies the kernel image into the memory, from Go code
		// the race detector instruments.
		k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20})
		if err != nil {
			t.Fatal(err)
		}
		kernels = append(kernels, k)
	}
	// The heap grows on beside them: it needs the addresses the race
	// detector keeps for it, and what it then spans must be its own.
	ballast := make([][]byte, 0, 16)
	for range cap(ballast) {
		ballast = append(ballast, make([]byte, 64<<20))
	}
	k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20})
	if err != nil {
		t.Fatal(err)
	}
	kernels = append(kernels, k)
	runtime.KeepAlive(ballast)
}

// A kernel that is closed holds no memory any more, however long it is
// kept: a program that keeps its machines after it closed them (in a
// list of what it ran) gives their memory back with Close.
func TestClosedKernelsGiveTheirMemoryBack(t *testing.T) {
	if raceDetector || testing.Short() {
		t.Skip("makes kernels of several GiB in all, which takes seconds")
	}
	const count = 24
	before := heapBytes()
	kept := make([]*kernel.Kernel, 0, count)
	for range count {
		k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20})
		if err != nil {
			t.Fatal(err)
		}
		if err := k.Close(); err != nil {
			t.Fatal(err)
		}
		kept = append(kept, k)
	}
	after := heapBytes()
	runtime.KeepAlive(kept)
	// Less than four kernels' memories: one that keeps its own after
	// Close keeps 24 of them.
	if grown := int64(after) - int64(before); grown > 4*128<<20 {
		t.Errorf("the heap grew by %d MiB over %d kernels closed and kept", grown>>20, count)
	}
}

// heapBytes is what the heap's live objects take, once the garbage
// collector has found what is not live.
func heapBytes() uint64 {
	runtime.GC()
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(sample)
	return sample[0].Value.Uint64()
}
