package kernel_test

import (
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"testing"

	"github.com/goccy/go-linux/internal/kernel"
	"github.com/goccy/go-linux/internal/session"
	"github.com/goccy/go-linux/internal/translate"
)

// recordBytes is the size of one checkpoint of testdata/translate/insns.S
// (dump): x0-x30, sp, NZCV, a pad word, q0-q31.
const recordBytes = 800

// TestTranslatedCodeMatchesKwemu runs a guest program of many kinds of
// instructions (testdata/translate/insns.S) on kwemu and translated,
// and compares what it writes: its registers at checkpoints and its
// data area.
func TestTranslatedCodeMatchesKwemu(t *testing.T) {
	if err := translate.Available(); err != nil {
		if runtime.GOARCH == "arm64" && (runtime.GOOS == "linux" || runtime.GOOS == "darwin") {
			t.Fatalf("the translator does not run here: %v", err)
		}
		t.Skip(err)
	}
	prog, err := os.ReadFile("testdata/translate/insns.elf")
	if err != nil {
		t.Fatal(err)
	}
	out := map[bool]string{}
	for _, tr := range []bool{false, true} {
		k := start(t, kernel.Config{BasicBlockJIT: tr})
		stdout, stderr, status := run(t, k, session.Command{
			Args: []string{"sh", "-c", "cat > /tmp/insns && chmod +x /tmp/insns && /tmp/insns"},
			User: "root",
		}, string(prog))
		if status.Code != 0 || status.Signaled {
			t.Fatalf("translate=%v: status %+v, stderr %q", tr, status, stderr)
		}
		out[tr] = stdout
		// The counters are read after Close; the test's cleanup closes
		// k again, which a kernel allows.
		if err := k.Close(); err != nil {
			t.Fatal(err)
		}
		// The later rounds of the program run translated: most of what
		// the guest runs, its system's start included, is translated
		// code's.
		if st := k.TranslateStats(); tr && (st.Native < st.Kwemu || st.Refused != 0) {
			t.Errorf("translated code retired less than kwemu ran, or verify refused a translation: %+v", st)
		}
	}
	want, got := out[false], out[true]
	if len(want)%recordBytes != 512 || len(want) < recordBytes {
		t.Fatalf("kwemu's output has %d bytes: not records and the data area", len(want))
	}
	if got == want {
		return
	}
	if len(got) != len(want) {
		t.Errorf("translated output has %d bytes, kwemu's %d", len(got), len(want))
	}
	for i := 0; i < min(len(got), len(want)); i += 8 {
		if got[i:min(i+8, len(got))] == want[i:min(i+8, len(want))] {
			continue
		}
		t.Errorf("first difference at byte %d (%s): translated %#x, kwemu %#x", i, recordField(i, len(want)),
			le64(got[i:]), le64(want[i:]))
		break
	}
}

// recordField names the byte at offset off of the program's output.
func recordField(off, total int) string {
	records := (total - 512) / recordBytes
	if off >= records*recordBytes {
		return fmt.Sprintf("data area + %d", off-records*recordBytes)
	}
	r, o := off/recordBytes, off%recordBytes
	switch {
	case o < 248:
		return fmt.Sprintf("checkpoint %d, x%d", r, o/8)
	case o < 256:
		return fmt.Sprintf("checkpoint %d, sp", r)
	case o < 272:
		return fmt.Sprintf("checkpoint %d, NZCV", r)
	default:
		return fmt.Sprintf("checkpoint %d, q%d", r, (o-272)/16)
	}
}

func le64(s string) uint64 {
	var b [8]byte
	copy(b[:], s)
	return binary.LittleEndian.Uint64(b[:])
}
