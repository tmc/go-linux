//go:build !windows

package hostfs

import (
	"os"

	"github.com/tmc/go-linux/internal/p9"
)

// pathAttr is the attributes of the host file at name, a link as the
// link.
func pathAttr(root *os.Root, name string) (p9.Attr, error) {
	fi, err := root.Lstat(name)
	if err != nil {
		return p9.Attr{}, err
	}
	return attrOf(fi), nil
}

// fileAttr is the attributes of an open host file.
func fileAttr(f *os.File) (p9.Attr, error) {
	fi, err := f.Stat()
	if err != nil {
		return p9.Attr{}, err
	}
	return attrOf(fi), nil
}

// keptAsNamed reports whether the host keeps every name of a path as
// it is: here it does.
func keptAsNamed(string) bool { return true }

// renameOver renames oldName to newName, replacing a file of that name.
func renameOver(root *os.Root, oldName, newName string) error {
	return root.Rename(oldName, newName)
}

// identifyEntries has nothing to add: the entries of a directory come
// with their identities.
func identifyEntries(*os.File, []p9.DirEntry) error { return nil }

// notOpenedFor reports whether err is the host's refusal of an access
// an open file was not opened for. Here the host's error says so
// itself (EBADF).
func notOpenedFor(error) bool { return false }
