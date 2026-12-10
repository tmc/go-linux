//go:build linux && (amd64 || arm64)

package kernel

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const cowMapNoReserve = syscall.MAP_NORESERVE

func memfdCreateSyscall() uintptr {
	if runtime.GOARCH == "amd64" {
		return 319
	}
	return 279
}

// newCoWFile creates an anonymous in-memory file via memfd_create,
// falling back to an unlinked temporary file if memfd_create is
// unavailable.
func newCoWFile() (*os.File, error) {
	name := []byte("go-linux-snapshot\x00")
	const mfdCloexec = 1
	fd, _, errno := syscall.Syscall(memfdCreateSyscall(), uintptr(unsafe.Pointer(&name[0])), mfdCloexec, 0)
	if errno == syscall.ENOSYS {
		return newTempCoWFile()
	}
	if errno != 0 {
		return nil, fmt.Errorf("kernel: memfd_create: %w", errno)
	}
	return os.NewFile(fd, "go-linux-snapshot"), nil
}
