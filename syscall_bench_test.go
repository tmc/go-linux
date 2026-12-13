package linux_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"sync"
	"testing"

	linux "github.com/goccy/go-linux"
)

// noopHook sees every call and does nothing.
type noopHook struct{}

func (noopHook) Enter(*linux.Syscall) bool { return false }
func (noopHook) Exit(*linux.Syscall)       {}

// logHook writes a line per call, with the caller's PID and TID.
type logHook struct {
	mu  sync.Mutex
	buf bytes.Buffer
	n   int
}

func (h *logHook) Enter(c *linux.Syscall) bool { return false }

func (h *logHook) Exit(c *linux.Syscall) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.n++
	if h.buf.Len() > 1<<20 {
		h.buf.Reset()
	}
	fmt.Fprintf(&h.buf, "%d/%d %s(%#x, %#x, %#x) = %d\n", c.PID(), c.TID(), syscallName(c.Num), c.Args[0], c.Args[1], c.Args[2], c.Ret)
}

// BenchmarkSyscallHook runs a program that makes a system call per byte
// it copies, and one that computes, without a hook, with one that does
// nothing and with one that logs every call.
func BenchmarkSyscallHook(b *testing.B) {
	useHostBin := os.Getenv("SYSCALL_HOOK_BIN") != ""
	programs := []struct {
		name string
		cmd  []string
	}{
		// 2 calls (read, write) per byte: about 100000 calls.
		{"syscalls", []string{"dd", "if=/dev/zero", "of=/dev/null", "bs=1", "count=50000"}},
		{"cpu", []string{"awk", "BEGIN { for (i = 0; i < 300000; i++) s = (s + i * i) % 2147483647; print s }"}},
	}
	if useHostBin {
		programs[0].cmd = append([]string{"/hb/busybox"}, programs[0].cmd...)
		programs[1].cmd = append([]string{"/hb/busybox"}, programs[1].cmd...)
	}
	hooks := []struct {
		name string
		hook func() linux.SyscallHook
	}{
		{"off", func() linux.SyscallHook { return nil }},
		{"noop", func() linux.SyscallHook { return noopHook{} }},
		{"log", func() linux.SyscallHook { return new(logHook) }},
	}
	for _, jit := range []bool{false, true} {
		for _, p := range programs {
			for _, h := range hooks {
				b.Run(fmt.Sprintf("jit=%v/%s/hook=%s", jit, p.name, h.name), func(b *testing.B) {
					hook := h.hook()
					var vm *linux.Machine
					if useHostBin {
						vm = bootHooked(b, hook, jit)
					} else {
						jitMode := linux.NoJIT
						if jit {
							jitMode = linux.RegionJIT
						}
						var err error
						vm, err = linux.New(linux.Config{
							CPU: linux.CPUConfig{JIT: jitMode, Syscalls: hook},
						})
						if err != nil {
							b.Fatal(err)
						}
						closeAtEnd(b, vm)
					}
					ctx := context.Background()
					// Warm up the guest's page cache and the JIT.
					if res, err := vm.Exec(ctx, p.cmd[0], p.cmd[1:]...); err != nil || res.ExitCode != 0 {
						b.Fatalf("%+v, %v", res, err)
					}
					b.ResetTimer()
					for range b.N {
						if res, err := vm.Exec(ctx, p.cmd[0], p.cmd[1:]...); err != nil || res.ExitCode != 0 {
							b.Fatalf("%+v, %v", res, err)
						}
					}
					b.StopTimer()
					if lh, ok := hook.(*logHook); ok {
						b.ReportMetric(float64(lh.n)/float64(b.N+1), "calls/op")
					}
				})
			}
		}
	}
}
