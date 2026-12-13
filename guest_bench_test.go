package linux_test

import (
	"context"
	"testing"

	linux "github.com/goccy/go-linux"
)

// guestBenchmarks are the scripts of BenchmarkGuest and
// the JIT benchmarks, each run by one Exec of the base system's shell:
// loop is the shell counting, which is the emulated processor alone;
// clock reads the time in a loop, which is a system call each; spawn
// starts a program in a loop; file writes and reads a file of the
// guest's memory; sort sorts numbers; and sha256 hashes 16 MiB.
var guestBenchmarks = []struct{ name, script string }{
	{"loop", `i=0; while [ $i -lt 100000 ]; do i=$((i+1)); done`},
	{"clock", `i=0; while [ $i -lt 20000 ]; do read -t 0 x < /proc/uptime; i=$((i+1)); done`},
	{"spawn", `i=0; while [ $i -lt 300 ]; do /bin/true; i=$((i+1)); done`},
	{"file", `dd if=/dev/zero of=/tmp/f bs=64k count=512 2>/dev/null; cat /tmp/f > /dev/null; rm /tmp/f`},
	{"sort", `seq 100000 | sort -r > /dev/null`},
	{"sha256", `dd if=/dev/zero bs=64k count=256 2>/dev/null | sha256sum > /dev/null`},
}

// BenchmarkGuest measures the guest's own speed on its interpreter.
func BenchmarkGuest(b *testing.B) { benchmarkGuest(b, linux.NoJIT) }

// BenchmarkGuestRegionJIT measures it with RegionJIT compiling regions
// of hot code to native code (where it runs; elsewhere it is skipped).
func BenchmarkGuestRegionJIT(b *testing.B) { benchmarkGuest(b, linux.RegionJIT) }

// BenchmarkGuestBasicBlockJIT measures it with BasicBlockJIT
// translating each basic block to native code (where it runs; elsewhere
// it is skipped).
func BenchmarkGuestBasicBlockJIT(b *testing.B) { benchmarkGuest(b, linux.BasicBlockJIT) }

func benchmarkGuest(b *testing.B, kind linux.JIT) {
	if kind != linux.NoJIT {
		nativeCode(b, kind)
	}
	vm, err := linux.New(linux.Config{CPU: linux.CPUConfig{JIT: kind}})
	if err != nil {
		b.Fatal(err)
	}
	closeAtEnd(b, vm)
	ctx := context.Background()
	for _, c := range guestBenchmarks {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				if res, err := vm.Exec(ctx, "sh", "-c", c.script); err != nil || res.ExitCode != 0 {
					b.Fatal(err, res)
				}
			}
		})
	}
}
