// Package kernel hosts the Linux kernel that linuxwasm2go carries: it
// provides every import the kernel module declares (a WASI preview 1
// subset, task switching, and the device hooks) and drives the boot.
package kernel

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goccy/go-linux/internal/jit"
	"github.com/goccy/go-linux/internal/translate"
	"github.com/goccy/linuxwasm2go"
	"github.com/goccy/linuxwasm2go/base"
)

const pageSize = 65536

// Config describes one kernel instance.
type Config struct {
	// MemoryBytes is the guest RAM size, rounded up to the wasm page
	// size. The kernel image itself lives in this memory.
	MemoryBytes uint64
	// Cmdline is the kernel command line. Empty selects the one the
	// kernel bundle was built with.
	Cmdline string
	// RandomizeAddresses has the base initramfs's init turn the
	// guest's address space layout randomization on, which it otherwise
	// turns off (kw.aslr=1 on the command line). Restore does not use
	// it: the kernel has booted.
	RandomizeAddresses bool
	// Initrd is the initramfs (a cpio archive). Nil selects the base
	// initramfs of the kernel bundle.
	Initrd []byte
	// Disks are the guest's block devices, /dev/wda onwards. The base
	// initramfs boots the one whose volume is labelled kwroot as the
	// distro image, under an overlay kept in memory.
	Disks []Disk
	// Console receives everything the guest writes to its console. Nil
	// discards it.
	Console io.Writer
	// Network makes the host's end of the guest's network device; it
	// is given the function that queues an Ethernet frame for the
	// guest. Nil leaves the guest without a network device.
	Network func(deliver func(frame []byte)) Network
	// JIT lets the guest CPU compile regions of its hot code to native
	// code (see jit.go). It takes effect only where package jit runs:
	// arm64 on Linux and macOS, in a process that may map memory
	// executable.
	JIT bool
	// BasicBlockJIT runs the guest's code translated, a basic block at
	// a time, to host code (package translate, kwrun.go) in place of
	// kwemu's interpreter; kwemu's own JIT then sees no hot code. It
	// takes effect only where package translate runs: arm64 on Linux
	// and macOS.
	BasicBlockJIT bool
	// JITCache, if non-nil and JIT is enabled, shares compiled native
	// code across kernel instances.
	JITCache *jit.Cache
	// Blocks, if non-nil and JIT is enabled, is called before each
	// JIT-compiled guest block runs.
	Blocks BlockHook
	// StepLimit, if non-zero, caps the number of WebAssembly steps the
	// kernel may execute before stopping with ErrStepLimit.
	StepLimit uint64
	// Syscalls, if non-nil, sees every system call of the guest's
	// tasks, and may fail or replace any of them.
	Syscalls SyscallHook
	// Deterministic replaces the host's entropy (when Rand is nil) with
	// a ChaCha8 PRNG seeded from Seed and advances the monotonic clock
	// deterministically.
	Deterministic bool
	// Seed seeds the ChaCha8 PRNG when Deterministic is true and Rand is
	// nil. It has no effect otherwise.
	Seed int64
	// Rand supplies the host entropy for WASI random_get. When nil and
	// Deterministic is true, a ChaCha8 PRNG seeded from Seed is used;
	// otherwise crypto/rand.Reader is used.
	Rand io.Reader
	// Clock supplies the guest's wall-clock time (CLOCK_REALTIME). Nil
	// uses a fixed epoch plus the monotonic clock when Deterministic is
	// true, or time.Now otherwise.
	Clock func() time.Time
	// OnFallback, if non-nil, is called with what happened each time a
	// Deterministic kernel stops waiting for lockstep after detHoldMax
	// and goes on in a way that depends on the host's timing. It is
	// called from any goroutine and must not block.
	OnFallback func(what string)
}

// ExitKind says how a kernel run ended.
type ExitKind int

const (
	// ExitHalt is an orderly end: power off, halt or restart.
	ExitHalt ExitKind = iota
	// ExitPanic is a kernel panic; Result.Message has its text.
	ExitPanic
	// ExitStopped is a stop requested by the host (context cancellation).
	ExitStopped
)

// Result is how a kernel run ended.
type Result struct {
	Kind ExitKind
	// Code is the kernel's exit code for ExitHalt and ExitPanic
	// (0 power off, 1 halt, 2 restart, 253 panic).
	Code int32
	// Message is the panic text for ExitPanic.
	Message string
}

// ErrStepLimit reports a kernel that reached Config.StepLimit.
var ErrStepLimit = errors.New("kernel: step limit reached")

// ErrStopped reports an operation on a kernel that has already stopped.
var ErrStopped = errors.New("kernel: stopped")

// Kernel is one booted (or bootable) kernel instance.
type Kernel struct {
	cfg Config
	mod *base.Module
	// entry is where the kernel starts running: its boot, or the
	// resumption of a snapshot.
	entry func(*base.Module)
	// start is the host time of the kernel's monotonic clock's zero.
	start time.Time
	// vclock is the virtual monotonic clock in nanoseconds when
	// cfg.Deterministic is set.
	vclock atomic.Uint64
	// vclockBudget is nanoseconds of host-granted virtual-clock
	// fast-forward budget when cfg.Deterministic is set.
	vclockBudget atomic.Int64
	// rand is the entropy source used by Random_get when non-nil
	// (either cfg.Rand or a ChaCha8 PRNG seeded from cfg.Seed when
	// cfg.Deterministic is true).
	rand io.Reader

	wasi  *wasi
	tasks *tasks
	jit   *jitHost
	sys   *syscalls
	vsock *vsockDevice
	net   *netDevice

	// pendingIRQs are interrupt bits raised by the host and not yet
	// written into the kernel's word (see raiseIRQ).
	pendingIRQs atomic.Uint32
	// With cfg.Deterministic, heldSince is the host time (UnixNano)
	// pendingIRQs last became non-zero, and admitMu is held to queue
	// data for the guest with its interrupt and to hand both to the
	// kernel (see deliverIRQs).
	heldSince atomic.Int64
	admitMu   sync.Mutex
	// busyGuest is set, with cfg.Deterministic, from a fallback for a
	// guest that keeps busy until its next idle wait (see deliverIRQs).
	busyGuest atomic.Bool
	// expected counts the host's waits for the guest that Expect
	// began.
	expected atomic.Int32
	// quiet is closed while a deterministic kernel waits in its idle
	// wait with nothing to take and the host is settled (see
	// waitQuiet); quietMu guards it.
	quietMu sync.Mutex
	quiet   chan struct{}
	// busySince is when the idle wait of a deterministic kernel last
	// found the host busy after it was settled, zero while it is
	// settled. Only the kernel's goroutine uses it.
	busySince time.Time

	// done is closed once the kernel has exited or was stopped. Every
	// suspension point of the kernel watches it and unwinds its stack.
	done    chan struct{}
	started atomic.Bool
	// starting is held while Run starts the first task, so that Close
	// waits for the tasks only once that task is among them.
	starting sync.Mutex
	exitOnce sync.Once
	result   Result
	fault    error

	// wake ends an idle wait early (console input, a stop).
	wake chan struct{}

	// release gives the guest's memory back once, however many
	// callers close the kernel.
	release sync.Once

	// mappedMem, when non-nil, is a base.MapMemory reservation owned by
	// this Kernel (used by Restore and in-place Reset), released via
	// base.UnmapMemory instead of linuxwasm2go.ReleaseMemory.
	mappedMem        []byte
	mappedMemCleanup runtime.Cleanup

	// snapshots holds the Snapshot call that waits for the kernel's
	// snapshot point; it has room for one.
	snapshots chan *snapshotRequest

	inputMu sync.Mutex
	input   []byte

	// cpu is the host's side of the guest CPU (kwrun.go).
	cpu *guestCPU
}

// New instantiates the kernel without running it.
func New(cfg Config) (*Kernel, error) {
	k, size, err := newKernelBase(cfg)
	if err != nil {
		return nil, err
	}
	// The kernel imports its memory: the host decides its size, and the
	// kernel sizes its RAM from memory.size at boot. The instance starts
	// with the kernel image's pages and is grown to the configured size
	// before anything runs; MaxMem then keeps the guest from growing it.
	mod, err := instantiate(k, size)
	if err != nil {
		return nil, err
	}
	mod.MaxMem = size
	if k.cpu, err = takeGuestCPU(k, mod, nil); err != nil {
		return nil, err
	}
	if grow := (size - linuxwasm2go.InitialMemoryBytes) / pageSize; linuxwasm2go.GrowMemory(mod, int32(grow)) < 0 {
		k.cpu.release(mod)
		return nil, fmt.Errorf("kernel: cannot give the guest %d bytes of memory", size)
	}
	if cfg.StepLimit > 0 {
		mod.SetStepLimit(cfg.StepLimit)
	}
	if cfg.Syscalls != nil {
		if k.sys, err = installSyscallHook(mod, cfg.Syscalls); err != nil {
			return nil, err
		}
	}
	k.mod = mod
	return k, nil
}

func newKernelBase(cfg Config) (*Kernel, uint64, error) {
	if cfg.MemoryBytes < linuxwasm2go.InitialMemoryBytes {
		return nil, 0, fmt.Errorf("kernel: MemoryBytes %d is below the kernel image size %d", cfg.MemoryBytes, uint64(linuxwasm2go.InitialMemoryBytes))
	}
	size := (cfg.MemoryBytes + pageSize - 1) / pageSize * pageSize
	if len(cfg.Disks) > maxDisks {
		return nil, 0, fmt.Errorf("kernel: %d disks given, the kernel takes at most %d", len(cfg.Disks), maxDisks)
	}
	for i, disk := range cfg.Disks {
		if disk.Reader == nil || disk.Size <= 0 || disk.Size%blockSectorSize != 0 {
			return nil, 0, fmt.Errorf("kernel: disk %d needs a Reader and a size that is a positive multiple of %d bytes", i, blockSectorSize)
		}
	}
	if cfg.Cmdline == "" {
		cfg.Cmdline = linuxwasm2go.Cmdline
	}
	if cfg.RandomizeAddresses {
		// The base initramfs's /init reads kw.aslr from the command line
		// and writes kernel.randomize_va_space from it: 2 for 1, else 0.
		cfg.Cmdline += " kw.aslr=1"
	}
	if cfg.Initrd == nil {
		cfg.Initrd = linuxwasm2go.Initrd
	}
	if cfg.Console == nil {
		cfg.Console = io.Discard
	}
	k := &Kernel{
		cfg:       cfg,
		entry:     linuxwasm2go.Start,
		start:     time.Now(),
		done:      make(chan struct{}),
		wake:      make(chan struct{}, 1),
		quiet:     make(chan struct{}),
		snapshots: make(chan *snapshotRequest, 1),
	}
	if cfg.Rand != nil {
		k.rand = cfg.Rand
	} else if cfg.Deterministic {
		var key [32]byte
		binary.LittleEndian.PutUint64(key[:], uint64(cfg.Seed))
		k.rand = rand.NewChaCha8(key)
	}
	k.wasi = newWASI(k)
	k.tasks = newTasks(k)
	k.jit = newJITHost(k)
	k.vsock = newVsockDevice(k)
	if cfg.Network != nil {
		k.net = &netDevice{k: k}
		k.net.attach(cfg.Network(k.net.deliver))
	}
	return k, size, nil
}

// instantiate makes the kernel's module instance with room for size
// bytes of memory. The generated constructor panics when the host has
// no address space left for the memory; that is the caller's error to
// handle, not the end of the process.
func instantiate(k *Kernel, size uint64) (mod *base.Module, err error) {
	defer func() {
		if r := recover(); r != nil {
			mod, err = nil, fmt.Errorf("kernel: cannot make the guest's memory: %v", r)
		}
	}()
	return linuxwasm2go.NewWithWASIReserve(k.wasi, env{}, &devices{k: k}, int(size)), nil
}

var (
	snapshotGlobalsOnce sync.Once
	snapshotGlobals     [6]int64
)

func recordSnapshotGlobals(mod *base.Module) {
	snapshotGlobalsOnce.Do(func() {
		snapshotGlobals = [6]int64{mod.G0, mod.G1, mod.G2, mod.G3, mod.G4, mod.G5}
	})
}

func instantiateFromSnapshot(k *Kernel, mem []byte, size uint64) (mod *base.Module, err error) {
	defer func() {
		if r := recover(); r != nil {
			mod, err = nil, fmt.Errorf("kernel: cannot adopt the guest's memory: %v", r)
		}
	}()
	mod = linuxwasm2go.NewFromSnapshot(k.wasi, env{}, &devices{k: k}, mem, size, nil)
	recordSnapshotGlobals(mod)
	return mod, nil
}

// reuseModule rebinds a cleaned base.Module (from stopAndTakeState) to
// k without reallocating the 8622-entry function table T0.
func reuseModule(k *Kernel, mod *base.Module, size uint64) *base.Module {
	mod.G0 = snapshotGlobals[0]
	mod.G1 = snapshotGlobals[1]
	mod.G2 = snapshotGlobals[2]
	mod.G3 = snapshotGlobals[3]
	mod.G4 = snapshotGlobals[4]
	mod.G5 = snapshotGlobals[5]
	mod.Wasi_snapshot_preview1 = k.wasi
	mod.Env = env{}
	mod.Unkernel = &devices{k: k}
	if mod.MemMu == nil {
		mod.MemMu = &sync.Mutex{}
	}
	if mod.MemSize == nil {
		mod.MemSize = new(atomic.Uint64)
	}
	mod.MemSize.Store(size)
	mod.Threads = &base.ThreadPool{}
	mod.StepsLeft = 0
	mod.StepsSlice = 0
	mod.StepsShared = &base.StepBudget{}
	return mod
}

func unmapKernelMemory(mem []byte) {
	base.UnmapMemory(mem) //nolint:errcheck // GC cleanup has nowhere to report an unmap error
}

// Run boots the kernel, or resumes the snapshot it was restored from,
// and returns when it exits, panics, is closed or ctx ends. A kernel
// runs once: a second Run reports an error.
func (k *Kernel) Run(ctx context.Context) (Result, error) {
	if !k.started.CompareAndSwap(false, true) {
		return Result{}, errors.New("kernel: Run called more than once")
	}
	stop := context.AfterFunc(ctx, func() {
		k.exit(Result{Kind: ExitStopped})
	})
	defer stop()
	k.starting.Lock()
	if !k.exited() {
		mod := k.mod
		k.tasks.spawn(func() { k.entry(mod) })
	}
	k.starting.Unlock()
	<-k.done
	if k.fault != nil {
		return Result{}, k.fault
	}
	return k.result, nil
}

// Close stops the kernel if it still runs, waits until every kernel
// task has left guest code, after which nothing touches the guest
// memory any more, and gives the memory back. A running task leaves
// at its next entry into the host (a task switch, the idle wait, a
// yield or a clock read), or where the kernel's code next takes a
// slice of steps, within 65536 steps (base.Module.Interrupt): a
// kernel that runs a loop without entering the host, as one whose
// memory a guest program corrupted might, is stopped there too.
func (k *Kernel) Close() error {
	k.exit(Result{Kind: ExitStopped})
	// Once: every call returns when the first has given everything
	// back, and the module is not touched after that.
	k.release.Do(func() {
		if k.mod != nil {
			k.mod.Interrupt()
		}
		// A Run that is starting has started its first task or seen the
		// exit before the tasks are waited for.
		k.starting.Lock()
		k.starting.Unlock() //nolint:staticcheck // empty on purpose (SA2001): it waits for a Run that is starting
		k.tasks.running.Wait()
		k.jit.release(k.mod)
		k.sys.restore(k.mod)
		k.cpu.release(k.mod)
		// Where the guest's memory is address space reserved for its
		// largest size plus guard pages (Unix), it goes back now rather
		// than when the garbage collector gets to the instance.
		if k.mappedMem != nil {
			k.mappedMemCleanup.Stop()
			k.mappedMemCleanup = runtime.Cleanup{}
			mem := k.mappedMem
			k.mappedMem = nil
			k.mod.Memory, k.mod.MemReserve, k.mod.M = nil, nil, nil
			k.mod.MemSize.Store(0)
			base.UnmapMemory(mem) //nolint:errcheck // kernel is closing
		} else if k.mod != nil {
			linuxwasm2go.ReleaseMemory(k.mod)
		}
		// Elsewhere the memory is the Go heap's, which the collector
		// frees once the instance is unreachable: a closed kernel that
		// is kept holds it no longer.
		k.mod = nil
	})
	return nil
}

// stopAndTakeState stops the kernel like Close, cleans any JIT
// wrappers out of mod.T0, and if it owns a base.MapMemory
// reservation, detaches and returns the mapping, cleaned base.Module,
// and BasicBlockJIT translator CPU so an in-place Reset can remap
// memory and reuse mod.T0 and the translated code arena.
func (k *Kernel) stopAndTakeState() ([]byte, *base.Module, *translate.CPU) {
	k.exit(Result{Kind: ExitStopped})
	var mem []byte
	var mod *base.Module
	var tr *translate.CPU
	k.release.Do(func() {
		if k.mod != nil {
			k.mod.Interrupt()
		}
		k.starting.Lock()
		k.starting.Unlock() //nolint:staticcheck // empty on purpose (SA2001): it waits for a Run that is starting
		k.tasks.running.Wait()
		k.jit.release(k.mod)
		k.sys.restore(k.mod)
		if k.mappedMem != nil {
			tr = k.cpu.detach(k.mod)
			k.mappedMemCleanup.Stop()
			k.mappedMemCleanup = runtime.Cleanup{}
			mem = k.mappedMem
			k.mappedMem = nil
			mod = k.mod
		} else {
			k.cpu.release(k.mod)
			if k.mod != nil {
				linuxwasm2go.ReleaseMemory(k.mod)
			}
		}
		k.mod = nil
	})
	return mem, mod, tr
}

// Done is closed once the kernel has exited, panicked or was stopped.
func (k *Kernel) Done() <-chan struct{} { return k.done }

// Steps returns the number of WebAssembly steps the kernel has executed.
func (k *Kernel) Steps() uint64 {
	if k.mod == nil {
		return 0
	}
	return k.mod.Steps()
}

// Input queues console input for the guest.
func (k *Kernel) Input(p []byte) {
	k.inputMu.Lock()
	k.input = append(k.input, p...)
	k.inputMu.Unlock()
	k.wakeIdle()
}

// AdvanceClock adds d to a deterministic kernel's virtual-clock
// fast-forward budget, wakes an idle wait so pending timers can jump
// ahead without waiting in real wall time, and waits until the kernel
// has consumed the budget and returned to its quiet idle point (see
// waitQuiet).
func (k *Kernel) AdvanceClock(d time.Duration) error {
	if !k.cfg.Deterministic {
		return errors.New("kernel: AdvanceClock requires Deterministic")
	}
	if k.exited() {
		return ErrStopped
	}
	if d <= 0 {
		return nil
	}
	add := int64(d)
	k.quietMu.Lock()
	for {
		cur := k.vclockBudget.Load()
		var next int64
		if cur > math.MaxInt64-add {
			next = math.MaxInt64
		} else {
			next = cur + add
		}
		if k.vclockBudget.CompareAndSwap(cur, next) {
			break
		}
	}
	select {
	case <-k.quiet:
		k.quiet = make(chan struct{})
	default:
	}
	quiet := k.quiet
	k.quietMu.Unlock()
	k.wakeIdle()
	if !k.started.Load() {
		return nil
	}
	t := time.NewTimer(detHoldMax)
	defer t.Stop()
	select {
	case <-quiet:
		return nil
	case <-t.C:
		k.fallback("advance clock: the guest was not quiet")
		k.busyGuest.Store(true)
		return nil
	case <-k.done:
		return ErrStopped
	}
}

// takeClockBudget atomically deducts up to limit nanoseconds from
// vclockBudget (or the entire budget if limit <= 0) and returns the
// amount taken.
func (k *Kernel) takeClockBudget(limit int64) int64 {
	for {
		cur := k.vclockBudget.Load()
		if cur <= 0 {
			return 0
		}
		take := cur
		if limit > 0 && take > limit {
			take = limit
		}
		if k.vclockBudget.CompareAndSwap(cur, cur-take) {
			return take
		}
	}
}

// Expect tells a deterministic kernel that the host waits for the guest
// until the returned function is called, so that the guest's timers run
// meanwhile (see waitDeterministic). Waits in a vsock Dial and on a
// connection the host dialed need no Expect.
func (k *Kernel) Expect() (done func()) {
	if !k.cfg.Deterministic {
		return func() {}
	}
	k.expected.Add(1)
	k.wakeIdle()
	return func() {
		k.expected.Add(-1)
		k.wakeIdle()
	}
}

// setQuiet records whether the kernel is quiet (see waitQuiet).
func (k *Kernel) setQuiet(quiet bool) {
	k.quietMu.Lock()
	defer k.quietMu.Unlock()
	if quiet && k.vclockBudget.Load() > 0 {
		quiet = false
	}
	select {
	case <-k.quiet:
		if !quiet {
			k.quiet = make(chan struct{})
		}
	default:
		if quiet {
			close(k.quiet)
		}
	}
}

// waitQuiet waits until a deterministic kernel is quiet: it waits in
// its idle wait with nothing to take, and the host is settled. A new
// connection the host starts there reaches the guest at a point that
// does not depend on the host's timing, after the guest took all that
// the host sent before. A kernel not quiet within detHoldMax, one busy
// or one that the host keeps busy, is not waited for further.
func (k *Kernel) waitQuiet(ctx context.Context) error {
	k.quietMu.Lock()
	quiet := k.quiet
	k.quietMu.Unlock()
	t := time.NewTimer(detHoldMax)
	defer t.Stop()
	select {
	case <-quiet:
	case <-t.C:
		k.fallback("new connection: the guest was not quiet")
		k.busyGuest.Store(true)
	case <-k.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

func (k *Kernel) wakeIdle() {
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// exit records how the kernel ended. Only the first call counts.
func (k *Kernel) exit(r Result) {
	k.exitOnce.Do(func() {
		k.result = r
		close(k.done)
		k.closeDevices()
	})
}

// closeDevices ends the host's side of the devices that hold
// connections.
func (k *Kernel) closeDevices() {
	k.vsock.host.Close()
	if k.net != nil {
		k.net.host.Close()
	}
}

// fail records a host-side failure (a trap in the kernel or a broken
// host invariant) as the outcome of the run.
func (k *Kernel) fail(err error) {
	k.exitOnce.Do(func() {
		k.fault = err
		close(k.done)
		k.closeDevices()
	})
}

func (k *Kernel) exited() bool {
	select {
	case <-k.done:
		return true
	default:
		return false
	}
}

// monotonicNs is the kernel's monotonic clock: nanoseconds since the
// instance was made.
func (k *Kernel) monotonicNs() uint64 {
	if k.cfg.Deterministic {
		return k.vclock.Add(detStepNs)
	}
	return uint64(time.Since(k.start))
}

const (
	// detStepNs is how far the virtual monotonic clock advances per read.
	detStepNs = 20_000
	// detEpochNs is the default wall-clock base (2027-01-15T08:00:00Z)
	// when Deterministic is set without a custom Clock.
	detEpochNs = 1_800_000_000_000_000_000
)

var errTrap = errors.New("kernel: trap")

type env struct{}
