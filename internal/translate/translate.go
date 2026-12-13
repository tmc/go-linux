package translate

import "fmt"

// Translation of one block of guest code into host code.
//
// A block is straight-line guest code inside one page: at most
// maxBlock instructions, ending after the first branch or SVC, or
// before the first instruction kwemu has to run. Its code:
//
//	charge the block's instructions; if that leaves the budget
//	negative: exit (stubBudget, with the block's host address)
//	each instruction, translated
//	the end: a branch through the jump cache (dispatch, which checks the
//	interrupt word) to the next pc, a branch back to the block's start
//	after a check of the interrupt word (stubLoopIRQ if set), or an exit
//
// Out-of-line code follows the body; what is the same for every block
// is in the stubs. A load or store whose TLB set's first way misses
// looks at the second way out of line; on a miss of that too it exits
// (stubMiss) with the access's host address, which sites maps to the
// instruction. Go then refunds the charge of the instructions the block
// did not retire: all of them for stubBudget, from the access on for a
// TLB miss.

const maxBlock = 64

const pageSize = 4096

// Runtime stubs a block branches to.
const (
	stubExit     = iota // x16 = reason, x17 = pc: store the state, return to Go
	stubDispatch        // x17 = pc: continue at its translation, or exit
	stubBudget          // x17 = the block's host address: exitBudget
	stubLoopIRQ         // x17 = the block's host address: exitLoopIRQ
	stubMiss            // x17 = an access's host address: exitMiss
	stubUnlinked        // x17 = a link slot: dispatch to its pc and link it
	numStubs
)

type stubRef struct {
	at   int // word index of the B
	stub int
}

type builder struct {
	a    asm
	refs []stubRef
	// cold holds out-of-line code, emitted after the body: each is called
	// with the word index its branch must reach.
	cold  []coldCode
	sites []uint32 // accesses: word index << 8 | instruction index
	links []linkRef
	pc    uint64 // the block's first instruction
	n     int    // its instructions
	k     int    // the instruction being translated
}

type coldCode struct {
	branch int // word index of the branch to patch
	emit   func(b *builder)
}

// translation is the host code of the guest code at a pc.
type translation struct {
	words []uint32 // host code
	refs  []stubRef
	n     int      // guest instructions; 0: the first one is kwemu's
	sites []uint32 // its loads and stores: word index << 8 | instruction index
	links []linkRef
}

// linkRef is an exit to a pc of the block's own page, through a link
// slot (CPU.links): the MOVZ and MOVK at word at take the slot's number
// when the block is placed. Its code:
//
//	MOVZ x17, #slot & 0xffff; MOVK x17, #slot >> 16, LSL #16
//	LDR x16, [x25, #miscLinks]; ADD x16, x16, x17, LSL #4
//	LDR x16, [x16]; BR x16
//
// A slot holds the address of its pc's translation once linked, of the
// unlinked stub before. A link is never undone: the blocks of one
// virtual page translated from one linear page are checked, made valid
// again, and dropped together (cpu.go: lookup, dropPage, dropVPage), so
// a block that runs has live targets; an arena reset drops the slots
// with the code.
type linkRef struct {
	at int
	pc uint64
}

// translateBlock translates the guest instructions insns, which start
// at pc and stay in one page.
func translateBlock(pc uint64, insns []uint32) translation {
	var ds []insn
	for _, w := range insns {
		i := decode(w)
		if i.op == opFallback {
			break
		}
		ds = append(ds, i)
		if endsBlock(i.op) || len(ds) == maxBlock {
			break
		}
	}
	if len(ds) == 0 {
		return translation{}
	}
	b := &builder{pc: pc, n: len(ds)}
	b.prologue()
	ended := false
	for k, i := range ds {
		b.k = k
		ended = b.insn(i)
	}
	if !ended {
		b.jumpTo(pc + 4*uint64(len(ds)))
	}
	for len(b.cold) > 0 {
		c := b.cold[0]
		b.cold = b.cold[1:]
		b.a.patch(c.branch, b.a.pos())
		c.emit(b)
	}
	return translation{words: b.a.w, refs: b.refs, n: len(ds), sites: b.sites, links: b.links}
}

func endsBlock(o op) bool {
	switch o {
	case opB, opBCond, opCB, opTB, opBR, opSVC:
		return true
	}
	return false
}

// later records a branch just emitted, to code emitted after the body.
func (b *builder) later(emit func(b *builder)) {
	b.cold = append(b.cold, coldCode{branch: b.a.pos() - 1, emit: emit})
}

func (b *builder) toStub(stub int) {
	b.refs = append(b.refs, stubRef{at: b.a.pos(), stub: stub})
	b.a.b(0)
}

// exit returns to Go with reason, at the guest pc.
func (b *builder) exit(reason uint32, pc uint64) {
	b.a.movConst(t1, pc)
	b.a.movz(t0, reason, 0)
	b.toStub(stubExit)
}

// jumpTo continues at the guest pc: the block's own start (a loop)
// after a check of the interrupt word, a pc of the block's page through
// a link slot (after a check of the interrupt word for a pc below the
// block's), anything else through the jump cache.
func (b *builder) jumpTo(pc uint64) {
	switch {
	case pc == b.pc:
		b.loopBack()
	case pc>>12 == b.pc>>12:
		if pc < b.pc {
			// A cycle of linked blocks has a branch back: there it
			// sees the interrupt word, as dispatch would.
			b.a.ldrImm(3, t0, regS, 8*miscIRQ)
			b.a.ldrImm(2, t0, t0, 0)
			b.a.cbnz(false, t0, 0)
			b.later(func(b *builder) {
				b.a.movConst(t1, pc)
				b.toStub(stubDispatch)
			})
		}
		b.links = append(b.links, linkRef{at: b.a.pos(), pc: pc})
		b.a.movz(t1, 0, 0)
		b.a.movk(t1, 0, 1)
		b.a.ldrImm(3, t0, regS, 8*miscLinks)
		b.a.addReg(t0, t0, t1, 4)
		b.a.ldrImm(3, t0, t0, 0)
		b.a.br(t0)
	default:
		b.a.movConst(t1, pc)
		b.toStub(stubDispatch)
	}
}

// loopBack branches to the block's start, or exits through stubLoopIRQ
// if the interrupt word is set.
func (b *builder) loopBack() {
	b.a.ldrImm(3, t0, regS, 8*miscIRQ)
	b.a.ldrImm(2, t0, t0, 0)
	b.a.cbnz(false, t0, 2)
	b.a.b(-b.a.pos())
	b.blockExit(stubLoopIRQ)
}

// blockExit exits through stub with the block's host address in x17.
func (b *builder) blockExit(stub int) {
	b.a.adr(t1, -b.a.pos())
	b.toStub(stub)
}

func (b *builder) prologue() {
	b.a.subImm(regBudget, regBudget, uint64(b.n))
	b.a.tbnz(regBudget, 63, 0)
	b.later(func(b *builder) { b.blockExit(stubBudget) })
}

// insnPC is the guest address of the instruction being translated.
func (b *builder) insnPC() uint64 { return b.pc + 4*uint64(b.k) }

// load puts guest register g (0-30, or guestSP) in a host register:
// its home, or scratch s loaded from the state.
func (b *builder) load(g uint32, s reg) reg {
	if h := home[g]; h != noHome {
		return h
	}
	b.a.ldur(s, regS, slot(g))
	return s
}

// dest is the host register an instruction writes guest register g
// through: its home, or scratch s (stored with store afterwards).
func dest(g uint32, s reg) reg {
	if h := home[g]; h != noHome {
		return h
	}
	return s
}

// store writes s back to guest register g if g has no home.
func (b *builder) store(g uint32, s reg) {
	if home[g] == noHome {
		b.a.stur(s, regS, slot(g))
	}
}

// setReg sets guest register g (not 31) to the host register r.
func (b *builder) setReg(g uint32, r reg) {
	if h := home[g]; h != noHome {
		if h != r {
			b.a.movReg(h, r)
		}
		return
	}
	b.a.stur(r, regS, slot(g))
}

// insn translates one instruction and says whether it ended the block.
func (b *builder) insn(i insn) bool {
	switch i.op {
	case opCopy:
		b.copyInsn(i)
	case opNOP:
	case opADR:
		if i.rt != 31 {
			v := b.insnPC() + uint64(i.off)
			if i.page {
				v = b.insnPC()&^0xfff + uint64(i.off)
			}
			r := dest(i.rt, t0)
			b.a.movConst(r, v)
			b.store(i.rt, r)
		}
	case opMRS:
		if i.rt != 31 {
			r := dest(i.rt, t0)
			switch i.sys {
			case sysTPIDR:
				b.a.ldrImm(3, r, regS, 8*miscTPIDR)
			case sysNZCV:
				b.a.mrsNZCV(r)
			case sysConst:
				b.a.movConst(r, i.constVal)
			}
			b.store(i.rt, r)
		}
	case opMSR:
		r := zr
		if i.rt != 31 {
			r = b.load(i.rt, t0)
		}
		switch i.sys {
		case sysTPIDR:
			b.a.strImm(3, r, regS, 8*miscTPIDR)
		case sysNZCV:
			b.a.msrNZCV(r)
		}
	case opLoadStore:
		b.loadStore(i)
	case opDCZVA:
		b.dcZVA(i)
	case opB:
		target := b.insnPC() + uint64(i.off)
		if i.link {
			b.a.movConst(home[30], b.insnPC()+4)
		}
		b.jumpTo(target)
		return true
	case opBCond:
		taken := b.insnPC() + uint64(i.off)
		b.a.bcond(i.cond, 0)
		b.later(func(b *builder) { b.jumpTo(taken) })
		b.jumpTo(b.insnPC() + 4)
		return true
	case opCB, opTB:
		taken := b.insnPC() + uint64(i.off)
		r := zr
		if i.rt != 31 {
			r = b.load(i.rt, t2)
		}
		switch {
		case i.op == opCB && i.nonzero:
			b.a.cbnz(i.is64, r, 0)
		case i.op == opCB:
			b.a.cbz(i.is64, r, 0)
		case i.nonzero:
			b.a.tbnz(r, i.bit, 0)
		default:
			b.a.tbz(r, i.bit, 0)
		}
		b.later(func(b *builder) { b.jumpTo(taken) })
		b.jumpTo(b.insnPC() + 4)
		return true
	case opBR:
		if i.rn == 31 {
			b.a.movz(t1, 0, 0)
		} else if h := home[i.rn]; h != noHome {
			b.a.movReg(t1, h)
		} else {
			b.a.ldur(t1, regS, slot(i.rn))
		}
		if i.link {
			b.a.movConst(home[30], b.insnPC()+4)
		}
		b.toStub(stubDispatch)
		return true
	case opSVC:
		b.exit(exitSyscall, b.insnPC()+4)
		return true
	default:
		panic(fmt.Sprintf("translate: op %d in a block", i.op))
	}
	return false
}

// copyInsn emits a data-processing instruction as it is, with each
// register field pointing at the register's home or at a scratch
// register that holds it.
func (b *builder) copyInsn(i insn) {
	w := i.word
	scratch := [...]reg{t0, t1, t2, t3}
	// Guest registers without a home: the scratch register of each, and
	// whether any field reads or writes it.
	var sc [32]reg
	var reads, writes [32]bool
	var order []uint32
	guest := func(f field) (uint32, bool) {
		g := w >> f.shift & 31
		return g, g != 31 || f.sp // 31 without sp is XZR
	}
	for _, f := range i.fields {
		g, ok := guest(f)
		if !ok || home[g] != noHome {
			continue
		}
		if !reads[g] && !writes[g] {
			sc[g] = scratch[len(order)]
			order = append(order, g)
		}
		reads[g] = reads[g] || f.read
		writes[g] = writes[g] || f.write
	}
	for _, g := range order {
		if reads[g] {
			b.a.ldur(sc[g], regS, slot(g))
		}
	}
	for _, f := range i.fields {
		g, ok := guest(f)
		if !ok {
			continue
		}
		h := home[g]
		if h == noHome {
			h = sc[g]
		}
		w = w&^(31<<f.shift) | uint32(h)<<f.shift
	}
	b.a.emit(w)
	for _, g := range order {
		if writes[g] {
			b.a.stur(sc[g], regS, slot(g))
		}
	}
}

// loadStore emits a general-register load or store: the address, the
// TLB check, the access through the host address, and the writeback.
func (b *builder) loadStore(i insn) {
	pc := b.insnPC()
	bytes := int64(1) << i.size
	total := bytes
	if i.pair {
		total *= 2
	}
	// t0 = the address of the first byte.
	switch i.mode {
	case modeLiteral:
		b.a.movConst(t0, pc+uint64(i.off))
	case modeReg:
		base := b.load(i.rn, t3)
		idx := zr
		if i.rm != 31 {
			idx = b.load(i.rm, t2)
		}
		// ADD Xd, Xn, Rm, <extend> #amount
		b.a.emit(0x8b200000 | uint32(idx)<<16 | i.option<<13 | i.amount<<10 | uint32(base)<<5 | uint32(t0))
	default:
		base := b.load(i.rn, t3)
		if i.mode == modePost {
			b.addConst(t0, base, 0)
		} else {
			b.addConst(t0, base, i.imm)
		}
	}
	b.tlbCheck(!i.load, total)
	// The access: t1 is the host address of t0's page.
	if i.pair {
		r1, r2 := b.dataRegs(i, t2, t3)
		b.a.insertPageOffset(t1, t0)
		// opc V 101 0 010 L imm7=0 Rt2 Rn Rt
		b.a.emit(i.form | 0x29000000 | uint32(r2)<<10 | uint32(t1)<<5 | uint32(r1))
		if i.load && !i.simd {
			if i.rt != 31 {
				b.store(i.rt, r1)
			}
			if i.rt2 != 31 {
				b.store(i.rt2, r2)
			}
		}
	} else {
		// The offset in the page apart (it depends on t0 only, so the
		// access waits for no more than the page): t2.
		b.a.pageOffset(t2, t0)
		r1, _ := b.dataRegs(i, t3, t3)
		// size 111 V 00 opc 1 Rm 011 0 10 Rn Rt
		b.a.emit(i.form | 0x38206800 | uint32(t2)<<16 | uint32(t1)<<5 | uint32(r1))
		if i.load && !i.simd && i.rt != 31 {
			b.store(i.rt, r1)
		}
	}
	// Writeback.
	switch i.mode {
	case modePre:
		b.setReg(i.rn, t0)
	case modePost:
		b.addConst(t0, t0, i.imm)
		b.setReg(i.rn, t0)
	}
}

// tlbCheck emits the TLB check of an access of total bytes at t0 (a
// store if write) and leaves the entry's page in t1: the host address of
// t0's page, which the access adds t0's offset in its page to. The entry
// is indexed by the first byte's page (tlbIndex) and tagged with the
// last byte's (t2). A miss of the first way looks at the second, out of
// line, and goes back to the access or exits (stubMiss) with the
// access's host address.
//
// While the processor speculates past a mispredicted tag check, t1 is
// another entry's page: one of the guest's memory, or 0 for an emptied
// entry; the offset keeps the access within that page (and the bytes
// after it), never at an address the guest chose.
func (b *builder) tlbCheck(write bool, total int64) {
	woff := int64(tlbOffset)
	if write {
		woff += 16
	}
	b.a.addImm(t2, t0, uint64(total-1))
	b.a.tlbIndexCode()
	b.a.addReg(t1, regS, t1, 6)
	b.a.ldpX(t3, t1, t1, woff)
	b.a.eorLSR(t3, t3, t2, 12)
	b.a.cbnz(true, t3, 0)
	access := b.a.pos()
	b.sites = append(b.sites, uint32(access)<<8|uint32(b.k))
	b.later(func(b *builder) {
		// The set's address is gone (x17 holds the first way's page):
		// again, and the second way 32 bytes on.
		b.a.tlbIndexCode()
		b.a.addReg(t1, regS, t1, 6)
		b.a.ldpX(t3, t1, t1, woff+32)
		b.a.eorLSR(t3, t3, t2, 12)
		b.a.cbz(true, t3, access-b.a.pos())
		b.a.adr(t1, access-b.a.pos())
		b.toStub(stubMiss)
	})
}

// dcZVA emits DC ZVA: zero the 64 bytes at Xt rounded down to 64.
func (b *builder) dcZVA(i insn) {
	base := zr
	if i.rt != 31 {
		base = b.load(i.rt, t3)
	}
	// AND Xd, Xn, #~63
	b.a.emit(0x927ae400 | uint32(base)<<5 | uint32(t0))
	b.tlbCheck(true, 64)
	b.a.insertPageOffset(t1, t0)
	for off := int64(0); off < 64; off += 16 {
		b.a.stpX(zr, zr, t1, off)
	}
}

// dataRegs gives the host registers of a load's or store's data
// registers: their homes, or s1 and s2 (loaded from the state for a
// store). Register 31 is XZR.
func (b *builder) dataRegs(i insn, s1, s2 reg) (reg, reg) {
	pick := func(g uint32, s reg) reg {
		if i.simd {
			return reg(g) // V registers are the host's
		}
		if g == 31 {
			return zr
		}
		if i.load {
			return dest(g, s)
		}
		return b.load(g, s)
	}
	r1 := pick(i.rt, s1)
	r2 := zr
	if i.pair {
		r2 = pick(i.rt2, s2)
	}
	return r1, r2
}

// addConst emits d = n + v (n is not SP).
func (b *builder) addConst(d, n reg, v int64) {
	switch {
	case v >= 0 && v < 1<<12:
		b.a.addImm(d, n, uint64(v))
	case v < 0 && v > -(1<<12):
		b.a.subImm(d, n, uint64(-v))
	default:
		// Only unsigned offsets reach here (up to 2^15 for 8-byte
		// loads); 0x1000-aligned parts and the rest.
		if v < 0 || v >= 1<<24 {
			panic(fmt.Sprintf("translate: offset %d", v))
		}
		b.a.addImm(d, n, uint64(v)&^0xfff)
		if v&0xfff != 0 {
			b.a.addImm(d, d, uint64(v)&0xfff)
		}
	}
}
