//go:build arm64 && (darwin || linux)

package translate

import (
	"runtime/debug"
	"testing"
)

// fill uses up the arena: the next block placed resets it.
func (a *arena) fill() { a.used = len(a.mem) }

// Close gives the code memory back, once: a second Close does nothing.
func TestCloseReleasesTheCode(t *testing.T) {
	c, err := New()
	if err != nil {
		t.Skip(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if c.arena.mem != nil {
		t.Error("the code memory is still mapped")
	}
	if err := c.Close(); err != nil {
		t.Errorf("a second Close: %v", err)
	}
}

// Translated code is never writable outside the translator's writes: a
// store into the stubs, or into code just written, faults.
func TestCodeIsNotWritable(t *testing.T) {
	a, err := newArena()
	if err != nil {
		t.Skip(err)
	}
	defer a.release() //nolint:errcheck // the test's result is the fault
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	faulted := func(i int) (f bool) {
		defer func() { f = recover() != nil }()
		a.mem[i] = 0
		return false
	}
	if !faulted(0) {
		t.Error("a store into the stubs did not fault")
	}
	if err := a.write(a.start, []uint32{0xd503201f}); err != nil {
		t.Fatal(err)
	}
	if !faulted(a.start) {
		t.Error("a store into code just written did not fault")
	}
}
