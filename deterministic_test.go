package linux_test

import (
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

	// Without Deterministic/Seed, 10 restores must produce 10/10 distinct /dev/urandom bytes.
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
