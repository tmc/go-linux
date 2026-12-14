package hostfs

import (
	"io/fs"
	"syscall"
	"unsafe"

	"github.com/tmc/go-linux/internal/p9"
)

// kernel32.dll is in every Windows process, so its name alone finds it.
var procGetDiskFreeSpaceEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GetDiskFreeSpaceExW")

// statFSBlock is the block size the space is counted in: Windows
// reports bytes.
const statFSBlock = 4096

// statFS reports the space of the volume path is on. Windows does not
// count files, so their numbers stay unknown.
func statFS(path string) (p9.StatFS, error) {
	path16, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return p9.StatFS{}, &fs.PathError{Op: "statfs", Path: path, Err: err}
	}
	var available, total, free uint64
	ok, _, err := procGetDiskFreeSpaceEx.Call(
		uintptr(unsafe.Pointer(path16)),
		uintptr(unsafe.Pointer(&available)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&free)),
	)
	if ok == 0 {
		return p9.StatFS{}, &fs.PathError{Op: "statfs", Path: path, Err: err}
	}
	return p9.StatFS{
		BlockSize:       statFSBlock,
		Blocks:          total / statFSBlock,
		BlocksFree:      free / statFSBlock,
		BlocksAvailable: available / statFSBlock,
	}, nil
}
