package hostfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/tmc/go-linux/internal/p9"
)

// A file's inode number, device and link count are known on Windows
// only through a handle of the file (GetFileInformationByHandle), and
// os.Root gives none for a link or for a file that cannot be read. The
// handle is opened here, by the name below a directory handle that
// os.Root opened, and never through a link (OBJ_DONT_REPARSE): like
// os.Root's own opens, it cannot leave the directory.

// ntdll.dll is in every Windows process before any of its code runs, so
// its name alone finds it.
var (
	ntdll                     = syscall.NewLazyDLL("ntdll.dll")
	procNtCreateFile          = ntdll.NewProc("NtCreateFile")
	procRtlNtStatusToDosError = ntdll.NewProc("RtlNtStatusToDosError")
)

// The arguments of NtCreateFile, as wdm.h has them.
type (
	unicodeString struct {
		// Length and MaximumLength count bytes.
		Length        uint16
		MaximumLength uint16
		Buffer        *uint16
	}
	objectAttributes struct {
		Length                   uint32
		RootDirectory            syscall.Handle
		ObjectName               *unicodeString
		Attributes               uint32
		SecurityDescriptor       uintptr
		SecurityQualityOfService uintptr
	}
	ioStatusBlock struct {
		Status      uintptr
		Information uintptr
	}
)

const (
	objCaseInsensitive = 0x40
	objDontReparse     = 0x1000

	fileReadAttributes = 0x80
	synchronize        = 0x100000

	dispositionOpen = 1

	optionSynchronousIONonalert = 0x20
	optionOpenForBackupIntent   = 0x4000 // opens a directory too
	optionOpenReparsePoint      = 0x200000

	statusReparsePointEncountered = 0xC000050B

	// maxNameBytes is the longest name a unicodeString holds, with its
	// terminator.
	maxNameBytes = 0xFFFE
)

// infoBelow is what the host knows of the file at name below the
// directory dir, a link as the link. A name of "." is dir itself. A
// link on the way to the name is ELOOP: the guest resolves links
// itself and asks for no path through one.
func infoBelow(dir syscall.Handle, name string) (syscall.ByHandleFileInformation, error) {
	var info syscall.ByHandleFileInformation
	below := name
	if name == "." {
		below = ""
	}
	name16, err := syscall.UTF16FromString(below)
	if err != nil {
		return info, &fs.PathError{Op: "stat", Path: name, Err: err}
	}
	if len(name16)*2 > maxNameBytes {
		return info, &fs.PathError{Op: "stat", Path: name, Err: syscall.ENAMETOOLONG}
	}
	objectName := unicodeString{
		Length:        uint16((len(name16) - 1) * 2),
		MaximumLength: uint16(len(name16) * 2),
		Buffer:        &name16[0],
	}
	attributes := objectAttributes{
		RootDirectory: dir,
		ObjectName:    &objectName,
		Attributes:    objCaseInsensitive | objDontReparse,
	}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	var (
		h      syscall.Handle
		status ioStatusBlock
	)
	result, _, _ := procNtCreateFile.Call( //nolint:errcheck // the call's error is its result, an NTSTATUS: it sets no last error
		uintptr(unsafe.Pointer(&h)),
		fileReadAttributes|synchronize,
		uintptr(unsafe.Pointer(&attributes)),
		uintptr(unsafe.Pointer(&status)),
		0, // no size to allocate
		0, // no attributes for a new file
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		dispositionOpen,
		optionSynchronousIONonalert|optionOpenForBackupIntent|optionOpenReparsePoint,
		0, 0, // no extended attributes
	)
	if result != 0 {
		return info, &fs.PathError{Op: "stat", Path: name, Err: statusErrno(uint32(result))}
	}
	err = syscall.GetFileInformationByHandle(h, &info)
	if err := errors.Join(err, syscall.CloseHandle(h)); err != nil {
		return info, &fs.PathError{Op: "stat", Path: name, Err: err}
	}
	return info, nil
}

// statusErrno is the Windows error code of an NTSTATUS that is no
// success.
func statusErrno(status uint32) syscall.Errno {
	if status == statusReparsePointEncountered {
		return syscall.ELOOP
	}
	code, _, _ := procRtlNtStatusToDosError.Call(uintptr(status)) //nolint:errcheck // a conversion: it cannot fail
	return syscall.Errno(code)
}

// The permission bits the guest sees of a host file: Windows stores
// only whether the file can be written, and has no bit for running it.
const (
	permWritable = 0o777
	permReadOnly = 0o555
)

// infoAttr is a file's attributes for the guest. Of a link and the
// like (a reparse point) only the identity, the mode and the time are
// right: reparseAttr adds the rest.
func infoAttr(info *syscall.ByHandleFileInformation) p9.Attr {
	a := p9.Attr{
		Type:  p9.TypeFile,
		Mode:  permWritable,
		MTime: time.Unix(0, info.LastWriteTime.Nanoseconds()),
		Ino:   uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow),
		Dev:   uint64(info.VolumeSerialNumber),
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_READONLY != 0 {
		a.Mode = permReadOnly
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0 {
		// Windows counts the names of a directory, not the directories
		// in it as Linux does: its link count is left to the server.
		a.Type = p9.TypeDir
	} else {
		a.Size = uint64(info.FileSizeHigh)<<32 | uint64(info.FileSizeLow)
		a.Nlink = uint64(info.NumberOfLinks)
	}
	return a
}

// reparseAttr gives a the type and the size of the reparse point at
// name, which os.Root tells apart: a link is a link whatever it points
// to, and as long as its target. That is the size Linux reports, and
// the guest's kernel reads no more of a target than the link's size.
func reparseAttr(root *os.Root, name string, a p9.Attr) (p9.Attr, error) {
	fi, err := root.Lstat(name)
	if err != nil {
		return p9.Attr{}, err
	}
	a.Type, a.Size = typeOf(fi.Mode()), 0
	switch a.Type {
	case p9.TypeFile:
		a.Size = uint64(max(fi.Size(), 0))
	case p9.TypeSymlink:
		target, err := root.Readlink(name)
		if err != nil {
			return p9.Attr{}, err
		}
		a.Size = uint64(len(target))
	}
	return a, nil
}

// pathAttr is the attributes of the host file at name, a link as the
// link.
func pathAttr(root *os.Root, name string) (p9.Attr, error) {
	dir, err := root.Open(".")
	if err != nil {
		return p9.Attr{}, err
	}
	var info syscall.ByHandleFileInformation
	err = withHandle(dir, func(h syscall.Handle) (err error) {
		info, err = infoBelow(h, name)
		return err
	})
	if err := errors.Join(err, dir.Close()); err != nil {
		return p9.Attr{}, err
	}
	a := infoAttr(&info)
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return reparseAttr(root, name, a)
	}
	return a, nil
}

// withHandle calls do with the handle of an open file, which stays
// open for the call.
func withHandle(f *os.File, do func(syscall.Handle) error) error {
	conn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var doErr error
	if err := conn.Control(func(h uintptr) { doErr = do(syscall.Handle(h)) }); err != nil {
		// Control fails only for a file that is closed.
		return &fs.PathError{Op: "stat", Path: f.Name(), Err: fs.ErrClosed}
	}
	return doErr
}

// fileAttr is the attributes of an open host file, which is a regular
// file.
func fileAttr(f *os.File) (p9.Attr, error) {
	var info syscall.ByHandleFileInformation
	err := withHandle(f, func(h syscall.Handle) error {
		return syscall.GetFileInformationByHandle(h, &info)
	})
	if err != nil {
		return p9.Attr{}, err
	}
	return infoAttr(&info), nil
}

// identifyEntries gives the entries of the open directory f their
// identities, which a listing does not come with. An entry that cannot
// be identified (it went away meanwhile) keeps none, and the server
// derives one from its path.
func identifyEntries(f *os.File, entries []p9.DirEntry) error {
	return withHandle(f, func(dir syscall.Handle) error {
		for i := range entries {
			info, err := infoBelow(dir, entries[i].Name)
			if err != nil {
				continue
			}
			a := infoAttr(&info)
			entries[i].Ino, entries[i].Dev = a.Ino, a.Dev
		}
		return nil
	})
}

// notOpenedFor reports whether err is the host's refusal of an access
// an open file was not opened for: a handle without the right to read,
// write or flush answers that access is denied.
func notOpenedFor(err error) bool { return errors.Is(err, syscall.ERROR_ACCESS_DENIED) }

// keptAsNamed reports whether Windows keeps every name of a path as it
// is: it drops the dots and spaces a name ends with, so that "f." would
// be "f", another file than the guest asked for.
func keptAsNamed(name string) bool {
	for _, element := range strings.Split(name, string(filepath.Separator)) {
		if element != "." && strings.TrimRight(element, ". ") != element {
			return false
		}
	}
	return true
}

// renameOver renames oldName to newName, replacing a file of that
// name. Windows refuses to replace a read-only file, which Linux
// replaces as any other: its write permission is lifted for the rename,
// and given back if the rename fails all the same. Read-only is the
// file's, not the name's: a file with other names (hard links) would
// keep its write permission under them, so it is not replaced.
func renameOver(root *os.Root, oldName, newName string) error {
	err := root.Rename(oldName, newName)
	if !errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
		return err
	}
	replaced, statErr := pathAttr(root, newName)
	if statErr != nil || replaced.Type != p9.TypeFile || replaced.Nlink != 1 || replaced.Mode&0o200 != 0 {
		return err
	}
	if chmodErr := root.Chmod(newName, 0o666); chmodErr != nil {
		return errors.Join(err, chmodErr)
	}
	if err := root.Rename(oldName, newName); err != nil {
		return errors.Join(err, root.Chmod(newName, 0o444))
	}
	return nil
}
