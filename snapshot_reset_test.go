package linux_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/net"
)

type dummyImage struct {
	data []byte
}

func (d *dummyImage) ReadAt(p []byte, off int64) (int, error) {
	return bytes.NewReader(d.data).ReadAt(p, off)
}

func (d *dummyImage) Size() int64 { return int64(len(d.data)) }

// uncomparableImage is a value type with a slice field so interface
// equality (a == b) would panic if not guarded by sameImage.
type uncomparableImage struct {
	data []byte
}

func (u uncomparableImage) ReadAt(p []byte, off int64) (int, error) {
	return bytes.NewReader(u.data).ReadAt(p, off)
}

func (u uncomparableImage) Size() int64 { return int64(len(u.data)) }

func TestResetWithVariesMountsAndCPU(t *testing.T) {
	vm := boot(t, linux.Config{})
	output(t, vm, "echo baseline > /tmp/base")
	snap := snapshot(t, vm)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	mountA := fstest.MapFS{"id": {Data: []byte("mount-A\n")}}
	mountB := fstest.MapFS{"id": {Data: []byte("mount-B\n")}}

	m := restore(t, snap, linux.Config{
		Mounts:  []linux.Mount{{Path: "/work", FS: mountA, ReadOnly: true}},
		Process: linux.ProcessConfig{Env: []string{"MODE=first"}},
		CPU:     linux.CPUConfig{JIT: linux.NoJIT},
	})
	if got := output(t, m, "cat /tmp/base /work/id"); got != "baseline\nmount-A\n" {
		t.Fatalf("initial restore saw %q", got)
	}
	res, err := m.Exec(context.Background(), "sh", "-c", "echo $MODE")
	if err != nil || res.ExitCode != 0 || res.Stdout != "first\n" {
		t.Fatalf("initial env: res=%+v err=%v", res, err)
	}
	output(t, m, "echo dirty > /tmp/base && echo leak > /tmp/secret")

	// ResetWith new Mounts, CPU.JIT:      linux.RegionJIT, and Process.Env.
	if err := m.ResetWith(snap, linux.Config{
		Mounts:  []linux.Mount{{Path: "/work", FS: mountB, ReadOnly: true}},
		Process: linux.ProcessConfig{Env: []string{"MODE=second"}},
		CPU:     linux.CPUConfig{JIT: linux.RegionJIT},
	}); err != nil {
		t.Fatalf("ResetWith mountB: %v", err)
	}
	if got := output(t, m, "cat /tmp/base /work/id; test -e /tmp/secret && echo LEAK || echo CLEAN"); got != "baseline\nmount-B\nCLEAN\n" {
		t.Fatalf("after ResetWith mountB: got %q", got)
	}
	res, err = m.Exec(context.Background(), "sh", "-c", "echo $MODE")
	if err != nil || res.ExitCode != 0 || res.Stdout != "second\n" {
		t.Fatalf("after ResetWith mountB env: res=%+v err=%v", res, err)
	}

	// ResetWith no Mounts and CPU.JIT: false.
	if err := m.ResetWith(snap, linux.Config{
		Process: linux.ProcessConfig{Env: []string{"MODE=third"}},
		CPU:     linux.CPUConfig{JIT: linux.NoJIT},
	}); err != nil {
		t.Fatalf("ResetWith no mounts: %v", err)
	}
	if got := output(t, m, "cat /tmp/base; test -e /work/id && echo STILL_MOUNTED || echo UNMOUNTED"); got != "baseline\nUNMOUNTED\n" {
		t.Fatalf("after ResetWith no mounts: got %q", got)
	}
	res, err = m.Exec(context.Background(), "sh", "-c", "echo $MODE")
	if err != nil || res.ExitCode != 0 || res.Stdout != "third\n" {
		t.Fatalf("after ResetWith no mounts env: res=%+v err=%v", res, err)
	}
}

func TestResetWithValidationLeavesMachineAlive(t *testing.T) {
	vm := boot(t, linux.Config{})
	snap := snapshot(t, vm)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	m := restore(t, snap, linux.Config{
		Process: linux.ProcessConfig{Env: []string{"KEPT=yes"}},
	})
	output(t, m, "echo alive > /tmp/alive")

	net1 := &linux.Network{}
	badImage := &dummyImage{data: make([]byte, 4096)}
	uncompImage := uncomparableImage{data: make([]byte, 4096)}

	cases := []struct {
		name string
		snap *linux.Snapshot
		cfg  linux.Config
	}{
		{
			name: "nil snapshot",
			snap: nil,
			cfg:  linux.Config{},
		},
		{
			name: "mismatched MemoryBytes",
			snap: snap,
			cfg:  linux.Config{Limits: linux.Limits{MemoryBytes: snap.MemoryBytes() + (64 << 20)}},
		},
		{
			name: "mismatched Image",
			snap: snap,
			cfg:  linux.Config{Image: badImage},
		},
		{
			name: "mismatched uncomparable Image",
			snap: snap,
			cfg:  linux.Config{Image: uncompImage},
		},
		{
			name: "network allowed on networkless snapshot",
			snap: snap,
			cfg:  linux.Config{Network: linux.NetworkConfig{Allow: []*net.AllowPolicy{net.Allow("example.com")}}},
		},
		{
			name: "change Network.Join from nil",
			snap: snap,
			cfg:  linux.Config{Network: linux.NetworkConfig{Join: net1, Name: "box"}},
		},
		{
			name: "set Network.Name without Join",
			snap: snap,
			cfg:  linux.Config{Network: linux.NetworkConfig{Name: "box"}},
		},
		{
			name: "set Network.Aliases without Join",
			snap: snap,
			cfg:  linux.Config{Network: linux.NetworkConfig{Aliases: []string{"svc"}}},
		},
		{
			name: "set Network.Disconnected without Join",
			snap: snap,
			cfg:  linux.Config{Network: linux.NetworkConfig{Disconnected: true}},
		},
		{
			name: "invalid Mount path",
			snap: snap,
			cfg:  linux.Config{Mounts: []linux.Mount{{Path: "relative/path", FS: fstest.MapFS{}}}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := m.ResetWith(tc.snap, tc.cfg); err == nil {
				t.Fatalf("ResetWith(%s) succeeded, want error", tc.name)
			}
			// Machine must remain alive with its previous state and Config.
			if got := output(t, m, "cat /tmp/alive"); got != "alive\n" {
				t.Fatalf("after rejected ResetWith(%s): /tmp/alive = %q, want alive", tc.name, got)
			}
			res, err := m.Exec(context.Background(), "sh", "-c", "echo $KEPT")
			if err != nil || res.ExitCode != 0 || res.Stdout != "yes\n" {
				t.Fatalf("after rejected ResetWith(%s): env lost: res=%+v err=%v", tc.name, res, err)
			}
		})
	}
}

func TestResetWithJoinedNetworkValidationAndRace(t *testing.T) {
	net1 := &linux.Network{}
	net2 := &linux.Network{}

	baseCfg := linux.Config{
		Network: linux.NetworkConfig{
			Join:    net1,
			Name:    "box",
			Aliases: []string{"svc"},
		},
	}
	vm := boot(t, baseCfg)
	snap := snapshot(t, vm)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}
	if err := vm.Close(); err != nil {
		t.Fatalf("close template vm: %v", err)
	}

	m := restore(t, snap, baseCfg)
	output(t, m, "echo alive > /tmp/alive")

	invalid := []struct {
		name string
		net  linux.NetworkConfig
	}{
		{
			name: "drop Join",
			net:  linux.NetworkConfig{},
		},
		{
			name: "switch Join",
			net:  linux.NetworkConfig{Join: net2, Name: "box", Aliases: []string{"svc"}},
		},
		{
			name: "change Name",
			net:  linux.NetworkConfig{Join: net1, Name: "other", Aliases: []string{"svc"}},
		},
		{
			name: "change Aliases",
			net:  linux.NetworkConfig{Join: net1, Name: "box", Aliases: []string{"other"}},
		},
		{
			name: "change Disconnected",
			net:  linux.NetworkConfig{Join: net1, Name: "box", Aliases: []string{"svc"}, Disconnected: true},
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if err := m.ResetWith(snap, linux.Config{Network: tc.net}); err == nil {
				t.Fatalf("ResetWith(%s) succeeded, want error", tc.name)
			}
			if got := output(t, m, "cat /tmp/alive"); got != "alive\n" {
				t.Fatalf("after rejected ResetWith(%s): /tmp/alive = %q, want alive", tc.name, got)
			}
		})
	}

	// Concurrent ResetWith keeping Join/Name/Aliases/Disconnected unchanged
	// while a peer resolves the alias must be race-free under -race.
	peer := boot(t, linux.Config{
		Network: linux.NetworkConfig{
			Join: net1,
			Name: "peer",
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			if _, err := peer.Exec(ctx, "nslookup", "svc"); err != nil {
				return
			}
		}
	}()
	defer func() {
		cancel()
		wg.Wait()
	}()

	for i := range 3 {
		mount := fstest.MapFS{"iter": {Data: fmt.Appendf(nil, "iter-%d\n", i)}}
		cfg := baseCfg
		cfg.Mounts = []linux.Mount{{Path: "/work", FS: mount, ReadOnly: true}}
		if err := m.ResetWith(snap, cfg); err != nil {
			t.Fatalf("ResetWith iter %d: %v", i, err)
		}
		want := fmt.Sprintf("iter-%d\n", i)
		if got := output(t, m, "cat /work/iter"); got != want {
			t.Fatalf("iter %d: /work/iter = %q, want %q", i, got, want)
		}
	}
}

func TestResetWithPreservesT0ReuseAndJITCleanup(t *testing.T) {
	vm := boot(t, linux.Config{})
	snap := snapshot(t, vm)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	const workload = `i=0; s=0; while [ $i -lt 2000 ]; do s=$((s + i*i % 7)); i=$((i+1)); done; echo sum=$s`

	m := restore(t, snap, linux.Config{
		CPU:    linux.CPUConfig{JIT: linux.RegionJIT},
		Mounts: []linux.Mount{{Path: "/work", FS: fstest.MapFS{"v": {Data: []byte("jit1\n")}}, ReadOnly: true}},
	})
	want := output(t, m, workload)
	if got := output(t, m, "cat /work/v"); got != "jit1\n" {
		t.Fatalf("jit1 mount = %q", got)
	}

	// Switch to JIT: false with a different mount — dirty JIT slots in m.T0
	// must be cleaned before reuse.
	if err := m.ResetWith(snap, linux.Config{
		CPU:    linux.CPUConfig{JIT: linux.NoJIT},
		Mounts: []linux.Mount{{Path: "/work", FS: fstest.MapFS{"v": {Data: []byte("interp\n")}}, ReadOnly: true}},
	}); err != nil {
		t.Fatalf("ResetWith JIT=false: %v", err)
	}
	if got := output(t, m, workload); got != want {
		t.Fatalf("JIT=false workload = %q, want %q", got, want)
	}
	if got := output(t, m, "cat /work/v"); got != "interp\n" {
		t.Fatalf("interp mount = %q", got)
	}

	// Switch back to JIT: true with a third mount.
	if err := m.ResetWith(snap, linux.Config{
		CPU:    linux.CPUConfig{JIT: linux.RegionJIT},
		Mounts: []linux.Mount{{Path: "/work", FS: fstest.MapFS{"v": {Data: []byte("jit2\n")}}, ReadOnly: true}},
	}); err != nil {
		t.Fatalf("ResetWith JIT=true: %v", err)
	}
	if got := output(t, m, workload); got != want {
		t.Fatalf("JIT=true workload = %q, want %q", got, want)
	}
	if got := output(t, m, "cat /work/v"); got != "jit2\n" {
		t.Fatalf("jit2 mount = %q", got)
	}
}

func TestResetWithReseedsKernelCRNG(t *testing.T) {
	vm := boot(t, linux.Config{})
	snap := snapshot(t, vm)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	m := restore(t, snap, linux.Config{})
	seen := make(map[string]bool)
	for i := range 5 {
		if i > 0 {
			if err := m.ResetWith(snap, linux.Config{}); err != nil {
				t.Fatalf("ResetWith %d: %v", i, err)
			}
		}
		got := output(t, m, "od -An -tx1 -N16 /dev/urandom")
		if seen[got] {
			t.Fatalf("iter %d: duplicate /dev/urandom output %q across ResetWith", i, got)
		}
		seen[got] = true
	}
}

func TestResetWithAfterCloseReturnsErrStopped(t *testing.T) {
	vm := boot(t, linux.Config{})
	snap := snapshot(t, vm)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	m, err := linux.Restore(snap, linux.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if err := m.ResetWith(snap, linux.Config{}); !errors.Is(err, linux.ErrStopped) {
		t.Errorf("ResetWith after Close = %v, want ErrStopped", err)
	}
}

type resetSyscallCounter struct {
	enters atomic.Int64
}

func (c *resetSyscallCounter) Enter(*linux.Syscall) bool {
	c.enters.Add(1)
	return false
}

func (c *resetSyscallCounter) Exit(*linux.Syscall) {}

type resetBlockCounter struct {
	calls atomic.Int64
}

func (c *resetBlockCounter) Block(uint64) {
	c.calls.Add(1)
}

func TestResetWithVariesSeedSyscallsBlocksStepLimitAndMounts(t *testing.T) {
	vm := boot(t, linux.Config{
		System: linux.SystemConfig{Deterministic: true, Seed: 1},
	})
	snap := snapshot(t, vm)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	cache := linux.NewJITCache()
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Errorf("cache.Close: %v", err)
		}
	})

	const workload = `i=0; s=0; while [ $i -lt 2000 ]; do s=$((s + i*i % 7)); i=$((i+1)); done; echo sum=$s`
	jitSupported := runtime.GOARCH == "arm64" && (runtime.GOOS == "linux" || runtime.GOOS == "darwin")

	sys1 := &resetSyscallCounter{}
	blk1 := &resetBlockCounter{}
	cfg1 := linux.Config{
		CPU: linux.CPUConfig{
			JIT:      linux.RegionJIT,
			JITCache: cache,
			Syscalls: sys1,
			Blocks:   blk1,
		},
		System: linux.SystemConfig{Deterministic: true, Seed: 111},
		Mounts: []linux.Mount{{Path: "/work", FS: fstest.MapFS{"case": {Data: []byte("one\n")}}, ReadOnly: true}},
	}
	m := restore(t, snap, cfg1)
	if got := output(t, m, "cat /work/case"); got != "one\n" {
		t.Fatalf("cfg1 mount = %q, want one", got)
	}
	rand1 := output(t, m, "od -An -tx1 -N16 /dev/urandom")
	wantSum := output(t, m, workload)
	if sys1.enters.Load() == 0 {
		t.Fatal("sys1 saw 0 syscalls")
	}
	if jitSupported && blk1.calls.Load() == 0 {
		t.Fatal("blk1 saw 0 block calls on arm64")
	}

	// ResetWith varying Seed, Syscalls, Blocks, and Mounts.
	sys2 := &resetSyscallCounter{}
	blk2 := &resetBlockCounter{}
	cfg2 := linux.Config{
		CPU: linux.CPUConfig{
			JIT:      linux.RegionJIT,
			JITCache: cache,
			Syscalls: sys2,
			Blocks:   blk2,
		},
		System: linux.SystemConfig{Deterministic: true, Seed: 222},
		Mounts: []linux.Mount{{Path: "/work", FS: fstest.MapFS{"case": {Data: []byte("two\n")}}, ReadOnly: true}},
	}
	if err := m.ResetWith(snap, cfg2); err != nil {
		t.Fatalf("ResetWith cfg2: %v", err)
	}
	sys1After := sys1.enters.Load()
	blk1After := blk1.calls.Load()
	if got := output(t, m, "cat /work/case"); got != "two\n" {
		t.Fatalf("cfg2 mount = %q, want two", got)
	}
	rand2 := output(t, m, "od -An -tx1 -N16 /dev/urandom")
	if rand2 == rand1 {
		t.Fatalf("Seed 222 produced identical /dev/urandom %q as Seed 111", rand2)
	}
	if got := output(t, m, workload); got != wantSum {
		t.Fatalf("cfg2 workload = %q, want %q", got, wantSum)
	}
	if sys2.enters.Load() == 0 {
		t.Fatal("sys2 saw 0 syscalls after ResetWith")
	}
	if sys1.enters.Load() != sys1After {
		t.Fatalf("sys1 still invoked after ResetWith: before=%d after=%d", sys1After, sys1.enters.Load())
	}
	if jitSupported && blk2.calls.Load() == 0 {
		t.Fatal("blk2 saw 0 block calls after ResetWith on arm64")
	}
	if blk1.calls.Load() != blk1After {
		t.Fatalf("blk1 still invoked after ResetWith: before=%d after=%d", blk1After, blk1.calls.Load())
	}

	// ResetWith back to Seed 111 reproduces rand1 deterministically.
	if err := m.ResetWith(snap, linux.Config{
		System: linux.SystemConfig{Deterministic: true, Seed: 111},
		Mounts: []linux.Mount{{Path: "/work", FS: fstest.MapFS{"case": {Data: []byte("three\n")}}, ReadOnly: true}},
	}); err != nil {
		t.Fatalf("ResetWith seed 111: %v", err)
	}
	if got := output(t, m, "cat /work/case"); got != "three\n" {
		t.Fatalf("cfg3 mount = %q, want three", got)
	}
	if got := output(t, m, "od -An -tx1 -N16 /dev/urandom"); got != rand1 {
		t.Fatalf("ResetWith Seed 111 /dev/urandom = %q, want %q", got, rand1)
	}

	// ResetWith a tight StepLimit stops a busy loop with ErrStepLimit.
	if err := m.ResetWith(snap, linux.Config{
		Limits: linux.Limits{StepLimit: 2_000_000},
		System: linux.SystemConfig{Deterministic: true, Seed: 333},
	}); err != nil {
		t.Fatalf("ResetWith StepLimit: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := m.Exec(ctx, "sh", "-c", "while true; do :; done")
	if !errors.Is(err, linux.ErrStepLimit) {
		t.Fatalf("busy loop under StepLimit = %v, want ErrStepLimit", err)
	}
	if m.Steps() == 0 {
		t.Fatal("Steps() = 0 after hitting StepLimit")
	}
}

func TestResetWithDisksGeometryValidation(t *testing.T) {
	const diskSize = 64 * 1024
	disk1 := &memDisk{data: make([]byte, diskSize)}
	copy(disk1.data, "disk-one")

	baseCfg := linux.Config{
		Disks: []linux.Disk{{Reader: disk1, Writer: disk1, Size: diskSize}},
	}
	vm := boot(t, baseCfg)
	snap := snapshot(t, vm)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	m := restore(t, snap, baseCfg)
	output(t, m, "echo alive > /tmp/alive")

	invalid := []struct {
		name  string
		disks []linux.Disk
	}{
		{
			name:  "drop disk",
			disks: nil,
		},
		{
			name: "extra disk",
			disks: []linux.Disk{
				{Reader: disk1, Writer: disk1, Size: diskSize},
				{Reader: disk1, Writer: disk1, Size: diskSize},
			},
		},
		{
			name:  "different size",
			disks: []linux.Disk{{Reader: &memDisk{data: make([]byte, diskSize*2)}, Writer: &memDisk{data: make([]byte, diskSize*2)}, Size: diskSize * 2}},
		},
		{
			name:  "read-only mismatch",
			disks: []linux.Disk{{Reader: disk1, Size: diskSize}},
		},
		{
			name:  "nil reader",
			disks: []linux.Disk{{Writer: disk1, Size: diskSize}},
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if err := m.ResetWith(snap, linux.Config{Disks: tc.disks}); err == nil {
				t.Fatalf("ResetWith(%s) succeeded, want error", tc.name)
			}
			if got := output(t, m, "cat /tmp/alive"); got != "alive\n" {
				t.Fatalf("after rejected ResetWith(%s): /tmp/alive = %q, want alive", tc.name, got)
			}
		})
	}

	// Swapping to a fresh backing disk with identical geometry succeeds.
	disk2 := &memDisk{data: make([]byte, diskSize)}
	copy(disk2.data, "disk-two")
	if err := m.ResetWith(snap, linux.Config{
		Disks: []linux.Disk{{Reader: disk2, Writer: disk2, Size: diskSize}},
	}); err != nil {
		t.Fatalf("ResetWith matching disk geometry: %v", err)
	}
	got := output(t, m, "dd if=/dev/wda bs=8 count=1 2>/dev/null")
	if !strings.HasPrefix(got, "disk-two") {
		t.Fatalf("/dev/wda = %q, want prefix disk-two", got)
	}
}

// Compile-time check that dummyImage and uncomparableImage satisfy linux.Image.
var (
	_ linux.Image = (*dummyImage)(nil)
	_ linux.Image = uncomparableImage{}
	_ io.ReaderAt = (*dummyImage)(nil)
)
