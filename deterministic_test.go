package linux_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
)

func TestSystemDeterministicRestore(t *testing.T) {
	base := boot(t, linux.Config{
		System: linux.SystemConfig{Deterministic: true, Seed: 1},
	})
	snap := snapshot(t, base)

	fixed := time.Date(2026, 12, 9, 12, 34, 56, 0, time.UTC)
	fixedClock := func() time.Time { return fixed }

	const script = `od -An -tx1 -N16 /dev/urandom; cat /proc/sys/kernel/random/uuid; date -u +%Y-%m-%dT%H:%M:%SZ`

	// 10 restores with the same Seed and Clock must produce 1/10 identical output.
	seenDet := map[string]int{}
	var wantDet string
	for range 10 {
		vm := restore(t, snap, linux.Config{
			System: linux.SystemConfig{
				Deterministic: true,
				Seed:          42,
				Clock:         fixedClock,
			},
		})
		got := output(t, vm, script)
		seenDet[got]++
		wantDet = got
	}
	if len(seenDet) != 1 {
		t.Fatalf("deterministic restores produced %d distinct outputs out of 10, want 1:\n%v", len(seenDet), seenDet)
	}
	if !containsLine(wantDet, "2026-12-09T12:34:56Z") {
		t.Fatalf("deterministic date missing fixed clock time; got:\n%s", wantDet)
	}

	// A different Seed must produce different entropy.
	other := restore(t, snap, linux.Config{
		System: linux.SystemConfig{
			Deterministic: true,
			Seed:          43,
			Clock:         fixedClock,
		},
	})
	if got := output(t, other, script); got == wantDet {
		t.Fatalf("different Seed produced identical output:\n%s", got)
	}

	// Seed without Deterministic is a no-op: 10 restores must produce
	// 10/10 distinct /dev/urandom bytes (from crypto/rand.Reader).
	seenSeedNoop := map[string]int{}
	for range 10 {
		vm := restore(t, snap, linux.Config{
			System: linux.SystemConfig{Seed: 42},
		})
		got := output(t, vm, `od -An -tx1 -N16 /dev/urandom`)
		seenSeedNoop[got]++
	}
	if len(seenSeedNoop) != 10 {
		t.Fatalf("Seed without Deterministic produced %d distinct /dev/urandom outputs out of 10, want 10", len(seenSeedNoop))
	}

	// Custom Rand is read even when Deterministic is false.
	var customReads atomic.Int64
	var customKey [32]byte
	customKey[0] = 99
	vmRand := restore(t, snap, linux.Config{
		System: linux.SystemConfig{
			Rand: &countingReader{r: rand.NewChaCha8(customKey), n: &customReads},
		},
	})
	_ = output(t, vmRand, `od -An -tx1 -N16 /dev/urandom`)
	if customReads.Load() == 0 {
		t.Fatalf("custom Rand was never read with Deterministic: false")
	}

	// When both Deterministic and Rand are set, Rand takes precedence over Seed
	// and yields identical output across restores with the same Clock.
	seenCustomDet := map[string]int{}
	var customOut string
	for range 5 {
		vm := restore(t, snap, linux.Config{
			System: linux.SystemConfig{
				Deterministic: true,
				Seed:          42,
				Rand:          rand.NewChaCha8(customKey),
				Clock:         fixedClock,
			},
		})
		got := output(t, vm, script)
		seenCustomDet[got]++
		customOut = got
	}
	if len(seenCustomDet) != 1 {
		t.Fatalf("Deterministic+Rand produced %d distinct outputs out of 5, want 1", len(seenCustomDet))
	}
	if customOut == wantDet {
		t.Fatalf("Deterministic+Rand matched Seed=42 output; Rand did not override Seed")
	}

	// Without Deterministic/Rand, 10 restores must produce 10/10 distinct /dev/urandom bytes.
	seenRand := map[string]int{}
	for range 10 {
		vm := restore(t, snap, linux.Config{})
		got := output(t, vm, `od -An -tx1 -N16 /dev/urandom`)
		seenRand[got]++
	}
	if len(seenRand) != 10 {
		t.Fatalf("non-deterministic restores produced %d distinct /dev/urandom outputs out of 10, want 10", len(seenRand))
	}
}

func TestSystemDeterministicIdleExec(t *testing.T) {
	vm := boot(t, linux.Config{
		System: linux.SystemConfig{Deterministic: true, Seed: 7},
	})
	// Sleep briefly on the host so the guest sits in Poll_oneoff idle wait
	// before a subsequent Exec opens a new session.
	time.Sleep(150 * time.Millisecond)
	if got := output(t, vm, "echo alive"); got != "alive\n" {
		t.Fatalf("exec after idle wait = %q, want %q", got, "alive\n")
	}
}

// TestSystemDeterministicReplay restores one snapshot many times with the
// same Seed and checks that what the guest derives from its clocks
// repeats: ash seeds $RANDOM from its pid and the monotonic clock, musl's
// mktemp names files after the realtime clock's nanoseconds. Packets the
// host sends while the guest runs (flow control for the output, input
// that streams in while output streams out, the sessions of later
// commands) and how long the host takes between commands must not
// change the guest's time.
func TestSystemDeterministicReplay(t *testing.T) {
	for _, tt := range []struct {
		name    string
		scripts []string
		pause   time.Duration // the most the host sleeps before each command, under a GOMAXPROCS from 1 to 4
		input   []byte        // each command's standard input
	}{
		{"one", []string{`echo $RANDOM; mktemp; cat /proc/uptime; for i in $(seq 5); do ls -l /bin >/dev/null; done; mktemp; od -An -tx1 -N8 /dev/urandom`}, 0, nil},
		{"several", []string{`echo $RANDOM`, `mktemp`, `cat /proc/uptime`, `ls -l /bin >/dev/null; mktemp`, `sleep 0.05; cat /proc/uptime`, `echo $RANDOM; od -An -tx1 -N8 /dev/urandom`}, 0, nil},
		{"several-paused", []string{`echo $RANDOM`, `mktemp`, `cat /proc/uptime`, `ls -l /bin >/dev/null; mktemp`, `sleep 0.05; cat /proc/uptime`, `echo $RANDOM; od -An -tx1 -N8 /dev/urandom`}, 20 * time.Millisecond, nil},
		{"stream", []string{`cat; echo $RANDOM; cat /proc/uptime; od -An -tx1 -N8 /dev/urandom`}, 0, bytes.Repeat([]byte("0123456789abcdef"), 1<<16)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var fallbacks fallbackCount
			cfg := func(seed int64) linux.Config {
				return linux.Config{System: linux.SystemConfig{Deterministic: true, Seed: seed, OnFallback: fallbacks.add}}
			}
			snap := snapshot(t, boot(t, cfg(1)))
			fallbacks.reset(t)
			defer fallbacks.none(t)
			run := func(seed int64) string {
				if tt.pause > 0 {
					defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1 + rand.IntN(4)))
				}
				vm := restore(t, snap, cfg(seed))
				defer closeNow(t, vm)
				var out string
				for _, script := range tt.scripts {
					if tt.pause > 0 {
						time.Sleep(rand.N(tt.pause))
					}
					cmd := vm.Command("sh", "-c", script)
					cmd.User = "root"
					if tt.input != nil {
						cmd.Stdin = bytes.NewReader(tt.input)
					}
					b, err := cmd.Output(context.Background())
					if err != nil {
						t.Fatalf("%q: %v", script, err)
					}
					out += string(b)
				}
				return out
			}
			first := run(1)
			seen := map[string]int{first: 1}
			for range 19 {
				seen[run(1)]++
			}
			if len(seen) != 1 {
				var outs []string
				for out, n := range seen {
					outs = append(outs, fmt.Sprintf("%d× …%s", n, out[max(0, len(out)-200):]))
				}
				t.Errorf("20 restores with one Seed printed %d different outputs, want 1:\n%s", len(seen), strings.Join(outs, "\n"))
			}
			if got := run(2); got == first {
				t.Errorf("Seed 2 printed what Seed 1 did: …%s", got[max(0, len(got)-200):])
			}
		})
	}
}

// A deterministic machine's snapshot is taken after the guest took what
// the host sent before it (here, the close of the session that found the
// guest ready), so a machine restored from it without Deterministic,
// which takes the host's packets at once, can open a session.
func TestSystemDeterministicSnapshotRestoresNondeterministic(t *testing.T) {
	snap := snapshot(t, boot(t, linux.Config{System: linux.SystemConfig{Deterministic: true, Seed: 1}}))
	for range 5 {
		if got := output(t, restore(t, snap, linux.Config{}), "echo hi"); got != "hi\n" {
			t.Fatalf("restored machine printed %q", got)
		}
	}
}

// A deterministic guest that never idles still takes the host's input:
// here, the signal that stops a busy loop.
func TestSystemDeterministicBusyGuestStops(t *testing.T) {
	var fallbacks fallbackCount
	vm := boot(t, linux.Config{System: linux.SystemConfig{Deterministic: true, Seed: 1, OnFallback: fallbacks.add}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := vm.Command("sh", "-c", "while :; do :; done")
	if err := cmd.Start(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	if err := cmd.Signal(linux.SIGKILL); err != nil {
		t.Fatal(err)
	}
	var exit *linux.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.Signal() != linux.SIGKILL {
		t.Fatalf("Wait = %v, want the process killed by SIGKILL", err)
	}
	t.Logf("stopped after %v", time.Since(start))
	fallbacks.some(t)
}

// A deterministic guest whose host stays busy still runs its timers:
// here the host copies the program's input from a pipe that is written
// only after the program, which sleeps first, has printed a line.
func TestSystemDeterministicBusyHost(t *testing.T) {
	var fallbacks fallbackCount
	vm := boot(t, linux.Config{System: linux.SystemConfig{Deterministic: true, Seed: 1, OnFallback: fallbacks.add}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := vm.Command("sh", "-c", "sleep 0.1; echo slept; cat")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(ctx); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	line := make(chan string, 1)
	go func() {
		b := make([]byte, 6)
		_, err := io.ReadFull(out, b)
		if err != nil {
			line <- err.Error()
			return
		}
		line <- string(b)
	}()
	select {
	case got := <-line:
		if got != "slept\n" {
			t.Fatalf("read %q, want %q", got, "slept\n")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the guest did not wake from its sleep while the host waited for input")
	}
	t.Logf("slept after %v", time.Since(start))
	fallbacks.some(t)
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, out); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

// A command runs on a guest that never waits idle held up once for
// detHoldMax (a second), not at every exchange with the host.
func TestSystemDeterministicBusyGuestExec(t *testing.T) {
	var fallbacks fallbackCount
	vm := boot(t, linux.Config{System: linux.SystemConfig{Deterministic: true, Seed: 1, OnFallback: fallbacks.add}})
	output(t, vm, `setsid sh -c 'while :; do :; done' </dev/null >/dev/null 2>&1 &`)
	for range 3 {
		start := time.Now()
		output(t, vm, "true")
		if d := time.Since(start); d > 2500*time.Millisecond {
			t.Errorf("exec on a busy guest took %v, want about 1s", d)
		}
	}
	fallbacks.some(t)
}

// A daemon keeps running in step with the commands the host runs and
// the connections it makes: how often its timer fired between two of
// them repeats, and so does what it wrote.
func TestSystemDeterministicDaemon(t *testing.T) {
	var fallbacks fallbackCount
	cfg := func(seed int64) linux.Config {
		return linux.Config{System: linux.SystemConfig{Deterministic: true, Seed: seed, OnFallback: fallbacks.add}}
	}
	vm := boot(t, cfg(1))
	output(t, vm, `setsid sh -c 'while :; do echo $(cut -d" " -f1 /proc/uptime) >> /tmp/ticks; sleep 0.01; done' </dev/null >/dev/null 2>&1 &
		setsid nc -lk -p 7000 -e sh -c 'wc -l < /tmp/ticks' </dev/null >/dev/null 2>&1 &`)
	snap := snapshot(t, vm)
	fallbacks.reset(t)
	defer fallbacks.none(t)
	// dial stands for a connection to the second daemon, which answers
	// with the first one's count of lines.
	const dial = ""
	scripts := []string{`wc -l < /tmp/ticks`, `sleep 0.1; wc -l < /tmp/ticks`, dial, `wc -l < /tmp/ticks; tail -1 /tmp/ticks`, dial, `sleep 0.05; wc -l < /tmp/ticks; md5sum < /tmp/ticks; od -An -tx1 -N8 /dev/urandom`}
	run := func(seed int64) (string, []int) {
		vm := restore(t, snap, cfg(seed))
		defer closeNow(t, vm)
		var out string
		var ticks []int
		for _, script := range scripts {
			time.Sleep(rand.N(20 * time.Millisecond))
			var got string
			if script == dial {
				got = dialLine(t, vm, "127.0.0.1:7000")
			} else {
				got = output(t, vm, script)
			}
			var n int
			if _, err := fmt.Sscan(got, &n); err != nil {
				t.Fatalf("parse tick count %q: %v", got, err)
			}
			ticks = append(ticks, n)
			out += got
		}
		return out, ticks
	}
	first, ticks := run(1)
	t.Logf("lines the daemon wrote by each command: %v", ticks)
	if !(ticks[0] < ticks[1] && ticks[1] <= ticks[2] && ticks[4] < ticks[5]) {
		t.Errorf("the daemon did not write while the commands slept: %v", ticks)
	}
	seen := map[string]int{first: 1}
	for range 9 {
		out, _ := run(1)
		seen[out]++
	}
	if len(seen) != 1 {
		t.Errorf("10 restores with one Seed printed %d different outputs, want 1:\n%v", len(seen), seen)
	}
	if got, _ := run(2); got == first {
		t.Errorf("Seed 2 printed what Seed 1 did:\n%s", got)
	}
}

// dialLine connects to address in vm and returns the line it answers.
func dialLine(t *testing.T, vm *linux.Machine, address string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := vm.Dial(ctx, "tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Errorf("close %s: %v", address, err)
		}
	}()
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("read from %s: %v", address, err)
	}
	return line
}

// fallbackCount counts a machine's lockstep fallbacks
// (SystemConfig.OnFallback).
type fallbackCount struct {
	mu   sync.Mutex
	what []string
}

func (f *fallbackCount) add(what string) {
	f.mu.Lock()
	f.what = append(f.what, what)
	f.mu.Unlock()
}

// reset forgets the fallbacks so far, which booting a machine to
// snapshot may need: only restores of the snapshot are to replay.
func (f *fallbackCount) reset(t *testing.T) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.what) > 0 {
		t.Logf("%d lockstep fallbacks before the snapshot: %q", len(f.what), f.what)
	}
	f.what = nil
}

// none fails t if a fallback happened: the run did not keep to
// lockstep, and so may have passed by its timing.
func (f *fallbackCount) none(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.what) > 0 {
		t.Errorf("%d lockstep fallbacks: %q", len(f.what), f.what)
	}
}

// some fails t if no fallback happened.
func (f *fallbackCount) some(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.what) == 0 {
		t.Error("no lockstep fallback, want one")
	}
	t.Logf("fallbacks: %q", f.what)
}

type countingReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func containsLine(s, want string) bool {
	for line := range splitLines(s) {
		if line == want {
			return true
		}
	}
	return false
}

func splitLines(s string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for len(s) > 0 {
			i := 0
			for i < len(s) && s[i] != '\n' {
				i++
			}
			line := s[:i]
			if i < len(s) {
				s = s[i+1:]
			} else {
				s = ""
			}
			if !yield(line) {
				return
			}
		}
	}
}
