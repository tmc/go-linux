package kernel

import (
	"encoding/binary"
	"fmt"
	"sync/atomic"

	"github.com/goccy/linuxwasm2go/base"
)

// The guest's system calls all pass through one indirect call: the
// arch's do_syscall (unkernel arch/wasm/kernel/traps.c) runs
//
//	regs->user.x[0] = sys_call_table[nr](regs);
//
// for every number in range, after seccomp and a tracer's entry stop.
// sys_call_table holds function table indexes, so wrapping the table's
// entries of the module's function table hooks every call, in the
// interpreter and in the native code alike (both call through T0).
//
// The table's place is a property of the kernel bundle; readSyscallTable
// checks it before wrapping anything.
const (
	// sysCallTable is the linear address of sys_call_table in
	// linuxwasm2go v0.1.0 (Fn194: CMP $472; MOVD $96032).
	sysCallTable = 96032
	// numSyscalls is its length, __NR_syscalls.
	numSyscalls = 473
)

// arm64 system call numbers the hook itself uses.
const (
	sysGetpid = 172
	sysGettid = 178
)

// syscallFunc is the type of a system call's entry: it takes the
// address of the caller's pt_regs and returns the result.
type syscallFunc = func(*base.Module, int64) int64

// Syscall is one system call of a guest task, as the hook sees it.
type Syscall struct {
	// Num is the arm64 system call number (x8).
	Num int
	// Args are the arguments (x0 to x5). Pointers are the task's
	// virtual addresses.
	Args [6]uint64
	// Ret is the result: in Exit, what the call returned; in Enter, the
	// result to return instead of making the call.
	Ret int64

	s    *syscalls
	m    *base.Module
	regs int64
}

// SyscallHook observes and may replace the guest's system calls. Its
// methods run on the guest's CPU, one at a time, inside the kernel:
// they must not block, and must not use the machine.
type SyscallHook interface {
	// Enter is called before the kernel runs a call. If it returns
	// true the call is not made and c.Ret is its result (a negative
	// errno for an error).
	Enter(c *Syscall) (skip bool)
	// Exit is called after the call with c.Ret set. It is not called
	// for a skipped call, nor for one that does not return (exit,
	// exit_group), nor when the kernel ends while a call blocks.
	Exit(c *Syscall)
}

// PID returns the calling task's process ID in its own PID namespace.
func (c *Syscall) PID() int { return int(c.s.orig[sysGetpid](c.m, c.regs)) }

// TID returns the calling task's thread ID in its own PID namespace.
func (c *Syscall) TID() int { return int(c.s.orig[sysGettid](c.m, c.regs)) }

// Task returns an identifier of the calling task that needs no call
// into the kernel: the address of its saved registers, which is unique
// among live tasks and reused once a task is gone.
func (c *Syscall) Task() uint64 { return uint64(c.regs) }

// syscalls is the hook installed into one module.
type syscalls struct {
	hook SyscallHook
	// orig is each number's entry before wrapping, and slot its
	// function table index.
	orig [numSyscalls]syscallFunc
	slot [numSyscalls]int
	// stray counts calls whose x8 does not name the slot they came
	// through: a call from elsewhere than do_syscall, or a misread of
	// pt_regs.
	stray atomic.Int64
}

// readSyscallTable returns the function table index of each system
// call, checking that the table is where this package expects it.
func readSyscallTable(m *base.Module) ([numSyscalls]int, error) {
	var idx [numSyscalls]int
	if uint64(len(m.Memory)) < sysCallTable+8*numSyscalls {
		return idx, fmt.Errorf("kernel: memory too small for sys_call_table")
	}
	for nr := range idx {
		v := binary.LittleEndian.Uint64(m.Memory[sysCallTable+8*nr:])
		if v == 0 || v >= uint64(len(m.T0)) {
			return idx, fmt.Errorf("kernel: sys_call_table[%d] = %d is not a function", nr, v)
		}
		if _, ok := m.T0[v].(syscallFunc); !ok {
			return idx, fmt.Errorf("kernel: sys_call_table[%d] = %d has type %T", nr, v, m.T0[v])
		}
		idx[nr] = int(v)
	}
	return idx, nil
}

// installSyscallHook wraps every entry of m's system call table with
// hook.
func installSyscallHook(m *base.Module, hook SyscallHook) (*syscalls, error) {
	idx, err := readSyscallTable(m)
	if err != nil {
		return nil, err
	}
	s := &syscalls{hook: hook}
	for nr, i := range idx {
		s.orig[nr] = m.T0[i].(syscallFunc)
	}
	s.slot = idx
	// Many numbers share an entry (sys_ni_syscall): wrap each slot
	// once, and let the wrapper take the number from x8, as do_syscall
	// did.
	done := map[int]bool{}
	for _, i := range idx {
		if done[i] {
			continue
		}
		done[i] = true
		orig := m.T0[i].(syscallFunc)
		m.T0[i] = syscallFunc(func(m *base.Module, regs int64) int64 {
			return s.call(m, regs, i, orig)
		})
	}
	return s, nil
}

// restore puts the original unwrapped system call entries back into
// m.T0 so m can be reused across an in-place Reset without retaining
// the previous kernel's hook.
func (s *syscalls) restore(m *base.Module) {
	if s == nil || m == nil {
		return
	}
	for nr, slot := range s.slot {
		if slot >= 0 && slot < len(m.T0) && s.orig[nr] != nil {
			m.T0[slot] = s.orig[nr]
		}
	}
}

// call runs one system call through the hook.
func (s *syscalls) call(m *base.Module, regs int64, slot int, orig syscallFunc) int64 {
	r := m.Memory[uint32(regs):]
	c := &Syscall{
		Num:  int(int32(binary.LittleEndian.Uint64(r[8*8:]))),
		s:    s,
		m:    m,
		regs: regs,
	}
	for i := range c.Args {
		c.Args[i] = binary.LittleEndian.Uint64(r[8*i:])
	}
	if c.Num < 0 || c.Num >= numSyscalls || s.slot[c.Num] != slot {
		s.stray.Add(1)
	}
	if s.hook.Enter(c) {
		return c.Ret
	}
	c.Ret = orig(m, regs)
	s.hook.Exit(c)
	return c.Ret
}

// SyscallStrays returns how many calls reached the hook through a slot
// that their number does not name. It is zero unless something other
// than do_syscall calls the table's entries, or pt_regs is misread.
func (k *Kernel) SyscallStrays() int {
	if k.sys == nil {
		return 0
	}
	return int(k.sys.stray.Load())
}
