package translate

import (
	"runtime"
	"syscall"
	_ "unsafe" // go:linkname
)

// mapJIT is macOS's MAP_JIT: memory whose writes and execution each
// thread switches between (pthread_jit_write_protect_np), never both at
// once for a thread, and with no system call.
const mapJIT = 0x800

// perThread says whether threads switch MAP_JIT memory here. Where they
// cannot (some virtual machines), MAP_JIT memory would be writable and
// executable at once: the arena is switched with mprotect instead, as
// on Linux.
var perThread = jitWriteProtectSupported()

// reserveCode reserves the arena's address space: as MAP_JIT memory, which
// a thread may execute and not write until writable lets it, if
// perThread.
func reserveCode() ([]byte, error) {
	if !perThread {
		return reserveProtected()
	}
	return syscall.Mmap(-1, 0, arenaSize, syscall.PROT_READ|syscall.PROT_WRITE|syscall.PROT_EXEC, syscall.MAP_PRIVATE|syscall.MAP_ANON|mapJIT)
}

// writable lets the calling thread write the arena, and not execute it,
// until executable: the goroutine stays on that thread meanwhile. Other
// threads may still execute it and never write it.
func writable(win []byte) error {
	if !perThread {
		return protectWritable(win)
	}
	runtime.LockOSThread()
	jitWriteProtect(false)
	return nil
}

// executable lets the thread execute the arena again, and not write it.
func executable(win []byte) error {
	if !perThread {
		return protectExecutable(win)
	}
	jitWriteProtect(true)
	runtime.UnlockOSThread()
	return nil
}

// jitWriteProtectSupported calls pthread_jit_write_protect_supported_np.
func jitWriteProtectSupported() bool {
	r, _, _ := syscall_syscall(libc_pthread_jit_write_protect_supported_np_trampoline_addr, 0, 0, 0) //nolint:errcheck // it sets no errno
	return r != 0
}

//go:cgo_import_dynamic libc_pthread_jit_write_protect_np pthread_jit_write_protect_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_pthread_jit_write_protect_supported_np pthread_jit_write_protect_supported_np "/usr/lib/libSystem.B.dylib"

var (
	libc_pthread_jit_write_protect_np_trampoline_addr           uintptr
	libc_pthread_jit_write_protect_supported_np_trampoline_addr uintptr
)

//go:linkname syscall_syscall syscall.syscall
func syscall_syscall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err syscall.Errno)

// jitWriteProtect calls pthread_jit_write_protect_np(on).
func jitWriteProtect(on bool) {
	v := uintptr(0)
	if on {
		v = 1
	}
	syscall_syscall(libc_pthread_jit_write_protect_np_trampoline_addr, v, 0, 0) //nolint:errcheck // it returns nothing and sets no errno
}
