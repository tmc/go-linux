package kernel

import (
	"encoding/binary"
	"time"

	"github.com/goccy/linuxwasm2go"
)

// Host interrupt lines: bits of the kernel's wasm_host_irqs word.
const (
	irqNet   = 2
	irqVsock = 6
	// irqSnapshot asks the kernel to bring every task to rest and call
	// wasm_snapshot_point; irqDropCaches, set with it, to write back
	// and drop its file caches first.
	irqSnapshot   = 8
	irqDropCaches = 11

	snapshotIRQs = 1<<irqSnapshot | 1<<irqDropCaches
)

// raiseIRQ asks for the interrupt and ends an idle wait. It may be
// called from any goroutine.
//
// Guest memory belongs to the goroutine that runs kernel code, so the
// bit is not written here: it is kept in pendingIRQs and written by
// deliverIRQs, which the kernel's goroutine calls from the imports the
// kernel makes right before it looks at the word (the clock read at the
// end of every slice and at its reschedule points, the idle wait, the
// yield; with Config.Deterministic, the idle wait only).
func (k *Kernel) raiseIRQ(line uint) { k.raiseIRQs(1 << line) }

// raiseIRQs raises several interrupts so that the kernel sees them
// together. A device that queues data for the guest with the interrupt
// holds admitMu around both when cfg.Deterministic is set.
func (k *Kernel) raiseIRQs(bits uint32) {
	if k.pendingIRQs.Or(bits) == 0 && k.cfg.Deterministic {
		k.heldSince.Store(time.Now().UnixNano())
	}
	k.wakeIdle()
}

// deliverIRQs writes the pending interrupt bits into the kernel's word.
// Only the goroutine that runs kernel code calls it; idle says that it
// calls from the idle wait.
//
// With cfg.Deterministic the kernel takes the host's interrupts, and the
// packets and frames they announce, only in its idle wait. Anywhere else
// where it took them would depend on when the host's goroutines ran,
// and so would the number of times it reads its clock, which is what
// the virtual clock counts. A kernel that keeps busy for detHoldMax with
// interrupts pending takes them at its next clock read or yield, so that
// a guest that never idles can still be signaled and stopped, and one
// that keeps busy for detHoldMax after it sent the host a packet hands
// the host its packets there (see handOver), so that its output is
// read. After either, or after a new connection did not find it quiet
// (see waitQuiet), the kernel hands over packets and takes input at
// once until its next idle wait, so that a guest that never idles is
// held up once, not at every exchange; those cases depend on the
// host's timing.
func (k *Kernel) deliverIRQs(idle bool) {
	if k.cfg.Deterministic {
		if !idle {
			busy := k.busyGuest.Load()
			if s := k.vsock.sentSince.Load(); s != 0 && (busy || time.Since(time.Unix(0, s)) >= detHoldMax) {
				if !busy {
					k.fallback("busy guest: packets handed to the host")
					k.busyGuest.Store(true)
				}
				k.vsock.handOver()
			}
			if k.pendingIRQs.Load() == 0 {
				return
			}
			if !k.busyGuest.Load() {
				if time.Since(time.Unix(0, k.heldSince.Load())) < detHoldMax {
					return
				}
				k.fallback("busy guest: host input taken")
				k.busyGuest.Store(true)
			}
		}
		k.admitMu.Lock()
		defer k.admitMu.Unlock()
		k.vsock.admit()
		if k.net != nil {
			k.net.admit()
		}
	}
	bits := k.pendingIRQs.Swap(0)
	if k.cfg.Deterministic && bits&snapshotIRQs != 0 && bits&^snapshotIRQs != 0 {
		// The guest takes what the host sent before the snapshot
		// request first, as it does when interrupts are taken as they
		// come: the snapshot waits for the next idle wait.
		k.raiseIRQs(bits & snapshotIRQs)
		bits &^= snapshotIRQs
	}
	if bits == 0 {
		return
	}
	word := k.mod.Memory[uint32(linuxwasm2go.WasmHostIrqs(k.mod)):]
	binary.LittleEndian.PutUint32(word, binary.LittleEndian.Uint32(word)|bits)
}

// fallback reports, through cfg.OnFallback, that a deterministic kernel
// stopped waiting for lockstep after detHoldMax. Any goroutine may call
// it.
func (k *Kernel) fallback(what string) {
	if f := k.cfg.OnFallback; f != nil {
		f(what)
	}
}

// detHoldMax is how long a deterministic kernel that keeps busy may hold
// the host's interrupts back from it.
const detHoldMax = time.Second
