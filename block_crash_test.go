package linux_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/net"
	"github.com/goccy/go-linux/oci"
)

const crashSectorSize = 512

type sectorWrite struct {
	sector int64
	data   [crashSectorSize]byte
}

// crashDisk models a block device with a volatile write cache and
// 512-byte sector write-ordering / torn-sector power-loss semantics.
type crashDisk struct {
	mu        sync.Mutex
	durable   []byte
	live      []byte
	pending   []sectorWrite
	dropFlush atomic.Bool
	flushes   atomic.Int64
	epoch     atomic.Int64
}

func newCrashDisk(size int64) *crashDisk {
	return &crashDisk{
		durable: make([]byte, size),
		live:    make([]byte, size),
	}
}

func (d *crashDisk) Disk() linux.Disk {
	return linux.Disk{
		Reader: d,
		Writer: d,
		Size:   int64(len(d.live)),
	}
}

func (d *crashDisk) ReadAt(p []byte, off int64) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if off < 0 || off+int64(len(p)) > int64(len(d.live)) {
		return 0, syscall.EIO
	}
	return copy(p, d.live[off:]), nil
}

func (d *crashDisk) WriteAt(p []byte, off int64) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if off < 0 || off+int64(len(p)) > int64(len(d.live)) {
		return 0, syscall.EIO
	}
	n := copy(d.live[off:], p)
	firstSector := off / crashSectorSize
	lastSector := (off + int64(n) - 1) / crashSectorSize
	for sec := firstSector; sec <= lastSector; sec++ {
		var w sectorWrite
		w.sector = sec
		copy(w.data[:], d.live[sec*crashSectorSize:(sec+1)*crashSectorSize])
		d.pending = append(d.pending, w)
	}
	return n, nil
}

func (d *crashDisk) Flush() error {
	d.flushes.Add(1)
	if d.dropFlush.Load() {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	copy(d.durable, d.live)
	d.pending = d.pending[:0]
	d.epoch.Add(1)
	return nil
}

func (d *crashDisk) Flushes() int64 { return d.flushes.Load() }
func (d *crashDisk) Epoch() int64   { return d.epoch.Load() }

// PowerCut simulates abrupt power loss: all writes persisted by prior
// Flush barriers survive; pending unflushed 512B sectors may be dropped,
// reordered, or partially torn.
func (d *crashDisk) PowerCut(tear, reorder bool, seed uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	crashed := make([]byte, len(d.durable))
	copy(crashed, d.durable)

	if len(d.pending) > 0 {
		rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
		order := make([]sectorWrite, len(d.pending))
		copy(order, d.pending)
		if reorder && len(order) > 1 {
			rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		}
		// Keep a strict prefix of pending writes (at least 0, at most len-1)
		// so at least one unflushed write is lost or torn.
		keep := rng.IntN(len(order))
		for i := range keep {
			off := order[i].sector * crashSectorSize
			copy(crashed[off:off+crashSectorSize], order[i].data[:])
		}
		if tear {
			victim := order[keep]
			off := victim.sector * crashSectorSize
			// Tear the 512B sector at a non-trivial byte boundary.
			split := 1 + rng.IntN(crashSectorSize-1)
			copy(crashed[off:off+int64(split)], victim.data[:split])
		}
	}

	copy(d.durable, crashed)
	copy(d.live, crashed)
	d.pending = d.pending[:0]
}

func (d *crashDisk) SnapshotImage() []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	img := make([]byte, len(d.durable))
	copy(img, d.durable)
	return img
}

func (d *crashDisk) RestoreImage(img []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	copy(d.durable, img)
	copy(d.live, img)
	d.pending = d.pending[:0]
}

// TestBlockDiskPowerLossReset verifies 512-byte torn-sector and reordered
// power-loss behavior on /dev/wda across CoW Machine.Reset, completely
// offline with zero external dependencies.
func TestBlockDiskPowerLossReset(t *testing.T) {
	if testing.Short() {
		t.Skip("boots a machine")
	}

	disk := newCrashDisk(4 << 20)
	vm, err := linux.New(linux.Config{
		Disks: []linux.Disk{disk.Disk()},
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
	snap, err := vm.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}
	cleanImg := disk.SnapshotImage()

	// Control: flushed 4 KiB commit at sector 0 survives 10/10 torn/reordered
	// power cuts while subsequent unflushed writes at sector 16 are dropped/torn.
	for seed := uint64(1); seed <= 10; seed++ {
		disk.RestoreImage(cleanImg)
		disk.dropFlush.Store(false)
		if err := vm.Reset(snap); err != nil {
			t.Fatalf("seed %d Reset: %v", seed, err)
		}

		// Write 4 KiB deterministic payload to offset 0 and fsync (REQ_OP_FLUSH).
		flushesBefore := disk.Flushes()
		res, err := vm.Exec(ctx, "sh", "-c",
			fmt.Sprintf("printf 'COMMIT-%04d-' | dd bs=4096 count=1 conv=sync 2>/dev/null | dd of=/dev/wda bs=4096 count=1 conv=fsync 2>/dev/null", seed))
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("seed %d flushed write: err=%v exit=%d stderr=%q", seed, err, res.ExitCode, res.Stderr)
		}
		if disk.Flushes() <= flushesBefore {
			t.Fatalf("seed %d: expected Flush() count to advance after conv=fsync", seed)
		}

		// Write unflushed bytes directly into the volatile cache (no Flush).
		unflushed := bytes.Repeat([]byte{0xA5}, 4096)
		if _, err := disk.WriteAt(unflushed, 16*crashSectorSize); err != nil {
			t.Fatalf("seed %d WriteAt unflushed: %v", seed, err)
		}

		// Cut power and reset guest in place.
		disk.PowerCut(true, true, seed)
		if err := vm.Reset(snap); err != nil {
			t.Fatalf("seed %d Reset after power cut: %v", seed, err)
		}

		// Verify committed 4 KiB block survived intact.
		wantPrefix := fmt.Sprintf("COMMIT-%04d-", seed)
		res, err = vm.Exec(ctx, "sh", "-c", "dd if=/dev/wda bs=4096 count=1 2>/dev/null | sha256sum")
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("seed %d readback: err=%v exit=%d", seed, err, res.ExitCode)
		}
		wantBuf := make([]byte, 4096)
		copy(wantBuf, wantPrefix)
		sum := sha256.Sum256(wantBuf)
		wantHash := hex.EncodeToString(sum[:])
		if !strings.HasPrefix(res.Stdout, wantHash) {
			t.Fatalf("seed %d: flushed commit corrupted after power cut: got %q, want prefix %q", seed, res.Stdout, wantHash)
		}
	}

	// Permissive mutant (neg=fail): dropFlush ignores REQ_OP_FLUSH barriers, so
	// PowerCut MUST corrupt or lose the "committed" block.
	disk.RestoreImage(cleanImg)
	disk.dropFlush.Store(true)
	if err := vm.Reset(snap); err != nil {
		t.Fatalf("mutant Reset: %v", err)
	}
	res, err := vm.Exec(ctx, "sh", "-c",
		"printf 'MUTANT-COMMIT' | dd bs=4096 count=1 conv=sync 2>/dev/null | dd of=/dev/wda bs=4096 count=1 conv=fsync 2>/dev/null")
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("mutant write: err=%v exit=%d", err, res.ExitCode)
	}
	disk.PowerCut(true, true, 42)
	if err := vm.Reset(snap); err != nil {
		t.Fatalf("mutant Reset after power cut: %v", err)
	}
	res, err = vm.Exec(ctx, "sh", "-c", "dd if=/dev/wda bs=4096 count=1 2>/dev/null | sha256sum")
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("mutant readback: err=%v exit=%d", err, res.ExitCode)
	}
	mutantWant := make([]byte, 4096)
	copy(mutantWant, "MUTANT-COMMIT")
	mutantSum := sha256.Sum256(mutantWant)
	if strings.HasPrefix(res.Stdout, hex.EncodeToString(mutantSum[:])) {
		t.Fatal("neg=fail mutant unexpectedly preserved unflushed commit after dropFlush + PowerCut")
	}
}

// TestBlockDiskSQLitePowerLoss runs unmodified C sqlite3 on an ext4 filesystem
// mounted from /dev/wdb (zero Docker, works on macOS and Linux) and verifies
// WAL + synchronous=FULL survives 512B torn-sector power cuts across
// Machine.Reset while dropFlush fails deterministically.
//
// Gated on GOLINUX_SQLITE_TEST=1 because provisioning installs sqlite and
// e2fsprogs from dl-cdn.alpinelinux.org inside the guest.
func TestBlockDiskSQLitePowerLoss(t *testing.T) {
	if os.Getenv("GOLINUX_SQLITE_TEST") == "" {
		t.Skip("set GOLINUX_SQLITE_TEST=1 to run zero-Docker sqlite3 + ext4 power-loss test")
	}
	ctx := context.Background()
	img, err := oci.Open("alpine:3.21", oci.Options{})
	if err != nil {
		img, err = oci.Pull(ctx, "alpine:3.21", oci.Options{})
		if err != nil {
			t.Skipf("alpine:3.21 unavailable: %v", err)
		}
	}
	t.Cleanup(func() {
		if err := img.Close(); err != nil {
			t.Errorf("img.Close: %v", err)
		}
	})

	disk := newCrashDisk(8 << 20)
	vm, err := linux.New(linux.Config{
		Image: img,
		Disks: []linux.Disk{disk.Disk()},
		Network: linux.NetworkConfig{
			Allow: []*net.AllowPolicy{net.Allow("dl-cdn.alpinelinux.org")},
		},
	})
	if err != nil {
		t.Fatalf("linux.New: %v", err)
	}
	t.Cleanup(func() {
		if err := vm.Close(); err != nil {
			t.Errorf("vm.Close: %v", err)
		}
	})

	// Provision sqlite3 + e2fsprogs and format /dev/wdb with ext4 inside the guest.
	res, err := vm.Exec(ctx, "sh", "-c",
		"apk add --no-cache sqlite e2fsprogs && mkfs.ext4 -q -F -b 4096 -O has_journal,^metadata_csum /dev/wdb && mkdir -p /mnt")
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("provision sqlite+ext4: err=%v exit=%d out=%q err=%q", err, res.ExitCode, res.Stdout, res.Stderr)
	}
	cleanExt4 := disk.SnapshotImage()

	snap, err := vm.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	// Control: WAL + synchronous=FULL survives torn-sector power cuts across Reset.
	for seed := uint64(1); seed <= 5; seed++ {
		disk.RestoreImage(cleanExt4)
		disk.dropFlush.Store(false)
		if err := vm.Reset(snap); err != nil {
			t.Fatalf("seed %d Reset: %v", seed, err)
		}
		flushesBefore := disk.Flushes()
		res, err := vm.Exec(ctx, "sh", "-c", fmt.Sprintf(
			`mount -t ext4 /dev/wdb /mnt && sqlite3 /mnt/test.db "PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; CREATE TABLE kv(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO kv VALUES(1,'seed-%d'),(2,'durable');"`,
			seed,
		))
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("seed %d sqlite commit: err=%v exit=%d out=%q err=%q", seed, err, res.ExitCode, res.Stdout, res.Stderr)
		}
		if disk.Flushes() <= flushesBefore {
			t.Fatalf("seed %d: expected Flush() calls > 0 on synchronous=FULL", seed)
		}

		// Abrupt power cut without umount, then in-place Reset.
		disk.PowerCut(true, true, seed)
		if err := vm.Reset(snap); err != nil {
			t.Fatalf("seed %d Reset after power cut: %v", seed, err)
		}

		res, err = vm.Exec(ctx, "sh", "-c",
			`mount -t ext4 /dev/wdb /mnt && sqlite3 /mnt/test.db "PRAGMA integrity_check; SELECT k,v FROM kv ORDER BY k;"`)
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("seed %d recovery: err=%v exit=%d out=%q err=%q", seed, err, res.ExitCode, res.Stdout, res.Stderr)
		}
		want := fmt.Sprintf("ok\n1|seed-%d\n2|durable\n", seed)
		if res.Stdout != want {
			t.Fatalf("seed %d recovery output = %q, want %q", seed, res.Stdout, want)
		}
	}

	// Permissive mutant (neg=fail): dropFlush + synchronous=OFF must lose data or fail integrity_check.
	caught := false
	for seed := uint64(1); seed <= 5; seed++ {
		disk.RestoreImage(cleanExt4)
		disk.dropFlush.Store(true)
		if err := vm.Reset(snap); err != nil {
			t.Fatalf("mutant seed %d Reset: %v", seed, err)
		}
		res, err := vm.Exec(ctx, "sh", "-c", fmt.Sprintf(
			`mount -t ext4 /dev/wdb /mnt && sqlite3 /mnt/test.db "PRAGMA journal_mode=WAL; PRAGMA synchronous=OFF; CREATE TABLE kv(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO kv VALUES(1,'seed-%d');"`,
			seed,
		))
		if err != nil || res.ExitCode != 0 {
			caught = true
			break
		}
		disk.PowerCut(true, true, seed+100)
		if err := vm.Reset(snap); err != nil {
			t.Fatalf("mutant seed %d Reset after cut: %v", seed, err)
		}
		res, err = vm.Exec(ctx, "sh", "-c",
			`mount -t ext4 /dev/wdb /mnt && sqlite3 /mnt/test.db "PRAGMA integrity_check; SELECT k,v FROM kv ORDER BY k;"`)
		want := fmt.Sprintf("ok\n1|seed-%d\n", seed)
		if err != nil || res.ExitCode != 0 || res.Stdout != want {
			caught = true
			break
		}
	}
	if !caught {
		t.Fatal("neg=fail mutant (dropFlush + synchronous=OFF) was not caught")
	}
}
