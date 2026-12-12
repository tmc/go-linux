package session

import (
	"bytes"
	"io"
	"testing"
)

func TestPipeRingWrapAround(t *testing.T) {
	p := newPipe()

	makePattern := func(n int, seed byte) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(i*13+int(seed)) ^ 0xa5
		}
		return b
	}

	// Fill past half of bufPoolMin (4096), then read 2000 bytes so head advances.
	part1 := makePattern(3000, 1)
	p.write(part1)
	got1 := make([]byte, 2000)
	if _, err := io.ReadFull(p, got1); err != nil {
		t.Fatalf("read part1 prefix: %v", err)
	}
	if !bytes.Equal(got1, part1[:2000]) {
		t.Fatal("part1 prefix mismatch")
	}

	// Write 2500 bytes: wraps around index 0 without growing.
	part2 := makePattern(2500, 2)
	p.write(part2)
	p.mu.Lock()
	if len(p.buf) != bufPoolMin {
		t.Fatalf("cap after wrapped write = %d, want %d", len(p.buf), bufPoolMin)
	}
	if p.head != 2000 || p.n != 3500 {
		t.Fatalf("after wrapped write: head=%d n=%d, want 2000, 3500", p.head, p.n)
	}
	p.mu.Unlock()

	// Write 3000 more bytes: forces growth while wrapped.
	part3 := makePattern(3000, 3)
	p.write(part3)
	p.mu.Lock()
	if len(p.buf) != bufPoolMin*2 {
		t.Fatalf("cap after growth = %d, want %d", len(p.buf), bufPoolMin*2)
	}
	p.mu.Unlock()

	// Drain everything and verify logical order and release.
	var want []byte
	want = append(want, part1[2000:]...)
	want = append(want, part2...)
	want = append(want, part3...)
	got := make([]byte, len(want))
	if _, err := io.ReadFull(p, got); err != nil {
		t.Fatalf("read remaining: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("wrapped pipe bytes did not match expected data")
	}
	p.mu.Lock()
	if p.buf != nil || p.bp != nil || p.n != 0 || p.head != 0 {
		t.Fatalf("after drain: buf=%v bp=%v n=%d head=%d, want nil/nil/0/0",
			p.buf != nil, p.bp != nil, p.n, p.head)
	}
	p.mu.Unlock()
}

func TestPipeReleasedWhenDrained(t *testing.T) {
	p := newPipe()

	// Grow pipe to full pipeCapacity (256 KiB).
	chunk := bytes.Repeat([]byte("b"), 32<<10)
	for sent := 0; sent < pipeCapacity; sent += len(chunk) {
		p.write(chunk)
	}
	p.mu.Lock()
	if len(p.buf) != pipeCapacity || p.n != pipeCapacity {
		t.Fatalf("after burst: cap=%d n=%d, want %d, %d", len(p.buf), p.n, pipeCapacity, pipeCapacity)
	}
	p.mu.Unlock()

	// Drain while keeping the pipe open.
	buf := make([]byte, 32<<10)
	for read := 0; read < pipeCapacity; {
		n, err := p.Read(buf)
		if err != nil {
			t.Fatalf("read after burst: %v", err)
		}
		read += n
	}
	p.mu.Lock()
	if p.buf != nil || p.bp != nil || p.n != 0 || p.head != 0 {
		t.Fatalf("idle pipe retained buffer: buf=%v bp=%v n=%d head=%d",
			p.buf != nil, p.bp != nil, p.n, p.head)
	}
	p.mu.Unlock()

	// Subsequent writes still work and release again.
	p.write([]byte("idle-ok"))
	got := make([]byte, len("idle-ok"))
	if _, err := io.ReadFull(p, got); err != nil {
		t.Fatalf("read after idle: %v", err)
	}
	if string(got) != "idle-ok" {
		t.Fatalf("got %q, want %q", got, "idle-ok")
	}
	p.mu.Lock()
	if p.buf != nil || p.bp != nil {
		t.Fatalf("pipe retained buffer after second drain: buf=%v bp=%v", p.buf != nil, p.bp != nil)
	}
	p.mu.Unlock()
}
