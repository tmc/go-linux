//go:build !(arm64 && (darwin || linux))

package translate

import "errors"

type arena struct {
	base  uintptr
	stubs [numStubs]uintptr
}

func newArena() (*arena, error) {
	return nil, errors.New("translate: translated code runs on arm64 Linux and macOS only")
}

func (a *arena) place(translation) (uintptr, bool, error) { return 0, false, nil }

func (a *arena) publish() error { return nil }

func (a *arena) isExecutable(uintptr) bool { return false }

func (a *arena) stagedBytes() int { return 0 }

func (a *arena) fits(int) bool { return false }

func (a *arena) release() error { return nil }

func (a *arena) reset() {}

func (a *arena) run(uintptr, *state, int64) int64 { return 0 }

// Available reports whether translated code runs here: never on this
// system or processor.
func Available() error {
	_, err := newArena()
	return err
}
