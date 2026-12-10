package linux

import "github.com/goccy/go-linux/internal/kernel"

// A Syscall is one system call of a guest program: its arm64 number,
// its arguments (x0 to x5) and its result. Pointer arguments are
// addresses in the calling program, which the host cannot read.
//
// PID and TID return the caller's process and thread IDs in its own
// PID namespace; Task returns an identifier of the calling thread that
// costs nothing to get.
type Syscall = kernel.Syscall

// A SyscallHook observes and may replace the guest's system calls.
//
// Enter is called before the kernel runs a call; returning true skips
// the call, and the program gets c.Ret instead (a negative errno for an
// error: -5 for EIO). Exit is called after a call that was made and
// returned, with c.Ret set. A call a signal interrupts returns one of
// the kernel's restart codes (-512 to -516) there, which the program
// never sees: the kernel makes the call again, or restart_syscall, and
// the hook sees that call too.
//
// The hook runs on the guest's processor, inside the kernel, one call
// at a time: it must not block or use the machine. It sees the calls
// do_syscall dispatches, which is every call of a number the kernel
// knows, after seccomp and a tracer have had their say; a call that
// seccomp or a tracer skips, and a number out of range, it does not
// see. The kernel has no vDSO: clock_gettime and gettimeofday are
// system calls too.
type SyscallHook = kernel.SyscallHook
