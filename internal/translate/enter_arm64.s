//go:build darwin || linux

#include "textflag.h"

// func enter(entry, target, s uintptr, budget int64) int64
//
// Runs translated code: the entry stub loads the guest registers from
// the state at s and branches to target; the exit stub stores them and
// returns here with the budget left in R26. Translated code never
// touches R18, R28 (g), R29 or RSP; every other general register is
// the guest's or scratch, which Go assembly may clobber.
TEXT ·enter(SB), NOSPLIT, $16-40
	MOVD	entry+0(FP), R0
	MOVD	target+8(FP), R27
	MOVD	s+16(FP), R25
	MOVD	budget+24(FP), R26
	CALL	(R0)
	MOVD	R26, ret+32(FP)
	RET

// func enterSync(entry, target, s uintptr, budget int64) int64
//
// enter after an instruction barrier: for code written since this CPU
// last ran translated code.
TEXT ·enterSync(SB), NOSPLIT, $16-40
	MOVD	entry+0(FP), R0
	MOVD	target+8(FP), R27
	MOVD	s+16(FP), R25
	MOVD	budget+24(FP), R26
	ISB	$15
	CALL	(R0)
	MOVD	R26, ret+32(FP)
	RET

// func syncCode(start, end uintptr)
//
// Cleans the data cache and invalidates the instruction cache over
// [start, end), by 16-byte lines (the smallest the architecture allows:
// macOS traps reads of CTR_EL0, which states the real ones).
TEXT ·syncCode(SB), NOSPLIT, $0-16
	MOVD	start+0(FP), R0
	MOVD	end+8(FP), R1
	BIC	$15, R0, R5
dloop:
	WORD	$0xd50b7b25 // DC CVAU, X5
	ADD	$16, R5, R5
	CMP	R1, R5
	BLO	dloop
	WORD	$0xd5033b9f // DSB ISH
	BIC	$15, R0, R5
iloop:
	WORD	$0xd50b7525 // IC IVAU, X5
	ADD	$16, R5, R5
	CMP	R1, R5
	BLO	iloop
	WORD	$0xd5033b9f // DSB ISH
	WORD	$0xd5033fdf // ISB
	RET
