package linux_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
)

func TestCoWSnapshotZeroCrossVMLeak(t *testing.T) {
	vm := boot(t, linux.Config{})
	output(t, vm, "echo baseline > /tmp/base")
	snap := snapshot(t, vm)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	// VM1 mutates /tmp/base and writes /tmp/secret.
	vm1 := restore(t, snap, linux.Config{})
	output(t, vm1, "echo topsecret > /tmp/secret && echo dirty > /tmp/base")
	if got := output(t, vm1, "cat /tmp/secret /tmp/base"); got != "topsecret\ndirty\n" {
		t.Fatalf("vm1 saw %q", got)
	}

	// VM2 restored from the same CoW snapshot must not see /tmp/secret or dirty /tmp/base.
	vm2 := restore(t, snap, linux.Config{})
	if got := output(t, vm2, "cat /tmp/base; test -e /tmp/secret && echo LEAK || echo CLEAN"); got != "baseline\nCLEAN\n" {
		t.Fatalf("vm2 saw %q, want baseline\\nCLEAN\\n", got)
	}

	// Concurrent restores writing distinct files must stay completely isolated.
	const n = 6
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			m, err := linux.Restore(snap, linux.Config{})
			if err != nil {
				t.Errorf("restore %d: %v", id, err)
				return
			}
			defer func() {
				if err := m.Close(); err != nil {
					t.Errorf("close %d: %v", id, err)
				}
			}()
			got := output(t, m, fmt.Sprintf("test ! -e /tmp/secret && echo vm%d > /tmp/secret && cat /tmp/secret /tmp/base", id))
			want := fmt.Sprintf("vm%d\nbaseline\n", id)
			if got != want {
				t.Errorf("vm%d saw %q, want %q", id, got, want)
			}
		}(i)
	}
	wg.Wait()
}

func TestMachineResetInPlace(t *testing.T) {
	vm := boot(t, linux.Config{})
	output(t, vm, "echo baseline > /tmp/base")
	snap := snapshot(t, vm)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	m := restore(t, snap, linux.Config{})
	for i := range 10 {
		if got := output(t, m, "cat /tmp/base; test -e /tmp/secret && echo LEAK || echo CLEAN"); got != "baseline\nCLEAN\n" {
			t.Fatalf("iter %d before write: got %q", i, got)
		}
		output(t, m, fmt.Sprintf("echo secret%d > /tmp/secret && echo dirty%d > /tmp/base", i, i))
		if err := m.Reset(snap); err != nil {
			t.Fatalf("iter %d Reset: %v", i, err)
		}
	}
	if got := output(t, m, "cat /tmp/base; test -e /tmp/secret && echo LEAK || echo CLEAN"); got != "baseline\nCLEAN\n" {
		t.Fatalf("after final reset: got %q", got)
	}

	// Invalid Reset leaves machine running.
	if err := m.Reset(nil); err == nil {
		t.Error("Reset(nil) succeeded, want error")
	}
	if got := output(t, m, "echo still-alive"); got != "still-alive\n" {
		t.Fatalf("after failed Reset: got %q", got)
	}

	// Reset after Close returns ErrStopped.
	m2, err := linux.Restore(snap, linux.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m2.Close(); err != nil {
		t.Fatal(err)
	}
	if err := m2.Reset(snap); !errors.Is(err, linux.ErrStopped) {
		t.Errorf("Reset after Close = %v, want ErrStopped", err)
	}
}

func TestCoWReplayStability10x(t *testing.T) {
	cfg := linux.Config{}
	vm := boot(t, cfg)
	output(t, vm, "echo stable-state > /tmp/marker")
	snap := snapshot(t, vm)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	const script = "cat /tmp/marker; sha256sum /tmp/marker"

	// 10/10 CoW Restore replay stability.
	var want string
	for i := range 10 {
		m, err := linux.Restore(snap, cfg)
		if err != nil {
			t.Fatalf("restore %d: %v", i, err)
		}
		got := output(t, m, script)
		if err := m.Close(); err != nil {
			t.Fatalf("close %d: %v", i, err)
		}
		if i == 0 {
			want = got
		} else if got != want {
			t.Fatalf("CoW Restore iter %d diverged:\ngot:  %q\nwant: %q", i, got, want)
		}
	}

	// 10/10 in-place Reset replay stability.
	m := restore(t, snap, cfg)
	for i := range 10 {
		got := output(t, m, script)
		if got != want {
			t.Fatalf("Reset iter %d diverged:\ngot:  %q\nwant: %q", i, got, want)
		}
		output(t, m, "echo mutated > /tmp/marker")
		if err := m.Reset(snap); err != nil {
			t.Fatalf("Reset %d: %v", i, err)
		}
	}
}

// TestCoWSnapshotABBA runs an ABBA timing & RSS benchmark comparing
// stock Restore+Close, CoW Restore+Close, and CoW Reset on both thin
// and fat64 (64 MiB in /tmp) snapshots.
//
// Enable with COW_BENCH=1 (and optional PROBE_N=50).
func TestCoWSnapshotABBA(t *testing.T) {
	if os.Getenv("COW_BENCH") != "1" {
		t.Skip("set COW_BENCH=1 to run ABBA timing benchmark")
	}
	n := 50
	if raw := os.Getenv("PROBE_N"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			t.Fatalf("invalid PROBE_N=%q", raw)
		}
		n = v
	}

	type profile struct {
		name  string
		mem   uint64
		setup string
	}
	profiles := []profile{
		{name: "thin", mem: 128 << 20, setup: "echo thin > /tmp/tag"},
		{name: "fat64", mem: 256 << 20, setup: "dd if=/dev/urandom of=/tmp/blob bs=1048576 count=64 2>/dev/null && echo fat64 > /tmp/tag"},
	}

	for _, p := range profiles {
		t.Run(p.name, func(t *testing.T) {
			cfg := linux.Config{Limits: linux.Limits{MemoryBytes: p.mem}}
			vm := boot(t, cfg)
			output(t, vm, p.setup)
			snapStock := snapshot(t, vm)
			snapCoW := snapshot(t, vm)
			if err := snapCoW.PrepareCoW(); err != nil {
				t.Fatalf("PrepareCoW: %v", err)
			}

			// Warmup each arm once.
			if m, err := linux.Restore(snapStock, cfg); err != nil {
				t.Fatal(err)
			} else if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			if m, err := linux.Restore(snapCoW, cfg); err != nil {
				t.Fatal(err)
			} else if err := m.Close(); err != nil {
				t.Fatal(err)
			}

			measureRestoreClose := func(s *linux.Snapshot, iters int, withExec bool) []time.Duration {
				ds := make([]time.Duration, 0, iters)
				for range iters {
					t0 := time.Now()
					m, err := linux.Restore(s, cfg)
					if err != nil {
						t.Fatal(err)
					}
					if withExec {
						res, err := m.Exec(context.Background(), "true")
						if err != nil || res.ExitCode != 0 {
							t.Fatalf("exec: %v %+v", err, res)
						}
					}
					if err := m.Close(); err != nil {
						t.Fatal(err)
					}
					ds = append(ds, time.Since(t0))
				}
				return ds
			}

			measureReset := func(s *linux.Snapshot, iters int, withExec bool) []time.Duration {
				m, err := linux.Restore(s, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := m.Close(); err != nil {
						t.Errorf("close: %v", err)
					}
				}()
				ds := make([]time.Duration, 0, iters)
				for range iters {
					t0 := time.Now()
					if err := m.Reset(s); err != nil {
						t.Fatal(err)
					}
					if withExec {
						res, err := m.Exec(context.Background(), "true")
						if err != nil || res.ExitCode != 0 {
							t.Fatalf("exec: %v %+v", err, res)
						}
					}
					ds = append(ds, time.Since(t0))
				}
				return ds
			}

			// ABBA order: A1 (stock), B1 (cow), C1 (reset), C2 (reset), B2 (cow), A2 (stock)
			half := max(1, n/2)
			for _, withExec := range []bool{false, true} {
				mode := "restore+close"
				if withExec {
					mode = "restore+exec+close"
				}
				a1 := measureRestoreClose(snapStock, half, withExec)
				b1 := measureRestoreClose(snapCoW, half, withExec)
				c1 := measureReset(snapCoW, half, withExec)
				c2 := measureReset(snapCoW, n-half, withExec)
				b2 := measureRestoreClose(snapCoW, n-half, withExec)
				a2 := measureRestoreClose(snapStock, n-half, withExec)

				stock := append(a1, a2...)
				cow := append(b1, b2...)
				rst := append(c1, c2...)

				sp50, sp90 := percentiles(stock)
				cp50, cp90 := percentiles(cow)
				rp50, rp90 := percentiles(rst)
				t.Logf("[%s %s N=%d] stock p50=%v p90=%v | cow p50=%v p90=%v (%.2fx) | reset p50=%v p90=%v (%.2fx)",
					p.name, mode, n,
					sp50, sp90,
					cp50, cp90, float64(sp50)/float64(cp50),
					rp50, rp90, float64(sp50)/float64(rp50),
				)
			}

			// Measure RSS delta for 16 concurrent live VMs: stock vs CoW.
			if rssSupported() {
				const live = 16
				measureRSS := func(label string, s *linux.Snapshot) int64 {
					runtime.GC()
					before := procVmRSSBytes(t)
					vms := make([]*linux.Machine, 0, live)
					for range live {
						m, err := linux.Restore(s, cfg)
						if err != nil {
							t.Fatal(err)
						}
						if res, err := m.Exec(context.Background(), "cat", "/tmp/tag"); err != nil || res.ExitCode != 0 {
							t.Fatalf("%s exec: %v %+v", label, err, res)
						}
						vms = append(vms, m)
					}
					after := procVmRSSBytes(t)
					for _, m := range vms {
						if err := m.Close(); err != nil {
							t.Errorf("%s close: %v", label, err)
						}
					}
					runtime.GC()
					delta := after - before
					t.Logf("[%s RSS %d live VMs] %s: before=%.1f MiB after=%.1f MiB delta=%.1f MiB (%.2f MiB/VM)",
						p.name, live, label,
						float64(before)/(1<<20), float64(after)/(1<<20),
						float64(delta)/(1<<20), float64(delta)/(float64(live)*(1<<20)),
					)
					return delta
				}
				measureRSS("stock", snapStock)
				measureRSS("cow", snapCoW)
			}
		})
	}
}

func percentiles(ds []time.Duration) (p50, p90 time.Duration) {
	cp := slices.Clone(ds)
	slices.Sort(cp)
	p50 = cp[len(cp)/2]
	p90 = cp[(len(cp)*9)/10]
	return p50, p90
}

func rssSupported() bool {
	_, err := os.Stat("/proc/self/status")
	return err == nil
}

func procVmRSSBytes(t *testing.T) int64 {
	t.Helper()
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(b)) {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "VmRSS:" {
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			return kb << 10
		}
	}
	t.Fatal("/proc/self/status has no VmRSS")
	return 0
}

func BenchmarkMachineReset(b *testing.B) {
	ctx := context.Background()
	vm, err := linux.New(linux.Config{})
	if err != nil {
		b.Fatal(err)
	}
	snap, err := vm.Snapshot(ctx)
	if closeErr := vm.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		b.Fatal(err)
	}
	if err := snap.PrepareCoW(); err != nil {
		b.Fatalf("PrepareCoW: %v", err)
	}

	b.Run("reset-only", func(b *testing.B) {
		m, err := linux.Restore(snap, linux.Config{})
		if err != nil {
			b.Fatal(err)
		}
		defer func() {
			if err := m.Close(); err != nil {
				b.Errorf("Close: %v", err)
			}
		}()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if err := m.Reset(snap); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("reset-exec", func(b *testing.B) {
		m, err := linux.Restore(snap, linux.Config{})
		if err != nil {
			b.Fatal(err)
		}
		defer func() {
			if err := m.Close(); err != nil {
				b.Errorf("Close: %v", err)
			}
		}()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if err := m.Reset(snap); err != nil {
				b.Fatal(err)
			}
			res, err := m.Exec(ctx, "true")
			if err != nil || res.ExitCode != 0 {
				b.Fatalf("exec: err=%v exit=%d", err, res.ExitCode)
			}
		}
	})
}
