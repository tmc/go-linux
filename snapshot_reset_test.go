package linux_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"testing/fstest"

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
		CPU:     linux.CPUConfig{JIT: false},
	})
	if got := output(t, m, "cat /tmp/base /work/id"); got != "baseline\nmount-A\n" {
		t.Fatalf("initial restore saw %q", got)
	}
	res, err := m.Exec(context.Background(), "sh", "-c", "echo $MODE")
	if err != nil || res.ExitCode != 0 || res.Stdout != "first\n" {
		t.Fatalf("initial env: res=%+v err=%v", res, err)
	}
	output(t, m, "echo dirty > /tmp/base && echo leak > /tmp/secret")

	// ResetWith new Mounts, CPU.JIT: true, and Process.Env.
	if err := m.ResetWith(snap, linux.Config{
		Mounts:  []linux.Mount{{Path: "/work", FS: mountB, ReadOnly: true}},
		Process: linux.ProcessConfig{Env: []string{"MODE=second"}},
		CPU:     linux.CPUConfig{JIT: true},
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
		CPU:     linux.CPUConfig{JIT: false},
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
		CPU:    linux.CPUConfig{JIT: true},
		Mounts: []linux.Mount{{Path: "/work", FS: fstest.MapFS{"v": {Data: []byte("jit1\n")}}, ReadOnly: true}},
	})
	want := output(t, m, workload)
	if got := output(t, m, "cat /work/v"); got != "jit1\n" {
		t.Fatalf("jit1 mount = %q", got)
	}

	// Switch to JIT: false with a different mount — dirty JIT slots in m.T0
	// must be cleaned before reuse.
	if err := m.ResetWith(snap, linux.Config{
		CPU:    linux.CPUConfig{JIT: false},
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
		CPU:    linux.CPUConfig{JIT: true},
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

// Compile-time check that dummyImage and uncomparableImage satisfy linux.Image.
var (
	_ linux.Image = (*dummyImage)(nil)
	_ linux.Image = uncomparableImage{}
	_ io.ReaderAt = (*dummyImage)(nil)
)
