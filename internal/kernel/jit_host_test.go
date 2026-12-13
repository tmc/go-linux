package kernel

import (
	"reflect"
	"runtime"
	"testing"

	"github.com/goccy/go-linux/internal/jit"
)

// jitModule is a module of the shape kwemu hands the host, around the
// instructions of its one function (without the function's end).
func jitModule(instrs ...byte) []byte {
	m := []byte{0, 'a', 's', 'm', 1, 0, 0, 0}
	section := func(id byte, content ...byte) {
		m = append(append(m, id, byte(len(content))), content...)
	}
	const i64 = 0x7e
	section(1, 1, 0x60, 4, i64, i64, i64, i64, 1, i64)                        // (x, cpu, irqp, jl i64) -> i64
	section(2, 1, 3, 'e', 'n', 'v', 6, 'm', 'e', 'm', 'o', 'r', 'y', 2, 4, 1) // a 64-bit memory of a page or more
	section(3, 1, 0)
	section(7, 1, 1, 'f', 0, 0)
	body := append(append([]byte{0}, instrs...), 0x0b)
	section(10, append([]byte{1, byte(len(body))}, body...)...)
	return m
}

// jitSlotOf is a slot of kwemu's pool in k: one of the entries before
// the guest CPU's slots, holding a stub of the compiled functions' type.
func jitSlotOf(t testing.TB, k *Kernel) int32 {
	t.Helper()
	for slot := jitSlotsEnd - 1; slot >= jitSlotsEnd-jitSlots && slot > 0; slot-- {
		if _, ok := k.mod.T0[slot].(jitFunc); ok {
			return int32(slot)
		}
	}
	t.Fatal("the kernel's table has no slot for compiled code")
	return 0
}

// Without Config.JIT the host offers no JIT, and refuses whatever kwemu
// hands it anyway: compiles and frees alike.
func TestJITOffRefusesEverything(t *testing.T) {
	k := newKernel(t, Config{})
	s := newScratch(k)
	module := s.put(jitModule(0x42, 0)) // i64.const 0
	if caps := k.jit.caps(); caps != 0 {
		t.Errorf("caps %d without Config.JIT, want none", caps)
	}
	if got := k.jit.compile(k.mod, int64(module), int64(len(jitModule(0x42, 0))), jitSlotOf(t, k)); got != -1 {
		t.Errorf("compile: %d, want a refusal", got)
	}
	k.jit.free(k.mod, jitSlotOf(t, k))
	if st := k.JITStats(); st.Enabled || st.Refused != 2 || st.Compiled != 0 {
		t.Errorf("stats %+v, want two refusals and nothing compiled", st)
	}
}

// With the JIT, the host refuses a module outside the kernel's memory,
// of no size or too large, into a slot that is not kwemu's, or that is
// not one it can compile; it compiles one it can, replaces it on a
// second compile into the slot, and puts the stub back on free.
func TestJITCompilesOnlyWhatItCan(t *testing.T) {
	nativeCode(t)
	k := newKernel(t, Config{JIT: true})
	h, s := k.jit, newScratch(k)
	slot := jitSlotOf(t, k)
	stub := k.mod.T0[slot]
	valid := jitModule(0x42, 7) // i64.const 7
	module := int64(s.put(valid))
	size := int64(len(valid))
	end := int64(len(s.mem))
	for _, c := range []struct {
		name      string
		ptr, n    int64
		slot      int32
		wantStats int
	}{
		{"a module past the memory", end - 4, size, slot, 1},
		{"a negative address", -1, size, slot, 2},
		{"a module of no size", module, 0, slot, 3},
		{"a module too large", module, jit.MaxModuleBytes + 1, slot, 4},
		{"slot 0", module, size, 0, 5},
		{"a slot past the table", module, size, int32(len(k.mod.T0)), 6},
		{"a slot before kwemu's", module, size, int32(jitSlotsEnd - jitSlots - 1), 7},
		{"the guest CPU's first slot", module, size, int32(jitSlotsEnd), 8},
		{"bytes that are no module", int64(s.put([]byte("not a wasm module"))), 17, slot, 9},
	} {
		if got := h.compile(k.mod, c.ptr, c.n, c.slot); got != -1 || h.stats.Refused != c.wantStats {
			t.Errorf("%s: %d, %d refusals; want a refusal", c.name, got, h.stats.Refused)
		}
	}
	if k.mod.T0[slot] == nil || h.stats.Compiled != 0 {
		t.Fatal("a refused module changed the slot")
	}

	for range 2 {
		if got := h.compile(k.mod, module, size, slot); got != 0 {
			t.Fatalf("compile: %d", got)
		}
		f, ok := k.mod.T0[slot].(jitFunc)
		if !ok {
			t.Fatalf("the slot holds a %T after the compile", k.mod.T0[slot])
		}
		if got := f(k.mod, 0, 0, 0, 0); got != 7 {
			t.Errorf("the compiled function returns %d, want 7", got)
		}
	}
	if st := h.stats; st.Compiled != 2 || st.Freed != 1 || st.Live != 1 {
		t.Errorf("after two compiles into one slot: %+v, want 2 compiled, 1 freed, 1 live", st)
	}
	h.free(k.mod, slot)
	if reflect.ValueOf(k.mod.T0[slot]).Pointer() != reflect.ValueOf(stub).Pointer() || h.stats.Live != 0 || h.stats.Freed != 2 {
		t.Errorf("after free: stats %+v, the stub back: %v; want it back", h.stats, reflect.ValueOf(k.mod.T0[slot]).Pointer() == reflect.ValueOf(stub).Pointer())
	}
}

// A trap in compiled code ends the kernel as a trap in its own code
// does, and compiled code that loops in a kernel that has ended unwinds
// the kernel's stack when its budget is spent.
func TestCompiledCodeTrapsAndUnwinds(t *testing.T) {
	nativeCode(t)
	k := newKernel(t, Config{JIT: true})
	h, s := k.jit, newScratch(k)
	slot := jitSlotOf(t, k)
	trap := jitModule(0x00) // unreachable
	if got := h.compile(k.mod, int64(s.put(trap)), int64(len(trap)), slot); got != 0 {
		t.Fatalf("compile: %d", got)
	}
	f, ok := k.mod.T0[slot].(jitFunc)
	if !ok {
		t.Fatalf("the slot holds a %T", k.mod.T0[slot])
	}
	trapped := func() (r any) {
		defer func() { r = recover() }()
		f(k.mod, 0, 0, 0, 0)
		return nil
	}()
	if _, ok := trapped.(error); !ok {
		t.Errorf("the trap panicked with %v, want the trap's error", trapped)
	}

	loop := jitModule(0x03, 0x40, 0x0c, 0, 0x0b, 0x42, 0) // loop br 0 end; i64.const 0
	if got := h.compile(k.mod, int64(s.put(loop)), int64(len(loop)), slot); got != 0 {
		t.Fatalf("compile: %d", got)
	}
	if f, ok = k.mod.T0[slot].(jitFunc); !ok {
		t.Fatalf("the slot holds a %T", k.mod.T0[slot])
	}
	k.exit(Result{Kind: ExitStopped})
	if !unwinds(func() { f(k.mod, 0, 0, 0, 0) }) {
		t.Error("the loop of an ended kernel did not unwind")
	}
}

// nativeCode skips a test of the JIT on a platform it has no code
// generator for, and fails it where it has one (arm64 on Linux and
// macOS) and does not run: there a JIT that broke is no skip.
func nativeCode(t testing.TB) {
	t.Helper()
	err := jit.Available()
	if err == nil {
		return
	}
	if runtime.GOARCH != "arm64" || (runtime.GOOS != "linux" && runtime.GOOS != "darwin") {
		t.Skipf("no native code on %s/%s: %v", runtime.GOOS, runtime.GOARCH, err)
	}
	t.Fatalf("the JIT does not run on %s/%s, which it is built for: %v", runtime.GOOS, runtime.GOARCH, err)
}

type recordBlockHook struct {
	ids []uint64
}

func (r *recordBlockHook) Block(id uint64) {
	r.ids = append(r.ids, id)
}

func TestJITBlockHookDisabled(t *testing.T) {
	hook := &recordBlockHook{}
	k := newKernel(t, Config{JIT: false, Blocks: hook})
	s := newScratch(k)
	mod := jitModule(0x42, 7)
	if caps := k.jit.caps(); caps != 0 {
		t.Fatalf("caps = %d with JIT: false, want 0", caps)
	}
	if got := k.jit.compile(k.mod, int64(s.put(mod)), int64(len(mod)), jitSlotOf(t, k)); got != -1 {
		t.Fatalf("compile = %d with JIT: false, want -1", got)
	}
	if len(hook.ids) != 0 {
		t.Fatalf("hook fired %d times with JIT: false, want 0", len(hook.ids))
	}
}

func TestJITBlockHookRefusedAndFree(t *testing.T) {
	nativeCode(t)
	hook := &recordBlockHook{}
	k := newKernel(t, Config{JIT: true, Blocks: hook})
	h, s := k.jit, newScratch(k)
	slot := jitSlotOf(t, k)
	stub := k.mod.T0[slot]

	// Refused module must not fire hook or touch the slot.
	bad := []byte("not a wasm module")
	if got := h.compile(k.mod, int64(s.put(bad)), int64(len(bad)), slot); got != -1 {
		t.Fatalf("compile(bad) = %d, want -1", got)
	}
	if len(hook.ids) != 0 {
		t.Fatalf("hook fired on refused module: %v", hook.ids)
	}

	valid := jitModule(0x42, 42)
	wantID := jit.BlockID(valid)
	if got := h.compile(k.mod, int64(s.put(valid)), int64(len(valid)), slot); got != 0 {
		t.Fatalf("compile(valid) = %d, want 0", got)
	}
	if len(hook.ids) != 0 {
		t.Fatalf("hook fired during compile before execution: %v", hook.ids)
	}
	f, ok := k.mod.T0[slot].(jitFunc)
	if !ok {
		t.Fatalf("slot holds %T, want jitFunc", k.mod.T0[slot])
	}
	for range 3 {
		if got := f(k.mod, 0, 0, 0, 0); got != 42 {
			t.Fatalf("call = %d, want 42", got)
		}
	}
	if len(hook.ids) != 3 {
		t.Fatalf("hook fired %d times, want 3", len(hook.ids))
	}
	for i, got := range hook.ids {
		if got != wantID {
			t.Fatalf("hook.ids[%d] = %#x, want %#x", i, got, wantID)
		}
	}

	// free restores the stub; hook must not fire again through the slot.
	h.free(k.mod, slot)
	if reflect.ValueOf(k.mod.T0[slot]).Pointer() != reflect.ValueOf(stub).Pointer() {
		t.Fatal("free did not restore stub")
	}
	if len(hook.ids) != 3 {
		t.Fatalf("hook count changed after free: %d", len(hook.ids))
	}
}

func TestJITBlockHookSharedCache(t *testing.T) {
	nativeCode(t)
	cache := jit.NewCache(16)
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Errorf("cache close: %v", err)
		}
	})

	mod1 := jitModule(0x42, 11)
	mod2 := jitModule(0x42, 22)
	want1 := jit.BlockID(mod1)
	want2 := jit.BlockID(mod2)
	if want1 == want2 {
		t.Fatalf("distinct modules collided on BlockID %#x", want1)
	}

	run := func(cfg Config) JITStats {
		k := newKernel(t, cfg)
		h, s := k.jit, newScratch(k)
		slot := jitSlotOf(t, k)
		for _, tc := range []struct {
			mod  []byte
			want int64
		}{
			{mod1, 11},
			{mod2, 22},
		} {
			if got := h.compile(k.mod, int64(s.put(tc.mod)), int64(len(tc.mod)), slot); got != 0 {
				t.Fatalf("compile = %d, want 0", got)
			}
			f := k.mod.T0[slot].(jitFunc)
			if got := f(k.mod, 0, 0, 0, 0); got != tc.want {
				t.Fatalf("call = %d, want %d", got, tc.want)
			}
		}
		return k.JITStats()
	}

	hookA := &recordBlockHook{}
	hookB := &recordBlockHook{}
	hookUncached := &recordBlockHook{}

	stA := run(Config{JIT: true, JITCache: cache, Blocks: hookA})
	stB := run(Config{JIT: true, JITCache: cache, Blocks: hookB})
	stNil := run(Config{JIT: true, JITCache: cache})
	_ = run(Config{JIT: true, Blocks: hookUncached})

	if stA.CacheMisses != 2 || stB.CacheHits != 2 || stNil.CacheHits != 2 {
		t.Fatalf("cache stats A=%+v B=%+v nil=%+v; want A misses=2, B hits=2, nil hits=2", stA, stB, stNil)
	}
	want := []uint64{want1, want2}
	for name, got := range map[string][]uint64{
		"hookA":        hookA.ids,
		"hookB":        hookB.ids,
		"hookUncached": hookUncached.ids,
	} {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s observed %x, want %x", name, got, want)
		}
	}
}

type noopBlockHook struct{}

func (*noopBlockHook) Block(uint64) {}

type bitmapBlockHook struct {
	prev uint64
	bits [65536]byte
}

func (b *bitmapBlockHook) Block(id uint64) {
	b.bits[((b.prev>>1)^id)&0xffff]++
	b.prev = id
}

func BenchmarkJITBlockHook(b *testing.B) {
	nativeCode(b)
	for _, tc := range []struct {
		name string
		hook BlockHook
	}{
		{"off", nil},
		{"noop", &noopBlockHook{}},
		{"bitmap", &bitmapBlockHook{}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			k, err := New(Config{MemoryBytes: 64 << 20, JIT: true, Blocks: tc.hook})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := k.Close(); err != nil {
					b.Errorf("close: %v", err)
				}
			})
			s := newScratch(k)
			slot := jitSlotOf(b, k)
			mod := jitModule(0x42, 7)
			if got := k.jit.compile(k.mod, int64(s.put(mod)), int64(len(mod)), slot); got != 0 {
				b.Fatalf("compile = %d, want 0", got)
			}
			f := k.mod.T0[slot].(jitFunc)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if got := f(k.mod, 0, 0, 0, 0); got != 7 {
					b.Fatalf("call = %d, want 7", got)
				}
			}
		})
	}
}

// kwemu's pool is the jitSlots entries just before the guest CPU's
// slots: its first and last entries are usable, and those around it not.
func TestJITSlotWindow(t *testing.T) {
	nativeCode(t)
	k := newKernel(t, Config{JIT: true})
	h := k.jit
	for _, c := range []struct {
		slot int
		want bool
	}{
		{jitSlotsEnd - jitSlots, true},
		{jitSlotsEnd - 1, true},
		{jitSlotsEnd - jitSlots - 1, false},
		{jitSlotsEnd, false},
	} {
		if got := h.slotUsable(k.mod, int32(c.slot)); got != c.want {
			t.Errorf("slot %d (pool %d to %d): usable %v, want %v", c.slot, jitSlotsEnd-jitSlots, jitSlotsEnd-1, got, c.want)
		}
	}
}
