//go:build ignore

// gen.go builds insns.elf from insns.S: clang assembles it for
// aarch64-linux, and the .text section (which must have no
// relocations) becomes the one RWX segment of a static ELF, loaded at
// 0x401000 and entered at its first byte.
//
//	go run gen.go
package main

import (
	"debug/elf"
	"encoding/binary"
	"log"
	"os"
	"os/exec"
	"path/filepath"
)

const (
	vaddr  = 0x401000
	offset = 0x1000
)

func main() {
	dir, err := os.MkdirTemp("", "insns")
	if err != nil {
		log.Fatal(err)
	}
	obj := filepath.Join(dir, "insns.o")
	cmd := exec.Command("clang", "--target=aarch64-linux-gnu", "-c", "insns.S", "-o", obj)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		log.Fatal(err)
	}
	f, err := elf.Open(obj)
	if err != nil {
		log.Fatal(err)
	}
	for _, s := range f.Sections {
		if (s.Name == ".rela.text" || s.Name == ".rel.text") && s.Size != 0 {
			log.Fatal(".text has relocations")
		}
	}
	code, err := f.Section(".text").Data()
	if err != nil {
		log.Fatal(err)
	}
	le := binary.LittleEndian
	img := make([]byte, offset+len(code))
	copy(img, "\x7fELF\x02\x01\x01")
	le.PutUint16(img[16:], 2)   // ET_EXEC
	le.PutUint16(img[18:], 183) // EM_AARCH64
	le.PutUint32(img[20:], 1)
	le.PutUint64(img[24:], vaddr) // entry
	le.PutUint64(img[32:], 64)    // program headers
	le.PutUint16(img[52:], 64)
	le.PutUint16(img[54:], 56)
	le.PutUint16(img[56:], 1)
	p := img[64:]
	le.PutUint32(p[0:], 1) // PT_LOAD
	le.PutUint32(p[4:], 7) // RWX
	le.PutUint64(p[8:], offset)
	le.PutUint64(p[16:], vaddr)
	le.PutUint64(p[24:], vaddr)
	le.PutUint64(p[32:], uint64(len(code)))
	le.PutUint64(p[40:], uint64(len(code)))
	le.PutUint64(p[48:], 0x1000)
	copy(img[offset:], code)
	if err := os.WriteFile("insns.elf", img, 0o644); err != nil {
		log.Fatal(err)
	}
}
