//go:build unix

package kernel_test

import (
	"errors"
	"io/fs"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"

	"github.com/tmc/go-linux/internal/kernel"
)

// The address space a kernel reserves for its memory is a mapping of
// its own on these systems: elsewhere the memory is the Go heap's, and
// TestClosedKernelsGiveTheirMemoryBack covers it.

// A process that makes kernels faster than the garbage collector finds
// the old ones must not run out of address space: Close gives a
// kernel's reservation back.
func TestClosedKernelsGiveTheirAddressSpaceBack(t *testing.T) {
	if raceDetector || testing.Short() {
		t.Skip("makes more kernels than the address space holds, which takes seconds")
	}
	// Nothing but Close frees a reservation while the collector is off.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	if before, ok := addressSpace(t); ok {
		// Where the process's address space can be read (Linux), it
		// is: a kernel that keeps its reservation (4 GiB and more) after
		// Close shows in it at once, whatever the address space holds
		// (256 TiB of 64-bit ARM's, 128 TiB of x86-64's).
		const count = 50
		for range count {
			k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20})
			if err != nil {
				t.Fatal(err)
			}
			if err := k.Close(); err != nil {
				t.Fatal(err)
			}
		}
		after, _ := addressSpace(t)
		// A GiB a kernel at most, a fourth of a reservation that stays.
		if grown := int64(after) - int64(before); grown > count<<30 {
			t.Errorf("the address space grew by %d GiB over %d kernels made and closed", grown>>30, count)
		}
		return
	}
	// Elsewhere it runs out: the address space of a 64-bit host (128
	// TiB at most for a process there) holds fewer reservations of 8 GiB
	// than this.
	for range 17000 {
		k, err := kernel.New(kernel.Config{MemoryBytes: 128 << 20})
		if err != nil {
			t.Fatal(err)
		}
		if err := k.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// addressSpace is the size of this process's address space, as Linux's
// /proc/self/status says it (VmSize, in kB), and false where there is
// no such file.
func addressSpace(t *testing.T) (uint64, bool) {
	t.Helper()
	status, err := os.ReadFile("/proc/self/status")
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false
	}
	if err != nil {
		t.Fatal(err)
	}
	// The file is the kernel's text, a field to a line: "VmSize:", then
	// the number and its unit.
	for line := range strings.Lines(string(status)) {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "VmSize:" {
			continue
		}
		kB, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil || fields[2] != "kB" {
			t.Fatalf("/proc/self/status: %q", line)
		}
		return kB << 10, true
	}
	t.Fatal("/proc/self/status has no VmSize")
	return 0, false
}
