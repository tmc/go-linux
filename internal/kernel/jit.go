package kernel

import (
	"time"

	"github.com/goccy/go-linux/internal/jit"
	"github.com/goccy/linuxwasm2go"
	"github.com/goccy/linuxwasm2go/base"
)

// The guest CPU's JIT (kwemu) translates hot guest code into small wasm
// modules and asks its host to compile and install them in its function
// table (unkernel's .agents/kwemu.md, "Host contract"). With Config.JIT
// this host compiles them to native code (package jit); without it, or
// where native code cannot run, it offers no JIT and the guest CPU stays
// on its interpreter.

// kw_host_jit_caps bits.
const (
	// jitCapAvailable: the host compiles. The other bits stay clear: a
	// 64-bit memory, not eager, not shared, no function table (kwemu
	// then hands the ops it would call the interpreter for back
	// instead), no SIMD.
	jitCapAvailable = 1
)

// jitSlots is the size of kwemu's slot pool: the last entries of the
// function table kwemu was linked with, just before the guest CPU's slots
// the bundle's builder appended, stubs of the compiled functions' type.
const jitSlots = 1024

// jitSlotsEnd is the index after kwemu's last slot: the size of the
// table before the bundle's builder appended the guest CPU's slots.
const jitSlotsEnd = linuxwasm2go.KWSlotsStart

// jitFunc is the type of a compiled function in the kernel's table.
type jitFunc = func(*base.Module, int64, int64, int64, int64) int64

// BlockHook receives the 64-bit identifier of each JIT-compiled guest
// block before it executes. Implementations should use pointer receivers
// so configurations containing a BlockHook remain comparable.
type BlockHook interface {
	Block(id uint64)
}

// JITStats counts what the JIT host did.
type JITStats struct {
	// Enabled: Config.JIT is set and native code runs here.
	Enabled bool
	// Compiled modules, and those of them installed now.
	Compiled, Live int
	// Freed modules: replaced, evicted or dropped by kwemu.
	Freed int
	// Refused modules (kwemu interprets those blocks), and refused
	// calls.
	Refused int
	// WasmBytes and CodeBytes are the sizes of the compiled modules and
	// of their machine code.
	WasmBytes, CodeBytes int
	// CacheHits and CacheMisses count lookups against Config.JITCache.
	CacheHits, CacheMisses int
	// CompileTime is the time spent compiling and loading.
	CompileTime time.Duration
}

// jitHost is the host side of kwemu's JIT for one kernel.
type jitHost struct {
	k *Kernel
	// frame is the memory compiled code runs with. The kernel has one
	// CPU and compiled code calls nothing, so at most one call runs at
	// a time and they share it.
	frame *jit.Frame
	// yieldFn caches the h.yield method value once so compiled-code
	// calls do not construct it per invocation.
	yieldFn func()
	// slots holds the slots that have a compiled function, with what
	// the slot held before the first compile into it.
	slots map[int32]*jitSlot
	stats JITStats
}

type jitSlot struct {
	stub   any
	code   *jit.Code
	cached *jit.CachedCode
}

func (s *jitSlot) release() {
	if s.cached != nil {
		s.cached.Release()
		s.cached = nil
		s.code = nil
		return
	}
	if s.code != nil {
		s.code.Free()
		s.code = nil
	}
}

func newJITHost(k *Kernel) *jitHost {
	h := &jitHost{k: k, slots: map[int32]*jitSlot{}}
	h.stats.Enabled = k.cfg.JIT && jit.Available() == nil
	if h.stats.Enabled {
		h.frame = new(jit.Frame)
		h.yieldFn = h.yield
	}
	return h
}

func (h *jitHost) caps() int32 {
	if !h.stats.Enabled {
		return 0
	}
	return jitCapAvailable
}

// memory is the kernel's memory, as long as its current size.
func memory(m *base.Module) []byte {
	mem := m.Memory
	if n := m.MemSize.Load(); uint64(len(mem)) > n {
		mem = mem[:n]
	}
	return mem
}

// compile compiles the module at [ptr, ptr+n) of the kernel's memory
// into slot. The bytes are the guest's and may be anything: whatever
// fails refuses the module (-1), and kwemu interprets that block.
func (h *jitHost) compile(m *base.Module, ptr, n int64, slot int32) int32 {
	if !h.stats.Enabled {
		h.stats.Refused++
		return -1
	}
	start := time.Now()
	mem := memory(m)
	if ptr < 0 || n <= 0 || n > jit.MaxModuleBytes || uint64(ptr) > uint64(len(mem)) || uint64(n) > uint64(len(mem))-uint64(ptr) {
		h.stats.Refused++
		return -1
	}
	if !h.slotUsable(m, slot) {
		h.stats.Refused++
		return -1
	}
	// A copy: what is compiled is what was validated.
	module := append([]byte(nil), mem[ptr:ptr+n]...)
	var (
		code      *jit.Code
		cached    *jit.CachedCode
		codeBytes int
		blockID   uint64
	)
	if cache := h.k.cfg.JITCache; cache != nil {
		var (
			hit bool
			err error
		)
		cached, hit, err = cache.GetOrCompile(module, uint64(len(mem)))
		if err != nil {
			h.stats.Refused++
			return -1
		}
		code = cached.Code()
		codeBytes = cached.CodeBytes()
		blockID = cached.BlockID()
		if hit {
			h.stats.CacheHits++
		} else {
			h.stats.CacheMisses++
		}
	} else {
		f, err := jit.Parse(module, uint64(len(mem)))
		if err != nil {
			h.stats.Refused++
			return -1
		}
		p, err := jit.Compile(f, uint64(len(mem)))
		if err != nil {
			h.stats.Refused++
			return -1
		}
		code, err = jit.Load(p)
		if err != nil {
			h.stats.Refused++
			return -1
		}
		codeBytes = 4 * len(p.Code)
	}
	s := h.slots[slot]
	if s == nil {
		s = &jitSlot{stub: m.T0[slot]}
		h.slots[slot] = s
	} else {
		// kw_cpu_init forgets slots without freeing them: a compile
		// into an installed slot replaces its code.
		s.release()
		h.stats.Freed++
	}
	s.code = code
	s.cached = cached
	frame := h.frame
	yield := h.yieldFn
	if blocks := h.k.cfg.Blocks; blocks != nil {
		if cached == nil {
			blockID = jit.BlockID(module)
		}
		m.T0[slot] = jitFunc(func(m *base.Module, x, cpu, irqp, jl int64) int64 {
			blocks.Block(blockID)
			r, err := code.Call4(frame, memory(m), x, cpu, irqp, jl, yield)
			if err != nil {
				panic(err)
			}
			return r
		})
	} else {
		m.T0[slot] = jitFunc(func(m *base.Module, x, cpu, irqp, jl int64) int64 {
			r, err := code.Call4(frame, memory(m), x, cpu, irqp, jl, yield)
			if err != nil {
				panic(err)
			}
			return r
		})
	}
	h.stats.Compiled++
	h.stats.Live = len(h.slots)
	h.stats.WasmBytes += len(module)
	h.stats.CodeBytes += codeBytes
	h.stats.CompileTime += time.Since(start)
	return 0
}

// slotUsable says whether slot is one of kwemu's: among the jitSlots
// entries before jitSlotsEnd, holding a stub of the compiled functions'
// type or code of ours.
func (h *jitHost) slotUsable(m *base.Module, slot int32) bool {
	if slot <= 0 || int(slot) >= min(len(m.T0), jitSlotsEnd) || int(slot) < jitSlotsEnd-jitSlots {
		return false
	}
	if _, ok := h.slots[slot]; ok {
		return true
	}
	_, ok := m.T0[slot].(jitFunc)
	return ok
}

// free puts back the stub of a slot that has a compiled function.
// kwemu frees only between calls of compiled code, which calls nothing,
// so the code is not running.
func (h *jitHost) free(m *base.Module, slot int32) {
	s, ok := h.slots[slot]
	if !ok {
		h.stats.Refused++
		return
	}
	m.T0[slot] = s.stub
	s.release()
	delete(h.slots, slot)
	h.stats.Freed++
	h.stats.Live = len(h.slots)
}

// yield runs each time compiled code has spent its budget, between two
// stretches of it: a kernel that has ended (Close) unwinds the stack
// here, even if its code never leaves a loop.
func (h *jitHost) yield() {
	if h.k.exited() {
		panic(stackDropped{})
	}
}

// release restores any JIT-compiled function table slots back to
// their original stubs (if m != nil) and frees every compiled
// function; the kernel no longer runs.
func (h *jitHost) release(m *base.Module) {
	for slot, s := range h.slots {
		if m != nil && int(slot) >= 0 && int(slot) < len(m.T0) {
			m.T0[slot] = s.stub
		}
		s.release()
		delete(h.slots, slot)
	}
}

// JITStats reports what the JIT host has done. Call it after Close, or
// from the kernel's own goroutines.
func (k *Kernel) JITStats() JITStats {
	return k.jit.stats
}
