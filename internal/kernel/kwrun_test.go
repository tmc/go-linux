package kernel

import (
	"context"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goccy/go-linux/internal/translate"
	"github.com/goccy/linuxwasm2go"
	"github.com/goccy/linuxwasm2go/base"
)

// The kernel calls kw_run through its slot: a kernel boots and runs
// guest programs with every call of kw_run passing through what the slot
// holds (here kwemu's own function, wrapped to count the calls).
func TestKWRunGoesThroughItsSlot(t *testing.T) {
	out := &lockedBuffer{}
	k := newKernel(t, Config{MemoryBytes: 128 << 20, Console: out})
	host, ok := k.mod.T0[linuxwasm2go.KWRunSlot].(kwRunFunc)
	if !ok {
		t.Fatalf("kw_run's slot holds %T", k.mod.T0[linuxwasm2go.KWRunSlot])
	}
	var calls atomic.Int64
	k.mod.T0[linuxwasm2go.KWRunSlot] = kwRunFunc(func(m *base.Module, cpu, regs int64) int32 {
		calls.Add(1)
		return host(m, cpu, regs)
	})
	k.Input([]byte("echo through-the-slot; poweroff -f\n"))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res, err := k.Run(ctx)
	if err != nil || res.Kind != ExitHalt {
		t.Fatalf("Run = %+v, %v\nconsole:\n%s", res, err, out.String())
	}
	if !strings.Contains(out.String(), "through-the-slot") {
		t.Errorf("console lacks the program's output:\n%s", out.String())
	}
	if calls.Load() == 0 {
		t.Error("kw_run never went through its slot")
	}
	t.Logf("%d calls of kw_run", calls.Load())
}

// A table without the guest CPU's functions in their slots is refused.
func TestTakeGuestCPURefusesAnotherEntry(t *testing.T) {
	k := &Kernel{}
	m := &base.Module{T0: make([]any, linuxwasm2go.KWFlushTLBRangeSlot+1)}
	if _, err := takeGuestCPU(k, m, nil); err == nil {
		t.Error("empty slots were taken")
	}
	m.T0 = m.T0[:linuxwasm2go.KWRunSlot]
	if _, err := takeGuestCPU(k, m, nil); err == nil {
		t.Error("a table without the slots was taken")
	}
}

// With Translate the guest's code runs translated: a shell loop gives
// the result it gives on kwemu, and translated code retired most of its
// instructions.
func TestTranslatedGuestRunsAShellLoop(t *testing.T) {
	needTranslator(t)
	want := 0
	for i := range 3000 {
		want += i * i % 7
	}
	out := &lockedBuffer{}
	k := newKernel(t, Config{MemoryBytes: 128 << 20, Console: out, BasicBlockJIT: true})
	k.Input([]byte("i=0; s=0; while [ $i -lt 3000 ]; do s=$((s + i*i % 7)); i=$((i+1)); done; echo sum=$s; poweroff -f\n"))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res, err := k.Run(ctx)
	if cerr := k.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	st := k.TranslateStats() // after Close: no task runs
	t.Logf("translator: %+v", st)
	if err != nil || res.Kind != ExitHalt {
		t.Fatalf("Run = %+v, %v\nconsole:\n%s", res, err, out.String())
	}
	if !strings.Contains(out.String(), "sum="+strconv.Itoa(want)) {
		t.Errorf("console lacks sum=%d:\n%s", want, out.String())
	}
	if st.Native == 0 {
		t.Error("translated code retired nothing")
	}
	if st.Refused != 0 {
		t.Errorf("verify refused %d translations", st.Refused)
	}
}

// needTranslator skips a test of BasicBlockJIT where it has no code
// generator, and fails it where it has one (arm64 on Linux and macOS)
// and does not run.
func needTranslator(t *testing.T) {
	t.Helper()
	err := translate.Available()
	if err == nil {
		return
	}
	if runtime.GOARCH != "arm64" || (runtime.GOOS != "linux" && runtime.GOOS != "darwin") {
		t.Skipf("no translator on %s/%s: %v", runtime.GOOS, runtime.GOARCH, err)
	}
	t.Fatalf("the translator does not run on %s/%s: %v", runtime.GOOS, runtime.GOARCH, err)
}

// lockedBuffer is a console the kernel's tasks write and the test
// reads.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
