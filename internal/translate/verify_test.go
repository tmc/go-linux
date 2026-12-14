package translate

import (
	"encoding/binary"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
)

// guestCode is the code of the kernel package's differential test
// program: real instructions of every kind the translator handles.
func guestCode(t *testing.T) []uint32 { return guestCodeB(t) }

func guestCodeB(t testing.TB) []uint32 {
	t.Helper()
	b, err := os.ReadFile("../kernel/testdata/translate/insns.elf")
	if err != nil {
		t.Fatal(err)
	}
	b = b[0x1000:] // the code, at file offset 0x1000 (gen.go)
	w := make([]uint32, len(b)/4)
	for i := range w {
		w[i] = binary.LittleEndian.Uint32(b[4*i:])
	}
	return w
}

// blockAt translates the guest words from index k as the block at pc
// would be: at most to the end of pc's page.
func blockAt(words []uint32, k int, pc uint64) translation {
	n := min(int((pageSize-pc&0xfff)/4), maxBlock, len(words)-k)
	return translateBlock(pc, words[k:k+n])
}

// TestTranslationsVerify: every block the translator makes of real
// code, and of random code, passes verify.
func TestTranslationsVerify(t *testing.T) {
	code := guestCode(t)
	blocks := 0
	for k := range code {
		pc := uint64(0x401000 + 4*k)
		tr := blockAt(code, k, pc)
		if tr.n == 0 {
			continue
		}
		blocks++
		if err := verify(pc, tr, len(tr.links)); err != nil {
			t.Fatalf("block at word %d: %v", k, err)
		}
		if mt := translateMetered(pc, code[k:k+tr.n]); mt.n != tr.n {
			t.Fatalf("metered block at word %d: %d instructions, want %d", k, mt.n, tr.n)
		} else if err := verify(pc, mt, len(mt.links)); err != nil {
			t.Fatalf("metered block at word %d: %v", k, err)
		}
	}
	t.Logf("%d blocks of the test program", blocks)

	rng := rand.New(rand.NewPCG(1, 2))
	random := 0
	for range 20000 {
		words := make([]uint32, maxBlock)
		for j := range words {
			words[j] = randomWord(rng)
		}
		pc := rng.Uint64N(1<<36) &^ 3
		tr := blockAt(words, 0, pc)
		if tr.n == 0 {
			continue
		}
		random++
		if err := verify(pc, tr, len(tr.links)); err != nil {
			t.Fatalf("random block %#08x: %v", words[:tr.n], err)
		}
		if mt := translateMetered(pc, words[:tr.n]); mt.n != tr.n {
			t.Fatalf("metered random block %#08x: %d instructions", words[:tr.n], mt.n)
		} else if err := verify(pc, mt, len(mt.links)); err != nil {
			t.Fatalf("metered random block %#08x: %v", words[:tr.n], err)
		}
	}
	t.Logf("%d random blocks", random)
}

// templates are encodings of the instruction kinds the translator
// handles, with their register fields and immediates cleared:
// randomWord fills those with random bits.
var templates = []struct{ fixed, mask uint32 }{
	{0x91000000, 0x7f800000}, // add/sub (immediate), flags
	{0x8b000000, 0x7f200000}, // add/sub (shifted register)
	{0x8b200000, 0x7fe00000}, // add/sub (extended register)
	{0x0a000000, 0x7f000000}, // logical (shifted register)
	{0x12000000, 0x7f800000}, // logical (immediate)
	{0x12800000, 0x7f800000}, // move wide
	{0x13000000, 0x7f800000}, // bitfield
	{0x1a800000, 0x7fe00800}, // conditional select
	{0x1b000000, 0x7fe00000}, // 3 source
	{0x1ac00000, 0x7fe00000}, // 2 source
	{0xf8400000, 0xffe00000}, // LDR/STR X (unscaled, pre, post)
	{0xf9400000, 0xffc00000}, // LDR X (unsigned offset)
	{0x38200800, 0x3b200c00}, // register offset, any size
	{0xa9400000, 0xffc00000}, // LDP X
	{0x29000000, 0x3b800000}, // pairs, any
	{0x3d800000, 0xffc00000}, // STR Q
	{0x18000000, 0x3b000000}, // literal
	{0x14000000, 0x7c000000}, // B, BL
	{0x54000000, 0xff000010}, // B.cond
	{0x34000000, 0x7e000000}, // CBZ/CBNZ
	{0x36000000, 0x7e000000}, // TBZ/TBNZ
	{0xd61f0000, 0xff9ffc1f}, // BR, BLR, RET
	{0xd4000001, 0xffe0001f}, // SVC
	{0xd53bd040, 0xffffffe0}, // MRS TPIDR_EL0
	{0xd51bd040, 0xffffffe0}, // MSR TPIDR_EL0
	{0xd50b7420, 0xffffffe0}, // DC ZVA
	{0x10000000, 0x1f000000}, // ADR, ADRP
	{0x0e000c00, 0xbfe0fc00}, // DUP (general)
}

func randomWord(rng *rand.Rand) uint32 {
	if rng.IntN(8) == 0 {
		return rng.Uint32()
	}
	tp := templates[rng.IntN(len(templates))]
	w := tp.fixed&tp.mask | rng.Uint32()&^tp.mask
	// Favour the registers that live in the state, and sp.
	for _, shift := range []uint{0, 5, 10, 16} {
		if rng.IntN(3) == 0 {
			g := []uint32{16, 17, 18, 24, 25, 26, 27, 28, 29, 31}[rng.IntN(10)]
			w = w&^(31<<shift) | g<<shift
		}
	}
	return w&^tp.mask | tp.fixed&tp.mask
}

// TestVerifyRefuses: verify refuses blocks that break each of its
// promises. Each case makes one change to a block the translator made.
func TestVerifyRefuses(t *testing.T) {
	// ldr x24, [x2, #8]; str x3, [x4, #16]; add x16, x17, x0; cbz x24, .+8
	// (through base registers with no page cache: the TLB's checks)
	guestWords := []uint32{0xf9400458, 0xf9000883, 0x8b000230, 0xb4000058}
	const pc = 0x401000
	base := translateBlock(pc, guestWords)
	if base.n != len(guestWords) {
		t.Fatalf("translated %d of %d instructions", base.n, len(guestWords))
	}
	if err := verify(pc, base, len(base.links)); err != nil {
		t.Fatalf("the unchanged block: %v", err)
	}
	find := func(tr translation, from int, match func(uint32) bool) int {
		for i := from; i < len(tr.words); i++ {
			if match(tr.words[i]) {
				return i
			}
		}
		t.Fatal("no such word")
		return -1
	}
	var a asm
	enc := func(f func(*asm)) uint32 {
		a.w = a.w[:0]
		f(&a)
		return a.w[0]
	}
	isAccess := func(w uint32) bool { return w&0x3b200c00 == 0x38200800 }
	ldpRead := enc(func(a *asm) { a.ldpX(t3, t1, t1, tlbOffset) })
	ldpWrite := enc(func(a *asm) { a.ldpX(t3, t1, t1, tlbOffset+16) })
	tagCheck := func(w uint32) bool { return w&0xff00001f == 0xb5000000|uint32(t3) }
	// The copy of add x16, x17, x0: the only ADD (shifted register) whose
	// third register is x0.
	copiedAdd := func(w uint32) bool { return w&0xff200000 == 0x8b000000 && bits(w, 20, 16) == 0 }
	for _, c := range []struct {
		name   string
		change func(tr *translation)
	}{
		{"an access through another register", func(tr *translation) {
			i := find(*tr, 0, isAccess)
			tr.words[i] = tr.words[i]&^(31<<16) | uint32(t0)<<16 // the whole address, not its offset in the page
		}},
		{"an access at an offset of another address", func(tr *translation) {
			i := find(*tr, 0, func(w uint32) bool { return w == wOffset })
			tr.words[i] = enc(func(a *asm) { a.pageOffset(t2, 3) }) // of x3
		}},
		{"a load through the write half", func(tr *translation) {
			tr.words[find(*tr, 0, func(w uint32) bool { return w == ldpRead })] = ldpWrite
		}},
		{"a store through the read half", func(tr *translation) {
			first := find(*tr, 0, func(w uint32) bool { return w == ldpRead })
			tr.words[find(*tr, first+1, func(w uint32) bool { return w == ldpWrite })] = ldpRead
		}},
		{"an access without its tag check", func(tr *translation) {
			tr.words[find(*tr, 0, tagCheck)] = enc(func(a *asm) { a.movReg(0, 0) })
		}},
		{"no charge of the budget", func(tr *translation) {
			tr.words[0] = enc(func(a *asm) { a.subImm(regBudget, regBudget, 0) })
		}},
		{"a budget test that exits on a positive budget", func(tr *translation) {
			tr.words[1] &^= 1 << 24 // TBNZ -> TBZ
		}},
		{"the guest sees a TLB entry's page", func(tr *translation) {
			i := find(*tr, 0, func(w uint32) bool { return w == ldpRead })
			tr.words[i+1] = enc(func(a *asm) { a.movReg(0, t1) })
		}},
		{"a copied instruction reads the state pointer", func(tr *translation) {
			i := find(*tr, 2, copiedAdd)
			tr.words[i] = tr.words[i]&^(31<<5) | uint32(regS)<<5
		}},
		{"a copied instruction writes x28", func(tr *translation) {
			i := find(*tr, 2, copiedAdd)
			tr.words[i] = tr.words[i]&^31 | 28
		}},
		{"a load from the state's TLB", func(tr *translation) {
			i := find(*tr, 2, func(w uint32) bool { return w&0xffe00c00 == 0xf8400000 && bits(w, 9, 5) == uint32(regS) })
			tr.words[i] = enc(func(a *asm) { a.ldrImm(3, t3, regS, 8*miscCount) })
		}},
		{"a write of the state pointer", func(tr *translation) {
			tr.words[2] = enc(func(a *asm) { a.movz(regS, 0, 0) })
		}},
		{"the budget's test branching to the block's start", func(tr *translation) {
			tr.words[1] = enc(func(a *asm) { a.tbnz(regBudget, 63, -1) })
		}},
		{"the budget's test branching to the next word", func(tr *translation) {
			tr.words[1] = enc(func(a *asm) { a.tbnz(regBudget, 63, 1) })
		}},
		{"a charge of the budget in the body", func(tr *translation) {
			tr.words[find(*tr, 2, copiedAdd)] = enc(func(a *asm) { a.subImm(regBudget, regBudget, 0xfff000) })
		}},
		{"a charge of other than the block's instructions", func(tr *translation) {
			tr.words[0] = enc(func(a *asm) { a.subImm(regBudget, regBudget, 1) })
		}},
		{"a TLB miss's exit naming another access", func(tr *translation) {
			if len(tr.sites) < 2 {
				t.Fatal("fewer than two accesses")
			}
			r := refOf(t, tr, stubMiss)
			other := int(tr.sites[1] >> 8)
			tr.words[r.at-1] = enc(func(a *asm) { a.adr(t1, other-(r.at-1)) })
		}},
		{"the budget given back", func(tr *translation) {
			tr.words[find(*tr, 2, copiedAdd)] = enc(func(a *asm) { a.addImm(regBudget, regBudget, 4095) })
		}},
		{"a cycle that does not charge the budget", func(tr *translation) {
			i := find(*tr, 2, copiedAdd) + 1
			tr.words[i] = 0x14000000 | uint32(2-i)&0x3ffffff // B to word 2, past the charge
		}},
		{"a branch out of the block", func(tr *translation) {
			i := find(*tr, 2, copiedAdd) + 1
			tr.words[i] = 0x14000000 | uint32(len(tr.words)+10-i)
		}},
		{"a TLB miss's exit at no access", func(tr *translation) {
			r := refOf(t, tr, stubMiss)
			tr.words[r.at-1] = enc(func(a *asm) { a.adr(t1, 1) }) // the B itself
		}},
		{"the second way's other half", func(tr *translation) {
			r := refOf(t, tr, stubMiss)
			switch w := &tr.words[r.at-4]; *w {
			case wLoadRead1:
				*w = wLoadWrit1
			case wLoadWrit1:
				*w = wLoadRead1
			default:
				t.Fatalf("no second way's load at word %d", r.at-4)
			}
		}},
		{"an access after the second way's tag without its compare", func(tr *translation) {
			r := refOf(t, tr, stubMiss)
			tr.words[r.at-3] = enc(func(a *asm) { a.cbnz(true, 3, 2) }) // on x3, not the tag
		}},
		{"an access of an instruction past the block's", func(tr *translation) {
			tr.sites = append([]uint32(nil), tr.sites...)
			tr.sites[0] = tr.sites[0]&^0xff | uint32(tr.n)
		}},
		{"accesses out of the order of their words", func(tr *translation) {
			if len(tr.sites) < 2 {
				t.Fatal("fewer than two accesses")
			}
			tr.sites = append([]uint32(nil), tr.sites...)
			tr.sites[0], tr.sites[1] = tr.sites[1], tr.sites[0]
		}},
		{"a link slot past the CPU's slots", func(tr *translation) {
			l := linkOf(t, tr)
			tr.words[l.at] = enc(func(a *asm) { a.movz(t1, uint32(len(tr.links)), 0) })
		}},
		{"a budget exit without the block's address", func(tr *translation) {
			for _, r := range tr.refs {
				if r.stub == stubBudget {
					tr.words[r.at-1] = enc(func(a *asm) { a.adr(t1, 1) })
					return
				}
			}
			t.Fatal("no budget exit")
		}},
		{"a dispatch to a host value", func(tr *translation) {
			r := tr.refs[len(tr.refs)-1]
			tr.words[r.at-1] = enc(func(a *asm) { a.movReg(t1, regS) })
		}},
		{"a host branch", func(tr *translation) {
			tr.words[2] = enc(func(a *asm) { a.br(0) })
		}},
	} {
		tr := base
		tr.words = append([]uint32(nil), base.words...)
		c.change(&tr)
		if err := verify(pc, tr, len(base.links)); err == nil {
			t.Errorf("%s: accepted", c.name)
		} else {
			t.Logf("%s: %v", c.name, err)
		}
	}
}

// BenchmarkTranslation measures translateBlock and verify on the blocks
// of the differential test program (ns/block: per block made).
func BenchmarkTranslation(b *testing.B) {
	code := guestCodeB(b)
	var trs []translation
	var pcs []uint64
	for k := range code {
		pc := uint64(0x401000 + 4*k)
		tr := blockAt(code, k, pc)
		if tr.n > 0 {
			trs = append(trs, tr)
			pcs = append(pcs, pc)
		}
	}
	b.Run("translate", func(b *testing.B) {
		for b.Loop() {
			for k := range code {
				blockAt(code, k, uint64(0x401000+4*k))
			}
		}
		b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(len(trs)), "ns/block")
	})
	b.Run("verify", func(b *testing.B) {
		for b.Loop() {
			for i := range trs {
				if err := verify(pcs[i], trs[i], len(trs[i].links)); err != nil {
					b.Fatal(err)
				}
			}
		}
		b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(len(trs)), "ns/block")
	})
}

// linkOf is a block's first exit through a link slot.
func linkOf(t *testing.T, tr *translation) linkRef {
	t.Helper()
	if len(tr.links) == 0 {
		t.Fatal("no link")
	}
	return tr.links[0]
}

// The unlinked stub writes the slot x17 numbers: a branch through a
// link slot must have x17 still number that slot.
func TestVerifyRefusesALinkBranchWithAnotherNumber(t *testing.T) {
	block := func(change bool) translation {
		b := &builder{pc: 0x401000, n: 1}
		b.prologue()
		x := linkIndex(0)
		b.a.movz(t1, x&0xffff, 0)
		b.a.movk(t1, x>>16, 1)
		b.a.emit(wLinkLoad)
		if change {
			b.a.movz(t1, linkIndex(1)&0xffff, 0)
		}
		b.a.br(t0)
		for len(b.cold) > 0 {
			c := b.cold[0]
			b.cold = b.cold[1:]
			b.a.patch(c.branch, b.a.pos())
			c.emit(b)
		}
		return translation{words: b.a.w, refs: b.refs, n: 1}
	}
	if err := verify(0x401000, block(false), 2); err != nil {
		t.Fatalf("the unchanged block: %v", err)
	}
	if err := verify(0x401000, block(true), 2); err == nil {
		t.Fatal("accepted")
	} else {
		t.Log(err)
	}
}

// refOf is a block's first branch to stub.
func refOf(t *testing.T, tr *translation, stub int) stubRef {
	t.Helper()
	for _, r := range tr.refs {
		if r.stub == stub {
			return r
		}
	}
	t.Fatalf("no branch to stub %d", stub)
	return stubRef{}
}

// DC ZVA's stores go from the checked address up: one below it is
// refused.
func TestVerifyRefusesAZeroingStoreBelowItsAddress(t *testing.T) {
	const pc = 0x401000
	tr := translateBlock(pc, []uint32{0xd50b7420, 0xd4000001}) // dc zva, x0; svc #0
	if tr.n != 2 {
		t.Fatalf("translated %d instructions; want 2", tr.n)
	}
	if err := verify(pc, tr, 0); err != nil {
		t.Fatalf("the unchanged block: %v", err)
	}
	const stp = 0xa9000000 | 31<<10 | uint32(t1)<<5 | 31 // STP XZR, XZR, [x17, #imm]
	for i, w := range tr.words {
		if w&^(0x7f<<15) != stp {
			continue
		}
		tr.words = append([]uint32(nil), tr.words...)
		tr.words[i] = stp | 0x40<<15 // imm7 = -64: -512 bytes
		if err := verify(pc, tr, 0); err == nil {
			t.Fatal("accepted")
		} else {
			t.Log(err)
		}
		return
	}
	t.Fatal("no zeroing store")
}

// A guest ADD x16, x16, x17, LSL #4 is copied as the same word a link
// exit uses: it is a guest value then, not a link slot.
func TestVerifyAcceptsAGuestAddLikeALinkSlot(t *testing.T) {
	const pc = 0x401000
	tr := translateBlock(pc, []uint32{0x8b111210, 0xd4000001}) // add x16, x16, x17, lsl #4; svc #0
	if tr.n != 2 {
		t.Fatalf("translated %d instructions; want 2", tr.n)
	}
	if err := verify(pc, tr, 0); err != nil {
		t.Fatal(err)
	}
}

// A block's exit to Go says exitSyscall, a constant: a guest value there
// would have Run take the guest's pc for a host address.
func TestVerifyRefusesAnExitReasonOfTheGuest(t *testing.T) {
	const pc = 0x401000
	tr := translateBlock(pc, []uint32{0xd503201f, 0xd4000001}) // nop; svc #0
	if err := verify(pc, tr, 0); err != nil {
		t.Fatalf("the unchanged block: %v", err)
	}
	r := refOf(t, &tr, stubExit)
	tr.words = append([]uint32(nil), tr.words...)
	tr.words[r.at-1] = 0xaa0003f0 // mov x16, x0
	if err := verify(pc, tr, 0); err == nil {
		t.Fatal("accepted")
	} else {
		t.Log(err)
	}
}

// MSR FPCR writes only a value ANDed with the bits kwemu keeps: the
// host's trap enables are never set.
func TestVerifyMSRFPCR(t *testing.T) {
	const pc = 0x401000
	// mrs x0, fpcr; msr fpcr, x1; mrs x2, fpsr; msr fpsr, x3; svc #0
	base := translateBlock(pc, []uint32{0xd53b4400, 0xd51b4401, 0xd53b4422, 0xd51b4423, 0xd4000001})
	if base.n != 5 {
		t.Fatalf("translated %d instructions; want 5", base.n)
	}
	if err := verify(pc, base, 0); err != nil {
		t.Fatalf("the unchanged block: %v", err)
	}
	enc := func(f func(*asm)) uint32 {
		var a asm
		f(&a)
		return a.w[0]
	}
	at := func(tr translation, w uint32) int {
		for i, x := range tr.words {
			if x == w {
				return i
			}
		}
		t.Fatalf("no word %#08x", w)
		return 0
	}
	msr := enc(func(a *asm) { a.msrFPCR(t2) })
	for _, c := range []struct {
		name   string
		change func(tr *translation)
	}{
		{"MSR FPCR of a register as the guest has it", func(tr *translation) {
			tr.words[at(*tr, msr)] = enc(func(a *asm) { a.msrFPCR(1) })
		}},
		{"MSR FPCR of a constant with trap enables", func(tr *translation) {
			i := at(*tr, msr)
			tr.words[i-1] = enc(func(a *asm) { a.movz(t2, 0x1f00, 0) }) // IOE ... IXE
		}},
		{"MSR FPCR of another AND", func(tr *translation) {
			i := at(*tr, msr)
			tr.words[i-1] = enc(func(a *asm) { a.andRegW(t2, 1, 1) })
		}},
	} {
		tr := base
		tr.words = append([]uint32(nil), base.words...)
		c.change(&tr)
		if err := verify(pc, tr, 0); err == nil {
			t.Errorf("%s: accepted", c.name)
		} else {
			t.Logf("%s: %v", c.name, err)
		}
	}
}

// An instruction that depends on FPCR or sets FPSR runs only after the
// test of the flag that has stubFPLoad put the guest's in the host's.
func TestVerifyFPInstructionsNeedTheGuestsFPEnvironment(t *testing.T) {
	const pc = 0x401000
	base := translateBlock(pc, []uint32{0x1e622820, 0xd4000001}) // fadd d0, d1, d2; svc #0
	if base.n != 2 {
		t.Fatalf("translated %d instructions; want 2", base.n)
	}
	if err := verify(pc, base, 0); err != nil {
		t.Fatalf("the unchanged block: %v", err)
	}
	enc := func(f func(*asm)) uint32 {
		var a asm
		f(&a)
		return a.w[0]
	}
	flagLoad := -1
	for i, w := range base.words {
		if w == enc(func(a *asm) { a.ldrImm(3, t0, regS, 8*miscFPState) }) {
			flagLoad = i
		}
	}
	if flagLoad < 0 {
		t.Fatal("no load of the FP state's flag")
	}
	for _, c := range []struct {
		name   string
		change func(tr *translation)
	}{
		{"the check skipped", func(tr *translation) {
			tr.words[flagLoad+1] = enc(func(a *asm) { a.b(1) })
		}},
		{"another word checked", func(tr *translation) {
			tr.words[flagLoad] = enc(func(a *asm) { a.ldrImm(3, t0, regS, 8*miscIRQ) })
		}},
		{"stubFPLoad called without the flag's test", func(tr *translation) {
			call := refOf(t, tr, stubFPLoad).at
			tr.words[flagLoad+1] = enc(func(a *asm) { a.b(call - 1 - (flagLoad + 1)) }) // to the ADR before it
		}},
		{"stubFPLoad returning elsewhere than its ADR's target", func(tr *translation) {
			call := refOf(t, tr, stubFPLoad).at
			tr.words[flagLoad] = enc(func(a *asm) { a.adr(t1, -flagLoad) })         // x17: the block's start
			tr.words[flagLoad+1] = enc(func(a *asm) { a.b(call - (flagLoad + 1)) }) // past the ADR
		}},
	} {
		tr := base
		tr.words = append([]uint32(nil), base.words...)
		c.change(&tr)
		if err := verify(pc, tr, 0); err == nil {
			t.Errorf("%s: accepted", c.name)
		} else {
			t.Logf("%s: %v", c.name, err)
		}
	}
}

// A metered block (translateMetered) verifies, and one changed to give
// budget back, to charge its first instruction more than once, or to
// leave at its budget's end with an address that is no meter's is
// refused.
func TestVerifyMeteredBlocks(t *testing.T) {
	const pc = 0x401000
	// nop; cbz x0, .+12; nop; ldr x1, [x2]; svc #0
	insns := []uint32{0xd503201f, 0xb4000060, 0xd503201f, 0xf9400041, 0xd4000001}
	base := translateMetered(pc, insns)
	if base.n != len(insns) {
		t.Fatalf("translated %d of %d instructions", base.n, len(insns))
	}
	if err := verify(pc, base, len(base.links)); err != nil {
		t.Fatalf("the unchanged block: %v", err)
	}
	var a asm
	enc := func(f func(*asm)) uint32 {
		a.w = a.w[:0]
		f(&a)
		return a.w[0]
	}
	meter := wMeter
	meters := 0
	for _, w := range base.words {
		if w == meter {
			meters++
		}
	}
	if meters != len(insns) {
		t.Fatalf("%d meters for %d instructions", meters, len(insns))
	}
	for _, c := range []struct {
		name   string
		change func(tr *translation)
	}{
		{"a refund", func(tr *translation) {
			for i := 2; i < len(tr.words); i++ {
				if tr.words[i] == meter {
					tr.words[i] = enc(func(a *asm) { a.addImm(regBudget, regBudget, 1) })
					return
				}
			}
		}},
		{"a first charge of the whole block", func(tr *translation) {
			tr.words[0] = enc(func(a *asm) { a.subImm(regBudget, regBudget, uint64(len(insns))) })
		}},
		{"the last meter's exit naming the second meter", func(tr *translation) {
			at, second := lastBudgetExit(t, tr), meterAt(t, tr, 1)
			tr.words[at-1] = enc(func(a *asm) { a.adr(t1, second-(at-1)) })
		}},
		{"a budget exit naming an access", func(tr *translation) {
			at := lastBudgetExit(t, tr)
			access := int(tr.sites[len(tr.sites)-1] >> 8)
			for _, x := range tr.sites {
				if tr.words[x>>8] != meter {
					access = int(x >> 8)
				}
			}
			tr.words[at-1] = enc(func(a *asm) { a.adr(t1, access-(at-1)) })
		}},
		{"a meter left out", func(tr *translation) {
			m := meterAt(t, tr, 2)
			tr.words[m] = 0xd280001f   // movz xzr, #0
			tr.words[m+1] = 0xd280001f // movz xzr, #0
		}},
		{"x17 set after the first meter, then its exit's branch", func(tr *translation) {
			exit := 1 + int(sext(uint64(bits(tr.words[1], 18, 5)), 14))   // the ADR of meter 0's exit
			w := meterAt(t, tr, 3) + 2                                    // the ldr's code
			tr.words[w] = enc(func(a *asm) { a.adr(t1, -w) })             // x17: meter 0
			tr.words[w+1] = enc(func(a *asm) { a.b(exit + 1 - (w + 1)) }) // to its B stubBudget
		}},
		{"a meter's test going on to the next meter", func(tr *translation) {
			m, next := meterAt(t, tr, 2), meterAt(t, tr, 3)
			tr.words[m+1] = enc(func(a *asm) { a.tbnz(regBudget, 63, next-(m+1)) })
		}},
		{"a meter's test made a second charge", func(tr *translation) {
			m := meterAt(t, tr, 2)
			tr.words[m+1] = meter
		}},
		{"a budget exit at a word that is no meter", func(tr *translation) {
			for k := len(tr.refs) - 1; k >= 0; k-- {
				if r := tr.refs[k]; r.stub == stubBudget {
					// The last meter's exit: ADR x17 of word 1 (the test, no site)
					tr.words[r.at-1] = enc(func(a *asm) { a.adr(t1, 1-(r.at-1)) })
					return
				}
			}
			t.Fatal("no budget exit")
		}},
	} {
		tr := base
		tr.words = append([]uint32(nil), base.words...)
		c.change(&tr)
		if err := verify(pc, tr, len(base.links)); err == nil {
			t.Errorf("%s: accepted", c.name)
		} else {
			t.Logf("%s: %v", c.name, err)
		}
	}
}

// lastBudgetExit is the word of the last branch of tr to stubBudget.
func lastBudgetExit(t *testing.T, tr *translation) int {
	t.Helper()
	for k := len(tr.refs) - 1; k >= 0; k-- {
		if tr.refs[k].stub == stubBudget {
			return tr.refs[k].at
		}
	}
	t.Fatal("no budget exit")
	return -1
}

// meterAt is the word of the meter of instruction k of metered tr.
func meterAt(t *testing.T, tr *translation, k int) int {
	t.Helper()
	for _, x := range tr.sites {
		if int(x&0xff) == k && tr.words[x>>8] == wMeter {
			return int(x >> 8)
		}
	}
	t.Fatalf("no meter of instruction %d", k)
	return -1
}

// Refunds of a block's charge add up with what Run gives back at an
// exit to less than the charge, and a budget exit is only reached from
// the test after the charge: changed blocks that would make Run give
// back more than was charged, or count out work, are refused.
func TestVerifyRefundsAndBudgetExits(t *testing.T) {
	const pc = 0x401000
	// cbz x0, .+8; nop; ldr x1, [x2]; svc #0
	base := translateBlock(pc, []uint32{0xb4000040, 0xd503201f, 0xf9400041, 0xd4000001})
	if base.n != 4 {
		t.Fatalf("translated %d instructions; want 4", base.n)
	}
	if err := verify(pc, base, len(base.links)); err != nil {
		t.Fatalf("the unchanged block: %v", err)
	}
	var a asm
	enc := func(f func(*asm)) uint32 {
		a.w = a.w[:0]
		f(&a)
		return a.w[0]
	}
	refund := -1
	for i, w := range base.words {
		if w&0xffc003ff == 0x91000000|uint32(regBudget)<<5|uint32(regBudget) {
			refund = i
		}
	}
	if refund < 0 {
		t.Fatal("no refund")
	}
	budgetExit := 1 + int(sext(uint64(bits(base.words[1], 18, 5)), 14)) // the ADR before B stubBudget
	for _, c := range []struct {
		name   string
		change func(tr *translation)
	}{
		{"a refund of more than the instructions skipped, then a TLB miss", func(tr *translation) {
			tr.words[refund] = enc(func(a *asm) { a.addImm(regBudget, regBudget, 3) })
		}},
		{"a refund, then the budget exit", func(tr *translation) {
			tr.words[refund+1] = enc(func(a *asm) { a.b(budgetExit - (refund + 1)) })
		}},
		{"a branch to the budget exit from the body", func(tr *translation) {
			tr.words[2] = enc(func(a *asm) { a.cbz(true, 0, budgetExit-2) }) // cbz x0
		}},
		{"x17 set elsewhere, then the budget exit's branch", func(tr *translation) {
			tr.words[2] = enc(func(a *asm) { a.adr(t1, -2) })           // x17: the block's start
			tr.words[3] = enc(func(a *asm) { a.b(budgetExit + 1 - 3) }) // to the B stubBudget
		}},
		{"the budget's test going to the next word, its exit", func(tr *translation) {
			// sub x26, #n; tbnz x26, #63, .+4; adr x17, <start>; b stubBudget
			exit := budgetExit
			copy(tr.words[2:], tr.words[exit:exit+2])
			tr.words[1] = enc(func(a *asm) { a.tbnz(regBudget, 63, 1) })
			tr.refs = append([]stubRef(nil), tr.refs...)
			for k := range tr.refs {
				if tr.refs[k].at == exit+1 {
					tr.refs[k].at = 3
				}
			}
			tr.words[2] = enc(func(a *asm) { a.adr(t1, -2) })
		}},
		{"the end's exit made a loop's", func(tr *translation) {
			for k, r := range tr.refs {
				if r.stub == stubExit {
					tr.refs = append([]stubRef(nil), tr.refs...)
					tr.refs[k].stub = stubLoopIRQ
					tr.words[r.at-1] = enc(func(a *asm) { a.adr(t1, -(r.at - 1)) })
					return
				}
			}
			t.Fatal("no exit")
		}},
	} {
		tr := base
		tr.words = append([]uint32(nil), base.words...)
		c.change(&tr)
		if err := verify(pc, tr, len(base.links)); err == nil {
			t.Errorf("%s: accepted", c.name)
		} else {
			t.Logf("%s: %v", c.name, err)
		}
	}
}

// A load through a register with a page cache verifies, and a check
// changed to let the cache's page through unchecked, too narrowly, with
// other flags, or a call of stubPageCache with a wrong cache or return,
// is refused.
func TestVerifyPageCaches(t *testing.T) {
	const pc = 0x401000
	base := translateBlock(pc, []uint32{0xf9400261, 0xd4000001}) // ldr x1, [x19]; svc #0
	if err := verify(pc, base, len(base.links)); err != nil {
		t.Fatalf("the unchanged block: %v", err)
	}
	var a asm
	enc := func(f func(*asm)) uint32 {
		a.w = a.w[:0]
		f(&a)
		return a.w[0]
	}
	find := func(tr translation, match func(uint32) bool) int {
		for i, w := range tr.words {
			if match(w) {
				return i
			}
		}
		t.Fatal("no such word")
		return -1
	}
	isMask := func(w uint32) bool { return wPCMask[w] != [2]uint64{} }
	isKey := func(w uint32) bool { return wPCKey[w] != 0 }
	call := func(tr translation) int {
		for _, r := range tr.refs {
			if r.stub >= stubPageCache {
				return r.at
			}
		}
		t.Fatal("no call of stubPageCache")
		return -1
	}
	for _, c := range []struct {
		name   string
		change func(tr *translation)
	}{
		{"a branch on another register than the check", func(tr *translation) {
			i := find(*tr, isMask) + 1
			tr.words[i] = tr.words[i]&^31 | 1 // cbnz x1
		}},
		{"a mask of the page only, for 8 bytes", func(tr *translation) {
			i := find(*tr, isMask)
			tr.words[i] = enc(func(a *asm) { a.andImm(t3, t3, ^uint64(0xfff)|pageCacheValid) })
		}},
		{"a store's key with a load's mask", func(tr *translation) {
			i := find(*tr, isKey)
			tr.words[i] = enc(func(a *asm) { a.orrImm(t2, t0, pageCacheValid|pageCacheWritable) })
		}},
		{"a page cache past the last", func(tr *translation) {
			at := call(*tr)
			tr.words[at-2] = enc(func(a *asm) { a.movz(t3, uint32(len(pageCacheSlots)), 0) })
		}},
		{"stubPageCache returning to no access", func(tr *translation) {
			at := call(*tr)
			tr.words[at-1] = enc(func(a *asm) { a.adr(t1, -(at - 1)) }) // the block's start
		}},
	} {
		tr := base
		tr.words = append([]uint32(nil), base.words...)
		c.change(&tr)
		if err := verify(pc, tr, len(base.links)); err == nil {
			t.Errorf("%s: accepted", c.name)
		} else {
			t.Logf("%s: %v", c.name, err)
		}
	}
}

// A metered block whose first meter is not listed (so that Run could not
// find the instruction of a budget exit at word 0) is refused, and so is
// a translation verified as metered or not other than it is.
func TestVerifyMeteredMeterListAndMode(t *testing.T) {
	const pc = 0x401000
	insns := []uint32{0xd503201f, 0xd503201f, 0xd503201f, 0xd4000001} // nop x3; svc #0
	base := translateMetered(pc, insns)
	if err := verifyAs(pc, base, len(base.links), true); err != nil {
		t.Fatalf("the unchanged block: %v", err)
	}
	tr := base
	tr.sites = nil
	for _, x := range base.sites {
		if x>>8 != 0 {
			tr.sites = append(tr.sites, x>>8<<8|(x&0xff-1))
		}
	}
	tr.n--
	if err := verifyAs(pc, tr, len(tr.links), true); err == nil {
		t.Error("a metered block without its first meter listed: accepted")
	} else {
		t.Log(err)
	}
	if err := verifyAs(pc, base, len(base.links), false); err == nil {
		t.Error("a metered block verified as a block: accepted")
	}
	plain := translateBlock(pc, insns)
	if err := verifyAs(pc, plain, len(plain.links), true); err == nil {
		t.Error("a block verified as metered: accepted")
	}
}

// A budget or loop exit is on the branch of its test, never its
// fall-through, and a loop's tests the interrupt word: Run takes a
// budget exit as a budget that ran out (it runs the block again,
// metered) and a loop's as an interrupt.
func TestVerifyExitsOnTheirTestsBranch(t *testing.T) {
	const pc = 0x401000
	loop := translateBlock(pc, []uint32{0x14000000}) // b .
	// 0 charge; 1 tbnz x26 -> 8; 2-3 the interrupt word; 4 cbnz w16 -> 6;
	// 5 b -> 0; 6-7 the loop's exit; 8-9 the budget exit.
	if err := verify(pc, loop, 0); err != nil || len(loop.words) != 10 || loop.words[4] != 0x35000050 {
		t.Fatalf("the loop as translated: %v, %d words", err, len(loop.words))
	}
	var a asm
	enc := func(f func(*asm)) uint32 {
		a.w = a.w[:0]
		f(&a)
		return a.w[0]
	}
	for _, c := range []struct {
		name, why string
		tr        translation
	}{
		{"a loop's exit after a test of a guest value", "a loop's exit not after the test of the interrupt word", func() translation {
			tr := loop
			tr.words = slices.Clone(loop.words)
			tr.words[2] = enc(func(a *asm) { a.movz(t0, 1, 0) })
			tr.words[3] = enc(func(a *asm) { a.movz(t0, 5, 0) })
			return tr
		}()},
		{"a loop's exit on its test's fall-through", "an exit not right after its address and its test", func() translation {
			tr := loop
			tr.words = slices.Clone(loop.words)
			tr.words[4] = enc(func(a *asm) { a.cbnz(false, t0, 3) }) // -> 7: b -> 0 below
			tr.words[5] = enc(func(a *asm) { a.adr(t1, -5) })
			tr.words[6] = 0x14000000 // B stubLoopIRQ
			tr.words[7] = enc(func(a *asm) { a.b(-7) })
			tr.refs = []stubRef{{6, stubLoopIRQ}, {9, stubBudget}}
			return tr
		}()},
		{"a budget exit on its test's fall-through", "an exit not right after its address and its test", translation{
			words: []uint32{
				enc(func(a *asm) { a.subImm(regBudget, regBudget, 1) }),
				enc(func(a *asm) { a.tbnz(regBudget, 63, 3) }),
				enc(func(a *asm) { a.adr(t1, -2) }), 0x14000000,
				enc(func(a *asm) { a.adr(t1, -4) }), 0x14000000,
			},
			refs: []stubRef{{3, stubBudget}, {5, stubBudget}},
			n:    1,
		}},
	} {
		if err := verify(pc, c.tr, 0); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%s: %v; want refused: %s", c.name, err, c.why)
		}
	}
}
