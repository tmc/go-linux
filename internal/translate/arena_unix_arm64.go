//go:build darwin || linux

package translate

import (
	"encoding/binary"
	"fmt"
	"syscall"
	"unsafe"
)

func enter(entry, target, s uintptr, budget int64) int64
func enterSync(entry, target, s uintptr, budget int64) int64
func syncCode(start, end uintptr)

// arenaSize is the address space reserved for translated code: every
// branch from a block to a stub must reach it (B: +-128 MiB).
const arenaSize = 64 << 20

// arena is the memory of translated code: the stubs, then blocks, one
// after the other until it is full; then it starts over after the
// stubs. Code is never writable and executable at once: it is writable
// only while the translator writes it (reserveCode, writable,
// executable): the pages written, for the whole process (mprotect); on
// macOS where threads switch MAP_JIT memory, the arena, for the
// translator's thread alone.
type arena struct {
	mem   []byte
	base  uintptr
	used  int
	stubs [numStubs]uintptr
	entry uintptr
	// start is where blocks begin, after the stubs.
	start int
	// fresh: code was written since translated code last ran.
	fresh bool
	// state is the memory of the CPU's state (newState).
	state []byte
}

func newArena() (*arena, error) {
	mem, err := reserveCode()
	if err != nil {
		return nil, fmt.Errorf("translate: reserving code memory: %w", err)
	}
	a := &arena{mem: mem, base: uintptr(unsafe.Pointer(unsafe.SliceData(mem)))}
	stubs, entry, offs := stubCode()
	if err := a.write(0, stubs); err != nil {
		syscall.Munmap(mem) //nolint:errcheck // the error above is the one to report
		return nil, err
	}
	a.entry = a.base + uintptr(4*entry)
	for i, o := range offs {
		a.stubs[i] = a.base + uintptr(4*o)
	}
	a.start = align(4 * len(stubs))
	a.used = a.start
	a.fresh = true
	return a, nil
}

func align(n int) int { return (n + 15) &^ 15 }

// fits reports whether a translation of n words fits the arena.
func (a *arena) fits(n int) bool { return a.used+4*n <= len(a.mem) }

// place writes a translation and returns its address; false when the
// arena is full.
func (a *arena) place(t translation) (uintptr, bool, error) {
	n := 4 * len(t.words)
	if a.used+n > len(a.mem) {
		return 0, false, nil
	}
	addr := a.base + uintptr(a.used)
	words := append([]uint32(nil), t.words...)
	for _, r := range t.refs {
		off := (int64(a.stubs[r.stub]) - int64(addr) - 4*int64(r.at)) / 4
		words[r.at] = 0x14000000 | uint32(off)&0x3ffffff
	}
	if err := a.write(a.used, words); err != nil {
		return 0, false, err
	}
	a.used = align(a.used + n)
	return addr, true, nil
}

// reset forgets every block: the next one goes after the stubs.
func (a *arena) reset() { a.used = a.start }

// write puts words at byte offset off, through a writable window over
// the pages they cover, closed again whatever happens meanwhile.
func (a *arena) write(off int, words []uint32) (err error) {
	page := syscall.Getpagesize()
	lo := off &^ (page - 1)
	hi := (off + 4*len(words) + page - 1) &^ (page - 1)
	win := a.mem[lo:hi]
	if err := writable(win); err != nil {
		return err
	}
	defer func() {
		if e := executable(win); err == nil {
			err = e
		}
	}()
	for i, w := range words {
		binary.LittleEndian.PutUint32(a.mem[off+4*i:], w)
	}
	syncCode(a.base+uintptr(off), a.base+uintptr(off+4*len(words)))
	a.fresh = true
	return nil
}

// reserveProtected reserves the arena's address space, inaccessible
// until the translator writes it.
func reserveProtected() ([]byte, error) {
	return syscall.Mmap(-1, 0, arenaSize, syscall.PROT_NONE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
}

// protectWritable makes the arena's pages win writable, and not
// executable, for the translator to write them.
func protectWritable(win []byte) error {
	if err := syscall.Mprotect(win, syscall.PROT_READ|syscall.PROT_WRITE); err != nil {
		return fmt.Errorf("translate: making code memory writable: %w", err)
	}
	return nil
}

// protectExecutable makes the arena's pages win executable again, and
// not writable.
func protectExecutable(win []byte) error {
	if err := syscall.Mprotect(win, syscall.PROT_READ|syscall.PROT_EXEC); err != nil {
		return fmt.Errorf("translate: making code executable: %w", err)
	}
	return nil
}

// run enters translated code at target.
func (a *arena) run(target uintptr, s *state, budget int64) int64 {
	sp := uintptr(unsafe.Pointer(&s.misc[0]))
	if a.fresh {
		a.fresh = false
		return enterSync(a.entry, target, sp, budget)
	}
	return enter(a.entry, target, sp, budget)
}

// Available reports whether translated code runs here: arm64 Linux and
// macOS, in a process that may map memory executable.
func Available() error {
	a, err := newArena()
	if err != nil {
		return err
	}
	return a.release()
}

// release gives the arena's memory back; it must not run code again.
func (a *arena) release() error {
	if a.mem == nil {
		return nil
	}
	err := syscall.Munmap(a.mem)
	a.mem = nil
	if a.state != nil {
		if e := syscall.Munmap(a.state); err == nil {
			err = e
		}
		a.state = nil
	}
	return err
}

// newState maps the memory of a CPU's state: zero pages the system
// gives as they are first touched, so that the link slots cost memory
// only as they are taken (the garbage collector would clear a reused
// allocation all through). It goes with the arena (release).
func (a *arena) newState() (*state, error) {
	mem, err := syscall.Mmap(-1, 0, int(unsafe.Sizeof(state{})), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		return nil, fmt.Errorf("translate: mapping the state: %w", err)
	}
	a.state = mem
	return (*state)(unsafe.Pointer(unsafe.SliceData(mem))), nil
}
