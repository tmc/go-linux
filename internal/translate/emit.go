package translate

import (
	"fmt"
	mathbits "math/bits"
)

// Host arm64 instruction encodings the translator emits. Registers are
// numbers 0-31; 31 is SP or XZR as the instruction defines.

// reg is a host general register number.
type reg uint32

const (
	zr reg = 31 // XZR in the instructions that read it so
	sp reg = 31 // SP in the instructions that read it so
)

// asm collects machine code words.
type asm struct {
	w []uint32
}

func (a *asm) emit(w uint32) { a.w = append(a.w, w) }

// pos is the index of the next word.
func (a *asm) pos() int { return len(a.w) }

// addImm emits ADD Xd, Xn, #imm (imm < 4096, or a multiple of 4096 below
// 2^24). Xd and Xn may be SP.
func (a *asm) addImm(d, n reg, imm uint64) { a.emit(addSubImm(false, d, n, imm)) }

// subImm emits SUB Xd, Xn, #imm.
func (a *asm) subImm(d, n reg, imm uint64) { a.emit(addSubImm(true, d, n, imm)) }

func addSubImm(sub bool, d, n reg, imm uint64) uint32 {
	w := uint32(0x91000000)
	if sub {
		w = 0xd1000000
	}
	switch {
	case imm < 1<<12:
	case imm&0xfff == 0 && imm < 1<<24:
		w |= 1 << 22
		imm >>= 12
	default:
		panic(fmt.Sprintf("translate: add/sub immediate %#x", imm))
	}
	return w | uint32(imm)<<10 | uint32(n)<<5 | uint32(d)
}

// addReg emits ADD Xd, Xn, Xm, LSL #shift.
func (a *asm) addReg(d, n, m reg, shift uint32) {
	a.emit(0x8b000000 | uint32(m)<<16 | shift<<10 | uint32(n)<<5 | uint32(d))
}

// eorLSR emits EOR Xd, Xn, Xm, LSR #shift.
func (a *asm) eorLSR(d, n, m reg, shift uint32) {
	a.emit(0xca400000 | uint32(m)<<16 | shift<<10 | uint32(n)<<5 | uint32(d))
}

// andHighOrLow emits AND Xd, Xn, #0xffff000000000003: the bits of an
// address past 48 bits, and those a word-aligned one has clear.
func (a *asm) andHighOrLow(d, n reg) {
	// N=1, immr=16, imms=17: 18 ones rotated right by 16.
	a.emit(0x92000000 | 1<<22 | 16<<16 | 17<<10 | uint32(n)<<5 | uint32(d))
}

// pageOffset emits AND Xd, Xn, #0xfff: the offset of Xn in its page.
func (a *asm) pageOffset(d, n reg) { a.emit(0x92402c00 | uint32(n)<<5 | uint32(d)) }

// insertPageOffset emits BFXIL Xd, Xn, #0, #12: Xd, a page's address,
// with Xn's offset in its page.
func (a *asm) insertPageOffset(d, n reg) { a.emit(0xb3402c00 | uint32(n)<<5 | uint32(d)) }

// andW emits AND Wd, Wn, #imm for imm = fpcrBits (five ones from bit
// 22): the only 32-bit logical immediate the translator needs.
func (a *asm) andW(d, n reg, imm uint32) {
	if imm != fpcrBits {
		panic("translate: andW of another immediate")
	}
	a.emit(0x12000000 | 10<<16 | 4<<10 | uint32(n)<<5 | uint32(d))
}

// andRegW emits AND Wd, Wn, Wm.
func (a *asm) andRegW(d, n, m reg) { a.emit(0x0a000000 | uint32(m)<<16 | uint32(n)<<5 | uint32(d)) }

// sturW emits STUR Wt, [Xn, #off].
func (a *asm) sturW(t, n reg, off int64) { a.emit(ldstUnscaled(2, 0, t, n, off)) }

// mrsFPCR, msrFPCR, mrsFPSR, msrFPSR emit MRS Xt, FPCR; MSR FPCR, Xt;
// and the same of FPSR.
func (a *asm) mrsFPCR(t reg) { a.emit(0xd53b4400 | uint32(t)) }
func (a *asm) msrFPCR(t reg) { a.emit(0xd51b4400 | uint32(t)) }
func (a *asm) mrsFPSR(t reg) { a.emit(0xd53b4420 | uint32(t)) }
func (a *asm) msrFPSR(t reg) { a.emit(0xd51b4420 | uint32(t)) }

// andLowBits emits AND Xd, Xn, #(1<<k - 1), k of 1 to 4: the bits an
// access of 1<<k bytes must have clear to be aligned.
func (a *asm) andLowBits(d, n reg, k uint32) {
	if k < 1 || k > 4 {
		panic("translate: andLowBits of another size")
	}
	a.emit(0x92400000 | (k-1)<<10 | uint32(n)<<5 | uint32(d))
}

// movn emits MOVN Xd, #imm16: ^imm16.
func (a *asm) movn(d reg, imm uint32) { a.emit(0x92800000 | imm<<5 | uint32(d)) }

// eorBit emits EOR Xd, Xn, #(1 << bit).
func (a *asm) eorBit(d, n reg, bit uint32) {
	a.emit(0xd2400000 | (64-bit)%64<<16 | uint32(n)<<5 | uint32(d))
}

// adr emits ADR Xd to the word at off (relative to the ADR).
func (a *asm) adr(d reg, off int) {
	b := uint32(off * 4)
	a.emit(0x10000000 | (b&3)<<29 | (b>>2&0x7ffff)<<5 | uint32(d))
}

// movReg emits MOV Xd, Xm (ORR Xd, XZR, Xm).
func (a *asm) movReg(d, m reg) { a.emit(0xaa0003e0 | uint32(m)<<16 | uint32(d)) }

// ubfx emits UBFX Xd, Xn, #lsb, #width.
func (a *asm) ubfx(d, n reg, lsb, width uint32) {
	// UBFM Xd, Xn, #lsb, #(lsb+width-1)
	a.emit(0xd3400000 | lsb<<16 | (lsb+width-1)<<10 | uint32(n)<<5 | uint32(d))
}

// movz emits MOVZ Xd, #imm16, LSL #(16*hw).
func (a *asm) movz(d reg, imm16 uint32, hw uint32) {
	a.emit(0xd2800000 | hw<<21 | imm16<<5 | uint32(d))
}

// movk emits MOVK Xd, #imm16, LSL #(16*hw).
func (a *asm) movk(d reg, imm16 uint32, hw uint32) {
	a.emit(0xf2800000 | hw<<21 | imm16<<5 | uint32(d))
}

// movConst sets Xd to v with MOVZ and MOVK (one to four words).
func (a *asm) movConst(d reg, v uint64) {
	first := true
	for hw := uint32(0); hw < 4; hw++ {
		part := uint32(v>>(16*hw)) & 0xffff
		if part == 0 && !(first && hw == 3) {
			continue
		}
		if first {
			a.movz(d, part, hw)
			first = false
		} else {
			a.movk(d, part, hw)
		}
	}
	if first {
		a.movz(d, 0, 0)
	}
}

// Loads and stores of general registers. size is log2 of the bytes.

// ldrImm emits LDR (unsigned offset) of 1<<size bytes, zero-extended:
// LDRB, LDRH, LDR Wt, LDR Xt. off must be a multiple of the size.
func (a *asm) ldrImm(size uint32, t, n reg, off uint64) {
	a.emit(ldstUImm(size, 1, t, n, off))
}

// strImm emits STR (unsigned offset) of 1<<size bytes.
func (a *asm) strImm(size uint32, t, n reg, off uint64) {
	a.emit(ldstUImm(size, 0, t, n, off))
}

func ldstUImm(size, opc uint32, t, n reg, off uint64) uint32 {
	if off&(1<<size-1) != 0 || off>>size >= 1<<12 {
		panic(fmt.Sprintf("translate: unsigned offset %#x of size %d", off, size))
	}
	return 0x39000000 | size<<30 | opc<<22 | uint32(off>>size)<<10 | uint32(n)<<5 | uint32(t)
}

// ldur emits LDUR Xt, [Xn, #off] (64-bit, -256 <= off < 256).
func (a *asm) ldur(t, n reg, off int64) { a.emit(ldstUnscaled(3, 1, t, n, off)) }

// stur emits STUR Xt, [Xn, #off] (64-bit).
func (a *asm) stur(t, n reg, off int64) { a.emit(ldstUnscaled(3, 0, t, n, off)) }

// ldurW emits LDUR Wt, [Xn, #off].
func (a *asm) ldurW(t, n reg, off int64) { a.emit(ldstUnscaled(2, 1, t, n, off)) }

func ldstUnscaled(size, opc uint32, t, n reg, off int64) uint32 {
	if off < -256 || off > 255 {
		panic(fmt.Sprintf("translate: unscaled offset %d", off))
	}
	return 0x38000000 | size<<30 | opc<<22 | (uint32(off)&0x1ff)<<12 | uint32(n)<<5 | uint32(t)
}

// ldpX emits LDP Xt1, Xt2, [Xn, #off] (signed offset, multiple of 8).
func (a *asm) ldpX(t1, t2, n reg, off int64) { a.emit(ldstPair(1, t1, t2, n, off)) }

// stpX emits STP Xt1, Xt2, [Xn, #off].
func (a *asm) stpX(t1, t2, n reg, off int64) { a.emit(ldstPair(0, t1, t2, n, off)) }

func ldstPair(l uint32, t1, t2, n reg, off int64) uint32 {
	if off%8 != 0 || off < -512 || off > 504 {
		panic(fmt.Sprintf("translate: pair offset %d", off))
	}
	return 0xa9000000 | l<<22 | (uint32(off/8)&0x7f)<<15 | uint32(t2)<<10 | uint32(n)<<5 | uint32(t1)
}

// ldpQ emits LDP Qt1, Qt2, [Xn, #off] (signed offset, multiple of 16).
func (a *asm) ldpQ(t1, t2 uint32, n reg, off int64) { a.emit(ldstPairQ(1, t1, t2, n, off)) }

// stpQ emits STP Qt1, Qt2, [Xn, #off].
func (a *asm) stpQ(t1, t2 uint32, n reg, off int64) { a.emit(ldstPairQ(0, t1, t2, n, off)) }

func ldstPairQ(l, t1, t2 uint32, n reg, off int64) uint32 {
	if off%16 != 0 || off < -1024 || off > 1008 {
		panic(fmt.Sprintf("translate: pair offset %d", off))
	}
	return 0xad000000 | l<<22 | (uint32(off/16)&0x7f)<<15 | t2<<10 | uint32(n)<<5 | t1
}

// Branches. Offsets are in words, relative to the branch.

// b emits B to the word at off.
func (a *asm) b(off int) { a.emit(0x14000000 | uint32(off)&0x3ffffff) }

// bcond emits B.cond to the word at off.
func (a *asm) bcond(cond uint32, off int) { a.emit(0x54000000 | (uint32(off)&0x7ffff)<<5 | cond) }

// cbnz emits CBNZ Xt (or Wt with !x) to the word at off.
func (a *asm) cbnz(x bool, t reg, off int) { a.emit(cmpBranch(x, 1, t, off)) }

// cbz emits CBZ Xt (or Wt with !x) to the word at off.
func (a *asm) cbz(x bool, t reg, off int) { a.emit(cmpBranch(x, 0, t, off)) }

func cmpBranch(x bool, op uint32, t reg, off int) uint32 {
	w := uint32(0x34000000) | op<<24 | (uint32(off)&0x7ffff)<<5 | uint32(t)
	if x {
		w |= 1 << 31
	}
	return w
}

// tbnz emits TBNZ Xt, #bit to the word at off.
func (a *asm) tbnz(t reg, bit uint32, off int) { a.emit(testBranch(1, t, bit, off)) }

// tbz emits TBZ Xt, #bit to the word at off.
func (a *asm) tbz(t reg, bit uint32, off int) { a.emit(testBranch(0, t, bit, off)) }

func testBranch(op uint32, t reg, bit uint32, off int) uint32 {
	return 0x36000000 | (bit>>5)<<31 | op<<24 | (bit&31)<<19 | (uint32(off)&0x3fff)<<5 | uint32(t)
}

// br emits BR Xn.
func (a *asm) br(n reg) { a.emit(0xd61f0000 | uint32(n)<<5) }

// ret emits RET (X30).
func (a *asm) ret() { a.emit(0xd65f03c0) }

// mrsNZCV emits MRS Xt, NZCV.
func (a *asm) mrsNZCV(t reg) { a.emit(0xd53b4200 | uint32(t)) }

// msrNZCV emits MSR NZCV, Xt.
func (a *asm) msrNZCV(t reg) { a.emit(0xd51b4200 | uint32(t)) }

// patch sets the offset of the branch at word i to the word at target.
func (a *asm) patch(i, target int) {
	off := target - i
	w := a.w[i]
	switch {
	case w&0x7c000000 == 0x14000000: // B, BL
		w = w&^0x3ffffff | uint32(off)&0x3ffffff
	case w&0x7e000000 == 0x34000000, w&0xff000010 == 0x54000000: // CBZ/CBNZ, B.cond
		w = w&^(0x7ffff<<5) | (uint32(off)&0x7ffff)<<5
	case w&0x7e000000 == 0x36000000: // TBZ/TBNZ
		w = w&^(0x3fff<<5) | (uint32(off)&0x3fff)<<5
	default:
		panic(fmt.Sprintf("translate: patching %#08x", w))
	}
	a.w[i] = w
}

// logicalImm encodes v as a logical immediate (N, immr, imms in bits 22,
// 21-16 and 15-10); false if v is none: a rotated run of ones, repeated
// in elements of 2 to 64 bits.
func logicalImm(v uint64) (uint32, bool) {
	if v == 0 || v == ^uint64(0) {
		return 0, false
	}
	size := 64
	for size > 2 {
		half := size / 2
		m := uint64(1)<<half - 1
		if v&m != v>>half&m {
			break
		}
		size = half
	}
	mask := ^uint64(0) >> (64 - size)
	elem := v & mask
	ones := mathbits.OnesCount64(elem)
	run := uint64(1)<<ones - 1
	for r := range size {
		if (elem>>r|elem<<(size-r))&mask == run {
			n := uint32(0)
			if size == 64 {
				n = 1
			}
			immr := uint32((size - r) % size)
			imms := uint32(-size<<1|(ones-1)) & 0x3f
			return n<<22 | immr<<16 | imms<<10, true
		}
	}
	return 0, false
}

// andImm emits AND Xd, Xn, #v; orrImm ORR Xd, Xn, #v. v must be a
// logical immediate.
func (a *asm) andImm(d, n reg, v uint64) { a.logical(0x92000000, d, n, v) }
func (a *asm) orrImm(d, n reg, v uint64) { a.logical(0xb2000000, d, n, v) }

func (a *asm) logical(op uint32, d, n reg, v uint64) {
	f, ok := logicalImm(v)
	if !ok {
		panic(fmt.Sprintf("translate: %#x is no logical immediate", v))
	}
	a.emit(op | f | uint32(n)<<5 | uint32(d))
}
