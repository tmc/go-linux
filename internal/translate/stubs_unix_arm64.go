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
	// The guest's FPCR and FPSR back into struct kw_regs and the host's
	// back into the host's, if stubFPLoad swapped them. A write of either
	// is dear: only where they differ (mostly both are 0).
	a.ldrImm(3, t1, regS, 8*miscFPState)
	notLoaded := a.pos()
	a.cbz(true, t1, 0)
	restore := func(mrs, msr func(reg), host int, off int64) {
		mrs(t1)
		a.sturW(t1, t0, off)
		a.ldrImm(3, t2, regS, 8*uint64(host))
		a.eorLSR(t1, t1, t2, 0)
		same := a.pos()
		a.cbz(true, t1, 0)
		msr(t2)
		a.patch(same, a.pos())
	}
	restore(a.mrsFPCR, a.msrFPCR, miscHostFPCR, regsFPCR-regsV)
	restore(a.mrsFPSR, a.msrFPSR, miscHostFPSR, regsFPSR-regsV)
	a.strImm(3, zr, regS, 8*miscFPState)
	a.patch(notLoaded, a.pos())
	a.ldrImm(3, 30, regS, 8*miscHostLR)
	a.ret()

	// dispatch, unlinked: the same lookup; unlinked first takes the pc
	// from the link slot x17 numbers, and on a hit stores the
	// translation's address in the slot.
	for _, link := range []bool{false, true} {
		// Each starts a cache line: dispatch is the hottest of the stubs,
		// and where it falls among fetch blocks shows in every indirect
		// branch (padding after the B or RET before it, never run).
		for a.pos()%16 != 0 {
			a.emit(0xd503201f) // NOP
		}
		if link {
			offs[stubUnlinked] = a.pos()
			a.addReg(t2, regS, t1, 3) // x17: the slot's linkIndex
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
				// Link the slot, and note it for Go, which undoes the
				// links to another page (CPU.drainLinked); past
				// linkedRing, miscLinked stays there and Go undoes them
				// all.
				a.ldrImm(3, t2, regS, 8*miscLinkSlot)
				a.strImm(3, t0, t2, 0)
				a.ldrImm(3, t3, regS, 8*miscLinked)
				full := a.pos()
				a.tbnz(t3, linkedBits, 0)
				a.addReg(t1, regS, t3, 3)
				a.addImm(t1, t1, linkedOffset&^0xfff)
				a.strImm(3, t2, t1, linkedOffset&0xfff)
				a.addImm(t3, t3, 1)
				a.strImm(3, t3, regS, 8*miscLinked)
				a.patch(full, a.pos())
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
	offs[stubStep] = a.pos()
	a.movz(t0, exitStep, 0)
	a.b(offs[stubExit] - a.pos())

	// fpLoad (x17 = the address to return to): the guest's FPCR (the
	// bits kwemu keeps: no trap enables) and FPSR into the host's, whose
	// own the state keeps meanwhile; writes only where they differ.
	// Uses x16, x24, x27; leaves the flags alone.
	offs[stubFPLoad] = a.pos()
	a.ldrImm(3, t2, regS, 8*miscVRegs)
	load := func(mrs, msr func(reg), host int, off int64, mask bool) {
		mrs(t0)
		a.strImm(3, t0, regS, 8*uint64(host))
		a.ldurW(t3, t2, off)
		if mask {
			a.andW(t3, t3, fpcrBits)
		}
		a.eorLSR(t0, t0, t3, 0)
		same := a.pos()
		a.cbz(true, t0, 0)
		msr(t3)
		a.patch(same, a.pos())
	}
	load(a.mrsFPCR, a.msrFPCR, miscHostFPCR, regsFPCR-regsV, true)
	load(a.mrsFPSR, a.msrFPSR, miscHostFPSR, regsFPSR-regsV, false)
	a.movz(t0, 1, 0)
	a.strImm(3, t0, regS, 8*miscFPState)
	a.br(t1)

	// miss
	offs[stubMiss] = a.pos()
	a.movz(t0, exitMiss, 0)
	a.b(offs[stubExit] - a.pos())

	// pageCache (stubPageCacheOf: x16 = an access's address, x17 = its
	// site, x27 = its page cache): the TLB check of the access, as
	// tlbCheck's, both ways; on a hit, the cache takes the page (x16's
	// page address with pageCacheValid, and pageCacheWritable for a
	// store) and it goes on at x17 with x17 the page; on a miss, it exits
	// as a TLB miss there. Uses x24 and x27; leaves the flags alone.
	for n := 0; n < 6; n++ {
		for _, write := range []bool{false, true} {
			total := int64(1) << n
			offs[stubPageCacheOf(write, total)] = a.pos()
			woff := int64(tlbOffset)
			flags := uint64(pageCacheValid)
			if write {
				woff += 16
				flags |= pageCacheWritable
			}
			a.strImm(3, t1, regS, 8*miscPCReturn)
			a.strImm(3, t3, regS, 8*miscPCSlot)
			a.addImm(t2, t0, uint64(total-1))
			way := func(w int64) int {
				a.tlbIndexCode()
				a.addReg(t1, regS, t1, 6)
				a.ldpX(t3, t1, t1, woff+w)
				a.eorLSR(t3, t3, t2, 12)
				at := a.pos()
				a.cbz(true, t3, 0)
				return at
			}
			first := way(0)
			second := way(32)
			a.ldrImm(3, t1, regS, 8*miscPCReturn)
			a.b(offs[stubMiss] - a.pos())
			a.patch(first, a.pos())
			a.patch(second, a.pos())
			a.ldrImm(3, t3, regS, 8*miscPCSlot)
			a.addReg(t3, regS, t3, 4)
			a.andImm(t2, t0, ^uint64(0xfff))
			a.orrImm(t2, t2, flags)
			a.stpX(t2, t1, t3, pageCacheOffset)
			a.ldrImm(3, t3, regS, 8*miscPCReturn)
			// x24 holds a guest-chosen address: an access a mispredicted
			// BR may start speculatively must not add it to x17's page.
			a.pageOffset(t2, t0)
			a.br(t3)
		}
	}
	return a.w, entry, offs
}
