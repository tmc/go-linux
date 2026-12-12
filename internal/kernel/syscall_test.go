package kernel

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/goccy/linuxwasm2go/base"
)

type stubHook struct {
	enter func(*Syscall) bool
	exit  func(*Syscall)
}

func (h stubHook) Enter(c *Syscall) bool {
	if h.enter != nil {
		return h.enter(c)
	}
	return false
}

func (h stubHook) Exit(c *Syscall) {
	if h.exit != nil {
		h.exit(c)
	}
}

func makeFakeSyscallModule(t *testing.T) *base.Module {
	t.Helper()
	mem := make([]byte, sysCallTable+8*numSyscalls+4096)
	t0 := make([]any, 5)
	// Slot 1: shared default syscall returning 42.
	t0[1] = syscallFunc(func(m *base.Module, regs int64) int64 { return 42 })
	// Slot 2: getpid returning 123.
	t0[2] = syscallFunc(func(m *base.Module, regs int64) int64 { return 123 })
	// Slot 3: gettid returning 456.
	t0[3] = syscallFunc(func(m *base.Module, regs int64) int64 { return 456 })
	// Slot 4: distinct syscall returning x0 + x1.
	t0[4] = syscallFunc(func(m *base.Module, regs int64) int64 {
		r := m.Memory[uint32(regs):]
		return int64(binary.LittleEndian.Uint64(r[0:]) + binary.LittleEndian.Uint64(r[8:]))
	})
	for nr := range numSyscalls {
		slot := uint64(1)
		switch nr {
		case sysGetpid:
			slot = 2
		case sysGettid:
			slot = 3
		case 56: // openat
			slot = 4
		}
		binary.LittleEndian.PutUint64(mem[sysCallTable+8*nr:], slot)
	}
	return &base.Module{Memory: mem, T0: t0}
}

func writeRegs(mem []byte, regs int64, nr int, args [6]uint64) {
	r := mem[uint32(regs):]
	for i, a := range args {
		binary.LittleEndian.PutUint64(r[8*i:], a)
	}
	binary.LittleEndian.PutUint64(r[8*8:], uint64(nr))
}

func TestReadSyscallTableErrors(t *testing.T) {
	t.Run("memory too small", func(t *testing.T) {
		m := &base.Module{Memory: make([]byte, sysCallTable)}
		_, err := readSyscallTable(m)
		if err == nil || !strings.Contains(err.Error(), "memory too small") {
			t.Fatalf("err = %v, want memory too small", err)
		}
	})

	t.Run("zero slot", func(t *testing.T) {
		m := makeFakeSyscallModule(t)
		binary.LittleEndian.PutUint64(m.Memory[sysCallTable:], 0)
		_, err := readSyscallTable(m)
		if err == nil || !strings.Contains(err.Error(), "not a function") {
			t.Fatalf("err = %v, want not a function", err)
		}
	})

	t.Run("slot out of range", func(t *testing.T) {
		m := makeFakeSyscallModule(t)
		binary.LittleEndian.PutUint64(m.Memory[sysCallTable+8*5:], uint64(len(m.T0)))
		_, err := readSyscallTable(m)
		if err == nil || !strings.Contains(err.Error(), "not a function") {
			t.Fatalf("err = %v, want not a function", err)
		}
	})

	t.Run("wrong function type", func(t *testing.T) {
		m := makeFakeSyscallModule(t)
		m.T0[4] = func() {}
		_, err := readSyscallTable(m)
		if err == nil || !strings.Contains(err.Error(), "has type") {
			t.Fatalf("err = %v, want has type", err)
		}
	})
}

func TestInstallSyscallHookAndStrays(t *testing.T) {
	m := makeFakeSyscallModule(t)
	var entered, exited int
	var gotPID, gotTID int
	var gotTask uint64
	var gotArgs [6]uint64
	var gotRet int64
	skipNext := false

	hook := stubHook{
		enter: func(c *Syscall) bool {
			entered++
			gotPID = c.PID()
			gotTID = c.TID()
			gotTask = c.Task()
			gotArgs = c.Args
			if skipNext {
				c.Ret = -5
				return true
			}
			return false
		},
		exit: func(c *Syscall) {
			exited++
			gotRet = c.Ret
		},
	}

	s, err := installSyscallHook(m, hook)
	if err != nil {
		t.Fatal(err)
	}
	k := &Kernel{sys: s}
	if n := (&Kernel{}).SyscallStrays(); n != 0 {
		t.Fatalf("nil sys SyscallStrays = %d, want 0", n)
	}

	regs := int64(sysCallTable + 8*numSyscalls + 64)
	// Normal call through slot 4 (openat = 56).
	writeRegs(m.Memory, regs, 56, [6]uint64{10, 20, 3, 4, 5, 6})
	ret := m.T0[4].(syscallFunc)(m, regs)
	if ret != 30 || gotRet != 30 {
		t.Fatalf("ret=%d gotRet=%d, want 30", ret, gotRet)
	}
	if entered != 1 || exited != 1 {
		t.Fatalf("entered=%d exited=%d, want 1, 1", entered, exited)
	}
	if gotPID != 123 || gotTID != 456 || gotTask != uint64(regs) {
		t.Fatalf("pid=%d tid=%d task=%d, want 123, 456, %d", gotPID, gotTID, gotTask, regs)
	}
	if gotArgs != ([6]uint64{10, 20, 3, 4, 5, 6}) {
		t.Fatalf("args = %v", gotArgs)
	}
	if n := k.SyscallStrays(); n != 0 {
		t.Fatalf("SyscallStrays = %d, want 0", n)
	}

	// Skipped call does not invoke Exit.
	skipNext = true
	ret = m.T0[4].(syscallFunc)(m, regs)
	if ret != -5 {
		t.Fatalf("skipped ret = %d, want -5", ret)
	}
	if entered != 2 || exited != 1 {
		t.Fatalf("after skip: entered=%d exited=%d, want 2, 1", entered, exited)
	}
	skipNext = false

	// Stray call: x8 names syscall 1 (slot 1) but invokes slot 4.
	writeRegs(m.Memory, regs, 1, [6]uint64{})
	_ = m.T0[4].(syscallFunc)(m, regs)
	if n := k.SyscallStrays(); n != 1 {
		t.Fatalf("SyscallStrays = %d, want 1", n)
	}
}
