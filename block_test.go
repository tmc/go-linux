package linux_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	linux "github.com/goccy/go-linux"
)

type memDisk struct {
	mu       sync.Mutex
	data     []byte
	flushes  atomic.Int64
	writeErr atomic.Pointer[error]
	flushErr atomic.Pointer[error]
}

func newMemDisk(size int64) *memDisk {
	return &memDisk{data: make([]byte, size)}
}

func (d *memDisk) ReadAt(p []byte, off int64) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if off < 0 || off+int64(len(p)) > int64(len(d.data)) {
		return 0, syscall.EIO
	}
	return copy(p, d.data[off:]), nil
}

func (d *memDisk) WriteAt(p []byte, off int64) (int, error) {
	if ep := d.writeErr.Load(); ep != nil && *ep != nil {
		return 0, *ep
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if off < 0 || off+int64(len(p)) > int64(len(d.data)) {
		return 0, syscall.EIO
	}
	return copy(d.data[off:], p), nil
}

func (d *memDisk) Flush() error {
	d.flushes.Add(1)
	if ep := d.flushErr.Load(); ep != nil && *ep != nil {
		return *ep
	}
	return nil
}

func TestBlockDiskFlushAndErrors(t *testing.T) {
	if testing.Short() {
		t.Skip("boots a machine")
	}
	disk := newMemDisk(4 << 20) // 4 MiB
	vm, err := linux.New(linux.Config{
		Disks: []linux.Disk{{
			Reader: disk,
			Writer: disk,
			Size:   int64(len(disk.data)),
		}},
	})
	if err != nil {
		t.Fatalf("linux.New: %v", err)
	}
	t.Cleanup(func() {
		if err := vm.Close(); err != nil {
			t.Errorf("vm.Close: %v", err)
		}
	})

	ctx := context.Background()

	// Check /proc/filesystems, /dev/wda, and sysfs queue/write_cache.
	res, err := vm.Exec(ctx, "sh", "-c", "ls -la /dev/wd*; cat /sys/block/wda/queue/write_cache 2>&1; cat /sys/block/wda/queue/fua 2>&1; dmesg | grep -i -E 'wd|blk|kwblk' | head -n 20")
	if err != nil {
		t.Fatalf("probe exec: %v", err)
	}
	t.Logf("guest probe (exit=%d):\n%s\nstderr:%s", res.ExitCode, res.Stdout, res.Stderr)

	// Write to /dev/wda and fsync to trigger REQ_OP_FLUSH.
	res, err = vm.Exec(ctx, "sh", "-c", "dd if=/dev/zero of=/dev/wda bs=4096 count=4 conv=fsync 2>&1")
	if err != nil {
		t.Fatalf("dd fsync exec: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("dd fsync failed (exit=%d): %s %s", res.ExitCode, res.Stdout, res.Stderr)
	}
	if got := disk.flushes.Load(); got == 0 {
		t.Fatalf("Flush() count = 0 after dd conv=fsync on /dev/wda, want > 0")
	}
	t.Logf("Flush() count after dd conv=fsync: %d", disk.flushes.Load())

	// Inject EIO on write and verify guest sees an I/O error.
	eioErr := error(syscall.EIO)
	disk.writeErr.Store(&eioErr)
	res, err = vm.Exec(ctx, "sh", "-c", "dd if=/dev/zero of=/dev/wda bs=4096 count=1 seek=8 conv=fsync 2>&1")
	if err != nil {
		t.Fatalf("dd EIO exec: %v", err)
	}
	t.Logf("EIO write result (exit=%d): %s", res.ExitCode, res.Stdout)
	if res.ExitCode == 0 || !strings.Contains(res.Stdout+res.Stderr, "I/O error") {
		t.Fatalf("expected guest I/O error on EIO write, got exit=%d out=%q err=%q", res.ExitCode, res.Stdout, res.Stderr)
	}
	disk.writeErr.Store(nil)

	// Inject EIO on flush and verify guest fsync fails.
	disk.flushErr.Store(&eioErr)
	res, err = vm.Exec(ctx, "sh", "-c", "dd if=/dev/zero of=/dev/wda bs=4096 count=1 seek=10 conv=fsync 2>&1")
	if err != nil {
		t.Fatalf("dd flush EIO exec: %v", err)
	}
	t.Logf("EIO flush result (exit=%d): %s", res.ExitCode, res.Stdout)
	if res.ExitCode == 0 {
		t.Fatalf("expected non-zero exit on EIO flush, got exit=0 out=%q", res.Stdout)
	}
	disk.flushErr.Store(nil)

	// Inject ENOSPC on write and verify guest sees an error (ENOSPC or EIO depending on block layer).
	enospcErr := error(syscall.ENOSPC)
	disk.writeErr.Store(&enospcErr)
	res, err = vm.Exec(ctx, "sh", "-c", "dd if=/dev/zero of=/dev/wda bs=4096 count=1 seek=12 conv=fsync 2>&1")
	if err != nil {
		t.Fatalf("dd ENOSPC exec: %v", err)
	}
	t.Logf("ENOSPC write result (exit=%d): %s", res.ExitCode, res.Stdout)
	if res.ExitCode == 0 {
		t.Fatalf("expected non-zero exit on ENOSPC write, got exit=0 out=%q", res.Stdout)
	}
	disk.writeErr.Store(nil)
}
