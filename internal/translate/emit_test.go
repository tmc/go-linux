package translate

import "testing"

// TestEncodings compares the encoder with what an assembler (clang
// --target=aarch64-linux-gnu) makes of the same instructions.
func TestEncodings(t *testing.T) {
	var a asm
	a.addImm(1, 2, 4095)                   // add x1, x2, #4095
	a.addImm(25, sp, 4096)                 // add x25, sp, #1, lsl #12
	a.subImm(16, 25, 512)                  // sub x16, x25, #512
	a.subImm(sp, 3, 8)                     // sub sp, x3, #8
	a.addReg(16, 25, 17, 5)                // add x16, x25, x17, lsl #5
	a.eorLSR(24, 24, 17, 12)               // eor x24, x24, x17, lsr #12
	a.movReg(5, 30)                        // mov x5, x30
	a.ubfx(17, 16, 12, 10)                 // ubfx x17, x16, #12, #10
	a.movz(17, 0x1234, 1)                  // movz x17, #0x1234, lsl #16
	a.movk(17, 0xbeef, 2)                  // movk x17, #0xbeef, lsl #32
	a.ldrImm(0, 3, 4, 7)                   // ldrb w3, [x4, #7]
	a.ldrImm(1, 3, 4, 14)                  // ldrh w3, [x4, #14]
	a.ldrImm(2, 3, 4, 28)                  // ldr w3, [x4, #28]
	a.ldrImm(3, 3, 4, 32760)               // ldr x3, [x4, #32760]
	a.strImm(0, 3, 4, 1)                   // strb w3, [x4, #1]
	a.strImm(3, 3, 4, 8)                   // str x3, [x4, #8]
	a.ldur(16, 25, -256)                   // ldur x16, [x25, #-256]
	a.stur(17, 25, -8)                     // stur x17, [x25, #-8]
	a.ldurW(16, 16, 4)                     // ldur w16, [x16, #4]
	a.ldpX(24, 16, 16, 256)                // ldp x24, x16, [x16, #256]
	a.stpX(0, 1, 16, -512)                 // stp x0, x1, [x16, #-512]
	a.ldpX(2, 3, 16, 504)                  // ldp x2, x3, [x16, #504]
	a.b(2)                                 // b .+8
	a.b(-1)                                // b .-4
	a.bcond(1, 3)                          // b.ne .+12
	a.bcond(0, -2)                         // b.eq .-8
	a.cbnz(true, 24, 4)                    // cbnz x24, .+16
	a.cbz(false, 16, 2)                    // cbz w16, .+8
	a.cbnz(false, 16, -1)                  // cbnz w16, .-4
	a.tbnz(26, 63, 5)                      // tbnz x26, #63, .+20
	a.tbz(3, 5, -2)                        // tbz x3, #5, .-8
	a.br(16)                               // br x16
	a.ret()                                // ret
	a.mrsNZCV(16)                          // mrs x16, nzcv
	a.msrNZCV(16)                          // msr nzcv, x16
	a.eorBit(17, 17, 9)                    // eor x17, x17, #0x200
	a.eorBit(1, 2, 0)                      // eor x1, x2, #1
	a.ldpQ(0, 1, 16, 256)                  // ldp q0, q1, [x16, #256]
	a.stpQ(30, 31, 16, 736)                // stp q30, q31, [x16, #736]
	a.addImm(16, 25, 49152)                // add x16, x25, #12, lsl #12
	a.stpX(zr, zr, 17, 48)                 // stp xzr, xzr, [x17, #48]
	a.adr(17, 0)                           // adr x17, .
	a.adr(27, 7)                           // adr x27, .+28
	a.adr(17, -10)                         // adr x17, .-40
	a.andHighOrLow(16, 17)                 // and x16, x17, #0xffff000000000003
	a.pageOffset(24, 16)                   // and x24, x16, #0xfff
	a.insertPageOffset(17, 16)             // bfxil x17, x16, #0, #12
	a.andW(24, 3, fpcrBits)                // and w24, w3, #0x07c00000
	a.andRegW(24, 3, 27)                   // and w24, w3, w27
	a.sturW(24, 17, -20)                   // stur w24, [x17, #-20]
	a.ldurW(5, 17, -16)                    // ldur w5, [x17, #-16]
	a.andLowBits(24, 16, 1)                // and x24, x16, #1
	a.andLowBits(24, 16, 3)                // and x24, x16, #7
	a.andLowBits(24, 16, 4)                // and x24, x16, #15
	a.movn(17, 0)                          // movn x17, #0
	a.andImm(24, 16, 0xfff)                // and x24, x16, #0xfff
	a.andImm(27, 27, ^uint64(0xfff)|0x807) // and x27, x27, #0xfffffffffffff807
	a.orrImm(24, 16, 0xc00)                // orr x24, x16, #0xc00
	a.andImm(27, 16, ^uint64(0xfff))       // and x27, x16, #0xfffffffffffff000
	want := []uint32{
		0x913ffc41, 0x914007f9, 0xd1080330, 0xd100207f, 0x8b111730, 0xca513318, 0xaa1e03e5,
		0xd34c5611, 0xd2a24691, 0xf2d7ddf1, 0x39401c83, 0x79401c83, 0xb9401c83, 0xf97ffc83,
		0x39000483, 0xf9000483, 0xf8500330, 0xf81f8331, 0xb8404210, 0xa9504218, 0xa9200600,
		0xa95f8e02, 0x14000002, 0x17ffffff, 0x54000061, 0x54ffffc0, 0xb5000098, 0x34000050,
		0x35fffff0, 0xb7f800ba, 0x362fffc3, 0xd61f0200, 0xd65f03c0, 0xd53b4210, 0xd51b4210,
		0xd2770231, 0xd2400041, 0xad480600, 0xad177e1e, 0x91403330, 0xa9037e3f,
		0x10000011, 0x100000fb, 0x10fffed1, 0x92504630, 0x92402e18, 0xb3402e11, 0x120a1078, 0xa1b0078, 0xb81ec238, 0xb85f0225, 0x92400218, 0x92400a18, 0x92400e18, 0x92800011, 0x92402e18, 0x9275df7b, 0xb2760618, 0x9274ce1b,
	}
	if len(a.w) != len(want) {
		t.Fatalf("%d words, want %d", len(a.w), len(want))
	}
	for i := range want {
		if a.w[i] != want[i] {
			t.Errorf("word %d: %#08x, want %#08x", i, a.w[i], want[i])
		}
	}
}

func TestPatch(t *testing.T) {
	var a asm
	a.b(0)
	a.bcond(1, 0)
	a.cbnz(true, 3, 0)
	a.tbz(4, 40, 0)
	for i := range 4 {
		a.patch(i, 10)
	}
	var w asm
	w.b(10)
	w.bcond(1, 9)
	w.cbnz(true, 3, 8)
	w.tbz(4, 40, 7)
	for i := range w.w {
		if a.w[i] != w.w[i] {
			t.Errorf("word %d: %#08x, want %#08x", i, a.w[i], w.w[i])
		}
	}
}

func TestMovConst(t *testing.T) {
	for _, c := range []struct {
		v     uint64
		words int
	}{{0, 1}, {0x400100, 2}, {0x7fff_f000_0000, 2}, {0xffff_0000_0000_0001, 2}, {0x1234_5678_9abc_def0, 4}} {
		var a asm
		a.movConst(17, c.v)
		if len(a.w) != c.words {
			t.Errorf("%#x: %d words, want %d", c.v, len(a.w), c.words)
		}
		// Evaluate the MOVZ/MOVK sequence.
		var x uint64
		for _, w := range a.w {
			hw := (w >> 21) & 3
			imm := uint64(w>>5) & 0xffff
			if w&0xff800000 == 0xd2800000 {
				x = imm << (16 * hw)
			} else {
				x = x&^(0xffff<<(16*hw)) | imm<<(16*hw)
			}
		}
		if x != c.v {
			t.Errorf("%#x: sequence makes %#x", c.v, x)
		}
	}
}
