package linux_test

import (
	"bufio"
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
)

func guestUptimeSeconds(t *testing.T, vm *linux.Machine) float64 {
	t.Helper()
	out := output(t, vm, "cat /proc/uptime")
	fields := strings.Fields(out)
	if len(fields) == 0 {
		t.Fatalf("unexpected /proc/uptime: %q", out)
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		t.Fatalf("parse /proc/uptime %q: %v", out, err)
	}
	return v
}

func startGuestSleep(t *testing.T, vm *linux.Machine, seconds string) <-chan error {
	t.Helper()
	cmd := vm.Command("sh", "-c", "echo ready; exec sleep "+seconds)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(context.Background()); err != nil {
		t.Fatalf("Start sleep: %v", err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("wait for sleep ready: line=%q err=%v", line, err)
	}
	// Give the guest a moment to finish exec'ing sleep and enter nanosleep.
	time.Sleep(150 * time.Millisecond)

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	return done
}

func TestAdvanceClockSleepFastForward(t *testing.T) {
	vm := boot(t, linux.Config{
		System: linux.SystemConfig{Deterministic: true, Seed: 1},
	})
	before := guestUptimeSeconds(t, vm)

	start := time.Now()
	done := startGuestSleep(t, vm, "10")

	// Grant 11s of fast-forward budget; sleep 10 should finish well under 3s wall time.
	if err := vm.AdvanceClock(11 * time.Second); err != nil {
		t.Fatalf("AdvanceClock: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("sleep 10: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sleep 10 did not fast-forward")
	}
	elapsed := time.Since(start)
	if elapsed >= 3*time.Second {
		t.Fatalf("sleep 10 took %v wall time, want < 3s", elapsed)
	}

	after := guestUptimeSeconds(t, vm)
	if delta := after - before; delta < 9.5 {
		t.Fatalf("guest uptime delta = %.2fs, want >= 9.5s", delta)
	}
}

func TestAdvanceClockPartialBudget(t *testing.T) {
	vm := boot(t, linux.Config{
		System: linux.SystemConfig{Deterministic: true, Seed: 2},
	})

	done := startGuestSleep(t, vm, "10")

	if err := vm.AdvanceClock(3 * time.Second); err != nil {
		t.Fatalf("AdvanceClock(3s): %v", err)
	}

	select {
	case err := <-done:
		t.Fatalf("sleep 10 finished early after only 3s budget (err=%v)", err)
	case <-time.After(250 * time.Millisecond):
	}

	if err := vm.AdvanceClock(8 * time.Second); err != nil {
		t.Fatalf("AdvanceClock(8s): %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("sleep 10: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sleep 10 did not complete after remaining 8s budget")
	}
}

func TestAdvanceClockNonDeterministicError(t *testing.T) {
	vm := boot(t, linux.Config{})
	if err := vm.AdvanceClock(time.Second); err == nil {
		t.Fatal("AdvanceClock on non-deterministic machine succeeded, want error")
	}
}

func TestAdvanceClockClosedError(t *testing.T) {
	vm, err := linux.New(linux.Config{
		System: linux.SystemConfig{Deterministic: true, Seed: 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := vm.AdvanceClock(0); err != nil {
		t.Fatalf("AdvanceClock(0): %v", err)
	}
	if err := vm.AdvanceClock(-time.Second); err != nil {
		t.Fatalf("AdvanceClock(-1s): %v", err)
	}
	if err := vm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := vm.AdvanceClock(time.Second); !errors.Is(err, linux.ErrStopped) {
		t.Fatalf("AdvanceClock after Close = %v, want ErrStopped", err)
	}
}

func TestAdvanceClockConcurrentRace(t *testing.T) {
	vm, err := linux.New(linux.Config{
		System: linux.SystemConfig{Deterministic: true, Seed: 4},
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					err := vm.AdvanceClock(10 * time.Millisecond)
					if err != nil && !errors.Is(err, linux.ErrStopped) {
						t.Errorf("AdvanceClock: %v", err)
						return
					}
					time.Sleep(time.Millisecond)
				}
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 5 {
			_, err := vm.Exec(context.Background(), "true")
			if err != nil && !errors.Is(err, linux.ErrStopped) {
				t.Errorf("Exec: %v", err)
				return
			}
		}
	}()

	time.Sleep(150 * time.Millisecond)
	if err := vm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	close(stop)
	wg.Wait()
}

func TestAdvanceClockDeterministicReplay(t *testing.T) {
	base := boot(t, linux.Config{
		System: linux.SystemConfig{Deterministic: true, Seed: 1},
	})
	snap := snapshot(t, base)

	fixed := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	fixedClock := func() time.Time { return fixed }

	var fallbacks []string
	var fbMu sync.Mutex
	onFallback := func(what string) {
		fbMu.Lock()
		fallbacks = append(fallbacks, what)
		fbMu.Unlock()
	}

	cfg := linux.Config{
		System: linux.SystemConfig{
			Deterministic: true,
			Seed:          1,
			Clock:         fixedClock,
			OnFallback:    onFallback,
		},
	}
	vm1 := restore(t, snap, cfg)
	vm2 := restore(t, snap, cfg)

	const probe = `cat /proc/uptime; date -u +%Y-%m-%dT%H:%M:%SZ; od -An -tx1 -N8 /dev/urandom`
	steps := []time.Duration{
		1 * time.Second,
		250 * time.Millisecond,
		1500 * time.Millisecond,
		50 * time.Millisecond,
		2 * time.Second,
	}

	prevUptime := guestUptimeSeconds(t, vm1)
	if u2 := guestUptimeSeconds(t, vm2); u2 != prevUptime {
		t.Fatalf("initial uptime diverged: vm1=%.2f vm2=%.2f", prevUptime, u2)
	}

	for i, d := range steps {
		if err := vm1.AdvanceClock(d); err != nil {
			t.Fatalf("round %d vm1.AdvanceClock(%v): %v", i, d, err)
		}
		if err := vm2.AdvanceClock(d); err != nil {
			t.Fatalf("round %d vm2.AdvanceClock(%v): %v", i, d, err)
		}

		out1 := output(t, vm1, probe)
		out2 := output(t, vm2, probe)
		if out1 != out2 {
			t.Fatalf("round %d (AdvanceClock(%v)) diverged:\nvm1:\n%s\nvm2:\n%s", i, d, out1, out2)
		}

		curUptime := guestUptimeSeconds(t, vm1)
		if u2 := guestUptimeSeconds(t, vm2); u2 != curUptime {
			t.Fatalf("round %d uptime diverged: vm1=%.2f vm2=%.2f", i, curUptime, u2)
		}
		if delta := curUptime - prevUptime; delta < d.Seconds()*0.8 {
			t.Fatalf("round %d uptime delta = %.2fs after AdvanceClock(%v), want >= %.2fs", i, delta, d, d.Seconds()*0.8)
		}
		prevUptime = curUptime
	}

	fbMu.Lock()
	defer fbMu.Unlock()
	if len(fallbacks) > 0 {
		t.Fatalf("unexpected lockstep fallbacks: %v", fallbacks)
	}
}
