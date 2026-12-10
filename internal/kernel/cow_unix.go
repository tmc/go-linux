//go:build (linux || darwin) && (amd64 || arm64)

package kernel

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const cowSupported = true

// cowImage is an immutable, unlinked file holding a Snapshot's full
// guest memory (sparse zeros for free/zero pages) so each Restore can
// map it copy-on-write with a single mmap(MAP_PRIVATE) syscall.
type cowImage struct {
	f       *os.File
	size    uint64
	cleanup runtime.Cleanup
}

func buildCoWImage(s *Snapshot) (*cowImage, error) {
	f, err := newCoWFile()
	if err != nil {
		return nil, err
	}
	if err := f.Truncate(int64(s.MemoryBytes)); err != nil {
		return nil, errors.Join(fmt.Errorf("kernel: sizing snapshot cow image: %w", err), f.Close())
	}
	for _, run := range s.Pages {
		if _, err := f.WriteAt(run.Data, int64(run.Offset)); err != nil {
			return nil, errors.Join(fmt.Errorf("kernel: writing snapshot cow image: %w", err), f.Close())
		}
	}
	img := &cowImage{f: f, size: s.MemoryBytes}
	img.cleanup = runtime.AddCleanup(img, closeCoWFile, f)
	return img, nil
}

func closeCoWFile(f *os.File) {
	f.Close() //nolint:errcheck // GC cleanup has nowhere to report a close error
}

func (c *cowImage) close() {
	if c == nil {
		return
	}
	c.cleanup.Stop()
	c.f.Close() //nolint:errcheck // best-effort release of unused duplicate cow image
}

// mapAt replaces mem (a base.MapMemory reservation) with a private
// copy-on-write mapping of c at the same address.
func (c *cowImage) mapAt(mem []byte) error {
	if uint64(len(mem)) != c.size {
		return fmt.Errorf("kernel: cow image size %d does not match mapping %d", c.size, len(mem))
	}
	addr := uintptr(unsafe.Pointer(unsafe.SliceData(mem)))
	_, _, errno := syscall.Syscall6(
		syscall.SYS_MMAP,
		addr,
		uintptr(len(mem)),
		syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_PRIVATE|syscall.MAP_FIXED|cowMapNoReserve,
		c.f.Fd(),
		0,
	)
	runtime.KeepAlive(c)
	if errno != 0 {
		return fmt.Errorf("kernel: mapping snapshot copy-on-write: %w", errno)
	}
	return nil
}

func newTempCoWFile() (*os.File, error) {
	f, err := os.CreateTemp("", "go-linux-snapshot-*")
	if err != nil {
		return nil, fmt.Errorf("kernel: creating snapshot cow file: %w", err)
	}
	// Unlink immediately so the file is unreachable by name and
	// reclaimed by the OS once its descriptor and mappings close.
	os.Remove(f.Name()) //nolint:errcheck // unlinking is best-effort; descriptor remains valid
	return f, nil
}
