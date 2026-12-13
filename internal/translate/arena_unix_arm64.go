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

// arena is the memory of translated code: the stubs in the first host
// page, then blocks in subsequent pages until it is full; then it starts
// over after the stubs. Pages in [0, execEnd) are read-execute and never
// made writable again until reset; pages in [execEnd, len(mem)) are
// read-write staging pages for newly translated blocks, published to
// read-execute in batches by publish.
type arena struct {
	mem     []byte
	base    uintptr
	page    int
	used    int
	execEnd int
	stubs   [numStubs]uintptr
	entry   uintptr
	// start is where blocks begin, on the host page after the stubs.
	start int
	// fresh: code was published since translated code last ran.
	fresh bool
}

func newArena() (*arena, error) {
	mem, err := syscall.Mmap(-1, 0, arenaSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		return nil, fmt.Errorf("translate: reserving code memory: %w", err)
	}
	page := syscall.Getpagesize()
	a := &arena{mem: mem, base: uintptr(unsafe.Pointer(unsafe.SliceData(mem))), page: page}
	stubs, entry, offs := stubCode()
	for i, w := range stubs {
		binary.LittleEndian.PutUint32(a.mem[4*i:], w)
	}
	syncCode(a.base, a.base+uintptr(4*len(stubs)))
	stubEnd := (4*len(stubs) + page - 1) &^ (page - 1)
	if err := syscall.Mprotect(a.mem[:stubEnd], syscall.PROT_READ|syscall.PROT_EXEC); err != nil {
		syscall.Munmap(mem) //nolint:errcheck // the error above is the one to report
		return nil, fmt.Errorf("translate: making code executable: %w", err)
	}
	a.entry = a.base + uintptr(4*entry)
	for i, o := range offs {
		a.stubs[i] = a.base + uintptr(4*o)
	}
	a.start = stubEnd
	a.used = a.start
	a.execEnd = a.start
	a.fresh = true
	return a, nil
}

func align(n int) int { return (n + 15) &^ 15 }

// fits reports whether a translation of n words fits the arena.
func (a *arena) fits(n int) bool { return a.used+4*n <= len(a.mem) }

// isExecutable reports whether a block at addr is in a published RX page.
func (a *arena) isExecutable(addr uintptr) bool { return int(addr-a.base) < a.execEnd }

// stagedBytes reports how many bytes of translated code are staged in RW pages.
func (a *arena) stagedBytes() int { return a.used - a.execEnd }

// place writes a translation into the arena's writable staging pages and
// returns its address; false when the arena is full. Callers must call
// publish before executing the placed block.
func (a *arena) place(t translation) (uintptr, bool, error) {
	n := 4 * len(t.words)
	if a.used+n > len(a.mem) {
		return 0, false, nil
	}
	off := a.used
	addr := a.base + uintptr(off)
	for i, w := range t.words {
		binary.LittleEndian.PutUint32(a.mem[off+4*i:], w)
	}
	for _, r := range t.refs {
		rel := (int64(a.stubs[r.stub]) - int64(addr) - 4*int64(r.at)) / 4
		binary.LittleEndian.PutUint32(a.mem[off+4*r.at:], 0x14000000|uint32(rel)&0x3ffffff)
	}
	a.used = align(off + n)
	return addr, true, nil
}

// publish flips all staged writable pages [execEnd, pageAlign(used)) to
// read-execute and flushes the instruction cache over the written bytes.
// Subsequent placements begin on the next fresh page so executable pages
// are never flipped back to writable until reset.
func (a *arena) publish() error {
	if a.used == a.execEnd {
		return nil
	}
	endPage := (a.used + a.page - 1) &^ (a.page - 1)
	syncCode(a.base+uintptr(a.execEnd), a.base+uintptr(a.used))
	if err := syscall.Mprotect(a.mem[a.execEnd:endPage], syscall.PROT_READ|syscall.PROT_EXEC); err != nil {
		return fmt.Errorf("translate: making code executable: %w", err)
	}
	a.execEnd = endPage
	a.used = endPage
	a.fresh = true
	return nil
}

// reset forgets every block: the next one goes after the stubs.
func (a *arena) reset() {
	if a.execEnd > a.start {
		// Return executable block pages to RW for reuse.
		syscall.Mprotect(a.mem[a.start:a.execEnd], syscall.PROT_READ|syscall.PROT_WRITE) //nolint:errcheck // arena is being recycled
	}
	a.used = a.start
	a.execEnd = a.start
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
	return err
}
