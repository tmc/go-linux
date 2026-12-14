package translate

// Decoding of guest A64 instructions into what the translator does with
// them. The guest is ARMv8.0-A at EL0 (unkernel's include/kw_emu.h); the
// host CPU may implement later architecture versions, whose encodings
// the guest must not reach: only encodings this decoder recognises
// exactly are translated, and everything else (including every
// encoding kwemu raises KW_EV_ILLEGAL for) is left to kwemu, one
// instruction at a time.

// op is what the translator does with an instruction.
type op uint8

const (
	opFallback  op = iota // kwemu runs it
	opCopy                // data processing: copied, registers remapped
	opADR                 // ADR / ADRP: Rd = the address
	opB                   // B / BL
	opBCond               // B.cond
	opCB                  // CBZ / CBNZ
	opTB                  // TBZ / TBNZ
	opBR                  // BR / BLR / RET
	opSVC                 // SVC: a system call event
	opNOP                 // hints, DMB, DSB, ISB, PRFM
	opLoadStore           // general-register loads and stores
	opMRS                 // MRS Xt, TPIDR_EL0 / NZCV / a constant register
	opMSR                 // MSR TPIDR_EL0 / NZCV, Xt
	opDCZVA               // DC ZVA, Xt: zero 64 bytes
	opExclusive           // LDXR, LDAXR, STXR, STLXR, and their pairs (rm: the status register)
	opCLREX               // CLREX: close the exclusive monitor
)

// field is a register field of a copied instruction.
type field struct {
	shift uint8 // bit position of the 5-bit field
	read  bool  // the instruction reads the register
	write bool  // the instruction writes it
	sp    bool  // number 31 is SP (else XZR)
}

// Access modes of loads and stores.
const (
	modeOffset  = iota // [Xn, #imm] (unsigned, unscaled or pair offset)
	modePre            // [Xn, #imm]!
	modePost           // [Xn], #imm
	modeReg            // [Xn, Xm, extend #amount]
	modeLiteral        // pc-relative
)

// insn is a decoded instruction.
type insn struct {
	word uint32
	op   op

	// opCopy: the register fields.
	fields []field

	// Branches and ADR: the target address relative to the instruction
	// (ADRP: relative to its page).
	off int64
	// opB, opBR: the branch writes the return address to X30 (BL, BLR).
	link bool
	// opADR: ADRP (the address of the instruction's page plus off).
	page bool
	// opCB, opTB: branch if non-zero / bit set (CBNZ, TBNZ); opTB: the bit;
	// opCB: 64-bit register.
	nonzero bool
	bit     uint32
	is64    bool
	// opBCond: the condition.
	cond uint32

	// Register operands of branches, ADR, MRS/MSR and loads/stores.
	rt, rt2, rn, rm uint32

	// opMRS, opMSR: the system register; opMRS of sysConst: its value.
	sys      sysReg
	constVal uint64

	// opLoadStore.
	load bool
	pair bool
	simd bool // the data registers are V registers
	// form: the bits of the host access instruction that say what it
	// accesses: size<31:30>, V<26>, opc<23:22> for a single register;
	// opc<31:30>, V<26>, L<22> for a pair.
	form   uint32
	size   uint32 // log2 of the bytes of one register's access
	mode   int
	imm    int64  // offset (pre/post/offset modes)
	option uint32 // modeReg: extend option
	amount uint32 // modeReg: shift amount
}

type sysReg uint8

const (
	sysTPIDR sysReg = iota + 1
	sysNZCV
	sysConst // a register kwemu gives a fixed value (CTR_EL0, DCZID_EL0)
	sysFPCR  // FPCR, in struct kw_regs
	sysFPSR  // FPSR, in struct kw_regs
)

// Values kwemu gives EL0 (src/a64/branch.zig).
const (
	kwemuCTR   = 0x8444c004
	kwemuDCZID = 4
)

func bits(w uint32, hi, lo uint) uint32 { return w >> lo & (1<<(hi-lo+1) - 1) }

func sext(v uint64, n uint) int64 { return int64(v<<(64-n)) >> (64 - n) }

// Common field sets.
var (
	fRd    = field{shift: 0, write: true}
	fRdSP  = field{shift: 0, write: true, sp: true}
	fRdRW  = field{shift: 0, read: true, write: true}
	fRn    = field{shift: 5, read: true}
	fRnSP  = field{shift: 5, read: true, sp: true}
	fRm    = field{shift: 16, read: true}
	fRa    = field{shift: 10, read: true}
	dpRdRn = []field{fRd, fRn}
)

// decode decodes one instruction.
func decode(w uint32) insn {
	i := insn{word: w}
	switch {
	case w&0x1c000000 == 0x10000000: // 100x: data processing, immediate
		decodeDPImm(&i)
	case w&0x1c000000 == 0x14000000: // 101x: branches, exceptions, system
		decodeBranchSys(&i)
	case w&0x0a000000 == 0x08000000: // x1x0: loads and stores
		decodeLoadStore(&i)
	case w&0x0e000000 == 0x0a000000: // x101: data processing, register
		decodeDPReg(&i)
	case w&0x0e000000 == 0x0e000000: // x111: data processing, SIMD&FP
		decodeSIMD(&i)
	}
	return i
}

func (i *insn) copy(fields ...field) {
	i.op = opCopy
	i.fields = fields
}

func decodeDPImm(i *insn) {
	w := i.word
	sf := bits(w, 31, 31)
	switch bits(w, 25, 23) {
	case 0, 1: // ADR, ADRP
		imm := uint64(bits(w, 23, 5))<<2 | uint64(bits(w, 30, 29))
		i.op = opADR
		i.rt = bits(w, 4, 0)
		if bits(w, 31, 31) == 1 { // ADRP
			i.page = true
			i.off = sext(imm, 21) << 12
		} else {
			i.off = sext(imm, 21)
		}
	case 2: // add/subtract (immediate)
		if bits(w, 29, 29) == 1 { // flag-setting: Rd 31 is XZR
			i.copy(fRd, fRnSP)
		} else {
			i.copy(fRdSP, fRnSP)
		}
	case 4: // logical (immediate)
		n := bits(w, 22, 22)
		if sf == 0 && n == 1 {
			return
		}
		if !validBitMask(n, bits(w, 15, 10), sf == 1) {
			return
		}
		if bits(w, 30, 29) == 3 { // ANDS: Rd 31 is XZR
			i.copy(fRd, fRn)
		} else {
			i.copy(fRdSP, fRn)
		}
	case 5: // move wide
		opc := bits(w, 30, 29)
		if opc == 1 || sf == 0 && bits(w, 22, 21) >= 2 {
			return
		}
		if opc == 3 { // MOVK keeps the other bits
			i.copy(fRdRW)
		} else {
			i.copy(fRd)
		}
	case 6: // bitfield
		opc := bits(w, 30, 29)
		n := bits(w, 22, 22)
		if opc == 3 || n != sf || sf == 0 && (bits(w, 21, 21) == 1 || bits(w, 15, 15) == 1) {
			return
		}
		if opc == 1 { // BFM keeps the other bits
			i.copy(fRdRW, fRn)
		} else {
			i.copy(fRd, fRn)
		}
	case 7: // extract
		if bits(w, 30, 29) != 0 || bits(w, 21, 21) != 0 || bits(w, 22, 22) != sf || sf == 0 && bits(w, 15, 15) == 1 {
			return
		}
		i.copy(fRd, fRn, fRm)
	}
}

// validBitMask says whether N:imms encodes a bitmask immediate
// (DecodeBitMasks does not make it UNDEFINED).
func validBitMask(n, imms uint32, is64 bool) bool {
	v := n<<6 | (^imms & 0x3f)
	if v == 0 {
		return false
	}
	length := 31
	for v>>uint(length)&1 == 0 {
		length--
	}
	if length < 1 || !is64 && length > 5 {
		return false
	}
	levels := uint32(1)<<uint(length) - 1
	return imms&levels != levels
}

func decodeDPReg(i *insn) {
	w := i.word
	sf := bits(w, 31, 31)
	op1 := bits(w, 28, 28)
	op2 := bits(w, 24, 21)
	if op1 == 0 {
		if op2&8 == 0 { // logical (shifted register)
			if sf == 0 && bits(w, 15, 15) == 1 {
				return
			}
			i.copy(fRd, fRn, fRm)
			return
		}
		if op2&1 == 0 { // add/subtract (shifted register)
			if bits(w, 23, 22) == 3 || sf == 0 && bits(w, 15, 15) == 1 {
				return
			}
			i.copy(fRd, fRn, fRm)
			return
		}
		// add/subtract (extended register)
		if bits(w, 23, 22) != 0 || bits(w, 12, 10) > 4 {
			return
		}
		if bits(w, 29, 29) == 1 {
			i.copy(fRd, fRnSP, fRm)
		} else {
			i.copy(fRdSP, fRnSP, fRm)
		}
		return
	}
	switch {
	case op2 == 0: // add/subtract with carry
		if bits(w, 15, 10) != 0 {
			return
		}
		i.copy(fRd, fRn, fRm)
	case op2 == 2: // conditional compare (register / immediate)
		if bits(w, 29, 29) != 1 || bits(w, 10, 10) != 0 || bits(w, 4, 4) != 0 {
			return
		}
		if bits(w, 11, 11) == 0 {
			i.copy(fRn, fRm)
		} else {
			i.copy(fRn)
		}
	case op2 == 4: // conditional select
		if bits(w, 29, 29) != 0 || bits(w, 11, 11) != 0 {
			return
		}
		i.copy(fRd, fRn, fRm)
	case op2 == 6:
		if bits(w, 29, 29) != 0 {
			return
		}
		opcode := bits(w, 15, 10)
		if bits(w, 30, 30) == 0 { // data processing (2 source)
			switch opcode {
			case 2, 3, 8, 9, 10, 11: // UDIV, SDIV, LSLV, LSRV, ASRV, RORV
				i.copy(fRd, fRn, fRm)
			}
			return
		}
		// data processing (1 source)
		if bits(w, 20, 16) != 0 {
			return
		}
		switch {
		case opcode <= 2, opcode == 4, opcode == 5: // RBIT, REV16, REV32/REV, CLZ, CLS
			i.copy(dpRdRn...)
		case opcode == 3 && sf == 1: // REV (64-bit)
			i.copy(dpRdRn...)
		}
	case op2&8 != 0: // data processing (3 source)
		if bits(w, 30, 29) != 0 {
			return
		}
		op31 := bits(w, 23, 21)
		o0 := bits(w, 15, 15)
		switch {
		case op31 == 0: // MADD, MSUB
			i.copy(fRd, fRn, fRm, fRa)
		case sf == 1 && (op31 == 1 || op31 == 5): // SMADDL, SMSUBL, UMADDL, UMSUBL
			i.copy(fRd, fRn, fRm, fRa)
		case sf == 1 && (op31 == 2 || op31 == 6) && o0 == 0 && bits(w, 14, 10) == 31: // SMULH, UMULH
			i.copy(fRd, fRn, fRm)
		}
	}
}

// decodeSIMD recognises the SIMD&FP data-processing instructions that
// are translated so far (copied: their V registers are the host's).
func decodeSIMD(i *insn) {
	w := i.word
	if decodeFP(i) {
		return
	}
	switch {
	case w&0x9f20fc00 == 0x0e201c00: // AdvSIMD logical: AND, BIC, ORR, ORN, EOR, BSL, BIT, BIF
		i.copy()
	case w&0xbfe0fc00 == 0x0e000c00: // DUP (general): 0 Q 001110000 imm5 000011 Rn Rd
		imm5 := bits(w, 20, 16)
		q := bits(w, 30, 30)
		if imm5&0xf == 0 || imm5&0xf == 8 && q == 0 {
			return // reserved
		}
		i.copy(fRn)
	case w&0x9ff80400 == 0x0f000400: // AdvSIMD modified immediate
		// 0 Q op 0111100000 abc cmode o2 1 defgh Rd. o2 = 1 is FMOV
		// (half precision, ARMv8.2); op = 1 with cmode 1111 is FMOV
		// (double) with Q = 1 and unallocated with Q = 0.
		if bits(w, 11, 11) == 1 {
			return
		}
		if bits(w, 15, 12) == 15 && bits(w, 29, 29) == 1 && bits(w, 30, 30) == 0 {
			return
		}
		i.copy()
	}
}

// decodeFP recognises the ARMv8.0 scalar floating-point data-processing
// instructions of single and double precision (ftype 00 and 01), which
// run on the host as kwemu runs them (with the guest's FPCR and FPSR in
// the host's while translated code runs): arithmetic, comparisons,
// conditional compare and select, rounding to integral, conversions
// between the two precisions and to and from general registers, and FMOV.
// Half precision, fixed point and later instructions (FJCVTZS, FRINT32)
// are kwemu's. It says whether w is one; i.op is opCopy then.
func decodeFP(i *insn) bool {
	w := i.word
	ftype := bits(w, 23, 22)
	switch {
	case w&0x7f20fc00 == 0x1e200000: // conversion between FP and integer
		rmode, opcode, sf := bits(w, 20, 19), bits(w, 18, 16), bits(w, 31, 31)
		switch {
		case ftype > 1 && !(ftype == 2 && sf == 1 && rmode == 1 && opcode >= 6):
			return false // half precision; type 10 only for FMOV of the top 64 bits
		case opcode <= 1: // FCVT{N,P,M,Z}{S,U}: FP to general
			i.copy(fRd)
		case opcode <= 3 && rmode == 0: // SCVTF, UCVTF: general to FP
			i.copy(fRn)
		case opcode <= 5 && rmode == 0: // FCVTA{S,U}
			i.copy(fRd)
		case opcode == 6 && (rmode == 0 && sf == ftype || ftype == 2): // FMOV general <- FP
			i.copy(fRd)
		case opcode == 7 && (rmode == 0 && sf == ftype || ftype == 2): // FMOV FP <- general
			i.copy(fRn)
		default:
			return false
		}
		return true
	case ftype > 1:
		return false
	case w&0xff20fc07 == 0x1e202000: // FCMP, FCMPE (Rm, or #0.0 with Rm 0)
		if bits(w, 3, 3) == 1 && bits(w, 20, 16) != 0 {
			return false
		}
		if bits(w, 2, 0) != 0 {
			return false
		}
	case w&0xff207c00 == 0x1e204000: // data-processing, one source
		switch opcode := bits(w, 20, 15); {
		case opcode <= 3: // FMOV, FABS, FNEG, FSQRT
		case opcode == 4 && ftype == 1, opcode == 5 && ftype == 0: // FCVT between single and double
		case opcode >= 8 && opcode <= 12, opcode == 14, opcode == 15: // FRINTN, P, M, Z, A, X, I
		default:
			return false
		}
	case w&0xff200c00 == 0x1e200800: // data-processing, two sources
		if bits(w, 15, 12) > 8 { // FMUL ... FNMUL
			return false
		}
	case w&0xff000000 == 0x1f000000: // FMADD, FMSUB, FNMADD, FNMSUB
	case w&0xff200c00 == 0x1e200400: // FCCMP, FCCMPE
	case w&0xff200c00 == 0x1e200c00: // FCSEL
	case w&0xff201fe0 == 0x1e201000: // FMOV (immediate)
	default:
		return false
	}
	i.copy()
	return true
}

// fpEnvWord says whether instruction w (one decode accepts) depends on
// FPCR or sets FPSR's flags: floating-point arithmetic, comparisons,
// conversions and rounding, and MRS and MSR of FPCR and FPSR. Moves of
// bits (FMOV, FABS, FNEG, FCSEL, vector logic) do neither. A block runs
// such an instruction only with the guest's FPCR and FPSR in the host's
// (stubFPLoad).
func fpEnvWord(w uint32) bool {
	switch {
	case w&0xffffffc0 == 0xd53b4400, w&0xffffffc0 == 0xd51b4400: // MRS, MSR of FPCR, FPSR
		return true
	case w&0x7f20fc00 == 0x1e200000: // conversion between FP and integer
		return bits(w, 18, 16) < 6 // not FMOV
	case w&0xff207c00 == 0x1e204000: // one source
		return bits(w, 20, 15) > 2 // not FMOV, FABS, FNEG
	case w&0xff200c00 == 0x1e200c00, w&0xff201fe0 == 0x1e201000: // FCSEL, FMOV (immediate)
		return false
	case w&0x5f000000 == 0x1e000000, w&0x5f000000 == 0x1f000000: // other scalar FP (ftype checked by decodeFP)
		return true
	}
	return false
}

// isExclusive says whether w is an instruction translated code and Go
// run against the translator's exclusive monitor (opExclusive, opCLREX),
// never kwemu, whose own monitor would disagree with it.
func isExclusive(w uint32) bool {
	switch decode(w).op {
	case opExclusive, opCLREX:
		return true
	}
	return false
}

func decodeBranchSys(i *insn) {
	w := i.word
	switch {
	case w&0x7c000000 == 0x14000000: // B, BL
		i.op = opB
		i.link = bits(w, 31, 31) == 1
		i.off = sext(uint64(bits(w, 25, 0))<<2, 28)
	case w&0x7e000000 == 0x34000000: // CBZ, CBNZ
		i.op = opCB
		i.is64 = bits(w, 31, 31) == 1
		i.nonzero = bits(w, 24, 24) == 1
		i.rt = bits(w, 4, 0)
		i.off = sext(uint64(bits(w, 23, 5))<<2, 21)
	case w&0x7e000000 == 0x36000000: // TBZ, TBNZ
		i.op = opTB
		i.nonzero = bits(w, 24, 24) == 1
		i.bit = bits(w, 31, 31)<<5 | bits(w, 23, 19)
		i.rt = bits(w, 4, 0)
		i.off = sext(uint64(bits(w, 18, 5))<<2, 16)
	case w&0xff000010 == 0x54000000: // B.cond (bit 24 clear: not BC.cond)
		i.op = opBCond
		i.cond = bits(w, 3, 0)
		i.off = sext(uint64(bits(w, 23, 5))<<2, 21)
	case w&0xff00001f == 0xd4000001 && bits(w, 23, 21) == 0: // SVC
		i.op = opSVC
	case w&0xfe000000 == 0xd6000000: // branch (register)
		if w&0x001ffc1f != 0x001f0000 {
			return
		}
		switch bits(w, 24, 21) {
		case 0: // BR
			i.op = opBR
		case 1: // BLR
			i.op = opBR
			i.link = true
		case 2: // RET
			i.op = opBR
		default:
			return
		}
		i.rn = bits(w, 9, 5)
	case w&0xffc00000 == 0xd5000000: // system
		decodeSystem(i)
	}
}

func decodeSystem(i *insn) {
	w := i.word
	l := bits(w, 21, 21)
	op0 := bits(w, 20, 19)
	op1 := bits(w, 18, 16)
	crn := bits(w, 15, 12)
	crm := bits(w, 11, 8)
	op2 := bits(w, 7, 5)
	rt := bits(w, 4, 0)
	switch op0 {
	case 0:
		if l == 1 || op1 != 3 || rt != 31 {
			return
		}
		switch {
		case crn == 2: // hints: all NOPs for the guest
			i.op = opNOP
		case crn == 3 && (op2 == 4 || op2 == 5 || op2 == 6): // DSB, DMB, ISB (one CPU)
			i.op = opNOP
		case crn == 3 && op2 == 2: // CLREX
			i.op = opCLREX
		}
	case 1:
		if l == 0 && op1 == 3 && crn == 7 && crm == 4 && op2 == 1 { // DC ZVA
			i.op = opDCZVA
			i.rt = rt
		}
	case 3:
		var r sysReg
		switch {
		case op1 == 3 && crn == 13 && crm == 0 && op2 == 2:
			r = sysTPIDR
		case op1 == 3 && crn == 4 && crm == 2 && op2 == 0:
			r = sysNZCV
		case op1 == 3 && crn == 4 && crm == 4 && op2 == 0:
			r = sysFPCR
		case op1 == 3 && crn == 4 && crm == 4 && op2 == 1:
			r = sysFPSR
		case l == 1 && op1 == 3 && crn == 0 && crm == 0 && op2 == 1:
			r, i.constVal = sysConst, kwemuCTR
		case l == 1 && op1 == 3 && crn == 0 && crm == 0 && op2 == 7:
			r, i.constVal = sysConst, kwemuDCZID
		default:
			return
		}
		i.sys = r
		i.rt = rt
		if l == 1 {
			i.op = opMRS
		} else {
			i.op = opMSR
		}
	}
}

func decodeLoadStore(i *insn) {
	w := i.word
	switch {
	case w&0x3f000000 == 0x08000000: // load/store exclusive, ordered
		// LDXR, LDAXR, STXR, STLXR (o2 = 0, o1 = 0) and LDXP, LDAXP,
		// STXP, STLXP (o1 = 1, a W or X pair), with Rt2 (where there is
		// none) and a load's Rs 11111, as kwemu requires. LDAR, STLR, CAS
		// and CASP are kwemu's: they leave the monitor alone.
		o2, l, o1 := bits(w, 23, 23), bits(w, 22, 22), bits(w, 21, 21)
		size, rs, rt2 := bits(w, 31, 30), bits(w, 20, 16), bits(w, 14, 10)
		if o2 != 0 || o1 == 1 && size < 2 || o1 == 0 && rt2 != 31 || l == 1 && rs != 31 {
			return
		}
		i.op = opExclusive
		i.load = l == 1
		i.pair = o1 == 1
		i.size = size
		i.rm = rs
		i.rn = bits(w, 9, 5)
		i.rt = bits(w, 4, 0)
		i.rt2 = rt2
	case w&0x3b000000 == 0x18000000: // load register (literal)
		i.rt = bits(w, 4, 0)
		if bits(w, 26, 26) == 1 { // SIMD&FP: LDR St, Dt, Qt
			i.off = sext(uint64(bits(w, 23, 5))<<2, 21)
			i.mode = modeLiteral
			i.load = true
			i.simd = true
			switch bits(w, 31, 30) {
			case 0:
				i.size, i.form = 2, 2<<30|1<<26|1<<22
			case 1:
				i.size, i.form = 3, 3<<30|1<<26|1<<22
			case 2:
				i.size, i.form = 4, 1<<26|3<<22
			default:
				return
			}
			i.op = opLoadStore
			return
		}
		i.off = sext(uint64(bits(w, 23, 5))<<2, 21)
		i.mode = modeLiteral
		i.load = true
		switch bits(w, 31, 30) {
		case 0: // LDR Wt
			i.size = 2
			i.form = 2<<30 | 1<<22
		case 1: // LDR Xt
			i.size = 3
			i.form = 3<<30 | 1<<22
		case 2: // LDRSW
			i.size = 2
			i.form = 2<<30 | 2<<22
		case 3: // PRFM
			i.op = opNOP
			return
		}
		i.op = opLoadStore
	case w&0x38000000 == 0x28000000: // load/store pair
		decodePair(i)
	case w&0x3b000000 == 0x38000000: // load/store register (not the atomics' bit-24-set space)
		decodeSingle(i)
	case w&0x3b000000 == 0x39000000: // load/store register (unsigned immediate)
		decodeSingle(i)
	}
}

func decodePair(i *insn) {
	w := i.word
	idx := bits(w, 25, 23)
	if idx > 3 {
		return
	}
	opc := bits(w, 31, 30)
	load := bits(w, 22, 22) == 1
	i.simd = bits(w, 26, 26) == 1
	if opc == 3 {
		return
	}
	if i.simd {
		i.size = 2 + opc // S, D, Q
	} else {
		if opc == 1 && (!load || idx == 0) { // STGP, LDNPSW
			return
		}
		i.size = 2
		if opc == 2 {
			i.size = 3
		}
	}
	i.load = load
	i.pair = true
	i.form = w & 0xc4400000
	i.rt = bits(w, 4, 0)
	i.rt2 = bits(w, 14, 10)
	i.rn = bits(w, 9, 5)
	i.imm = sext(uint64(bits(w, 21, 15)), 7) << i.size
	switch idx {
	case 0, 2:
		i.mode = modeOffset
	case 1:
		i.mode = modePost
	case 3:
		i.mode = modePre
	}
	// Cases the architecture leaves CONSTRAINED UNPREDICTABLE, and the
	// order kwemu gives them, stay with kwemu: a load of one register
	// twice, a load that writes back into a register it loads.
	if load && i.rt == i.rt2 {
		return
	}
	if load && !i.simd && i.mode != modeOffset && i.rn != 31 && (i.rn == i.rt || i.rn == i.rt2) {
		return
	}
	i.op = opLoadStore
}

func decodeSingle(i *insn) {
	w := i.word
	size := bits(w, 31, 30)
	opc := bits(w, 23, 22)
	uimm := bits(w, 24, 24) == 1
	i.simd = bits(w, 26, 26) == 1
	// scale: log2 of the bytes accessed.
	scale := size
	if i.simd && opc >= 2 {
		if size != 0 {
			return
		}
		scale = 4 // Q
	}
	if !uimm {
		if bits(w, 21, 21) == 1 { // register offset (bits 11:10 = 10) or atomics
			if bits(w, 11, 10) != 2 {
				return
			}
			if bits(w, 15, 13)&2 == 0 {
				return
			}
			i.mode = modeReg
			i.rm = bits(w, 20, 16)
			i.option = bits(w, 15, 13)
			if bits(w, 12, 12) == 1 {
				i.amount = scale
			}
		} else {
			switch bits(w, 11, 10) {
			case 0, 2: // unscaled, unprivileged (a plain access at EL0)
				if i.simd && bits(w, 11, 10) == 2 {
					return // no unprivileged SIMD&FP forms
				}
				i.mode = modeOffset
			case 1:
				i.mode = modePost
			case 3:
				i.mode = modePre
			}
			i.imm = sext(uint64(bits(w, 20, 12)), 9)
		}
	} else {
		i.mode = modeOffset
		i.imm = int64(bits(w, 21, 10)) << scale
	}
	if i.simd {
		i.load = opc&1 == 1
		i.size = scale
		i.form = w & 0xc4c00000
		i.rt = bits(w, 4, 0)
		i.rn = bits(w, 9, 5)
		i.op = opLoadStore
		return
	}
	switch opc {
	case 0:
		i.load = false
	case 1:
		i.load = true
	case 2:
		if size == 3 { // PRFM / PRFUM: no effect; pre/post/unprivileged forms unallocated
			if i.mode == modePre || i.mode == modePost || !uimm && i.mode == modeOffset && bits(w, 11, 10) == 2 {
				return
			}
			i.op = opNOP
			return
		}
		i.load = true // LDRS* into X
	case 3:
		if size > 1 {
			return
		}
		i.load = true // LDRS* into W
	}
	i.size = size
	i.form = w & 0xc4c00000
	i.rt = bits(w, 4, 0)
	i.rn = bits(w, 9, 5)
	// A load that writes back into the register it loads stays with
	// kwemu (CONSTRAINED UNPREDICTABLE; kwemu keeps the loaded value).
	if i.load && (i.mode == modePre || i.mode == modePost) && i.rn != 31 && i.rn == i.rt {
		return
	}
	i.op = opLoadStore
}
