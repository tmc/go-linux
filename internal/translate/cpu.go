// Package translate runs the guest's aarch64 code on an arm64 host by
// translating it into host code, in place of kwemu's interpreter, under
// kwemu's contract (unkernel's include/kw_emu.h): CPU.Run is kw_run, and
// the flush hooks follow kw_set_pgd, kw_flush_tlb_all and
// kw_flush_tlb_range. What it does not translate, kwemu runs, one
// instruction at a time.
package translate

import (
	"encoding/binary"
	"fmt"
	"hash/maphash"
	mathbits "math/bits"
	"sort"
	"unsafe"
)

// struct kw_cpu (the public fields) and struct kw_regs.
const (
	cpuPhysBase = 0
	cpuPGD      = 8
	cpuIRQ      = 16
	cpuBudget   = 24
	cpuICount   = 32
	cpuEvKind   = 40
	cpuEvAccess = 44
	cpuEvAddr   = 48
	cpuEvInsn   = 56

	regsSP    = 248
	regsPC    = 256
	regsNZCV  = 264
	regsTPIDR = 280
	regsV     = 288
	regsFPCR  = 268
	regsFPSR  = 272
)

// Event kinds (enum kw_event_kind).
const (
	evBudget    = 0
	evSyscall   = 1
	evFault     = 2
	evInterrupt = 6
)

// maxRun is the most instructions translated code runs before it
// returns to Go, so that the goroutine reaches Go code (preemption,
// yield) regularly.
const maxRun = 1 << 16

// CPU is the guest CPU of one kernel. It is not safe for concurrent
// use: the kernel has one CPU and calls it from one task at a time.
type CPU struct {
	st    *state
	arena *arena
	// filled: the TLB sets setTLB wrote since the TLB was last emptied
	// (up to maxFilled, past which FlushAll clears every set), so that
	// FlushAll, which a guest does at every switch of address space,
	// costs what was filled rather than the table's size.
	filled []uint16

	// mem is the kernel's memory as of the current Run.
	mem  []byte
	base uintptr

	blocks []block
	// freeBlocks: dropped records without code, whose slots may serve
	// again: no exit names them (blockAt finds only records with code,
	// which stay until the arena is reset).
	freeBlocks []uint32
	nlinks     int // link slots taken (state.links)
	// far says which slots are of links to another page than their
	// block's (a bit a slot); farLinked are those linked now, as far as Go
	// has taken the unlinked stub's notes (state.linked; drainLinked):
	// unlinkPages undoes them.
	far       [maxLinks / 64]uint64
	farLinked []uint32
	// metered: the metered translation of a block (meteredOf), by the
	// block's record; it goes when the block does (forget).
	metered map[uint32]uint32
	byPC    pcTable  // the block of each pc
	sites   []uint32 // the blocks' accesses: word index << 8 | instruction index
	// pages: the pages that hold translated code, by linear address.
	pages map[uint64]*codePage
	// vpages: the blocks of each virtual page number (those in byPC).
	vpages map[uint64][]uint32
	// byAddr: offset << 32 | block of each block placed in the arena
	// since its last reset, in the order of their offsets (a block
	// dropped since stays here, with its record: a link a kernel's missed
	// flush left may still reach its code).
	byAddr []uint64
	// fetch remembers exec walks that found their page, between flushes
	// (flushes counts them).
	fetch   [fetchEntries]fetchWalk
	entries [1 << entryBits]uint16 // runs on kwemu of code without a translation
	flushes uint64
	// gen counts flushes: a block of an older generation is checked
	// again (its page's content) before it runs. It starts at 1:
	// FlushRange marks the blocks it touches with 0.
	gen uint64

	pc, nzcv uint64

	stats Stats
}

// Stats counts what the CPU did.
type Stats struct {
	Translated  int // blocks translated
	GuestInsns  int // guest instructions in them
	CodeBytes   int // host code they took
	Refused     int // translations verify refused (a fault of the translator)
	Native      int // instructions retired by translated code
	Kwemu       int // instructions kwemu ran
	Misses      int // TLB misses
	Revalidated int // blocks checked again after a flush
	Dropped     int // pages whose translations a store dropped
	Resets      int // arena resets
	FlushAlls   int // FlushAll calls
	FlushRanges int // FlushRange calls
	Lookups     int // returns to Go to find a block
	JumpMisses  int // of them, to a valid block the jump cache lacked
}

// codePage is a page that holds translated code: the pcs of the blocks
// translated from it, and a hash of its content as they were translated,
// against which the page is checked (once per flush generation) before
// its blocks run again after a flush. The hash is keyed with a seed of
// this process the guest cannot know; a guest that still made two
// contents collide would only run its old code, which verify proved as
// safe as any.
type codePage struct {
	ids     []uint32 // the blocks
	hash    uint64
	checked uint64 // the flush (CPU.flushes) it was last found the same after
}

// threshold is how many times a block runs on kwemu before it is
// translated (counted per pc, in entries: pcs that share an entry count
// together). Code that runs once or a few times (much of a program's
// start) costs less to run on kwemu than to translate, verify and keep;
// 4 kept a third fewer translations than translating at once and was
// at least as fast on every workload measured (saved run
// 2026-12-12-threshold); 8 and more slowed starting Python.
const threshold = 4

const entryBits = 13

// pageSeed keys the hashes of code pages.
var pageSeed = maphash.MakeSeed()

const fetchEntries = 1024

type fetchWalk struct {
	vpn, lin, flushes uint64
}

// block is the record of the translation of the code at pc. Records
// hold no pointer and live in one slice (CPU.blocks), so that many of
// them cost little memory and nothing to the garbage collector.
type block struct {
	pc     uint64
	gen    uint64 // the flush generation it was checked in; dead: dropped
	addr   uint32 // byte offset of its code in the arena
	page   uint32 // linear page number of the code it translates
	sites  uint32 // its accesses: CPU.sites[sites : sites+nsites]
	n      uint8  // guest instructions; 0: kwemu runs the first
	nsites uint8
	// metered: the metered translation (translateMetered) of the block
	// CPU.metered names it for, which runs only right after that block
	// was looked up and goes with it.
	metered bool
}

// New returns a CPU, or an error where translated code cannot run.
func New() (*CPU, error) {
	a, err := newArena()
	if err != nil {
		return nil, err
	}
	st, err := a.newState()
	if err != nil {
		a.release() //nolint:errcheck // the error above is the one to report
		return nil, err
	}
	c := &CPU{st: st, arena: a, pages: map[uint64]*codePage{}, vpages: map[uint64][]uint32{}, metered: map[uint32]uint32{}, flushes: 1, gen: 1}
	c.st.clearTLB()
	c.st.clearPageCaches()
	c.st.clearJump()
	return c, nil
}

// Close gives back the memory of the translated code and of the state.
// The CPU must not run again; its counters stay.
func (c *CPU) Close() error {
	err := c.arena.release() // and the state's memory
	c.st = nil
	return err
}

// Reset clears per-run TLB, page caches, far links, jump cache epoch,
// exclusive monitor, FP state flag, entry counters, cached walks, and
// stats while keeping translated blocks in the code arena so a
// subsequent CoW Reset revalidates unchanged 4 KiB code pages without
// remapping or recompiling.
func (c *CPU) Reset() {
	c.FlushAll()
	c.st.misc[miscFPState] = 0
	c.st.misc[miscResvSize] = 0
	c.mem = nil
	c.base = 0
	clear(c.entries[:])
	c.pc = 0
	c.nzcv = 0
	c.stats = Stats{}
}

// Stats returns the counters.
func (c *CPU) Stats() Stats { return c.stats }

// maxFilled is how many filled sets FlushAll clears one by one.
const maxFilled = tlbSets / 8

// FlushAll follows kw_set_pgd and kw_flush_tlb_all.
func (c *CPU) FlushAll() {
	c.stats.FlushAlls++
	if len(c.filled) > maxFilled {
		c.st.clearTLB()
	} else {
		for _, i := range c.filled {
			c.st.clearSet(i)
		}
	}
	c.filled = c.filled[:0]
	c.st.clearPageCaches()
	c.unlinkFar()
	c.st.newEpoch()
	c.gen++
	c.flushes++
	c.st.misc[miscResvAddr] = closedMonitor // kw_set_pgd closes it
}

// FlushRange follows kw_flush_tlb_range(start, end).
func (c *CPU) FlushRange(start, end uint64) {
	c.stats.FlushRanges++
	if end <= start {
		return
	}
	first, last := start>>12, (end-1)>>12
	if last-first >= tlbSets {
		c.FlushAll()
		return
	}
	c.st.clearPageCaches()
	for vpn := first; ; vpn++ {
		i := tlbIndex(vpn)
		for w := range c.st.tlb[i] {
			e := &c.st.tlb[i][w]
			if e[0] == vpn {
				e[0], e[1] = invalidTag, 0
			}
			if e[2] == vpn {
				e[2], e[3] = invalidTag, 0
			}
		}
		if vpn == last {
			break
		}
	}
	// The blocks of those pages are checked again before they run, their
	// code pages hashed again (lookup: gen 0): a page unmapped here may
	// be freed, filled again by the kernel and mapped again without a
	// flush. The links to them from other pages are undone: a link goes
	// only to a block of vpages (a block leaves vpages through forget,
	// after its page's links are undone), so none goes to a page without
	// one.
	code := false
	for vpn := first; ; vpn++ {
		code = code || len(c.vpages[vpn]) != 0
		for _, id := range c.vpages[vpn] {
			c.blocks[id].gen = 0
			c.uncache(c.blocks[id].pc)
		}
		if vpn == last {
			break
		}
	}
	if code {
		c.unlinkPages(first, last)
	}
	c.flushes++
}

func (c *CPU) le64(a uint64) uint64 { return binary.LittleEndian.Uint64(c.mem[a:]) }
func (c *CPU) le32(a uint64) uint32 { return binary.LittleEndian.Uint32(c.mem[a:]) }
func (c *CPU) put64(a, v uint64)    { binary.LittleEndian.PutUint64(c.mem[a:], v) }
func (c *CPU) put32(a uint64, v uint32) {
	binary.LittleEndian.PutUint32(c.mem[a:], v)
}

// Run is kw_run(cpu, regs) on the kernel's memory mem: it runs guest
// code from regs until an event and returns its kind. kwemu runs kw_run
// of kwemu on the same cpu and regs (the instructions this package
// leaves to it); yield is called between stretches of translated code.
func (c *CPU) Run(mem []byte, cpu, regs uint64, kwemu func() uint32, yield func()) uint32 {
	if len(mem) == 0 {
		panic("translate: no memory")
	}
	if b := uintptr(unsafe.Pointer(unsafe.SliceData(mem))); b != c.base || len(mem) != len(c.mem) {
		// TLB entries hold host addresses.
		c.base = b
		c.FlushAll()
	}
	c.mem = mem
	left := c.le64(cpu + cpuBudget)
	if left == 0 {
		return c.event(cpu, evBudget, left)
	}
	irq, pending := c.irqWord(cpu)
	if pending {
		return c.event(cpu, evInterrupt, left)
	}
	c.st.misc[miscIRQ] = uint64(irq)
	if regs+regsV+512 > uint64(len(mem)) || regs&15 != 0 {
		panic(fmt.Sprintf("translate: struct kw_regs at %#x is outside the memory", regs))
	}
	c.st.misc[miscVRegs] = uint64(c.base) + regs + regsV
	c.loadRegs(regs)
	// The kernel closes the exclusive monitor before it returns to the
	// guest (kw_clear_reservation), which the host cannot follow: no slot
	// of the kernel's function table calls it. Every entry closes it
	// instead, which the architecture allows (a store-exclusive may fail
	// for no reason) and LL/SC loops take as a retry. kwemu keeps its
	// monitor over one return: after a stop for an instruction sample of
	// its profiler (kw_prof), which the host does not turn on.
	c.st.misc[miscResvAddr] = closedMonitor
	var lastMiss uint64 // the access whose TLB miss the last exit filled
	for {
		if left == 0 {
			c.storeRegs(regs)
			return c.event(cpu, evBudget, left)
		}
		b := c.lookup(cpu, c.pc)
		if b == nil || b.n == 0 {
			ev, ok := c.cold(cpu, regs, &left, kwemu)
			if !ok {
				return ev
			}
			continue
		}
		lim := min(left, maxRun)
		if uint64(b.n) > lim {
			// The end of the budget falls in the block: its metered
			// translation stops there.
			if m := c.meteredOf(b); m != nil {
				b = m
			}
		}
		rest := c.arena.run(c.code(b), c.st, int64(lim))
		reason := c.st.misc[miscReason]
		pc := c.st.misc[miscPC]
		at := pc // for exitMiss, the access's host address
		switch reason {
		case exitBudget, exitLoopIRQ, exitMiss, exitStep:
			// pc is a host address in a block: the block charged its
			// instructions on entry, and gives back those it did not
			// retire.
			hb := c.blockAt(uintptr(pc))
			n := int(hb.n)
			k := 0
			switch reason {
			case exitBudget: // before the block's first instruction
				if hb.metered {
					k = c.siteAt(hb, uintptr(pc)-c.code(hb)) // the meter of instruction k
				}
			case exitLoopIRQ:
				k = n
			case exitMiss, exitStep:
				k = c.siteAt(hb, uintptr(pc)-c.code(hb))
			}
			if hb.metered {
				// Charged an instruction at a time: all but the one it
				// left at, if it left at one.
				if reason != exitLoopIRQ {
					rest++
				}
			} else {
				rest += int64(n - k)
			}
			pc = hb.pc + 4*uint64(k)
			if reason == exitLoopIRQ {
				pc = hb.pc
			}
		}
		ran := lim - uint64(rest)
		left -= ran
		c.stats.Native += int(ran)
		c.put64(cpu+cpuICount, c.le64(cpu+cpuICount)+ran)
		c.pc = pc
		c.nzcv = c.st.misc[miscNZCV]
		switch reason {
		case exitLookup:
			c.stats.Lookups++
		case exitBudget:
			if left == 0 {
				continue
			}
			if lim == left+ran {
				// The whole budget was given and the block at pc is longer
				// than what is left: its metered translation runs that
				// (the next round), or else kwemu, as it runs cold code (a
				// stretch at a time, each store's target checked).
				if b := c.lookup(cpu, c.pc); b == nil || b.n == 0 || c.meteredOf(b) == nil {
					if ev, ok := c.cold(cpu, regs, &left, kwemu); !ok {
						return ev
					}
				}
				continue
			}
			// Only maxRun was given: a breath of Go, then on.
			yield()
		case exitIRQ, exitLoopIRQ:
			c.storeRegs(regs)
			return c.event(cpu, evInterrupt, left)
		case exitSyscall:
			c.storeRegs(regs)
			return c.event(cpu, evSyscall, left)
		case exitMiss:
			c.stats.Misses++
			// fill reads the instruction from memory. The same access
			// missing again with nothing retired since it filled its entry
			// means the code changed under its translation (a write of
			// the kernel's, with no IC IVAU yet): kwemu runs what is there.
			again := ran == 0 && at == lastMiss
			lastMiss = 0
			if again || !c.fill(cpu) {
				ev, ok := c.step(cpu, regs, &left, kwemu)
				if !ok {
					return ev
				}
			} else {
				lastMiss = at
			}
		case exitStep:
			ev, ok := c.step(cpu, regs, &left, kwemu)
			if !ok {
				return ev
			}
		default:
			panic(fmt.Sprintf("translate: exit reason %d", c.st.misc[miscReason]))
		}
	}
}

// irqWord is the host address of *cpu->irq_pending (or of a zero word
// when there is none), and whether it is set.
func (c *CPU) irqWord(cpu uint64) (uintptr, bool) {
	p := c.le64(cpu + cpuIRQ)
	if p == 0 || p+4 > uint64(len(c.mem)) || p&3 != 0 {
		return uintptr(unsafe.Pointer(&c.st.misc[miscZero])), false
	}
	return c.base + uintptr(p), c.le32(p) != 0
}

func (c *CPU) event(cpu uint64, kind uint32, left uint64) uint32 {
	c.put64(cpu+cpuBudget, left)
	c.put32(cpu+cpuEvKind, kind)
	c.put32(cpu+cpuEvAccess, 0)
	c.put64(cpu+cpuEvAddr, 0)
	c.put64(cpu+cpuEvInsn, 0)
	return kind
}

// bytesOf is the memory of a register array, which on a little-endian
// host has the layout of struct kw_regs's.
func bytesOf[T any](p *T) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(p)), unsafe.Sizeof(*p))
}

func (c *CPU) loadRegs(regs uint64) {
	copy(bytesOf(&c.st.regs), c.mem[regs:]) // x0-x30, sp
	c.pc = c.le64(regs + regsPC)
	c.nzcv = uint64(c.le32(regs + regsNZCV))
	c.st.misc[miscNZCV] = c.nzcv
	c.st.misc[miscTPIDR] = c.le64(regs + regsTPIDR)
}

func (c *CPU) storeRegs(regs uint64) {
	copy(c.mem[regs:], bytesOf(&c.st.regs))
	c.put64(regs+regsPC, c.pc)
	c.put32(regs+regsNZCV, uint32(c.nzcv)&0xf0000000)
	c.put64(regs+regsTPIDR, c.st.misc[miscTPIDR])
}

// cold runs the code at pc, which has no translation, on kwemu: up to
// its first branch or SVC (at most maxBlock instructions), in stretches
// that end before each store (which may change translated code: the
// store's target is known only once the instructions before it ran).
// ok is false when that ended the run with an event (returned).
func (c *CPU) cold(cpu, regs uint64, left *uint64, kwemu func() uint32) (uint32, bool) {
	lin, ok := c.fetchPage(cpu, c.pc)
	if !ok || c.pc&3 != 0 {
		return c.kwemuRun(cpu, regs, left, kwemu, 1) // kwemu raises the event
	}
	// The block: up to its first branch or SVC, at most maxBlock
	// instructions and to the end of the page; the stretches end before
	// each instruction that may store.
	code := c.mem[lin+c.pc&0xfff : lin+pageSize]
	n := min(len(code)/4, maxBlock)
	k := 0
	for k < n {
		if w := binary.LittleEndian.Uint32(code[4*k:]); exclusiveWord(w) {
			// Run here against the translator's monitor, never kwemu's.
			if *left == 0 {
				return 0, true
			}
			if ev, ok := c.exclusiveGo(cpu, regs, left, decode(w), kwemu); !ok {
				return ev, false
			}
			k++
			continue
		}
		j := k
		for {
			w := binary.LittleEndian.Uint32(code[4*j:])
			j++
			if j == n || branchOrSVC(w) {
				n = j
				break
			}
			if w := binary.LittleEndian.Uint32(code[4*j:]); c.mayStore(w) || exclusiveWord(w) {
				break
			}
		}
		if ev, ok := c.kwemuRun(cpu, regs, left, kwemu, j-k); !ok {
			return ev, false
		}
		k = j
	}
	return 0, true
}

// closedMonitor is miscResvAddr of a closed exclusive monitor.
const closedMonitor = ^uint64(0)

// exclusiveWord says whether w is an instruction that works on the
// translator's exclusive monitor (isExclusive), with a cheap test first.
func exclusiveWord(w uint32) bool {
	return (w&0x3f000000 == 0x08000000 || w&0xfffff0ff == 0xd503305f) && isExclusive(w)
}

// step runs the instruction at pc outside translated code: an exclusive
// one in Go (exclusiveGo), any other on kwemu.
func (c *CPU) step(cpu, regs uint64, left *uint64, kwemu func() uint32) (uint32, bool) {
	if lin, ok := c.fetchPage(cpu, c.pc); ok && c.pc&3 == 0 {
		if w := c.le32(lin + c.pc&0xfff); exclusiveWord(w) {
			if *left == 0 {
				return 0, true
			}
			return c.exclusiveGo(cpu, regs, left, decode(w), kwemu)
		}
	}
	return c.kwemuRun(cpu, regs, left, kwemu, 1)
}

// exclusiveGo runs an exclusive instruction (opExclusive, opCLREX) as
// translated code does, against the translator's monitor. kwemu's own
// monitor must stay out of it, or a store kwemu ran after a load
// translated code ran would fail every time: kwemu runs one only when its
// address is not aligned, which it refuses (KW_EV_MISALIGNED) before it
// opens or reads its monitor. The faults are raised here, as kwemu would
// (its page walk needs the same bits as pageOf); where kwemu would trap
// on memory it has not, it runs the instruction, the translator's
// monitor closed.
func (c *CPU) exclusiveGo(cpu, regs uint64, left *uint64, i insn, kwemu func() uint32) (uint32, bool) {
	x := func(g uint32) uint64 {
		if g == 31 {
			return 0
		}
		return c.st.regs[g]
	}
	set := func(g uint32, v uint64) {
		if g != 31 {
			c.st.regs[g] = v
		}
	}
	if i.op == opCLREX {
		c.st.misc[miscResvAddr] = closedMonitor
	} else {
		va := c.st.regs[i.rn] // 31: sp
		bytes := uint64(1) << i.size
		if i.pair {
			bytes *= 2
		}
		if va&(bytes-1) != 0 {
			return c.kwemuRun(cpu, regs, left, kwemu, 1) // KW_EV_MISALIGNED
		}
		acc := accRead
		if !i.load {
			acc = accWrite
		}
		lin, r := c.pageOf(cpu, va, acc)
		if r == walkKwemu {
			c.st.misc[miscResvAddr] = closedMonitor
			return c.kwemuRun(cpu, regs, left, kwemu, 1)
		}
		ok := r == walkOK
		if i.load {
			if !ok {
				return c.fault(cpu, regs, *left, va, acc)
			}
			var b [16]byte
			copy(b[:bytes], c.mem[lin+va&0xfff:])
			v1, v2 := binary.LittleEndian.Uint64(b[:]), binary.LittleEndian.Uint64(b[8:])
			if i.pair && i.size == 2 { // a W pair: one word
				v1, v2 = v1&0xffffffff, v1>>32
			}
			set(i.rt, v1)
			if i.pair {
				set(i.rt2, v2) // Rt = Rt2 (CONSTRAINED UNPREDICTABLE): Rt2 wins, as in kwemu
			}
			c.st.misc[miscResvAddr], c.st.misc[miscResvSize] = va, bytes
		} else {
			status := uint64(1)
			if c.st.misc[miscResvAddr] == va && c.st.misc[miscResvSize] == bytes {
				if !ok {
					return c.fault(cpu, regs, *left, va, acc)
				}
				if c.pages[lin] != nil {
					c.dropPage(lin) // a store into translated code
				}
				var b [16]byte
				v1, v2 := x(i.rt), x(i.rt2)
				if i.pair && i.size == 2 {
					v1 = v1&0xffffffff | v2<<32
				}
				binary.LittleEndian.PutUint64(b[:], v1)
				binary.LittleEndian.PutUint64(b[8:], v2)
				copy(c.mem[lin+va&0xfff:], b[:bytes])
				status = 0
			}
			c.st.misc[miscResvAddr] = closedMonitor
			set(i.rm, status)
		}
	}
	c.pc += 4
	*left--
	c.put64(cpu+cpuICount, c.le64(cpu+cpuICount)+1)
	return 0, true
}

// fault raises KW_EV_FAULT of an access at va, at the instruction at pc.
func (c *CPU) fault(cpu, regs, left, va uint64, acc int) (uint32, bool) {
	c.storeRegs(regs)
	ev := c.event(cpu, evFault, left)
	c.put32(cpu+cpuEvAccess, uint32(acc))
	c.put64(cpu+cpuEvAddr, va)
	return ev, false
}

// branchOrSVC says whether w is a branch or SVC: an instruction that
// ends a block. Others that branch (kwemu runs them) only make a block
// longer, which is harmless here.
func branchOrSVC(w uint32) bool {
	switch {
	case w&0x7c000000 == 0x14000000, // B, BL
		w&0x7e000000 == 0x34000000, // CBZ, CBNZ
		w&0x7e000000 == 0x36000000, // TBZ, TBNZ
		w&0xff000000 == 0x54000000, // B.cond, BC.cond
		w&0xfe000000 == 0xd6000000, // branch (register)
		w&0xff000000 == 0xd4000000: // exception generation
		return true
	}
	return false
}

// mayStore says whether w writes memory (storeRange's instructions), or
// says code changed (IC IVAU): what invalidateStoreTarget looks at.
func (c *CPU) mayStore(w uint32) bool {
	if isICIVAU(w) {
		return true
	}
	if w&0x0a000000 != 0x08000000 && w&0xffffffe0 != 0xd50b7420 { // loads and stores; DC ZVA
		return false
	}
	_, _, ok := c.storeRange(w)
	return ok
}

// kwemuRun has kwemu run n instructions from pc (fewer if the budget
// ends first). Only the first may be a store. ok is false when that
// ended the run with an event (returned).
func (c *CPU) kwemuRun(cpu, regs uint64, left *uint64, kwemu func() uint32, n int) (uint32, bool) {
	n = int(min(uint64(n), *left))
	if n == 0 {
		return 0, true // Run returns the budget's end
	}
	c.storeRegs(regs)
	c.invalidateStoreTarget(cpu)
	c.put64(cpu+cpuBudget, uint64(n))
	ev := kwemu()
	retired := uint64(n) - c.le64(cpu+cpuBudget)
	*left -= retired
	c.stats.Kwemu += int(retired)
	if ev != evBudget || retired != uint64(n) {
		c.put64(cpu+cpuBudget, *left)
		return ev, false
	}
	c.loadRegs(regs)
	// kwemu reads and writes memory through its own TLB; a store it made
	// into translated code is caught by invalidateStoreTarget.
	return 0, true
}

// ---- page tables -------------------------------------------------------

// Sv48-format PTE bits (include/kw_emu.h).
const (
	pteV = 1 << 0
	pteR = 1 << 1
	pteW = 1 << 2
	pteX = 1 << 3
	pteU = 1 << 4
	pteA = 1 << 6
	pteD = 1 << 7
)

const (
	accRead = iota
	accWrite
	accExec
)

// walk translates the virtual address va for an access as kwemu's
// page walker does, and returns the linear address of its page. false:
// kwemu would fault (or the tables are outside memory, which kwemu
// would trap on), or the page is not on a page boundary, of the linear
// addresses or of the host's (a phys_base that is not; then no page
// is): the caller leaves the access to kwemu.
func (c *CPU) walk(cpu, va uint64, access int) (uint64, bool) {
	lin, r := c.pageOf(cpu, va, access)
	if r != walkOK || (uint64(c.base)|lin)&(pageSize-1) != 0 {
		// Not on a page boundary (a phys_base that is not): the TLB
		// inserts an access's offset into its page's address (BFXIL), and
		// block records name pages by number. kwemu runs what is there.
		return 0, false
	}
	return lin, true
}

// walkResult is what a page walk (pageOf) found.
type walkResult uint8

const (
	walkOK    walkResult = iota // a page in memory
	walkFault                   // kwemu would raise KW_EV_FAULT
	walkKwemu                   // the tables or the page outside memory: kwemu would trap
)

// pageOf translates the virtual address va for an access as kwemu's
// page walker does, and returns the linear address of its page, on a
// page boundary or not.
func (c *CPU) pageOf(cpu, va uint64, access int) (uint64, walkResult) {
	if va>>48 != 0 {
		return 0, walkFault
	}
	physBase := c.le64(cpu + cpuPhysBase)
	table := c.le64(cpu + cpuPGD)
	var pte uint64
	for level := 3; ; level-- {
		idx := va >> (12 + 9*uint(level)) & 511
		a := physBase + table + idx*8
		if a < physBase || uint64(len(c.mem)) < 8 || a > uint64(len(c.mem))-8 {
			return 0, walkKwemu
		}
		e := c.le64(a)
		if e&pteV == 0 {
			return 0, walkFault
		}
		if e&(pteR|pteW|pteX) != 0 {
			if level != 0 {
				return 0, walkFault
			}
			pte = e
			break
		}
		if level == 0 {
			return 0, walkFault
		}
		table = (e >> 10 & (1<<44 - 1)) << 12
	}
	var need uint64
	switch access {
	case accRead:
		need = pteR | pteU | pteA
	case accWrite:
		need = pteW | pteU | pteA | pteD
	case accExec:
		need = pteX | pteU | pteA
	}
	if pte&need != need || pte&(pteW|pteR) == pteW {
		return 0, walkFault
	}
	lin := physBase + (pte>>10&(1<<44-1))<<12
	if lin < physBase || uint64(len(c.mem)) < pageSize || lin > uint64(len(c.mem))-pageSize {
		return 0, walkKwemu
	}
	return lin, walkOK
}

// fill handles a TLB miss of the load or store at pc: it fills the
// entry if the access is within one page and allowed, and the page of a
// store holds no translated code. false: kwemu runs the instruction.
func (c *CPU) fill(cpu uint64) bool {
	lin, ok := c.walk(cpu, c.pc, accExec)
	if !ok {
		return false
	}
	i := decode(c.le32(lin + c.pc&0xfff))
	var va, total uint64
	switch i.op {
	case opLoadStore:
		va, total = c.address(i)
	case opDCZVA:
		i.load = false
		if i.rt != 31 {
			va = c.st.regs[i.rt] &^ 63
		}
		total = 64
	case opExclusive:
		va, total = c.st.regs[i.rn], 1<<i.size
		if i.pair {
			total *= 2
		}
	default:
		return false
	}
	if va&0xfff+total > pageSize {
		return false
	}
	acc := accRead
	if !i.load {
		acc = accWrite
	}
	page, ok := c.walk(cpu, va, acc)
	if !ok {
		return false
	}
	if acc == accWrite && c.pages[page] != nil {
		// A store into translated code: drop the translations, and let
		// kwemu make the store (step); the code that follows is
		// translated again from what it wrote.
		c.dropPage(page)
		return false
	}
	vpn := va >> 12
	c.setTLB(vpn, uint64(c.base)+page, acc == accWrite)
	return true
}

// setTLB puts the read or write half of vpn's entry, the host address of
// its page, in its set: the first way, whose old content moves to the
// second.
func (c *CPU) setTLB(vpn, page uint64, write bool) {
	i := tlbIndex(vpn)
	h := 0
	if write {
		h = 2
	}
	if len(c.filled) <= maxFilled {
		c.filled = append(c.filled, uint16(i))
	}
	first, second := &c.st.tlb[i][0], &c.st.tlb[i][1]
	if first[h] != invalidTag && first[h] != vpn {
		second[h], second[h+1] = first[h], first[h+1]
	}
	first[h], first[h+1] = vpn, page
}

// address is the virtual address of a load's or store's first byte, and
// the bytes it accesses, from the current registers.
func (c *CPU) address(i insn) (uint64, uint64) {
	total := uint64(1) << i.size
	if i.pair {
		total *= 2
	}
	x := func(g uint32) uint64 {
		if g == 31 {
			return 0
		}
		return c.st.regs[g]
	}
	switch i.mode {
	case modeLiteral:
		return c.pc + uint64(i.off), total
	case modeReg:
		return c.st.regs[i.rn] + extendReg(x(i.rm), i.option, i.amount), total
	case modePost:
		return c.st.regs[i.rn], total
	default:
		return c.st.regs[i.rn] + uint64(i.imm), total
	}
}

// extendReg is the architecture's ExtendReg for the register-offset
// options (UXTW, LSL, SXTW, SXTX).
func extendReg(v uint64, option, shift uint32) uint64 {
	switch option {
	case 2: // UXTW
		v = uint64(uint32(v))
	case 6: // SXTW
		v = uint64(int64(int32(v)))
	}
	return v << shift
}

// ---- blocks ------------------------------------------------------------

// lookup returns the translation of the code at pc, translating it if
// needed, or nil when the fetch would fault (kwemu raises the fault).
// The pointer is into c.blocks: it holds until the next lookup.
func (c *CPU) lookup(cpu, pc uint64) *block {
	id, known := c.byPC.get(c.blocks, pc)
	if known && c.blocks[id].gen == c.gen {
		b := &c.blocks[id]
		if b.n > 0 {
			c.stats.JumpMisses++
		}
		c.cache(b)
		return b
	}
	if pc&3 != 0 {
		return nil
	}
	lin, ok := c.fetchPage(cpu, pc)
	if !ok {
		return nil
	}
	if known && uint64(c.blocks[id].page)<<12 == lin && c.unchanged(lin) {
		// The page is as it was translated: all its blocks mapped at
		// this virtual page may run again.
		for _, o := range c.vpages[pc>>12] {
			if b := &c.blocks[o]; b.gen != c.gen && uint64(b.page)<<12 == lin {
				c.stats.Revalidated++
				b.gen = c.gen
				c.cache(b)
			}
		}
		return &c.blocks[id]
	}
	// unchanged may have dropped the page, and the record with it.
	id, known = c.byPC.get(c.blocks, pc)
	if !known {
		// Translate code that has run before: count its entries.
		cnt := &c.entries[pcHash(pc)>>(64-entryBits)]
		if int(*cnt) < threshold-1 {
			*cnt++
			return nil
		}
		*cnt = 0
	}
	off := pc & 0xfff
	n := min((pageSize-off)/4, maxBlock)
	words := make([]uint32, n)
	for k := range words {
		words[k] = c.le32(lin + off + 4*uint64(k))
	}
	t := translateUpTo(pc, words, func(p uint64) bool {
		id, ok := c.byPC.get(c.blocks, p)
		return ok && c.blocks[id].n > 0 && c.blocks[id].gen == c.gen
	})
	if t.n > 0 && (!c.arena.fits(len(t.words)) || c.nlinks+len(t.links) > maxLinks) || len(c.freeBlocks) == 0 && len(c.blocks) >= maxBlocks {
		// The arena is full, or the records are many (records without
		// code take no arena space: code that runs once at fresh
		// addresses leaves them). A reset empties the link slots: before
		// the block takes its own.
		c.resetArena()
		known = false
	}
	if t.n > 0 {
		mark := c.nlinks
		c.linkSlots(&t)
		if err := verifyAs(pc, t, c.nlinks, false); err != nil {
			// A fault of the translator: kwemu runs the instruction.
			c.stats.Refused++
			c.nlinks = mark
			t = translation{}
		} else {
			c.noteFarLinks(pc, t, mark)
		}
	}
	nb := block{pc: pc, page: uint32(lin >> 12), n: uint8(t.n), gen: c.gen}
	if t.n > 0 {
		addr, placed, err := c.arena.place(t)
		if err != nil || !placed {
			panic(fmt.Sprintf("translate: a block does not fit an empty arena: %v", err))
		}
		nb.addr = uint32(addr - c.arena.base)
		nb.sites = uint32(len(c.sites))
		nb.nsites = uint8(len(t.sites))
		c.sites = append(c.sites, t.sites...)
		p := c.pages[lin]
		// The block joins the page's record only if the page still holds
		// what the record's hash is of.
		if p != nil && !c.unchanged(lin) {
			p = nil // unchanged dropped the translations of code that is gone
			_, known = c.byPC.get(c.blocks, pc)
		}
		if p == nil {
			p = &codePage{hash: maphash.Bytes(pageSeed, c.mem[lin:lin+pageSize]), checked: c.flushes}
			c.pages[lin] = p
			c.protect(lin)
		}
		c.stats.Translated++
		c.stats.GuestInsns += t.n
		c.stats.CodeBytes += 4 * len(t.words)
	}
	if known {
		// The record is of another linear page this virtual page mapped.
		c.dropVPage(pc>>12, uint64(c.blocks[id].page)<<12)
	}
	id = c.newBlock(nb)
	if nb.n > 0 {
		c.byAddr = append(c.byAddr, uint64(nb.addr)<<32|uint64(id))
		p := c.pages[lin]
		p.ids = append(p.ids, id)
	}
	c.vpages[pc>>12] = append(c.vpages[pc>>12], id)
	c.byPC.set(c.blocks, id)
	b := &c.blocks[id]
	c.cache(b)
	return b
}

// noMetered in CPU.metered: the block's metered translation could not
// be made (the arena full, or verify refused it); kwemu runs the
// budget's ends there.
const noMetered = ^uint32(0)

// meteredOf returns the metered translation of block b, which lookup
// just returned (its code page holds what b was translated from), made
// the first time it is asked for; nil if it cannot be made, where Run
// falls back to kwemu for the budget's end.
func (c *CPU) meteredOf(b *block) *block {
	id, ok := c.byPC.get(c.blocks, b.pc)
	if !ok || &c.blocks[id] != b {
		return nil
	}
	if m, ok := c.metered[id]; ok {
		if m == noMetered {
			return nil
		}
		return &c.blocks[m]
	}
	c.metered[id] = noMetered // until it is made
	lin, off := uint64(b.page)<<12, b.pc&0xfff
	words := make([]uint32, b.n)
	for k := range words {
		words[k] = c.le32(lin + off + 4*uint64(k))
	}
	t := translateMetered(b.pc, words)
	if t.n != int(b.n) || !c.arena.fits(len(t.words)) || c.nlinks+len(t.links) > maxLinks {
		return nil
	}
	mark := c.nlinks
	c.linkSlots(&t)
	if err := verifyAs(b.pc, t, c.nlinks, true); err != nil {
		c.stats.Refused++
		c.nlinks = mark
		return nil
	}
	addr, placed, err := c.arena.place(t)
	if err != nil || !placed {
		c.nlinks = mark
		return nil
	}
	c.noteFarLinks(b.pc, t, mark)
	mb := block{pc: b.pc, page: b.page, n: b.n, gen: c.gen, metered: true}
	mb.addr = uint32(addr - c.arena.base)
	mb.sites = uint32(len(c.sites))
	mb.nsites = uint8(len(t.sites))
	c.sites = append(c.sites, t.sites...)
	c.stats.CodeBytes += 4 * len(t.words)
	// b may move as blocks grows: id names it.
	m := c.newBlock(mb)
	c.byAddr = append(c.byAddr, uint64(mb.addr)<<32|uint64(m))
	c.metered[id] = m
	return &c.blocks[m]
}

// noteFarLinks marks which links of t, the block at pc, go to another
// page: they took slots first, first on, in order (linkSlots).
func (c *CPU) noteFarLinks(pc uint64, t translation, first int) {
	for k, l := range t.links {
		s := uint32(first + k)
		if l.pc>>12 != pc>>12 {
			c.far[s/64] |= 1 << (s % 64)
		} else {
			c.far[s/64] &^= 1 << (s % 64)
		}
	}
}

// unlinkPages undoes the links to virtual pages first to last from
// other pages: their slots go back to the unlinked stub, which looks their
// pcs up again (in the jump cache, which a flush empties as well) and
// links them again, noting them (drainLinked). A link to another page is
// not checked again with its block, as one to the block's own page is.
func (c *CPU) unlinkPages(first, last uint64) {
	c.drainLinked()
	unlinked := uint64(c.arena.stubs[stubUnlinked])
	k := 0
	for _, s := range c.farLinked {
		if vpn := c.st.links[s][1] >> 12; vpn >= first && vpn <= last {
			c.st.links[s][0] = unlinked
		} else {
			c.farLinked[k] = s
			k++
		}
	}
	c.farLinked = c.farLinked[:k]
}

// unlinkFar undoes, for FlushAll, every link to another page.
func (c *CPU) unlinkFar() {
	c.drainLinked()
	unlinked := uint64(c.arena.stubs[stubUnlinked])
	for _, s := range c.farLinked {
		c.st.links[s][0] = unlinked
	}
	c.farLinked = c.farLinked[:0]
}

// drainLinked takes the unlinked stub's notes of the slots it linked
// (state.linked) into farLinked, those of links to another page. Past
// linkedRing notes, the stub noted no more: every link to another page is
// undone then, so that none is left linked and unknown. A slot is in
// farLinked once at most: the stub links only a slot that is unlinked,
// and a slot leaves farLinked when it is unlinked.
func (c *CPU) drainLinked() {
	n := c.st.misc[miscLinked]
	if n == 0 {
		return
	}
	c.st.misc[miscLinked] = 0
	if n >= linkedRing {
		unlinked := uint64(c.arena.stubs[stubUnlinked])
		for w, bits := range c.far[:(c.nlinks+63)/64] {
			for ; bits != 0; bits &= bits - 1 {
				if s := w*64 + mathbits.TrailingZeros64(bits); s < c.nlinks {
					c.st.links[s][0] = unlinked
				}
			}
		}
		c.farLinked = c.farLinked[:0]
		return
	}
	base := uintptr(unsafe.Pointer(&c.st.links[0]))
	for _, a := range c.st.linked[:n] {
		s := (uintptr(a) - base) / 16
		if s < uintptr(c.nlinks) && c.far[s/64]&(1<<(s%64)) != 0 {
			c.farLinked = append(c.farLinked, uint32(s))
		}
	}
}

// linkSlots gives each of t's links a slot, unlinked, and writes its
// number into the link's MOVZ and MOVK.
func (c *CPU) linkSlots(t *translation) {
	if len(t.links) == 0 {
		return
	}
	t.words = append([]uint32(nil), t.words...)
	unlinked := uint64(c.arena.stubs[stubUnlinked])
	for _, l := range t.links {
		slot := uint32(c.nlinks)
		c.nlinks++
		c.st.links[slot] = [2]uint64{unlinked, l.pc}
		x := linkIndex(slot)
		t.words[l.at] = t.words[l.at]&^(0xffff<<5) | (x&0xffff)<<5
		t.words[l.at+1] = t.words[l.at+1]&^(0xffff<<5) | (x>>16)<<5
	}
}

// maxBlocks is the most block records before the arena is reset: 16 MiB
// of them, more than an arena of blocks of a usual size (about 150 bytes
// of code each: some 450K) needs, so that it bounds records without code.
const maxBlocks = 1 << 19

// newBlock stores a block record. A record with code lives as long as
// its code, until the arena is reset: an exit from the code of a block
// dropped since (reached through a link a kernel's missed flush left)
// still finds its record (blockAt). A dropped record without code leaves
// its slot to the next one.
func (c *CPU) newBlock(b block) uint32 {
	if n := len(c.freeBlocks); n > 0 {
		id := c.freeBlocks[n-1]
		c.freeBlocks = c.freeBlocks[:n-1]
		c.blocks[id] = b
		return id
	}
	c.blocks = append(c.blocks, b)
	return uint32(len(c.blocks) - 1)
}

// code is the host address of a block's code.
func (c *CPU) code(b *block) uintptr { return c.arena.base + uintptr(b.addr) }

// fetchPage is walk(pc, exec), remembered until the next flush.
func (c *CPU) fetchPage(cpu, pc uint64) (uint64, bool) {
	vpn := pc >> 12
	f := &c.fetch[vpn&(fetchEntries-1)]
	if f.flushes == c.flushes && f.vpn == vpn {
		return f.lin, true
	}
	lin, ok := c.walk(cpu, pc, accExec)
	if ok {
		// Only walks that found the page: a page not mapped yet is
		// mapped at its fault without a flush.
		*f = fetchWalk{vpn: vpn, lin: lin, flushes: c.flushes}
	}
	return lin, ok
}

// unchanged says whether code page lin holds what its translations
// were made from; if not, they are dropped. It hashes the page once after
// each flush: a flush (of a range, or of all) may have unmapped the page
// from its last address, which frees it to be filled again and mapped
// at a fault, with no flush.
func (c *CPU) unchanged(lin uint64) bool {
	p := c.pages[lin]
	if p == nil {
		return false
	}
	if p.checked == c.flushes {
		return true
	}
	if maphash.Bytes(pageSeed, c.mem[lin:lin+pageSize]) != p.hash {
		c.dropPage(lin)
		return false
	}
	p.checked = c.flushes
	return true
}

// cache puts a block with code in the jump cache.
func (c *CPU) cache(b *block) {
	if b.n == 0 {
		return
	}
	i := jumpIndex(b.pc)
	first, second := &c.st.jump[i], &c.st.jump[i^jumpWay]
	tag := c.st.jumpTag(b.pc)
	addr := uint64(c.code(b))
	switch {
	case first[0] == tag || second[0] == tag:
	case !c.st.current(first[0]):
		first[0], first[1] = tag, addr
	case !c.st.current(second[0]):
		second[0], second[1] = tag, addr
	default:
		*second = *first
		first[0], first[1] = tag, addr
	}
}

// protect drops the write-TLB entries of a page that now holds
// translated code, so that stores into it take the slow path.
func (c *CPU) protect(lin uint64) {
	host := uint64(c.base) + lin
	c.st.clearPageCaches() // a cache may hold the page writable
	for i := range c.st.tlb {
		for w := range c.st.tlb[i] {
			e := &c.st.tlb[i][w]
			if e[2] != invalidTag && e[3] == host {
				e[2], e[3] = invalidTag, 0
			}
		}
	}
}

// dropPage forgets the translations of code in page lin.
func (c *CPU) dropPage(lin uint64) {
	c.stats.Dropped++
	if p := c.pages[lin]; p != nil {
		unlinked := ^uint64(0) // the virtual page last unlinked
		for _, id := range p.ids {
			b := &c.blocks[id]
			if got, ok := c.byPC.get(c.blocks, b.pc); ok && got == id && uint64(b.page)<<12 == lin {
				if vpn := b.pc >> 12; vpn != unlinked {
					c.unlinkPages(vpn, vpn)
					unlinked = vpn
				}
				c.byPC.remove(c.blocks, b.pc)
				c.forget(id)
			}
		}
	}
	delete(c.pages, lin)
	c.st.newEpoch()
}

// dropVPage forgets the blocks of virtual page vpn translated from linear
// page lin. Links within a page (translate.go, linkRef) join blocks of one
// virtual page and one linear page and are never undone, so those blocks
// go together: one of them alone gone, the others, checked again when vpn
// maps lin once more, would branch to the code of a block that no longer
// is. Links to them from other pages are undone.
func (c *CPU) dropVPage(vpn, lin uint64) {
	var drop []uint32
	for _, id := range c.vpages[vpn] {
		if uint64(c.blocks[id].page)<<12 == lin {
			drop = append(drop, id)
		}
	}
	if len(drop) != 0 {
		c.unlinkPages(vpn, vpn)
	}
	for _, id := range drop {
		c.byPC.remove(c.blocks, c.blocks[id].pc)
		// Its record was stale, so the jump cache has no entry of it of
		// the epoch; emptied all the same, so that the unlinked stub can
		// never link a slot to a block that is gone.
		c.uncache(c.blocks[id].pc)
		c.forget(id)
	}
}

// uncache empties the jump cache's entry of pc, if it has one of the
// epoch.
func (c *CPU) uncache(pc uint64) {
	i := jumpIndex(pc)
	for _, e := range []*[2]uint64{&c.st.jump[i], &c.st.jump[i^jumpWay]} {
		if e[0] == c.st.jumpTag(pc) {
			e[0] = invalidTag
		}
	}
}

// dead is the generation of a dropped block: never a current one.
const dead = ^uint64(0)

// forget marks block id dropped, which has left byPC, and takes it out
// of vpages. Its record stays if it has code (newBlock). The links to its
// page from other pages must be undone first (unlinkPages): a link goes
// only to a block of vpages (FlushRange).
func (c *CPU) forget(id uint32) {
	if m, ok := c.metered[id]; ok {
		if m != noMetered {
			c.blocks[m].gen = dead
		}
		delete(c.metered, id)
	}
	b := &c.blocks[id]
	vpn := b.pc >> 12
	l := c.vpages[vpn]
	for i, o := range l {
		if o == id {
			l[i] = l[len(l)-1]
			l = l[:len(l)-1]
			break
		}
	}
	if len(l) == 0 {
		delete(c.vpages, vpn)
	} else {
		c.vpages[vpn] = l
	}
	b.gen = dead
	if b.n == 0 {
		c.freeBlocks = append(c.freeBlocks, id)
	}
}

func (c *CPU) resetArena() {
	c.arena.reset()
	// The jump cache's addresses point into code the arena now reuses:
	// none may lead a mispredicted tag check into the middle of a block
	// (an access whose x17 and x24 are no TLB page and offset there).
	// Entries of the old epoch never match; their addresses go to 0.
	for i := range c.st.jump {
		c.st.jump[i][1] = 0
	}
	c.stats.Resets++
	c.blocks = c.blocks[:0]
	c.freeBlocks = c.freeBlocks[:0]
	c.sites = c.sites[:0]
	c.nlinks = 0
	c.farLinked = c.farLinked[:0]
	clear(c.far[:])
	c.st.misc[miscLinked] = 0
	clear(c.metered)
	c.byPC.clear()
	clear(c.pages)
	clear(c.vpages)
	c.byAddr = c.byAddr[:0]
	c.st.newEpoch()
}

// blockAt is the block whose code holds the host address a. byAddr is
// in the order of the arena; a record with code keeps its slot until the
// arena is reset (newBlock), so the block is the one that code is of,
// dropped or not.
func (c *CPU) blockAt(a uintptr) *block {
	off := uint64(a - c.arena.base)
	i := sort.Search(len(c.byAddr), func(i int) bool { return c.byAddr[i]>>32 > off }) - 1
	if i < 0 {
		panic(fmt.Sprintf("translate: no block at %#x", a))
	}
	return &c.blocks[uint32(c.byAddr[i])]
}

// siteAt is the instruction of the access at byte offset off of the
// block's code.
func (c *CPU) siteAt(b *block, off uintptr) int {
	for _, s := range c.sites[b.sites : b.sites+uint32(b.nsites)] {
		if uintptr(s>>8)*4 == off {
			return int(s & 0xff)
		}
	}
	panic(fmt.Sprintf("translate: no access at %#x of the block at %#x", off, b.pc))
}

// invalidateStoreTarget drops the translations a store kwemu is about to
// make could change: for an instruction of the loads-and-stores group,
// or DC ZVA, the pages of every address it may write; for IC IVAU, the
// page of its address.
func (c *CPU) invalidateStoreTarget(cpu uint64) {
	if len(c.pages) == 0 {
		return
	}
	lin, ok := c.fetchPage(cpu, c.pc)
	if !ok {
		return
	}
	w := c.le32(lin + c.pc&0xfff)
	if isICIVAU(w) {
		// Code at Xt changed, maybe by the kernel (read() into it),
		// which no store of the guest showed: its page's translations go.
		g := bits(w, 4, 0)
		if g == 31 {
			return
		}
		page, ok := c.walk(cpu, c.st.regs[g], accRead)
		if !ok {
			page, ok = c.walk(cpu, c.st.regs[g], accExec) // an execute-only page
		}
		if ok && c.pages[page] != nil {
			c.dropPage(page)
		}
		return
	}
	lo, hi, ok := c.storeRange(w)
	if !ok {
		return
	}
	for va := lo &^ 0xfff; va < hi; va += pageSize {
		if page, ok := c.walk(cpu, va, accWrite); ok && c.pages[page] != nil {
			c.dropPage(page)
		}
		if va+pageSize < va {
			break
		}
	}
}

// isICIVAU says whether w is IC IVAU, Xt, which a program runs after it
// changed code (a store, or the kernel's write) and before it runs it.
func isICIVAU(w uint32) bool { return w&0xffffffe0 == 0xd50b7520 }

// storeRange is the range of guest virtual addresses the instruction w
// (which kwemu is about to run) may write, from the current registers:
// stores of the loads-and-stores group and DC ZVA. Loads write nothing.
func (c *CPU) storeRange(w uint32) (lo, hi uint64, ok bool) {
	xsp := func(g uint32) uint64 { return c.st.regs[g] } // 31 is sp
	x := func(g uint32) uint64 {
		if g == 31 {
			return 0
		}
		return c.st.regs[g]
	}
	if w&0xffffffe0 == 0xd50b7420 { // DC ZVA, Xt
		a := x(bits(w, 4, 0)) &^ 63
		return a, a + 64, true
	}
	if w&0x0a000000 != 0x08000000 {
		return 0, 0, false
	}
	base := xsp(bits(w, 9, 5))
	simd := bits(w, 26, 26) == 1
	switch {
	case w&0x3f000000 == 0x08000000: // exclusive and ordered (incl. CAS, CASP)
		if bits(w, 22, 22) == 1 && bits(w, 21, 21) == 0 && bits(w, 23, 23) == 0 {
			return 0, 0, false // LDXR, LDXP and their acquiring forms
		}
		return base, base + 16, true
	case w&0xbe000000 == 0x0c000000: // AdvSIMD structures
		if bits(w, 22, 22) == 1 {
			return 0, 0, false
		}
		return base, base + 64, true
	case w&0x3b000000 == 0x18000000: // literal: loads only
		return 0, 0, false
	case w&0x38000000 == 0x28000000: // pairs
		if bits(w, 22, 22) == 1 {
			return 0, 0, false
		}
		opc := bits(w, 31, 30)
		scale := uint32(2)
		if simd {
			scale = 2 + opc
		} else if opc == 2 {
			scale = 3
		}
		off := uint64(sext(uint64(bits(w, 21, 15)), 7) << scale)
		va := base + off
		if bits(w, 25, 23) == 1 {
			va = base
		}
		return va, va + 2<<scale, true
	case w&0x38000000 == 0x38000000: // single register, atomics
		if bits(w, 24, 24) == 0 && bits(w, 21, 21) == 1 && bits(w, 11, 10) == 0 {
			return base, base + 8, true // atomic memory operations, SWP
		}
		size := bits(w, 31, 30)
		opc := bits(w, 23, 22)
		scale := size
		if simd {
			if opc&1 == 1 {
				return 0, 0, false
			}
			if opc >= 2 {
				scale = 4
			}
		} else if opc != 0 {
			return 0, 0, false
		}
		var va uint64
		switch {
		case bits(w, 24, 24) == 1:
			va = base + uint64(bits(w, 21, 10))<<scale
		case bits(w, 21, 21) == 1:
			amount := uint32(0)
			if bits(w, 12, 12) == 1 {
				amount = scale
			}
			va = base + extendReg(x(bits(w, 20, 16)), bits(w, 15, 13), amount)
		case bits(w, 11, 10) == 1: // post-index
			va = base
		default:
			va = base + uint64(sext(uint64(bits(w, 20, 12)), 9))
		}
		return va, va + 1<<scale, true
	}
	return 0, 0, false
}
