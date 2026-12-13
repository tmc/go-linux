package translate

import (
	"encoding/binary"
	"testing"
	"time"
)

// machine is a kernel's memory of the test's making: struct kw_cpu,
// struct kw_regs, Sv48-format page tables (physical address = linear
// address: phys_base 0) and guest pages, run by a CPU; kwemu is never
// asked (the code is all translatable).
type machine struct {
	t    *testing.T
	mem  []byte
	cpu  *CPU
	next uint64 // the next free page for tables and code
}

const (
	testCPU   = 0x1000
	testRegs  = 0x2000
	testIRQ   = 0x3000
	testRoot  = 0x10000
	testPages = 0x20000
)

func newMachine(t *testing.T) *machine {
	t.Helper()
	c, err := New()
	if err != nil {
		t.Skip(err)
	}
	m := &machine{t: t, mem: make([]byte, 8<<20), cpu: c, next: testPages}
	le := binary.LittleEndian
	le.PutUint64(m.mem[testCPU+cpuPGD:], testRoot)
	le.PutUint64(m.mem[testCPU+cpuIRQ:], testIRQ)
	return m
}

// page returns a fresh zeroed page.
func (m *machine) page() uint64 {
	p := m.next
	m.next += pageSize
	return p
}

// mapPage maps virtual page va to linear page pa with the PTE bits
// perm (pteR, pteW, pteX), user, accessed and dirty.
func (m *machine) mapPage(va, pa, perm uint64) {
	le := binary.LittleEndian
	table := uint64(testRoot)
	for level := 3; level > 0; level-- {
		idx := va >> (12 + 9*uint(level)) & 511
		e := le.Uint64(m.mem[table+idx*8:])
		if e&pteV == 0 {
			next := m.page()
			e = next>>12<<10 | pteV
			le.PutUint64(m.mem[table+idx*8:], e)
		}
		table = e >> 10 << 12
	}
	le.PutUint64(m.mem[table+(va>>12&511)*8:], pa>>12<<10|perm|pteV|pteU|pteA|pteD)
}

// unmapPage clears the PTE of virtual page va (mapped by mapPage).
func (m *machine) unmapPage(va uint64) {
	le := binary.LittleEndian
	table := uint64(testRoot)
	for level := 3; level > 0; level-- {
		e := le.Uint64(m.mem[table+(va>>(12+9*uint(level))&511)*8:])
		table = e >> 10 << 12
	}
	le.PutUint64(m.mem[table+(va>>12&511)*8:], 0)
}

func (m *machine) put(pa uint64, words ...uint32) {
	for i, w := range words {
		binary.LittleEndian.PutUint32(m.mem[pa+4*uint64(i):], w)
	}
}

func (m *machine) reg(g int) uint64 { return binary.LittleEndian.Uint64(m.mem[testRegs+8*g:]) }

// hot counts the block at pc as run threshold-1 times, so that the next
// entry translates it (the machine has no kwemu for code still cold).
func (m *machine) hot(pc uint64) {
	m.cpu.entries[pcHash(pc)>>(64-entryBits)] = threshold - 1
}

// run runs from pc with a large budget and returns the event.
func (m *machine) run(pc uint64) uint32 {
	le := binary.LittleEndian
	le.PutUint64(m.mem[testRegs+regsPC:], pc)
	le.PutUint64(m.mem[testCPU+cpuBudget:], 1<<40)
	return m.cpu.Run(m.mem, testCPU, testRegs, func() uint32 {
		m.t.Fatalf("kwemu asked at pc %#x", le.Uint64(m.mem[testRegs+regsPC:]))
		return 0
	}, func() {})
}

// A flush of a range before any FlushAll makes the blocks of its pages
// be checked again: the code a remapped page now holds runs.
func TestFlushRangeChecksBlocksAgain(t *testing.T) {
	m := newMachine(t)
	const va = 0x400000
	a, b := m.page(), m.page()
	m.put(a, 0xd2800020, 0xd4000001) // movz x0, #1; svc #0
	m.put(b, 0xd2800040, 0xd4000001) // movz x0, #2; svc #0
	m.mapPage(va, a, pteR|pteX)
	m.hot(va)
	if ev := m.run(va); ev != evSyscall || m.reg(0) != 1 {
		t.Fatalf("event %d, x0 %d; want a system call with x0 1", ev, m.reg(0))
	}
	m.mapPage(va, b, pteR|pteX)
	m.cpu.FlushRange(va, va+pageSize)
	m.hot(va) // the page's translations were dropped
	if ev := m.run(va); ev != evSyscall || m.reg(0) != 2 {
		t.Fatalf("after the remap: event %d, x0 %d; want a system call with x0 2", ev, m.reg(0))
	}
}

// pcTable finds what was set, and nothing removed, through growth and
// removals that shift entries back.
func TestPCTable(t *testing.T) {
	var tab pcTable
	var blocks []block
	want := map[uint64]uint32{}
	rng := uint64(1)
	for step := range 20000 {
		rng = rng*6364136223846793005 + 1442695040888963407
		// Few distinct pcs, so that the probes collide and removals
		// shift.
		pc := (rng >> 33 % 3000) * 4
		if id, ok := want[pc]; ok && step%3 == 0 {
			tab.remove(blocks, pc)
			blocks[id].pc = ^uint64(0) // the slot is free
			delete(want, pc)
			continue
		}
		if _, ok := want[pc]; ok {
			continue
		}
		blocks = append(blocks, block{pc: pc})
		id := uint32(len(blocks) - 1)
		tab.set(blocks, id)
		want[pc] = id
	}
	for pc, id := range want {
		if got, ok := tab.get(blocks, pc); !ok || got != id {
			t.Fatalf("pc %#x: %d, %v; want %d", pc, got, ok, id)
		}
	}
	for pc := uint64(0); pc < 3000*4; pc += 4 {
		if _, ok := want[pc]; ok {
			continue
		}
		if id, ok := tab.get(blocks, pc); ok {
			t.Fatalf("pc %#x found as %d, never set or removed", pc, id)
		}
	}
	if tab.n != len(want) {
		t.Fatalf("%d entries, want %d", tab.n, len(want))
	}
}

// Two blocks of one page that branch to each other run linked: the
// result is the loop's, and the link slots point at translations.
func TestLinkedBlocks(t *testing.T) {
	m := newMachine(t)
	const va = 0x400000
	p := m.page()
	m.put(p,
		0x91000400, // a: add x0, x0, #1
		0x14000001, //    b b
		0xf1000421, // b: subs x1, x1, #1
		0x54ffffa1, //    b.ne a
		0xd4000001, //    svc #0
	)
	m.mapPage(va, p, pteR|pteX)
	for _, pc := range []uint64{va, va + 8, va + 16} {
		m.hot(pc)
	}
	binary.LittleEndian.PutUint64(m.mem[testRegs+8:], 1000)
	if ev := m.run(va); ev != evSyscall || m.reg(0) != 1000 || m.reg(1) != 0 {
		t.Fatalf("event %d, x0 %d, x1 %d; want a system call with x0 1000, x1 0", ev, m.reg(0), m.reg(1))
	}
	unlinked := uint64(m.cpu.arena.stubs[stubUnlinked])
	linked := 0
	for i := 0; i < len(m.cpu.links); i += 2 {
		if m.cpu.links[i] != unlinked {
			linked++
		}
	}
	if linked < 2 {
		t.Errorf("%d of %d link slots linked", linked, len(m.cpu.links)/2)
	}
	if st := m.cpu.Stats(); st.Lookups > 10 {
		t.Errorf("%d returns to Go for a block: the loop did not run linked", st.Lookups)
	}
}

// FlushAll empties the TLB whether few sets were filled since the last
// flush (cleared one by one) or many (the whole table).
func TestFlushAllEmptiesTheTLB(t *testing.T) {
	m := newMachine(t)
	for _, n := range []int{1, maxFilled, maxFilled + 1, 3 * tlbSets} {
		for k := range n {
			vpn := uint64(0x400 + 7*k)
			m.cpu.setTLB(vpn, 0x1000, k%2 == 0)
		}
		m.cpu.FlushAll()
		for i := range m.cpu.st.tlb {
			for w, e := range m.cpu.st.tlb[i] {
				if e != [4]uint64{invalidTag, 0, invalidTag, 0} {
					t.Fatalf("%d fills: set %d way %d holds %#x; want it empty, its pages 0", n, i, w, e)
				}
			}
		}
	}
}

// A block linked to another of its page must not outlive it: when a
// remap replaces the target's record and the page later comes back, the
// source runs again only with its links to live blocks (an exit of a
// replaced block's code would be taken for its record's new owner).
func TestLinkToAReplacedBlock(t *testing.T) {
	m := newMachine(t)
	const va, data = 0x400000, 0x600000
	a, b, d := m.page(), m.page(), m.page()
	m.put(a,
		0xd2800020, // movz x0, #1
		0x14000001, // b +4 (the next block, linked)
		0xf9400041, // ldr x1, [x2]
		0xd4000001, // svc #0
	)
	m.put(b,
		0xd2800000, // movz x0, #0
		0xd503201f, // nop
		0xd28000e0, // movz x0, #7
		0xd4000001, // svc #0
	)
	binary.LittleEndian.PutUint64(m.mem[d:], 0x1234)
	m.mapPage(data, d, pteR)
	binary.LittleEndian.PutUint64(m.mem[testRegs+8*2:], data)
	m.mapPage(va, a, pteR|pteX)
	m.hot(va)
	m.hot(va + 8)
	// Twice: the first run finds the target through Go, the second
	// through the jump cache, which links it.
	for range 2 {
		if ev := m.run(va); ev != evSyscall || m.reg(0) != 1 || m.reg(1) != 0x1234 {
			t.Fatalf("event %d, x0 %d, x1 %#x; want a system call with x0 1, x1 0x1234", ev, m.reg(0), m.reg(1))
		}
	}
	if unlinked := uint64(m.cpu.arena.stubs[stubUnlinked]); m.cpu.links[0] == unlinked {
		t.Fatal("the block at va is not linked")
	}
	// Another page at va: the block at va+8 is translated again from it.
	m.mapPage(va, b, pteR|pteX)
	m.cpu.FlushRange(va, va+pageSize)
	if ev := m.run(va + 8); ev != evSyscall || m.reg(0) != 7 {
		t.Fatalf("after the remap: event %d, x0 %d; want a system call with x0 7", ev, m.reg(0))
	}
	// The first page back, and the TLB empty: the load misses.
	m.mapPage(va, a, pteR|pteX)
	m.cpu.FlushAll()
	m.hot(va)
	m.hot(va + 8)
	binary.LittleEndian.PutUint64(m.mem[testRegs+8:], 0)
	if ev := m.run(va); ev != evSyscall || m.reg(0) != 1 || m.reg(1) != 0x1234 {
		t.Fatalf("the first page back: event %d, x0 %d, x1 %#x; want a system call with x0 1, x1 0x1234", ev, m.reg(0), m.reg(1))
	}
}

// A loop of two linked blocks of one page sees the interrupt word: set
// between two runs of maxRun instructions, it ends the loop.
func TestLinkedLoopSeesInterrupts(t *testing.T) {
	m := newMachine(t)
	const va = 0x400000
	p := m.page()
	m.put(p,
		0x91000400, // a: add x0, x0, #1
		0x14000001, //    b b
		0xf1000421, // b: subs x1, x1, #1
		0x54ffffa1, //    b.ne a
		0xd4000001, //    svc #0
	)
	m.mapPage(va, p, pteR|pteX)
	for _, pc := range []uint64{va, va + 8, va + 16} {
		m.hot(pc)
	}
	le := binary.LittleEndian
	le.PutUint64(m.mem[testRegs+8:], 1000)
	if ev := m.run(va); ev != evSyscall || m.reg(0) != 1000 {
		t.Fatalf("event %d, x0 %d; want a system call with x0 1000", ev, m.reg(0))
	}
	le.PutUint64(m.mem[testRegs:], 0)
	le.PutUint64(m.mem[testRegs+8:], 1<<30)
	le.PutUint64(m.mem[testRegs+regsPC:], va)
	le.PutUint64(m.mem[testCPU+cpuBudget:], 1<<40)
	ev := m.cpu.Run(m.mem, testCPU, testRegs, func() uint32 {
		t.Fatal("kwemu asked")
		return 0
	}, func() { le.PutUint32(m.mem[testIRQ:], 1) })
	if ev != evInterrupt {
		t.Fatalf("event %d after %d rounds; want an interrupt", ev, m.reg(0))
	}
	if n := m.reg(0); n > 2*maxRun {
		t.Errorf("the interrupt ended the loop after %d rounds; want at most %d", n, 2*maxRun)
	}
}

// A block placed after an arena reset takes link slots of the emptied
// table, not the ones it had before the reset, which blocks placed
// after it take again.
func TestLinksAcrossAnArenaReset(t *testing.T) {
	m := newMachine(t)
	const va = 0x400000
	p := m.page()
	put := func(off uint64, words ...uint32) { m.put(p+off, words...) }
	put(0x00, 0x14000010)             // b 0x40
	put(0x10, 0xd2800020, 0x14000004) // movz x0, #1; b 0x24
	put(0x24, 0xd4000001)             // svc #0
	put(0x30, 0x14000004)             // b 0x40
	put(0x40, 0xd2800040, 0xd4000001) // movz x0, #2; svc #0
	put(0x50, 0x17fffffc)             // b 0x40
	m.mapPage(va, p, pteR|pteX)
	run := func(off, want uint64) {
		t.Helper()
		for _, o := range []uint64{0x00, 0x10, 0x24, 0x30, 0x40, 0x50} {
			if _, ok := m.cpu.byPC.get(m.cpu.blocks, va+o); !ok {
				m.hot(va + o)
			}
		}
		// Twice: the second run links what the first translated.
		for range 2 {
			binary.LittleEndian.PutUint64(m.mem[testRegs:], 0)
			if ev := m.run(va + off); ev != evSyscall || m.reg(0) != want {
				t.Fatalf("from %#x: event %d, x0 %d; want a system call with x0 %d", off, ev, m.reg(0), want)
			}
		}
	}
	run(0x00, 2)
	m.cpu.arena.fill()
	run(0x10, 1)
	if m.cpu.stats.Resets != 1 {
		t.Fatalf("%d arena resets; want 1", m.cpu.stats.Resets)
	}
	run(0x30, 2)
	run(0x50, 2)
	run(0x10, 1)
}

// When the budget left is shorter than the block at pc, kwemu runs what
// is left of it; a store it makes there into translated code drops that
// code as any other store kwemu makes does.
func TestKwemuStoreAtTheBudgetsEnd(t *testing.T) {
	m := newMachine(t)
	const va = 0x400000
	p := m.page()
	m.put(p,
		0xb9000041, // str w1, [x2]
		0xd503201f, // nop
		0xd503201f, // nop
		0xd4000001, // svc #0
	)
	m.put(p+0x100, 0xd2800020, 0xd4000001) // movz x0, #1; svc #0
	m.mapPage(va, p, pteR|pteW|pteX)
	m.hot(va)
	m.hot(va + 0x100)
	le := binary.LittleEndian
	if ev := m.run(va + 0x100); ev != evSyscall || m.reg(0) != 1 {
		t.Fatalf("event %d, x0 %d; want a system call with x0 1", ev, m.reg(0))
	}
	// The block at va, translated (its store goes to kwemu: the page
	// holds translated code), then entered with 2 instructions of budget:
	// kwemu runs them.
	le.PutUint64(m.mem[testRegs+8:], 0xd2800040) // movz x0, #2
	le.PutUint64(m.mem[testRegs+16:], va+0x100)
	le.PutUint64(m.mem[testRegs+regsPC:], va)
	le.PutUint64(m.mem[testCPU+cpuBudget:], 2)
	ev := m.cpu.Run(m.mem, testCPU, testRegs, m.kwemuStoresAndNops, func() {})
	if ev != evBudget {
		t.Fatalf("event %d; want the budget's end", ev)
	}
	m.hot(va + 0x100) // its translation was dropped
	if ev := m.run(va + 0x100); ev != evSyscall || m.reg(0) != 2 {
		t.Fatalf("after the store: event %d, x0 %d; want a system call with x0 2", ev, m.reg(0))
	}
}

// linear is the linear address of va's page as the stand-in kwemu finds
// it: the page tables at phys_base, with no permission checked.
func (m *machine) linear(va uint64) (uint64, bool) {
	le := binary.LittleEndian
	pb := le.Uint64(m.mem[testCPU+cpuPhysBase:])
	table := le.Uint64(m.mem[testCPU+cpuPGD:])
	for level := 3; ; level-- {
		e := le.Uint64(m.mem[pb+table+(va>>(12+9*uint(level))&511)*8:])
		if e&pteV == 0 {
			return 0, false
		}
		table = (e >> 10 & (1<<44 - 1)) << 12
		if level == 0 {
			return pb + table, true
		}
	}
}

// evFault is KW_EV_FAULT, what a stand-in kwemu returns for a fault.
const evFault = 2

// kwemuStoresAndNops stands in for kwemu where a test needs it to run
// STR Wt, [Xn, #imm], MOVZ Xd, #imm, NOP, IC IVAU (nothing to do: it has
// no translations here) and SVC #0, until the budget ends or the SVC.
func (m *machine) kwemuStoresAndNops() uint32 {
	le := binary.LittleEndian
	reg := func(g uint32) uint64 { return le.Uint64(m.mem[testRegs+8*uint64(g):]) }
	for le.Uint64(m.mem[testCPU+cpuBudget:]) > 0 {
		pc := le.Uint64(m.mem[testRegs+regsPC:])
		lin, ok := m.linear(pc)
		if !ok {
			m.t.Fatalf("kwemu: no code at %#x", pc)
		}
		w := le.Uint32(m.mem[lin+pc&0xfff:])
		switch {
		case w == 0xd503201f, isICIVAU(w):
		case w == 0xd4000001:
			le.PutUint64(m.mem[testRegs+regsPC:], pc+4)
			le.PutUint64(m.mem[testCPU+cpuBudget:], le.Uint64(m.mem[testCPU+cpuBudget:])-1)
			return evSyscall
		case w&0xffe00000 == 0xd2800000: // MOVZ Xd, #imm
			le.PutUint64(m.mem[testRegs+8*uint64(w&31):], uint64(w>>5&0xffff))
		case w&0xffc00000 == 0xb9000000:
			va := reg(w>>5&31) + uint64(w>>10&0xfff)*4
			lin, ok := m.linear(va)
			if !ok {
				m.t.Fatalf("kwemu: no page at %#x", va)
			}
			le.PutUint32(m.mem[lin+va&0xfff:], uint32(reg(w&31)))
		default:
			m.t.Fatalf("kwemu: %#08x at %#x", w, pc)
		}
		le.PutUint64(m.mem[testRegs+regsPC:], pc+4)
		le.PutUint64(m.mem[testCPU+cpuBudget:], le.Uint64(m.mem[testCPU+cpuBudget:])-1)
	}
	return evBudget
}

// A code page unmapped (a flush of its range), filled again by the
// kernel and mapped again without a flush runs its new code.
func TestCodePageRefilledAfterAFlush(t *testing.T) {
	m := newMachine(t)
	const va = 0x400000
	p := m.page()
	m.put(p, 0xd2800020, 0xd4000001) // movz x0, #1; svc #0
	m.mapPage(va, p, pteR|pteX)
	m.hot(va)
	if ev := m.run(va); ev != evSyscall || m.reg(0) != 1 {
		t.Fatalf("event %d, x0 %d; want a system call with x0 1", ev, m.reg(0))
	}
	m.unmapPage(va) // munmap
	m.cpu.FlushRange(va, va+pageSize)
	m.put(p, 0xd2800040)        // the page freed and filled again: movz x0, #2
	m.mapPage(va, p, pteR|pteX) // and mapped at a fault: no flush
	m.hot(va)
	if ev := m.run(va); ev != evSyscall || m.reg(0) != 2 {
		t.Fatalf("the page filled again: event %d, x0 %d; want a system call with x0 2", ev, m.reg(0))
	}
}

// Code the kernel changed (no store of the guest shows it) runs anew
// after the guest's IC IVAU on it.
func TestICIVAUDropsTranslations(t *testing.T) {
	m := newMachine(t)
	const va = 0x400000
	p := m.page()
	m.put(p, 0xd50b7522, 0xd4000001)       // ic ivau, x2; svc #0
	m.put(p+0x100, 0xd2800020, 0xd4000001) // movz x0, #1; svc #0
	m.mapPage(va, p, pteR|pteX)
	m.hot(va + 0x100)
	if ev := m.run(va + 0x100); ev != evSyscall || m.reg(0) != 1 {
		t.Fatalf("event %d, x0 %d; want a system call with x0 1", ev, m.reg(0))
	}
	m.put(p+0x100, 0xd2800040) // the kernel's write (read() into the page): movz x0, #2
	le := binary.LittleEndian
	le.PutUint64(m.mem[testRegs+16:], va+0x100)
	le.PutUint64(m.mem[testRegs+regsPC:], va)
	le.PutUint64(m.mem[testCPU+cpuBudget:], 100)
	if ev := m.cpu.Run(m.mem, testCPU, testRegs, m.kwemuStoresAndNops, func() {}); ev != evSyscall {
		t.Fatalf("event %d; want the system call after IC IVAU", ev)
	}
	m.hot(va + 0x100)
	if ev := m.run(va + 0x100); ev != evSyscall || m.reg(0) != 2 {
		t.Fatalf("after IC IVAU: event %d, x0 %d; want a system call with x0 2", ev, m.reg(0))
	}
}

// A branch to a pc of 2^48 or more never runs a translation: its bits
// 48-63 would otherwise meet an older epoch's in a jump cache tag, and
// reach a dropped block's code.
func TestDispatchOfAPCPast48Bits(t *testing.T) {
	m := newMachine(t)
	const va, vb = 0x400000, 0x500000
	a, b := m.page(), m.page()
	m.put(a, 0xd2800020, 0xd4000001) // movz x0, #1; svc #0
	m.put(b, 0xd61f0020)             // br x1
	m.mapPage(va, a, pteR|pteX)
	m.mapPage(vb, b, pteR|pteX)
	m.hot(va)
	if ev := m.run(va); ev != evSyscall || m.reg(0) != 1 {
		t.Fatalf("event %d, x0 %d; want a system call with x0 1", ev, m.reg(0))
	}
	old := m.cpu.st.misc[miscEpoch]
	m.cpu.FlushAll()
	now := m.cpu.st.misc[miscEpoch]
	m.unmapPage(va)
	m.cpu.FlushRange(va, va+pageSize)
	le := binary.LittleEndian
	le.PutUint64(m.mem[testRegs+8:], va^old^now) // the old entry's tag in this epoch
	le.PutUint64(m.mem[testRegs:], 0)
	le.PutUint64(m.mem[testRegs+regsPC:], vb)
	le.PutUint64(m.mem[testCPU+cpuBudget:], 1<<40)
	m.hot(vb)
	asked := false
	m.cpu.Run(m.mem, testCPU, testRegs, func() uint32 { asked = true; return evFault }, func() {})
	if !asked {
		t.Errorf("a branch to %#x ran translated code (x0 %d); want kwemu's fault", va^old^now, m.reg(0))
	}
}

// A page unmapped, refilled, mapped and translated from, then unmapped
// and refilled with what it first held: no translation of the second
// content runs on the first.
func TestCodePageRefilledTwice(t *testing.T) {
	m := newMachine(t)
	const va = 0x400000
	p := m.page()
	m.put(p, 0xd2800020, 0xd4000001)       // movz x0, #1; svc #0
	m.put(p+0x100, 0xd28000a0, 0xd4000001) // movz x0, #5; svc #0
	m.mapPage(va, p, pteR|pteX)
	m.hot(va)
	if ev := m.run(va); ev != evSyscall || m.reg(0) != 1 {
		t.Fatalf("event %d, x0 %d; want a system call with x0 1", ev, m.reg(0))
	}
	refill := func(w uint32) {
		m.unmapPage(va)
		m.cpu.FlushRange(va, va+pageSize)
		m.put(p+0x100, w)
		m.mapPage(va, p, pteR|pteX)
		m.hot(va + 0x100)
	}
	refill(0xd2800060) // movz x0, #3
	if ev := m.run(va + 0x100); ev != evSyscall || m.reg(0) != 3 {
		t.Fatalf("the second content: event %d, x0 %d; want a system call with x0 3", ev, m.reg(0))
	}
	refill(0xd28000a0) // movz x0, #5 again
	if ev := m.run(va + 0x100); ev != evSyscall || m.reg(0) != 5 {
		t.Errorf("the first content back: event %d, x0 %d; want a system call with x0 5", ev, m.reg(0))
	}
}

// Code on a page mapped after a fault (no flush: the page was not
// mapped before) is translated, and a store kwemu makes from it into
// translated code drops that code.
func TestCodeMappedAfterAFault(t *testing.T) {
	m := newMachine(t)
	const vt, vs = 0x400000, 0x500000
	tp, sp := m.page(), m.page()
	m.put(tp, 0xd2800020, 0xd4000001) // movz x0, #1; svc #0
	m.mapPage(vt, tp, pteR|pteW|pteX)
	m.hot(vt)
	if ev := m.run(vt); ev != evSyscall || m.reg(0) != 1 {
		t.Fatalf("event %d, x0 %d; want a system call with x0 1", ev, m.reg(0))
	}
	le := binary.LittleEndian
	runAt := func(pc uint64, kwemu func() uint32) uint32 {
		le.PutUint64(m.mem[testRegs+regsPC:], pc)
		le.PutUint64(m.mem[testCPU+cpuBudget:], 100)
		return m.cpu.Run(m.mem, testCPU, testRegs, kwemu, func() {})
	}
	runAt(vs, func() uint32 { return evFault })  // not mapped: kwemu faults
	m.put(sp, 0xb9000041, 0xd4000001)            // str w1, [x2]; svc #0
	m.mapPage(vs, sp, pteR|pteX)                 // the fault maps it
	le.PutUint64(m.mem[testRegs+8:], 0xd2800040) // movz x0, #2
	le.PutUint64(m.mem[testRegs+16:], vt)
	if ev := runAt(vs, m.kwemuStoresAndNops); ev != evSyscall {
		t.Fatalf("event %d; want the system call after the store", ev)
	}
	m.hot(vt)
	if ev := m.run(vt); ev != evSyscall || m.reg(0) != 2 {
		t.Errorf("after the store: event %d, x0 %d; want a system call with x0 2", ev, m.reg(0))
	}
	before := m.cpu.stats.Translated
	for range threshold + 1 {
		le.PutUint64(m.mem[testRegs+16:], vt+0x800) // stores elsewhere now
		runAt(vs, m.kwemuStoresAndNops)
	}
	if m.cpu.stats.Translated == before {
		t.Error("the code mapped after the fault is never translated")
	}
}

// At the last epoch, a branch to 0x0000ffffffffffff (whose tag would be
// invalidTag) runs no emptied jump cache entry's stale code.
func TestDispatchAtTheLastEpoch(t *testing.T) {
	m := newMachine(t)
	const target = uint64(0xffffffffffff)
	const va, vb = 0x40000000, 0x500000
	a, b := m.page(), m.page()
	m.put(a, 0xd2800020, 0xd4000001) // movz x0, #1; svc #0
	m.put(b, 0xd61f0020)             // br x1
	m.mapPage(va, a, pteR|pteX)
	m.mapPage(vb, b, pteR|pteX)
	m.hot(va)
	if ev := m.run(va); ev != evSyscall || m.reg(0) != 1 {
		t.Fatalf("event %d, x0 %d; want a system call with x0 1", ev, m.reg(0))
	}
	m.unmapPage(va)
	m.cpu.FlushRange(va, va+pageSize) // the entry emptied, its address kept
	for m.cpu.st.misc[miscEpoch] != 0xffff<<48 {
		m.cpu.FlushAll()
	}
	le := binary.LittleEndian
	le.PutUint64(m.mem[testRegs+8:], target)
	le.PutUint64(m.mem[testRegs:], 0)
	le.PutUint64(m.mem[testRegs+regsPC:], vb)
	le.PutUint64(m.mem[testCPU+cpuBudget:], 1<<40)
	m.hot(vb)
	asked := false
	m.cpu.Run(m.mem, testCPU, testRegs, func() uint32 { asked = true; return evFault }, func() {})
	if !asked {
		t.Errorf("a branch to %#x ran translated code (x0 %d); want kwemu's fault", target, m.reg(0))
	}
}

// Code changed under its translation without a flush or IC IVAU (the
// kernel's write): a TLB miss of the translation, whose instruction now
// accesses elsewhere, does not keep Run from making progress.
func TestMissOnChangedCodeProgresses(t *testing.T) {
	m := newMachine(t)
	const va, d1, d2, d3 = 0x400000, 0x600000, 0x700000, 0x800000
	p := m.page()
	m.put(p, 0xf9400020, 0xd4000001) // ldr x0, [x1]; svc #0
	m.mapPage(va, p, pteR|pteX)
	for _, d := range []uint64{d1, d2, d3} {
		m.mapPage(d, m.page(), pteR)
	}
	le := binary.LittleEndian
	le.PutUint64(m.mem[testRegs+8:], d1)
	m.hot(va)
	if ev := m.run(va); ev != evSyscall {
		t.Fatalf("event %d; want a system call", ev)
	}
	m.put(p, 0xf9400040) // ldr x0, [x2]
	le.PutUint64(m.mem[testRegs+8:], d2)
	le.PutUint64(m.mem[testRegs+16:], d3)
	le.PutUint64(m.mem[testRegs+regsPC:], va)
	le.PutUint64(m.mem[testCPU+cpuBudget:], 1000)
	done := make(chan uint32, 1)
	go func() {
		done <- m.cpu.Run(m.mem, testCPU, testRegs, func() uint32 {
			// kwemu runs the instruction it finds: the new load, then
			// the budget left ends.
			le.PutUint64(m.mem[testRegs+regsPC:], le.Uint64(m.mem[testRegs+regsPC:])+4)
			le.PutUint64(m.mem[testCPU+cpuBudget:], le.Uint64(m.mem[testCPU+cpuBudget:])-1)
			return evBudget
		}, func() {})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("Run did not return; budget left %d", le.Uint64(m.mem[testCPU+cpuBudget:]))
	}
}

// A page mapped at two addresses: the first unmapped by a flush of all
// (a large range, or kw_flush_tlb_all), the second run (the page hashed
// again), then unmapped by a flush of its range; the page is refilled
// and mapped at the first address at a fault, without a flush. Its new
// code runs.
func TestCodePageRefilledAfterAnotherMappingsFlush(t *testing.T) {
	for _, c := range []struct {
		name  string
		flush func(m *machine, va uint64)
	}{
		{"a large range", func(m *machine, va uint64) { m.cpu.FlushRange(va, va+(tlbSets+1)*pageSize) }},
		{"all", func(m *machine, va uint64) { m.cpu.FlushAll() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newMachine(t)
			const va, v3 = 0x400000, 0x10000000
			p := m.page()
			m.put(p, 0xd2800020, 0xd4000001) // movz x0, #1; svc #0
			m.mapPage(va, p, pteR|pteX)
			m.mapPage(v3, p, pteR|pteX)
			for _, at := range []uint64{va, v3} {
				m.hot(at)
				if ev := m.run(at); ev != evSyscall || m.reg(0) != 1 {
					t.Fatalf("at %#x: event %d, x0 %d; want a system call with x0 1", at, ev, m.reg(0))
				}
			}
			m.unmapPage(va)
			c.flush(m, va)
			if ev := m.run(v3); ev != evSyscall || m.reg(0) != 1 {
				t.Fatalf("at %#x again: event %d, x0 %d; want a system call with x0 1", uint64(v3), ev, m.reg(0))
			}
			m.unmapPage(v3)
			m.cpu.FlushRange(v3, v3+pageSize)
			m.put(p, 0xd2800040)        // freed and refilled: movz x0, #2
			m.mapPage(va, p, pteR|pteX) // mapped at a fault: no flush
			m.hot(va)
			if ev := m.run(va); ev != evSyscall || m.reg(0) != 2 {
				t.Errorf("the refilled page: event %d, x0 %d; want a system call with x0 2", ev, m.reg(0))
			}
		})
	}
}

// A kernel that remaps a mapped page without a flush (a fault of the
// kernel's) leaves a link from a block of the new page to a block of the
// old one; once that block is dropped, the exits of its code still find
// its record: no panic of the host.
func TestRemapWithoutAFlush(t *testing.T) {
	m := newMachine(t)
	const va, data = 0x400000, 0x600000
	a, b, d := m.page(), m.page(), m.page()
	m.put(a,
		0xd2800020, // movz x0, #1
		0x14000001, // b the next block (linked)
		0xf9400041, // ldr x1, [x2]
		0xd4000001, // svc #0
	)
	m.put(b+8, 0xd503201f, 0xd503201f, 0xd503201f, 0xd2800120, 0xd4000001) // nops; movz x0, #9; svc #0
	m.put(b+0x100, 0xd2800060, 0x17ffffc1)                                 // movz x0, #3; b 0x8
	binary.LittleEndian.PutUint64(m.mem[d:], 0x1234)
	m.mapPage(data, d, pteR)
	binary.LittleEndian.PutUint64(m.mem[testRegs+8*2:], data)
	m.mapPage(va, a, pteR|pteX)
	m.hot(va)
	m.hot(va + 8)
	for range 2 {
		if ev := m.run(va); ev != evSyscall || m.reg(1) != 0x1234 {
			t.Fatalf("event %d, x1 %#x; want a system call with x1 0x1234", ev, m.reg(1))
		}
	}
	m.mapPage(va, b, pteR|pteX)          // no flush: the kernel's fault
	m.cpu.FlushRange(0x900000, 0x901000) // an unrelated flush
	m.hot(va + 0x100)
	m.run(va + 0x100)
	m.cpu.FlushAll()
	m.run(va + 8)
	// The dropped block's code misses the TLB; at its pc the page now
	// holds a NOP, which kwemu runs.
	le := binary.LittleEndian
	le.PutUint64(m.mem[testRegs+8:], 0)
	le.PutUint64(m.mem[testRegs+regsPC:], va+0x100)
	le.PutUint64(m.mem[testCPU+cpuBudget:], 1000)
	if ev := m.cpu.Run(m.mem, testCPU, testRegs, m.kwemuStoresAndNops, func() {}); ev != evSyscall || m.reg(0) != 9 {
		t.Errorf("event %d, x0 %d; want a system call with x0 9", ev, m.reg(0))
	}
}

// A block whose first instruction is kwemu's has a record without code;
// after each flush it is made again. Those records do not pile up (only
// records with code stay until the arena is reset, for exits from it).
func TestRecordsWithoutCodeDoNotPileUp(t *testing.T) {
	m := newMachine(t)
	const va = 0x400000
	p := m.page()
	m.put(p, 0xd50b7520, 0xd4000001) // ic ivau, x0; svc #0
	m.mapPage(va, p, pteR|pteX)
	le := binary.LittleEndian
	run := func() {
		le.PutUint64(m.mem[testRegs+regsPC:], va)
		le.PutUint64(m.mem[testCPU+cpuBudget:], 1000)
		if ev := m.cpu.Run(m.mem, testCPU, testRegs, m.kwemuStoresAndNops, func() {}); ev != evSyscall {
			t.Fatalf("event %d; want a system call", ev)
		}
	}
	for range 10 {
		run()
	}
	before := len(m.cpu.blocks)
	for range 1000 {
		m.cpu.FlushAll()
		run()
	}
	if after := len(m.cpu.blocks); after > before+2 {
		t.Errorf("%d block records after 1000 flushes, %d before", after, before)
	}
}

// Code that runs at ever new addresses and starts with an instruction
// kwemu runs leaves records without code, which take no arena space:
// past maxBlocks of them the arena is reset all the same.
func TestRecordsAreBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("makes maxBlocks records")
	}
	m := newMachine(t)
	p := m.page()
	m.put(p, 0xd50b7520, 0xd4000001) // ic ivau, x0; svc #0
	le := binary.LittleEndian
	const base = 0x10000000
	for i := range maxBlocks + 10 {
		va := uint64(base + i*pageSize)
		m.mapPage(va, p, pteR|pteX)
		m.hot(va)
		le.PutUint64(m.mem[testRegs+regsPC:], va)
		le.PutUint64(m.mem[testCPU+cpuBudget:], 100)
		if ev := m.cpu.Run(m.mem, testCPU, testRegs, m.kwemuStoresAndNops, func() {}); ev != evSyscall {
			t.Fatalf("at %#x: event %d; want a system call", va, ev)
		}
	}
	if n := len(m.cpu.blocks); n > maxBlocks {
		t.Errorf("%d block records; want at most %d", n, maxBlocks)
	}
	if m.cpu.stats.Resets == 0 {
		t.Error("no arena reset")
	}
}

// A dropped record without code waits for its slot to serve again; an
// arena reset in between takes it back with the others.
func TestFreeRecordsAcrossAnArenaReset(t *testing.T) {
	m := newMachine(t)
	const va, vb = 0x400000, 0x500000
	a, b, c := m.page(), m.page(), m.page()
	m.put(a, 0xd50b7520, 0xd50b7520, 0xd4000001) // ic ivau, x0 (twice); svc #0
	m.put(b, 0xd2800040, 0xd4000001)             // movz x0, #2; svc #0
	m.put(c, 0xd2800060, 0xd4000001)             // movz x0, #3; svc #0
	le := binary.LittleEndian
	runAt := func(pc uint64) uint32 {
		m.hot(pc)
		le.PutUint64(m.mem[testRegs+regsPC:], pc)
		le.PutUint64(m.mem[testCPU+cpuBudget:], 100)
		return m.cpu.Run(m.mem, testCPU, testRegs, m.kwemuStoresAndNops, func() {})
	}
	m.mapPage(va, a, pteR|pteX)
	runAt(va)
	runAt(va + 4) // two records without code
	m.mapPage(va, b, pteR|pteX)
	m.cpu.FlushAll()
	if ev := runAt(va); ev != evSyscall || m.reg(0) != 2 {
		t.Fatalf("event %d, x0 %d; want a system call with x0 2", ev, m.reg(0))
	}
	if len(m.cpu.freeBlocks) == 0 {
		t.Fatal("no free record: the test does not test what it says")
	}
	m.cpu.arena.fill() // the next block resets it
	m.mapPage(vb, c, pteR|pteX)
	if ev := runAt(vb); ev != evSyscall || m.reg(0) != 3 {
		t.Fatalf("after the reset: event %d, x0 %d; want a system call with x0 3", ev, m.reg(0))
	}
	m.cpu.FlushAll()
	if ev := runAt(va); ev != evSyscall || m.reg(0) != 2 {
		t.Errorf("event %d, x0 %d; want a system call with x0 2", ev, m.reg(0))
	}
}

// A flush of a range empties the entries of its pages to tags that match
// nothing and pages of 0: an access the processor speculates through an
// emptied entry reads no page of the host (tlbCheck).
func TestFlushRangeEmptiesEntriesToNoPage(t *testing.T) {
	m := newMachine(t)
	const vpn = 0x400
	m.cpu.setTLB(vpn, 0x7000, false)
	m.cpu.setTLB(vpn, 0x7000, true)
	m.cpu.FlushRange(vpn<<12, vpn<<12+pageSize)
	for w, e := range m.cpu.st.tlb[tlbIndex(vpn)] {
		if e != [4]uint64{invalidTag, 0, invalidTag, 0} {
			t.Errorf("way %d holds %#x; want it empty, its pages 0", w, e)
		}
	}
}

// A page that is not on a page boundary (a kernel's phys_base that is
// not; then no page is) goes into no TLB entry: an access through it,
// which would insert its offset into the page's address, is kwemu's.
func TestAccessToAPageOffItsBoundary(t *testing.T) {
	m := newMachine(t)
	const va, data = 0x400000, 0x500000
	code, d := m.page(), m.page()
	m.put(code, 0xa9400c02, 0xd4000001) // ldp x2, x3, [x0]; svc #0
	m.mapPage(va, code, pteR|pteX)
	m.mapPage(data, d, pteR|pteW)
	le := binary.LittleEndian
	le.PutUint64(m.mem[testCPU+cpuPhysBase:], 0x800)
	// The page tables are read at phys_base too: move them.
	copy(m.mem[0x800+testRoot:], append([]byte(nil), m.mem[testRoot:testPages+0x10000]...))
	m.hot(va)
	le.PutUint64(m.mem[testRegs:], data)
	le.PutUint64(m.mem[testRegs+regsPC:], va)
	le.PutUint64(m.mem[testCPU+cpuBudget:], 100)
	asked := false
	m.cpu.Run(m.mem, testCPU, testRegs, func() uint32 { asked = true; return evFault }, func() {})
	if !asked {
		t.Error("the access did not go to kwemu")
	}
	for i := range m.cpu.st.tlb {
		for w, e := range m.cpu.st.tlb[i] {
			if (e[0] != invalidTag && e[1]&(pageSize-1) != 0) || (e[2] != invalidTag && e[3]&(pageSize-1) != 0) {
				t.Errorf("set %d way %d holds a page off its boundary: %#x", i, w, e)
			}
		}
	}
}

// An arena reset leaves no jump cache address pointing into the code it
// will reuse.
func TestArenaResetEmptiesJumpAddresses(t *testing.T) {
	m := newMachine(t)
	const va = 0x400000
	p := m.page()
	m.put(p, 0xd2800020, 0xd4000001) // movz x0, #1; svc #0
	m.mapPage(va, p, pteR|pteX)
	m.hot(va)
	m.run(va)
	m.cpu.resetArena()
	for i, e := range m.cpu.st.jump {
		if e[1] != 0 {
			t.Fatalf("jump entry %d still points at %#x", i, e[1])
		}
	}
}

// With a phys_base off a page boundary, no page is translated from or
// put in the TLB (block records and the TLB name whole pages): kwemu
// runs it all, and code the kernel changes runs changed.
func TestPhysBaseOffAPageBoundary(t *testing.T) {
	m := newMachine(t)
	const va = 0x400000
	p := m.page()
	m.mapPage(va, p, pteR|pteX)
	le := binary.LittleEndian
	le.PutUint64(m.mem[testCPU+cpuPhysBase:], 0x800)
	copy(m.mem[0x800+testRoot:], append([]byte(nil), m.mem[testRoot:testPages+0x10000]...))
	m.put(p+0x800, 0xd2800020, 0xd4000001) // the page at phys_base 0x800: movz x0, #1; svc #0
	run := func() {
		t.Helper()
		m.hot(va)
		le.PutUint64(m.mem[testRegs+regsPC:], va)
		le.PutUint64(m.mem[testCPU+cpuBudget:], 100)
		if ev := m.cpu.Run(m.mem, testCPU, testRegs, m.kwemuStoresAndNops, func() {}); ev != evSyscall {
			t.Fatalf("event %d; want a system call", ev)
		}
	}
	for range threshold + 1 {
		run()
	}
	if m.reg(0) != 1 {
		t.Fatalf("x0 %d; want 1", m.reg(0))
	}
	m.put(p+0x800, 0xd2800040) // the kernel's write: movz x0, #2
	run()
	if m.reg(0) != 2 {
		t.Errorf("x0 %d after the code changed; want 2", m.reg(0))
	}
	if st := m.cpu.Stats(); st.Translated != 0 {
		t.Errorf("%d blocks translated from a page off its boundary", st.Translated)
	}
}
