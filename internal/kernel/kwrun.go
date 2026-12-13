package kernel

import (
	"fmt"

	"github.com/goccy/go-linux/internal/translate"
	"github.com/goccy/linuxwasm2go"
	"github.com/goccy/linuxwasm2go/base"
)

// The guest CPU's functions kw_run, kw_set_pgd, kw_flush_tlb_all and
// kw_flush_tlb_range call through entries of the kernel's function
// table (linuxwasm2go.KWRunSlot and the others), which the bundle's
// builder adds (linux-wasm's cmd/kwslots) and fills with kwemu's own.
// The host takes those entries: with Config.BasicBlockJIT (where package
// translate runs) kw_run runs the guest's code translated to host code,
// and the flushes reach the translator's TLB; otherwise every call goes
// to kwemu.

// The types of the functions in the table. Link-time optimisation of
// the uniprocessor kernel folded the one struct kw_cpu into kw_set_pgd
// (pgd) and kw_flush_tlb_all (no parameter).
type (
	kwRunFunc        = func(m *base.Module, cpu, regs int64) int32
	kwSetPgdFunc     = func(m *base.Module, pgd int64)
	kwFlushAllFunc   = func(m *base.Module)
	kwFlushRangeFunc = func(m *base.Module, cpu, start, end int64)
)

// guestCPU is the host's side of the guest CPU's functions.
type guestCPU struct {
	k          *Kernel
	tr         *translate.CPU
	run        kwRunFunc
	setPgd     kwSetPgdFunc
	flushAll   kwFlushAllFunc
	flushRange kwFlushRangeFunc
}

// slotFunc returns the function in slot of m's table as a T.
func slotFunc[T any](m *base.Module, slot int, name string) (T, error) {
	var zero T
	if slot >= len(m.T0) {
		return zero, fmt.Errorf("kernel: %s's slot %d is past the function table (%d entries)", name, slot, len(m.T0))
	}
	f, ok := m.T0[slot].(T)
	if !ok {
		return zero, fmt.Errorf("kernel: table entry %d holds %T, not %s", slot, m.T0[slot], name)
	}
	return f, nil
}

// takeGuestCPU puts the host's functions into the slots of m's table.
// If reuse is non-nil, takeGuestCPU takes ownership of it: when
// k.cfg.BasicBlockJIT is set, reuse is reset and bound to avoid
// reallocating the code arena; otherwise reuse is closed.
func takeGuestCPU(k *Kernel, m *base.Module, reuse *translate.CPU) (*guestCPU, error) {
	closeReuse := func() {
		if reuse != nil {
			reuse.Close() //nolint:errcheck // discarding unused translator arena
		}
	}
	g := &guestCPU{k: k}
	var err error
	if g.run, err = slotFunc[kwRunFunc](m, linuxwasm2go.KWRunSlot, "kw_run"); err != nil {
		closeReuse()
		return nil, err
	}
	if g.setPgd, err = slotFunc[kwSetPgdFunc](m, linuxwasm2go.KWSetPgdSlot, "kw_set_pgd"); err != nil {
		closeReuse()
		return nil, err
	}
	if g.flushAll, err = slotFunc[kwFlushAllFunc](m, linuxwasm2go.KWFlushTLBAllSlot, "kw_flush_tlb_all"); err != nil {
		closeReuse()
		return nil, err
	}
	if g.flushRange, err = slotFunc[kwFlushRangeFunc](m, linuxwasm2go.KWFlushTLBRangeSlot, "kw_flush_tlb_range"); err != nil {
		closeReuse()
		return nil, err
	}
	if k.cfg.BasicBlockJIT {
		if reuse != nil {
			reuse.Reset()
			g.tr = reuse
		} else if tr, err := translate.New(); err == nil {
			g.tr = tr
		}
	} else {
		closeReuse()
	}
	if g.tr == nil {
		// kwemu does it all.
		return g, nil
	}
	m.T0[linuxwasm2go.KWRunSlot] = kwRunFunc(func(m *base.Module, cpu, regs int64) int32 {
		return int32(g.tr.Run(memory(m), uint64(cpu), uint64(regs), func() uint32 {
			return uint32(g.run(m, cpu, regs))
		}, g.yield))
	})
	m.T0[linuxwasm2go.KWSetPgdSlot] = kwSetPgdFunc(func(m *base.Module, pgd int64) {
		g.setPgd(m, pgd)
		g.tr.FlushAll()
	})
	m.T0[linuxwasm2go.KWFlushTLBAllSlot] = kwFlushAllFunc(func(m *base.Module) {
		g.flushAll(m)
		g.tr.FlushAll()
	})
	m.T0[linuxwasm2go.KWFlushTLBRangeSlot] = kwFlushRangeFunc(func(m *base.Module, cpu, start, end int64) {
		g.flushRange(m, cpu, start, end)
		g.tr.FlushRange(uint64(start), uint64(end))
	})
	return g, nil
}

func (g *guestCPU) restoreSlots(m *base.Module) {
	if m != nil && len(m.T0) > linuxwasm2go.KWFlushTLBRangeSlot {
		m.T0[linuxwasm2go.KWRunSlot] = g.run
		m.T0[linuxwasm2go.KWSetPgdSlot] = g.setPgd
		m.T0[linuxwasm2go.KWFlushTLBAllSlot] = g.flushAll
		m.T0[linuxwasm2go.KWFlushTLBRangeSlot] = g.flushRange
	}
}

// detach restores the function table slots when m is non-nil and returns
// the translator CPU without closing its code arena, once no task runs.
func (g *guestCPU) detach(m *base.Module) *translate.CPU {
	if g == nil || g.tr == nil {
		return nil
	}
	g.restoreSlots(m)
	tr := g.tr
	g.tr = nil
	return tr
}

// release restores the function table slots when m is non-nil and gives
// back the translator's code memory, once no task runs.
func (g *guestCPU) release(m *base.Module) {
	if g == nil || g.tr == nil {
		return
	}
	g.restoreSlots(m)
	g.tr.Close() //nolint:errcheck // an unmap that fails leaves address space, nothing to do about it
}

// yield runs between stretches of translated code: a kernel that has
// ended (Close) unwinds the stack here.
func (g *guestCPU) yield() {
	if g.k.exited() {
		panic(stackDropped{})
	}
}

// TranslateStats returns the translator's counters (zero without it).
// The kernel's tasks update them while it runs: read them after Close.
func (k *Kernel) TranslateStats() translate.Stats {
	if k.cpu == nil || k.cpu.tr == nil {
		return translate.Stats{}
	}
	return k.cpu.tr.Stats()
}
