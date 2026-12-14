// A guest program for the differential test of the translator
// (TestTranslatedCodeMatchesKwemu): it runs instructions of every kind
// the translator handles, and some it leaves to kwemu, and writes to
// standard output a record of the registers (dump: x0-x30, sp, NZCV,
// q0-q31) at checkpoints, followed by its data area. Run on kwemu and
// translated, the outputs must be the same bytes. The body runs
// `rounds` times: code is translated only once it has run a few times
// (translate's threshold), so the later rounds run translated.
//
// Built with gen.go: clang --target=aarch64-linux-gnu assembles it
// (no relocations: adr, not adrp, finds the data), and the code is
// wrapped as a static ELF of one RWX segment, loaded at 0x401000.

	.equ	rounds, 6

	.text
	.globl _start

.macro DUMP
	bl	dump
.endm

// FPOPS runs floating-point operations under FPCR = x20 and dumps the
// registers: results in d/s and x registers, FPSR's flags in x17.
.macro FPOPS
	msr	fpcr, x20
	msr	fpsr, xzr
	movz	x0, #0x3ff0, lsl #48		// 1.0
	movz	x1, #0x4008, lsl #48		// 3.0
	movz	x2, #0x7ff4, lsl #48		// a signalling NaN
	movz	x3, #0x7ff8, lsl #48
	movk	x3, #0x0123			// a quiet NaN with a payload
	mov	x4, #1				// the smallest subnormal
	mov	x5, #0x7fefffffffffffff		// the largest double
	movz	x6, #0xbff8, lsl #48		// -1.5
	movz	x7, #0x3fe0, lsl #48		// 0.5
	movz	w8, #0x3fc0, lsl #16		// 1.5f
	movz	w9, #0x7f80, lsl #16
	movk	w9, #0x0001			// a signalling NaN (single)
	fmov	d0, x0
	fmov	d1, x1
	fmov	d2, x2
	fmov	d3, x3
	fmov	d4, x4
	fmov	d5, x5
	fmov	d6, x6
	fmov	d7, x7
	fmov	s8, w8
	fmov	s9, w9
	fdiv	d16, d0, d1			// inexact
	fadd	d17, d5, d5			// overflow
	fmul	d18, d4, d7			// underflow
	fdiv	d19, d0, d10			// d10 = 0: divide by zero after fmov below
	fmov	d10, xzr
	fdiv	d19, d0, d10
	fsub	d20, d2, d1			// invalid: a signalling NaN
	fadd	d21, d3, d1			// a quiet NaN propagates
	fmax	d22, d3, d1
	fmaxnm	d23, d3, d1
	fmin	d24, d6, d0
	fminnm	d25, d6, d3
	fnmul	d26, d6, d1
	fmadd	d27, d0, d1, d6
	fmsub	d28, d6, d6, d4
	fnmadd	d29, d7, d1, d0
	fnmsub	d30, d16, d1, d0
	fsqrt	d31, d1
	fabs	d11, d6
	fneg	d12, d0
	fcvt	s13, d16
	fcvt	d14, s8
	fadd	s15, s8, s9			// single, signalling NaN
	frintn	d0, d6
	frintp	d1, d6
	frintm	d2, d6
	frintz	d3, d6
	frinta	d4, d6
	frintx	d5, d16
	frinti	d7, d16
	fcvtzs	x21, d6
	fcvtzu	x22, d6
	fcvtns	x23, d27
	fcvtps	w24, d16
	fcvtms	x25, d6
	fcvtas	x26, d6
	fcvtau	w27, d16
	fcvtzs	w28, d17			// out of range: saturates, invalid
	scvtf	d8, x6
	ucvtf	s9, w6
	fmov	x10, d16
	fmov	w11, s8
	fmov	x12, v16.d[1]
	fmov	v20.d[1], x0
	fcmp	d16, d0
	cset	x13, mi
	fcmpe	d21, d0				// invalid: a NaN
	cset	x14, vs
	fcmp	d6, #0.0
	cset	x15, lt
	fccmp	d0, d1, #0x4, ne
	cset	x16, eq
	fcsel	d6, d0, d1, ge
	fmov	d10, #-2.5
	and	v0.16b, v16.16b, v17.16b
	orr	v1.16b, v16.16b, v17.16b
	eor	v2.16b, v16.16b, v17.16b
	bic	v3.16b, v16.16b, v17.16b
	orn	v4.8b, v16.8b, v17.8b
	mov	v5.16b, v16.16b
	bsl	v7.16b, v16.16b, v17.16b
	bit	v8.16b, v16.16b, v17.16b
	bif	v9.16b, v16.16b, v17.16b
	mrs	x17, fpsr
	mrs	x18, fpcr
	DUMP
.endm

_start:
	adr	x0, out
	msr	tpidr_el0, x0
body:
	mov	x29, sp
	// Distinct values in every register.
	movz	x0, #0x1111
	movk	x0, #0x2222, lsl #16
	movk	x0, #0x3333, lsl #32
	movk	x0, #0x8444, lsl #48
	mov	x1, #-7
	movz	x2, #0xfffe, lsl #48
	mov	x3, #0x7fffffff
	movz	x4, #0x8000, lsl #16
	mov	x5, #3
	mov	x6, #-1
	movz	x7, #0x1234
	mov	x8, #0x5555555555555555
	mov	x9, #0x0f0f0f0f0f0f0f0f
	mov	x10, #10
	mov	x11, #0x7f
	mov	x12, #0xff00
	mov	x13, #1
	mov	x14, #64
	mov	x15, #0x8000000000000000
	mov	x16, #0x1616
	mov	x17, #0x1717
	mov	x18, #0x1818
	mov	x19, #0x1919
	mov	x20, #-0x2020
	mov	x21, #0x2121
	mov	x22, #0x2222
	mov	x23, #0x2323
	mov	x24, #0x2424
	movz	x25, #0xabcd, lsl #16
	mov	x26, #-26
	mov	x27, #0x2727
	mov	x28, #0x2828
	DUMP

	// ---- integer data processing, homed and spilled registers ----
	add	x16, x17, x18
	sub	x24, x25, #0xfff
	add	x25, x24, #1, lsl #12
	adds	x26, x27, x28
	subs	x27, x26, x0
	add	w28, w16, w17, lsl #3
	sub	x29, x29, #0
	add	x0, x24, x25, asr #7
	add	x1, x26, w27, sxtw #2
	add	x2, x28, w16, uxth #1
	adds	x3, x3, #1
	adc	x4, x16, x17
	sbcs	x5, x24, x25
	and	x16, x8, #0xff00ff00ff00ff00
	orr	x17, x9, #0x8000000000000001
	eor	x18, x16, #0x7
	ands	x24, x8, #0x6
	bic	x25, x9, x16, lsl #4
	orn	x26, x24, x25, ror #3
	eon	w27, w16, w17
	ubfx	x6, x8, #3, #17
	sbfx	x7, x25, #40, #20
	bfi	x16, x9, #12, #8
	bfxil	x17, x24, #5, #11
	lsl	x18, x24, #13
	lsr	w24, w25, #9
	asr	x25, x26, #63
	extr	x26, x16, x17, #23
	ror	w27, w18, #5
	movk	x28, #0xbeef, lsl #32
	DUMP
	cmp	x16, x17
	csel	x0, x16, x17, lt
	csinc	x1, x24, x25, ge
	csinv	x2, x26, x27, eq
	csneg	x3, x28, x18, ne
	cset	x4, hi
	ccmp	x24, #5, #4, ne
	cset	x5, eq
	ccmn	x25, x26, #2, ge
	cset	x6, cs
	mul	x16, x17, x18
	madd	x24, x25, x26, x27
	msub	x7, x16, x24, x28
	smull	x25, w26, w27
	umulh	x26, x8, x9
	smulh	x27, x15, x1
	umaddl	x28, w8, w9, x16
	udiv	x16, x17, x10
	sdiv	x17, x15, x6
	sdiv	x18, x24, xzr
	udiv	w24, w25, w13
	lslv	x25, x26, x5
	lsrv	w26, w27, w14
	asrv	x27, x15, x10
	rorv	x28, x8, x24
	rbit	x16, x17
	rev	x17, x18
	rev16	w18, w24
	rev32	x24, x25
	clz	x25, x26
	cls	w26, w27
	DUMP

	// ---- loads and stores ----
	adr	x24, data
	mov	x19, x24
	str	x8, [x24]
	str	w9, [x24, #8]
	strh	w12, [x24, #12]
	strb	w11, [x24, #14]
	stur	x15, [x24, #17]
	ldr	x0, [x24]
	ldr	w1, [x24, #8]
	ldrh	w2, [x24, #12]
	ldrb	w3, [x24, #14]
	ldrsb	x4, [x24, #14]
	ldrsh	w5, [x24, #12]
	ldrsw	x6, [x19, #4]
	ldur	x7, [x24, #17]
	ldur	x16, [x24, #1]
	str	x27, [x24, #32]!
	ldr	x25, [x24], #-16
	str	x26, [x19, x10, lsl #3]
	ldr	x17, [x19, w10, uxtw #3]
	mov	x18, #-8
	ldr	x18, [x19, x18, sxtx]
	ldr	w28, [x19, w13, sxtw]
	stp	x16, x17, [x24, #64]
	ldp	x26, x27, [x24, #64]
	stp	w5, w6, [x24, #-8]!
	ldpsw	x16, x17, [x24], #24
	ldp	w18, w28, [x19]
	ldr	x20, lit
	ldr	w21, lit
	ldrsw	x22, lit
	prfm	pldl1keep, [x19]
	// sp as base, pre/post index
	sub	sp, sp, #64
	stp	x0, x1, [sp, #16]
	str	x2, [sp, #-16]!
	ldp	x23, x3, [sp, #32]
	ldr	x4, [sp], #16
	add	sp, sp, #64
	DUMP
	// SIMD and FP loads and stores, DUP, MOVI
	dup	v0.2d, x8
	dup	v1.4s, w9
	dup	v2.16b, w11
	movi	v3.2d, #0xff00ff00ff00ff00
	movi	v4.4s, #0x7f, lsl #8
	mvni	v5.8h, #0x12
	str	q0, [x19, #128]
	str	q1, [x19, #144]
	stur	q2, [x19, #161]
	str	d3, [x19, #192]
	str	s4, [x19, #200]
	stp	q1, q2, [x19, #224]
	ldr	q6, [x19, #128]
	ldur	q7, [x19, #161]
	ldr	d8, [x19, #192]
	ldr	s9, [x19, #200]
	ldp	q10, q11, [x19, #224]
	ldp	d12, d13, [x19, #128]
	ldr	q14, [x19, x14]
	ldr	q15, litq
	ldr	d16, lit
	stp	q5, q4, [x24, #32]!
	ldp	s17, s18, [x24], #-8
	DUMP
	// DC ZVA zeroes 64 bytes
	add	x0, x19, #320
	dc	zva, x0
	ldp	x1, x2, [x19, #320]
	ldp	x3, x4, [x19, #376]
	// An access across a page boundary (kwemu does it)
	adr	x5, page2
	str	x8, [x5, #-4]
	ldr	x6, [x5, #-4]
	ldr	w7, [x5, #-2]
	// Flags live across loads and stores
	cmp	x8, x8
	ldr	x9, [x19]
	str	x9, [x19, #8]
	cset	x10, eq
	DUMP

	// ---- branches ----
	mov	x0, #0
	mov	x1, #100
1:	add	x0, x0, x1
	subs	x1, x1, #1
	b.ne	1b
	mov	x2, #0
	mov	x24, #37
2:	tbz	x24, #0, 3f
	add	x2, x2, #1
3:	lsr	x24, x24, #1
	cbnz	x24, 2b
	mov	x3, #0
	mov	x25, #5
4:	add	x3, x3, x25
	sub	x25, x25, #1
	cbz	x25, 5f
	b	4b
5:	bl	leaf
	mov	x4, x0
	adr	x26, leaf
	blr	x26
	mov	x5, x0
	adr	x27, 6f
	br	x27
	mov	x5, #0xbad
6:	mov	x6, #0
	mov	x16, #8
7:	tbnz	x16, #3, 8f
	add	x6, x6, #1
8:	sub	x16, x16, #1
	cbnz	x16, 7b
	.inst	0x90000009              // adrp x9, . (this page)
	.inst	0xb000000a              // adrp x10, . + 4096
	.inst	0xf0fffffb              // adrp x27, . - 4096 (x27 is homeless)
	mov	x8, #174                // getuid: 0 for root, the same in both runs
	svc	#0
	mov	x7, #1
	DUMP

	// ---- NZCV and TPIDR by MRS and MSR ----
	mov	x0, #0x60000000
	msr	nzcv, x0
	mrs	x1, nzcv
	cset	x2, eq
	cset	x3, cs
	mrs	x16, tpidr_el0
	mov	x17, #0x1234
	msr	tpidr_el0, x17
	mrs	x18, tpidr_el0
	msr	tpidr_el0, x16
	mrs	x24, ctr_el0
	mrs	x25, dczid_el0
	DUMP

	// ---- FPCR and FPSR by MRS and MSR: only the bits kwemu keeps ----
	mrs	x19, fpcr
	mrs	x20, fpsr
	mov	x0, #-1
	msr	fpcr, x0
	mrs	x1, fpcr
	msr	fpsr, x0
	mrs	x2, fpsr
	movz	x26, #0x00c0, lsl #16	// RMode = RZ, a spilled register
	msr	fpcr, x26
	mrs	x24, fpcr		// into a spilled register
	movz	x3, #0x9f
	movk	x3, #0x0800, lsl #16
	msr	fpsr, x3
	mrs	x4, fpsr
	msr	fpcr, x19
	msr	fpsr, x20
	mrs	x5, fpcr
	mrs	x6, fpsr
	DUMP

	// ---- exclusive loads and stores of one register, and CLREX ----
	adr	x0, data
	add	x0, x0, #256
	movz	x1, #0x1122
	str	x1, [x0]
	add	x6, x0, #8
	ldaxr	x2, [x0]
	add	x2, x2, #1
	stlxr	w3, x2, [x0]		// passes: w3 = 0
	ldxr	w4, [x0]
	stxr	w5, w1, [x6]		// another address: fails
	stxr	w7, w1, [x0]		// the monitor closed by the failure: fails
	ldxrh	w8, [x0]
	stxrb	w9, w8, [x0]		// another size: fails
	ldxrb	w10, [x0]
	clrex
	stxrb	w11, w10, [x0]		// closed by CLREX: fails
	ldxr	x12, [x0]
	stxr	w13, xzr, [x0]		// passes: stores 0
	ldr	x14, [x0]
	ldaxrh	w15, [x6]
	stlxrh	w16, w1, [x6]		// passes
	ldr	x17, [x6]
	DUMP

	// pairs, and mixed sizes
	adr	x0, data
	add	x0, x0, #512
	movz	x1, #0x3344
	movk	x1, #0x5566, lsl #48
	stp	x1, x1, [x0]
	ldxp	x2, x3, [x0]
	add	x2, x2, #1
	stxp	w4, x3, x2, [x0]	// passes
	ldaxp	w5, w6, [x0]
	stlxp	w7, w6, w5, [x0]	// passes: one word
	ldxr	x8, [x0]
	stxp	w9, w1, w8, [x0]	// the same 8 bytes: passes
	ldxp	w10, w11, [x0]
	stxr	w12, x1, [x0]		// the same 8 bytes: passes
	ldxp	x13, x14, [x0]
	stxp	w15, w1, w1, [x0, #0]	// 16 bytes: passes
	ldxr	w16, [x0]
	stxp	w17, w1, w1, [x0]	// another size: fails
	ldxp	x19, x19, [x0]		// Rt = Rt2: Rt2 wins
	ldp	x20, x21, [x0]
	ldr	x22, [x0, #8]
	DUMP
	mov	x6, sp
	sub	sp, sp, #32
	stp	x1, x1, [sp]
	ldxr	x1, [sp]
	add	x1, x1, #2
	stxr	w2, x1, [sp]
	ldaxp	x3, x4, [sp]
	stlxp	w5, x4, x3, [sp]
	ldp	x7, x8, [sp]
	mov	sp, x6
	DUMP

	// ---- scalar floating point and vector logic: the same operations
	// under four FPCR settings (default; FZ and DN; RMode RP; RMode RM),
	// with FPSR's flags read after each set ----
	mrs	x19, fpcr
	mov	x20, #0
	FPOPS
	movz	x20, #0x0300, lsl #16		// FZ, DN
	FPOPS
	movz	x20, #0x0040, lsl #16		// RP
	FPOPS
	movz	x20, #0x0080, lsl #16		// RM
	FPOPS
	msr	fpcr, x19
	msr	fpsr, xzr

	// ---- self-modifying code ----
	adr	x0, smc
	ldr	w1, movz42
	str	w1, [x0]
	dc	cvau, x0
	dsb	ish
	ic	ivau, x0
	dsb	ish
	isb
	bl	smc
	mov	x2, x0
	adr	x0, smc
	ldr	w1, movz43
	str	w1, [x0]
	dc	cvau, x0
	dsb	ish
	ic	ivau, x0
	dsb	ish
	isb
	bl	smc
	mov	x3, x0
	DUMP

	// ---- the next round ----
	adr	x0, round
	ldr	x1, [x0]
	add	x1, x1, #1
	str	x1, [x0]
	cmp	x1, #rounds
	b.ne	body

	// ---- write the record and the data area, exit ----
	mrs	x2, tpidr_el0
	adr	x1, out
	sub	x2, x2, x1
	mov	x0, #1
	mov	x8, #64                 // write
	svc	#0
	adr	x1, data
	mov	x2, #512
	mov	x0, #1
	mov	x8, #64
	svc	#0
	mov	x0, #0
	mov	x8, #93                 // exit
	svc	#0

leaf:
	mov	x0, #77
	ret

smc:
	movz	x0, #1
	ret

	.balign 4
movz42:	movz	x0, #42
movz43:	movz	x0, #43
	.balign 16
litq:	.quad	0x0123456789abcdef, 0xfedcba9876543210
lit:	.quad	0x8899aabbccddeeff

// dump: append x0-x30, sp (as the caller had it), NZCV and q0-q31 to
// the record at TPIDR_EL0 (800 bytes), and move it on. Clobbers x30
// (the BL) only.
dump:
	str	x0, [sp, #-16]!
	mrs	x0, tpidr_el0
	stp	x1, x2, [x0, #8]
	stp	x3, x4, [x0, #24]
	stp	x5, x6, [x0, #40]
	stp	x7, x8, [x0, #56]
	stp	x9, x10, [x0, #72]
	stp	x11, x12, [x0, #88]
	stp	x13, x14, [x0, #104]
	stp	x15, x16, [x0, #120]
	stp	x17, x18, [x0, #136]
	stp	x19, x20, [x0, #152]
	stp	x21, x22, [x0, #168]
	stp	x23, x24, [x0, #184]
	stp	x25, x26, [x0, #200]
	stp	x27, x28, [x0, #216]
	stp	x29, x30, [x0, #232]
	ldr	x1, [sp]
	str	x1, [x0]
	add	x1, sp, #16
	str	x1, [x0, #248]
	mrs	x1, nzcv
	str	x1, [x0, #256]
	add	x1, x0, #272
	stp	q0, q1, [x1, #0]
	stp	q2, q3, [x1, #32]
	stp	q4, q5, [x1, #64]
	stp	q6, q7, [x1, #96]
	stp	q8, q9, [x1, #128]
	stp	q10, q11, [x1, #160]
	stp	q12, q13, [x1, #192]
	stp	q14, q15, [x1, #224]
	stp	q16, q17, [x1, #256]
	stp	q18, q19, [x1, #288]
	stp	q20, q21, [x1, #320]
	stp	q22, q23, [x1, #352]
	stp	q24, q25, [x1, #384]
	stp	q26, q27, [x1, #416]
	stp	q28, q29, [x1, #448]
	stp	q30, q31, [x1, #480]
	ldr	x1, [x0, #8]
	add	x0, x0, #800
	msr	tpidr_el0, x0
	ldr	x0, [sp], #16
	ret

	.balign 8
round:	.quad	0

	.balign 4096
data:	.skip	4096
page2:	.skip	4096
out:	.skip	131072
