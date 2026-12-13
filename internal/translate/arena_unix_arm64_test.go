//go:build arm64 && (darwin || linux)

package translate

import "testing"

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
