//go:build (darwin || linux) && arm64

package jit

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// enter runs compiled code from entry with the registers it expects
// (see compile.go) and returns its x0 and x1. It runs no instruction
// barrier: code at fresh addresses needs none (see map_unix_arm64.go).
//
//go:noescape
func enter(entry uintptr, frame *Frame, mem unsafe.Pointer, limit uint64, budget int64) (r0, r1 uint64)

// enterSync is enter for code at addresses other code held: it runs an
// instruction barrier first.
//
//go:noescape
func enterSync(entry uintptr, frame *Frame, mem unsafe.Pointer, limit uint64, budget int64) (r0, r1 uint64)

// syncCode makes the code just written at [start, end) visible to
// instruction fetch on every CPU: data cache clean to the point of
// unification, instruction cache invalidate, by lines of dline and
// iline bytes.
//
//go:noescape
func syncCode(start, end, dline, iline uintptr)

// Code is a compiled function in executable memory.
type Code struct {
	mem    []byte
	entry  uintptr
	resume []uintptr
	// recycled: the code's addresses held other code before, which a
	// CPU may have fetched; calls run an instruction barrier first.
	recycled bool
	// minMemory is Program.MinMemory; minCallMem is max(8, minMemory)
	// so Call checks both in one comparison.
	minMemory  uint64
	minCallMem uint64
	// source is Program.source, and checked its code without
	// parameter bases, compiled lazily when this code first returns
	// statusRecheck. Guarded so a Code shared across goroutines via
	// Cache is race-free.
	source    []byte
	checkedMu sync.Mutex
	checked   atomic.Pointer[Code]
	// cleanup discards the code once the Code is unreachable, unless
	// Free did.
	cleanup runtime.Cleanup
}

// Load copies a program into memory that is never writable and
// executable at once: written while read-write, then made read-execute.
// It refuses a program whose machine code verify cannot prove safe.
func Load(p *Program) (*Code, error) {
	if err := Available(); err != nil {
		return nil, err
	}
	if err := verify(p); err != nil {
		return nil, err
	}
	c, err := load(p.Code, p.Resume)
	if err != nil {
		return nil, err
	}
	c.minMemory = p.MinMemory
	c.minCallMem = max(8, p.MinMemory)
	c.source = p.source
	return c, nil
}

func load(words []uint32, resume []int) (*Code, error) {
	page := syscall.Getpagesize()
	size := (len(words)*4 + page - 1) / page * page
	mem, recycled, err := allocCode(size)
	if err != nil {
		return nil, fmt.Errorf("jit: mapping code: %w", err)
	}
	if err := syscall.Mprotect(mem, syscall.PROT_READ|syscall.PROT_WRITE); err != nil {
		discardCode(mem)
		return nil, fmt.Errorf("jit: making code memory writable: %w", err)
	}
	for i, w := range words {
		binary.LittleEndian.PutUint32(mem[4*i:], w)
	}
	// The rest of the last page stays zero: udf #0, which faults. The
	// caches are cleaned and invalidated while the page is not
	// executable yet, so that no CPU fetches it before.
	start := uintptr(unsafe.Pointer(unsafe.SliceData(mem)))
	dline, iline := cacheLines()
	syncCode(start, start+uintptr(size), dline, iline)
	if err := syscall.Mprotect(mem, syscall.PROT_READ|syscall.PROT_EXEC); err != nil {
		discardCode(mem)
		return nil, fmt.Errorf("jit: making code executable: %w", err)
	}
	c := &Code{mem: mem, entry: start, recycled: recycled}
	for _, r := range resume {
		c.resume = append(c.resume, start+uintptr(4*r))
	}
	c.cleanup = runtime.AddCleanup(c, discardCode, mem)
	return c, nil
}

// Free discards the code. It must not be running, and is not called
// again.
func (c *Code) Free() {
	if c.mem == nil {
		return
	}
	c.cleanup.Stop()
	discardCode(c.mem)
	c.mem = nil
	c.entry = 0
	c.resume = nil
	if chk := c.checked.Swap(nil); chk != nil {
		chk.Free()
	}
}

// Call runs the function with the parameters args (x, cpu, irqp, jl)
// on memory mem, whose length is the memory's size. Each time the code
// has spent its budget it returns to Go, which calls yield, when not
// nil, and resumes it: yield may panic to abandon the call.
func (c *Code) Call(fr *Frame, mem []byte, args [NumParams]int64, yield func()) (int64, error) {
	entry := c.entry
	if entry == 0 {
		panicFreed()
	}
	n := uint64(len(mem))
	if n < c.minCallMem {
		return 0, c.errMemory(len(mem))
	}
	fr[0] = uint64(args[0])
	fr[1] = uint64(args[1])
	fr[2] = uint64(args[2])
	fr[3] = uint64(args[3])
	base := unsafe.Pointer(unsafe.SliceData(mem))
	limit := n - 8
	var r0, r1 uint64
	if c.recycled {
		r0, r1 = enterSync(entry, fr, base, limit, budget)
	} else {
		r0, r1 = enter(entry, fr, base, limit, budget)
	}
	if r1 == statusReturned {
		runtime.KeepAlive(c)
		runtime.KeepAlive(mem)
		return int64(r0), nil
	}
	return c.callSlow(fr, mem, base, limit, yield, r0, r1)
}

// Call4 is Call with its four wasm parameters passed as separate
// arguments so register-ABI callers avoid spilling a [NumParams]int64
// array to the stack on every invocation.
func (c *Code) Call4(fr *Frame, mem []byte, x, cpu, irqp, jl int64, yield func()) (int64, error) {
	entry := c.entry
	if entry == 0 {
		panicFreed()
	}
	n := uint64(len(mem))
	if n < c.minCallMem {
		return 0, c.errMemory(len(mem))
	}
	fr[0] = uint64(x)
	fr[1] = uint64(cpu)
	fr[2] = uint64(irqp)
	fr[3] = uint64(jl)
	base := unsafe.Pointer(unsafe.SliceData(mem))
	limit := n - 8
	var r0, r1 uint64
	if c.recycled {
		r0, r1 = enterSync(entry, fr, base, limit, budget)
	} else {
		r0, r1 = enter(entry, fr, base, limit, budget)
	}
	if r1 == statusReturned {
		runtime.KeepAlive(c)
		runtime.KeepAlive(mem)
		return int64(r0), nil
	}
	return c.callSlow(fr, mem, base, limit, yield, r0, r1)
}

//go:noinline
func panicFreed() {
	panic("jit: call of freed code")
}

//go:noinline
func (c *Code) errMemory(n int) error {
	return fmt.Errorf("jit: a memory of %d bytes for code compiled for %d", n, c.minMemory)
}

//go:noinline
func (c *Code) callSlow(fr *Frame, mem []byte, base unsafe.Pointer, limit uint64, yield func(), r0, r1 uint64) (int64, error) {
	run := c
	for {
		var entry uintptr
		switch r1 {
		case statusReturned:
			runtime.KeepAlive(c)
			runtime.KeepAlive(mem)
			return int64(r0), nil
		case statusSuspended:
			if r0 >= uint64(len(run.resume)) {
				panic(fmt.Sprintf("jit: suspended at loop %d of %d", r0, len(run.resume)))
			}
			entry = run.resume[r0]
			if yield != nil {
				yield()
			}
		case statusRecheck:
			// A parameter base out of range: nothing has run yet. Run
			// the function compiled with a test at every access.
			if run != c || c.source == nil {
				panic("jit: recheck from code without parameter bases")
			}
			chk := c.checked.Load()
			if chk == nil {
				c.checkedMu.Lock()
				chk = c.checked.Load()
				if chk == nil {
					f, err := Parse(c.source, uint64(len(mem)))
					if err != nil {
						c.checkedMu.Unlock()
						return 0, err
					}
					p, err := compile(f, 0)
					if err != nil {
						c.checkedMu.Unlock()
						return 0, err
					}
					if err := verify(p); err != nil {
						c.checkedMu.Unlock()
						return 0, err
					}
					loaded, err := load(p.Code, p.Resume)
					if err != nil {
						c.checkedMu.Unlock()
						return 0, err
					}
					loaded.minMemory = p.MinMemory
					loaded.minCallMem = max(8, p.MinMemory)
					c.checked.Store(loaded)
					chk = loaded
				}
				c.checkedMu.Unlock()
			}
			if uint64(len(mem)) < chk.minMemory {
				return 0, fmt.Errorf("jit: a memory of %d bytes for code compiled for %d", len(mem), chk.minMemory)
			}
			run = chk
			entry = run.entry
		default:
			runtime.KeepAlive(c)
			runtime.KeepAlive(mem)
			return 0, Trap(r1)
		}
		if run.recycled {
			r0, r1 = enterSync(entry, fr, base, limit, budget)
		} else {
			r0, r1 = enter(entry, fr, base, limit, budget)
		}
	}
}

// ranChecked says whether a call has run the form of the function
// without parameter bases.
func (c *Code) ranChecked() bool { return c.checked.Load() != nil }

// selfTest runs a function that returns 42.
func selfTest() error {
	words := []uint32{
		movw(encMOVZ, true, 0, 42, 0),
		movr(true, 1, xzr),
		encRET,
	}
	c, err := load(words, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer c.Free()
	var fr Frame
	r0, r1 := enter(c.entry, &fr, unsafe.Pointer(&fr), 0, 1)
	if r0 != 42 || r1 != statusReturned {
		return fmt.Errorf("%w: the test function returned %d, %d", ErrUnavailable, r0, r1)
	}
	return nil
}
