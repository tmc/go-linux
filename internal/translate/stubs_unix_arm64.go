//go:build darwin || linux

package translate

// The runtime stubs at the start of the arena (state.go has the
// registers and the layout).
//
// entry (from enter: x25 = S, x26 = budget, x27 = the block): load the
// guest registers and NZCV from the state, and the V registers from
// struct kw_regs (at miscVRegs), and branch to the block.
//
// exit (x16 = reason, x17 = pc): store the guest registers, NZCV,
// reason and pc in the state, the V registers in struct kw_regs, and
// return to enter.
//
// dispatch (x17 = guest pc): exit with exitIRQ if the interrupt word
// is set; branch to pc's translation if pc is word-aligned and below
// 2^48 and the jump cache has it in the current epoch, else exit with
// exitLookup.
//
// unlinked (x17 = a link slot's number): what a link slot holds until
// its block is linked: dispatch to the slot's pc, and on a hit link the
// slot to the translation (store its address in the slot).
//
// budget, loopIRQ, miss (x17 = a block's host address, or an access's
// for miss): exit with exitBudget, exitLoopIRQ, exitMiss.
//
// No stub changes the flags.

// homes in the order the stubs load and store them: pairs at slot(g).
var homePairs = [][2]uint32{
	{0, 1}, {2, 3}, {4, 5}, {6, 7}, {8, 9}, {10, 11}, {12, 13}, {14, 15}, {19, 20}, {21, 22},
}

var homeSingles = []uint32{23, 30}

// stubCode returns the stubs' code, the index of entry, and the index of
// each stub.
func stubCode() (words []uint32, entry int, offs [numStubs]int) {
	var a asm
	regs := func() { a.subImm(t0, regS, 256) }

	// entry
	entry = a.pos()
	a.strImm(3, 30, regS, 8*miscHostLR)
	regs()
	for _, p := range homePairs {
		a.ldpX(reg(p[0]), reg(p[1]), t0, 8*int64(p[0]))
	}
	for _, g := range homeSingles {
		a.ldrImm(3, reg(g), t0, 8*uint64(g))
	}
	vregs := func() { a.ldrImm(3, t0, regS, 8*miscVRegs) }
	vregs()
	for q := uint32(0); q < 32; q += 2 {
		a.ldpQ(q, q+1, t0, 16*int64(q))
	}
	a.ldrImm(3, t0, regS, 8*miscNZCV)
	a.msrNZCV(t0)
	a.br(t3)

	// exit
	offs[stubExit] = a.pos()
	a.strImm(3, t0, regS, 8*miscReason)
	a.strImm(3, t1, regS, 8*miscPC)
	a.mrsNZCV(t0)
	a.strImm(3, t0, regS, 8*miscNZCV)
	regs()
	for _, p := range homePairs {
		a.stpX(reg(p[0]), reg(p[1]), t0, 8*int64(p[0]))
	}
	for _, g := range homeSingles {
		a.strImm(3, reg(g), t0, 8*uint64(g))
	}
	vregs()
	for q := uint32(0); q < 32; q += 2 {
		a.stpQ(q, q+1, t0, 16*int64(q))
	}
	a.ldrImm(3, 30, regS, 8*miscHostLR)
	a.ret()

	// dispatch, unlinked: the same lookup; unlinked first takes the pc
	// from the link slot x17 numbers, and on a hit stores the
	// translation's address in the slot.
	for _, link := range []bool{false, true} {
		if link {
			offs[stubUnlinked] = a.pos()
			a.ldrImm(3, t2, regS, 8*miscLinks)
			a.addReg(t2, t2, t1, 4)
			a.strImm(3, t2, regS, 8*miscLinkSlot)
			a.ldrImm(3, t1, t2, 8)
		} else {
			offs[stubDispatch] = a.pos()
		}
		a.ldrImm(3, t0, regS, 8*miscIRQ)
		a.ldrImm(2, t0, t0, 0)
		irq := a.pos()
		a.cbnz(false, t0, 0)
		// A pc of 2^48 or more, or not word-aligned, has no translation,
		// and its tag (state.go, jumpTag) could be another's: bits 48-63
		// mix with the epoch's (an old epoch's entry would match), and
		// an aligned pc's tag has bits 0-1 clear, so that none is
		// invalidTag. Go looks it up (and kwemu faults).
		a.andHighOrLow(t0, t1)
		high := a.pos()
		a.cbnz(true, t0, 0)
		slotOf := func(way bool) { // t0 = the entry of pc in a way
			a.eorLSR(t0, t1, t1, jumpFold)
			a.ubfx(t0, t0, 2, jumpBits)
			if way {
				a.eorBit(t0, t0, jumpWayBit)
			}
			a.addReg(t0, regS, t0, 4)
			a.addImm(t0, t0, jumpOffset&^0xfff)
		}
		hit := func() {
			a.ldrImm(3, t0, t0, jumpOffset&0xfff+8)
			if link {
				a.ldrImm(3, t2, regS, 8*miscLinkSlot)
				a.strImm(3, t0, t2, 0)
			}
			a.br(t0)
		}
		a.ldrImm(3, t2, regS, 8*miscEpoch)
		a.eorLSR(t2, t2, t1, 0) // t2 = the tag pc has
		slotOf(false)
		a.ldrImm(3, t3, t0, jumpOffset&0xfff)
		a.eorLSR(t3, t3, t2, 0)
		second := a.pos()
		a.cbnz(true, t3, 0)
		hit()
		a.patch(second, a.pos())
		slotOf(true)
		a.ldrImm(3, t3, t0, jumpOffset&0xfff)
		a.eorLSR(t3, t3, t2, 0)
		miss := a.pos()
		a.cbnz(true, t3, 0)
		hit()
		a.patch(miss, a.pos())
		a.patch(high, a.pos())
		a.movz(t0, exitLookup, 0)
		a.b(offs[stubExit] - a.pos())
		a.patch(irq, a.pos())
		a.movz(t0, exitIRQ, 0)
		a.b(offs[stubExit] - a.pos())
	}

	// budget, loopIRQ
	offs[stubBudget] = a.pos()
	a.movz(t0, exitBudget, 0)
	a.b(offs[stubExit] - a.pos())
	offs[stubLoopIRQ] = a.pos()
	a.movz(t0, exitLoopIRQ, 0)
	a.b(offs[stubExit] - a.pos())

	// miss
	offs[stubMiss] = a.pos()
	a.movz(t0, exitMiss, 0)
	a.b(offs[stubExit] - a.pos())
	return a.w, entry, offs
}
