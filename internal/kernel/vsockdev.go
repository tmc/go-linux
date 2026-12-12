package kernel

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goccy/go-linux/internal/vsock"
	"github.com/goccy/linuxwasm2go/base"
)

// vsockDevice is the kernel's end of AF_VSOCK: a packet pipe between
// the kernel's driver and the host's end of the protocol (vsock.Host).
type vsockDevice struct {
	k    *Kernel
	host *vsock.Host

	mu sync.Mutex
	// toGuest are the packets the kernel has not taken yet, oldest
	// first starting at toGuestHead. With Config.Deterministic a packet
	// waits in held until the kernel's idle wait admits it (see
	// deliverIRQs).
	toGuest, held [][]byte
	toGuestHead   int
	// With Config.Deterministic, fromGuest are the guest's packets the
	// host has not been handed yet (see handOver), and sentSince is the
	// host time (UnixNano) the oldest was sent, zero for none.
	fromGuest [][]byte
	sentSince atomic.Int64
}

// handOver hands the host the packets the guest sent since the last
// call. A deterministic kernel calls it in its idle wait: the host then
// reacts to all the guest sent before it waited, and never to a part
// of it while the guest goes on. Only the kernel's goroutine calls it,
// without admitMu.
func (v *vsockDevice) handOver() {
	v.mu.Lock()
	pkts := v.fromGuest
	v.fromGuest = nil
	v.sentSince.Store(0)
	v.mu.Unlock()
	v.host.HandlePackets(pkts)
}

func newVsockDevice(k *Kernel) *vsockDevice {
	v := &vsockDevice{k: k}
	v.host = vsock.NewHost(v.deliver)
	if k.cfg.Deterministic {
		v.host.Lockstep(k.wakeIdle)
	}
	return v
}

// deliver queues a packet for the guest and raises the interrupt. Any
// goroutine may call it.
func (v *vsockDevice) deliver(pkt []byte) {
	if v.k.cfg.Deterministic {
		v.k.admitMu.Lock()
		defer v.k.admitMu.Unlock()
	}
	v.mu.Lock()
	if v.k.cfg.Deterministic {
		v.held = append(v.held, pkt)
	} else {
		v.toGuest = append(v.toGuest, pkt)
	}
	v.mu.Unlock()
	v.k.raiseIRQ(irqVsock)
}

// admit hands the held packets to the kernel, in an order that does
// not depend on how the host's goroutines ran.
func (v *vsockDevice) admit() {
	v.mu.Lock()
	v.host.Order(v.held)
	v.toGuest = append(v.toGuest, v.held...)
	clear(v.held)
	v.held = v.held[:0]
	v.mu.Unlock()
}

// DialVsock connects to an AF_VSOCK port the guest listens on.
//
// With cfg.Deterministic it first waits for the kernel to be quiet (see
// waitQuiet).
func (k *Kernel) DialVsock(ctx context.Context, port uint32) (*vsock.Conn, error) {
	if k.cfg.Deterministic {
		if err := k.waitQuiet(ctx); err != nil {
			return nil, err
		}
	}
	return k.vsock.host.Dial(ctx, port)
}

// ListenVsock takes the guest's connections to an AF_VSOCK port of the
// host: accept runs with each one, on its own goroutine.
func (k *Kernel) ListenVsock(port uint32, accept func(*vsock.Conn)) error {
	_, err := k.vsock.host.Listen(port, accept)
	return err
}

// UnlistenVsock stops taking the guest's connections to an AF_VSOCK port
// of the host. Connections already accepted stay.
func (k *Kernel) UnlistenVsock(port uint32) {
	k.vsock.host.Unlisten(port)
}

// Wasm_driver_vsock_init is the driver's probe: the guest's CID and the
// largest packet the driver takes.
func (d *devices) Wasm_driver_vsock_init(_ *base.Module, guestCID, maxPacket int32) int32 {
	d.k.vsock.host.GuestReady(uint64(uint32(guestCID)), int(uint32(maxPacket)))
	return 0
}

// Wasm_driver_vsock_send takes one packet from the guest: its header
// and payload are copied out before the call returns.
func (d *devices) Wasm_driver_vsock_send(m *base.Module, hdr, data int64, length int32) int32 {
	mem := m.Memory
	head, ok := guestBytes(mem, uint64(hdr), vsock.HeaderSize)
	if !ok {
		return eio
	}
	payload, ok := guestBytes(mem, uint64(data), uint64(uint32(length)))
	if !ok {
		return eio
	}
	if v := d.k.vsock; d.k.cfg.Deterministic {
		pkt := make([]byte, 0, len(head)+len(payload))
		pkt = append(append(pkt, head...), payload...)
		v.mu.Lock()
		if len(v.fromGuest) == 0 {
			v.sentSince.Store(time.Now().UnixNano())
		}
		v.fromGuest = append(v.fromGuest, pkt)
		v.mu.Unlock()
		return 0
	}
	d.k.vsock.host.HandlePacketParts(head, payload)
	return 0
}

// Wasm_driver_vsock_rx_len is the length of the next packet for the
// guest, or 0 when none waits.
func (d *devices) Wasm_driver_vsock_rx_len(*base.Module) int32 {
	v := d.k.vsock
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.toGuestHead == len(v.toGuest) {
		return 0
	}
	return int32(len(v.toGuest[v.toGuestHead]))
}

// Wasm_driver_vsock_recv hands the next packet to the guest: at most
// max bytes of it are copied to buf, and its length is returned (0 when
// none waits).
func (d *devices) Wasm_driver_vsock_recv(m *base.Module, buf int64, max int32) int32 {
	v := d.k.vsock
	v.mu.Lock()
	if v.toGuestHead == len(v.toGuest) {
		v.mu.Unlock()
		return 0
	}
	pkt := v.toGuest[v.toGuestHead]
	v.toGuest[v.toGuestHead] = nil
	v.toGuestHead++
	if v.toGuestHead == len(v.toGuest) {
		if cap(v.toGuest) > 64 {
			v.toGuest = nil
		} else {
			v.toGuest = v.toGuest[:0]
		}
		v.toGuestHead = 0
	}
	v.mu.Unlock()
	n := min(len(pkt), int(uint32(max)))
	dst, ok := guestBytes(m.Memory, uint64(buf), uint64(n))
	if !ok {
		return eio
	}
	copy(dst, pkt)
	return int32(len(pkt))
}

// Wasm_driver_vsock_keep says whether a connection survives a snapshot
// restore. None does: the kernel resets every connected socket.
func (d *devices) Wasm_driver_vsock_keep(*base.Module, int32, int32) int32 { return 0 }
