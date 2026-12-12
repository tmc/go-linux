// Package vsock is the host's end of AF_VSOCK between the host and the
// guest: connections, credit flow control, shutdown and reset, over the
// packets of virtio-vsock (a 44-byte header, then the payload). It knows
// nothing about the kernel: it is given the guest's packets and a
// function that queues a packet for the guest.
//
// Only stream sockets exist. The host is CID 2; the guest's CID is what
// the kernel announces.
package vsock

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// HostCID is the host's address (VMADDR_CID_HOST).
const HostCID = 2

// HeaderSize is the size of a packet's header (struct virtio_vsock_hdr).
const HeaderSize = 44

const (
	typeStream = 1

	opRequest       = 1
	opResponse      = 2
	opReset         = 3
	opShutdown      = 4
	opReadWrite     = 5
	opCreditUpdate  = 6
	opCreditRequest = 7

	shutdownReceive = 1
	shutdownSend    = 2

	// receiveWindow is how many bytes of a connection the host buffers
	// for its reader: the credit the guest is given.
	receiveWindow = 256 << 10
	// rxRingMinShift and rxRingMaxShift bound the power-of-two ring
	// buffer pool sizes for Conn.rx (4 KiB .. receiveWindow).
	rxRingMinShift = 12
	rxRingMaxShift = 18
	rxRingMin      = 1 << rxRingMinShift
	// defaultMaxPayload bounds a packet's payload until the kernel has
	// said how large a packet it takes.
	defaultMaxPayload = 4096
	maxPayloadLimit   = 64 << 10
	// firstHostPort is where the host's own ports for Dial start.
	firstHostPort = 49152
	// closeTimeout is how long the guest gets to answer a full shutdown
	// with a reset before the host forgets the connection (Linux's
	// VSOCK_CLOSE_TIMEOUT).
	closeTimeout = 8 * time.Second
	// creditRetry is how often a writer without credit asks the guest
	// for its counters again.
	creditRetry = 500 * time.Millisecond
)

// Errors of a connection.
var (
	// ErrRefused reports a Dial the guest answered with a reset: nothing
	// listens on the port.
	ErrRefused = errors.New("vsock: connection refused")
	// ErrReset reports a connection the guest reset.
	ErrReset = errors.New("vsock: connection reset")
	// ErrClosed reports use of a connection or host that was closed.
	ErrClosed = errors.New("vsock: closed")
	// ErrPeerClosedReceive reports a write to a connection whose peer
	// receives no more.
	ErrPeerClosedReceive = errors.New("vsock: peer closed its receiving side")
)

// header is a decoded packet header.
type header struct {
	srcCID, dstCID   uint64
	srcPort, dstPort uint32
	length           uint32
	typ, op          uint16
	flags            uint32
	bufAlloc, fwdCnt uint32
}

func decodeHeader(pkt []byte) header {
	return header{
		srcCID:   binary.LittleEndian.Uint64(pkt[0:]),
		dstCID:   binary.LittleEndian.Uint64(pkt[8:]),
		srcPort:  binary.LittleEndian.Uint32(pkt[16:]),
		dstPort:  binary.LittleEndian.Uint32(pkt[20:]),
		length:   binary.LittleEndian.Uint32(pkt[24:]),
		typ:      binary.LittleEndian.Uint16(pkt[28:]),
		op:       binary.LittleEndian.Uint16(pkt[30:]),
		flags:    binary.LittleEndian.Uint32(pkt[32:]),
		bufAlloc: binary.LittleEndian.Uint32(pkt[36:]),
		fwdCnt:   binary.LittleEndian.Uint32(pkt[40:]),
	}
}

func encodePacket(h header, payload []byte) []byte {
	pkt := make([]byte, HeaderSize+len(payload))
	binary.LittleEndian.PutUint64(pkt[0:], h.srcCID)
	binary.LittleEndian.PutUint64(pkt[8:], h.dstCID)
	binary.LittleEndian.PutUint32(pkt[16:], h.srcPort)
	binary.LittleEndian.PutUint32(pkt[20:], h.dstPort)
	binary.LittleEndian.PutUint32(pkt[24:], uint32(len(payload)))
	binary.LittleEndian.PutUint16(pkt[28:], h.typ)
	binary.LittleEndian.PutUint16(pkt[30:], h.op)
	binary.LittleEndian.PutUint32(pkt[32:], h.flags)
	binary.LittleEndian.PutUint32(pkt[36:], h.bufAlloc)
	binary.LittleEndian.PutUint32(pkt[40:], h.fwdCnt)
	copy(pkt[HeaderSize:], payload)
	return pkt
}

// connKey names a connection by its two ports.
type connKey struct {
	hostPort, guestPort uint32
}

// Host is the host's end of the protocol. Its methods may be called
// from any goroutine.
type Host struct {
	// deliver queues a packet for the guest. It must not block and must
	// not call back into the Host.
	deliver func(pkt []byte)

	mu       sync.Mutex
	guestCID uint64
	ready    bool // the kernel's driver has announced itself
	// readyCh is closed once the driver has announced itself, or the
	// host has closed before it did: what Dial waits for.
	readyCh    chan struct{}
	maxPayload int
	conns      map[connKey]*Conn
	listeners  map[uint32]func(*Conn)
	nextPort   uint32
	closed     bool

	// With lockstep (see Lockstep), changed is called when busy or
	// waiting changes. busy is the sum over connections of their
	// members not waiting for the guest; waiting counts the Dials in
	// progress and the dialed connections that are open.
	changed       func()
	busy, waiting atomic.Int64
}

// Lockstep has the host keep the counts a guest that runs in lockstep
// with it needs (see Settled). changed is called, from any goroutine
// and with the host's locks held, whenever they change; it must not
// block or call back into the host. Call Lockstep before any other
// method.
func (h *Host) Lockstep(changed func()) { h.changed = changed }

// Settled reports, for a host in lockstep, whether every goroutine that
// acts on a connection (see Conn.Join) waits for the guest, so that
// nothing more comes from the host until the guest sends something or
// a caller calls in; and whether the host waits for the guest: a Dial
// is in progress or a connection it dialed is open.
func (h *Host) Settled() (settled, waiting bool) {
	return h.busy.Load() == 0, h.waiting.Load() > 0
}

// Order makes packets for the guest that a host in lockstep sent while
// it was busy independent of how its goroutines ran. It puts them in
// order by connection; on each connection, credit updates follow the
// other packets and shutdowns and resets come last, and packets of a
// kind keep the order they were sent in. Every packet of a connection
// tells the guest the count of bytes read that the connection has now,
// not the one it had when the packet was sent.
func (h *Host) Order(pkts [][]byte) {
	h.mu.Lock()
	for _, pkt := range pkts {
		if len(pkt) < HeaderSize {
			continue
		}
		hdr := decodeHeader(pkt)
		if c := h.conns[connKey{hostPort: hdr.srcPort, guestPort: hdr.dstPort}]; c != nil {
			fwdCnt := c.fwdCnt.Load()
			binary.LittleEndian.PutUint32(pkt[40:], fwdCnt)
			c.fwdCntSent.Store(fwdCnt)
		}
	}
	h.mu.Unlock()
	rank := func(op uint16) int {
		switch op {
		case opCreditUpdate:
			return 1
		case opShutdown, opReset:
			return 2
		}
		return 0
	}
	slices.SortStableFunc(pkts, func(a, b []byte) int {
		if len(a) < HeaderSize || len(b) < HeaderSize {
			return 0
		}
		ha, hb := decodeHeader(a), decodeHeader(b)
		return cmp.Or(
			cmp.Compare(ha.srcPort, hb.srcPort),
			cmp.Compare(ha.dstPort, hb.dstPort),
			cmp.Compare(rank(ha.op), rank(hb.op)),
		)
	})
}

func (h *Host) addWaiting(n int64) {
	if h.changed != nil {
		h.waiting.Add(n)
		h.changed()
	}
}

// NewHost makes a host that hands its packets for the guest to deliver.
func NewHost(deliver func(pkt []byte)) *Host {
	return &Host{
		deliver:    deliver,
		readyCh:    make(chan struct{}),
		maxPayload: defaultMaxPayload,
		conns:      map[connKey]*Conn{},
		listeners:  map[uint32]func(*Conn){},
		nextPort:   firstHostPort,
	}
}

// GuestReady records what the kernel's driver announced at its start:
// the guest's CID and the largest packet (header included) it takes.
func (h *Host) GuestReady(guestCID uint64, maxPacket int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.guestCID = guestCID
	if payload := maxPacket - HeaderSize; payload > 0 {
		h.maxPayload = min(payload, maxPayloadLimit)
	}
	if !h.ready {
		h.ready = true
		if !h.closed {
			close(h.readyCh)
		}
	}
}

// Announced returns what GuestReady recorded, in its terms, and whether
// it was called.
func (h *Host) Announced() (guestCID uint64, maxPacket int, ready bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.guestCID, h.maxPayload + HeaderSize, h.ready
}

// Close resets every connection and refuses new ones.
func (h *Host) Close() {
	h.mu.Lock()
	conns := make([]*Conn, 0, len(h.conns))
	for _, c := range h.conns {
		conns = append(conns, c)
	}
	h.conns = map[connKey]*Conn{}
	h.listeners = map[uint32]func(*Conn){}
	if !h.ready && !h.closed {
		// A Dial that waits for the driver learns of the close.
		close(h.readyCh)
	}
	h.closed = true
	h.mu.Unlock()
	for _, c := range conns {
		c.mu.Lock()
		c.fail(ErrClosed)
		c.mu.Unlock()
	}
}

// Dial connects to a port the guest listens on. It waits for the
// kernel's driver to come up, for the guest's answer, or for ctx. A
// host that is closed, before the driver came up or after, refuses it.
//
// The caller is the connection's first member (see Join) until it calls
// Leave or the connection ends.
func (h *Host) Dial(ctx context.Context, guestPort uint32) (*Conn, error) {
	select {
	case <-h.readyCh:
	default:
		// The host waits for the guest's driver to come up.
		h.addWaiting(1)
		select {
		case <-h.readyCh:
			h.addWaiting(-1)
		case <-ctx.Done():
			h.addWaiting(-1)
			return nil, ctx.Err()
		}
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, ErrClosed
	}
	c := &Conn{host: h, guestCID: h.guestCID, maxPayload: h.maxPayload}
	c.cond = sync.NewCond(&c.mu)
	c.established = make(chan struct{})
	c.setCounts(1, 0)
	for {
		c.key = connKey{hostPort: h.nextPort, guestPort: guestPort}
		h.nextPort++
		if h.nextPort < firstHostPort {
			h.nextPort = firstHostPort
		}
		if _, taken := h.conns[c.key]; !taken {
			break
		}
	}
	h.conns[c.key] = c
	h.mu.Unlock()

	c.mu.Lock()
	c.send(opRequest, 0, nil)
	if c.err == nil && !c.connected {
		c.setCounts(c.members, c.parked+1)
		// The host waits for the guest from here on, not before: a
		// guest in lockstep takes the request before a timer that
		// expired while the host waited for nothing.
		c.dialed = true
		h.addWaiting(1)
	}
	c.mu.Unlock()

	select {
	case <-c.established:
		c.mu.Lock()
		err := c.err
		c.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return c, nil
	case <-ctx.Done():
		c.mu.Lock()
		c.send(opReset, 0, nil)
		c.fail(ctx.Err())
		c.mu.Unlock()
		h.forget(c)
		return nil, ctx.Err()
	}
}

// ErrPortInUse reports a Listen on a port that is listened on already.
var ErrPortInUse = errors.New("vsock: port in use")

// Listen takes the guest's connections to a host port: accept is called
// with each one, on its own goroutine. The returned function stops
// listening; connections already accepted stay.
func (h *Host) Listen(port uint32, accept func(*Conn)) (stop func(), err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrClosed
	}
	if _, taken := h.listeners[port]; taken {
		return nil, ErrPortInUse
	}
	h.listeners[port] = accept
	return func() {
		h.mu.Lock()
		delete(h.listeners, port)
		h.mu.Unlock()
	}, nil
}

// Unlisten stops listening on port; connections already accepted stay.
func (h *Host) Unlisten(port uint32) {
	h.mu.Lock()
	delete(h.listeners, port)
	h.mu.Unlock()
}

func (h *Host) forget(c *Conn) {
	h.mu.Lock()
	if h.conns[c.key] == c {
		delete(h.conns, c.key)
	}
	h.mu.Unlock()
}

// HandlePacket takes one packet the guest sent. It does not block and
// does not keep pkt.
func (h *Host) HandlePacket(pkt []byte) {
	if c := h.handlePacket(pkt); c != nil {
		c.mu.Lock()
		c.wake()
		c.mu.Unlock()
	}
}

// HandlePackets takes packets the guest sent, in order, and only then
// wakes what waits on their connections: a goroutine of a connection
// sees what all of them changed, never a part of it. It does not block
// and does not keep the packets.
func (h *Host) HandlePackets(pkts [][]byte) {
	var woken []*Conn
	for _, pkt := range pkts {
		if c := h.handlePacket(pkt); c != nil && !slices.Contains(woken, c) {
			woken = append(woken, c)
		}
	}
	for _, c := range woken {
		c.mu.Lock()
		c.wake()
		c.mu.Unlock()
	}
}

// HandlePacketParts takes a packet's 44-byte header and payload slices
// separately, avoiding an intermediate copy when the caller holds them
// in disjoint buffers. It does not block and does not keep head or payload.
func (h *Host) HandlePacketParts(head, payload []byte) {
	if c := h.handlePacketParts(head, payload); c != nil {
		c.mu.Lock()
		c.wake()
		c.mu.Unlock()
	}
}

// handlePacket takes one packet the guest sent and returns the
// connection whose waiters are to be woken for it, if any.
func (h *Host) handlePacket(pkt []byte) *Conn {
	if len(pkt) < HeaderSize {
		return nil
	}
	return h.handlePacketParts(pkt[:HeaderSize], pkt[HeaderSize:])
}

// handlePacketParts takes a packet's 44-byte header and payload slices
// and returns the connection whose waiters are to be woken for it, if any.
func (h *Host) handlePacketParts(head, payload []byte) *Conn {
	if len(head) < HeaderSize {
		return nil
	}
	hdr := decodeHeader(head)
	if uint64(hdr.length) > uint64(len(payload)) {
		return nil
	}
	payload = payload[:hdr.length]

	h.mu.Lock()
	key := connKey{hostPort: hdr.dstPort, guestPort: hdr.srcPort}
	c := h.conns[key]
	guestCID := h.guestCID
	if accept := h.listeners[hdr.dstPort]; c == nil && accept != nil && hdr.typ == typeStream && hdr.op == opRequest {
		// The guest connects to a port the host listens on.
		c = &Conn{
			host: h, key: key, guestCID: hdr.srcCID, maxPayload: h.maxPayload,
			established: make(chan struct{}), connected: true,
			peerBufAlloc: hdr.bufAlloc, peerFwdCnt: hdr.fwdCnt,
		}
		c.cond = sync.NewCond(&c.mu)
		close(c.established)
		h.conns[key] = c
		h.mu.Unlock()
		c.mu.Lock()
		c.send(opResponse, 0, nil)
		c.setCounts(1, 0)
		c.mu.Unlock()
		go func() {
			accept(c)
			c.Leave()
		}()
		return nil
	}
	h.mu.Unlock()

	if c == nil || hdr.typ != typeStream {
		// Nothing here has that connection: a reset tells the guest,
		// unless its packet was one.
		if hdr.op != opReset {
			h.deliver(encodePacket(header{
				srcCID: HostCID, dstCID: guestCID,
				srcPort: hdr.dstPort, dstPort: hdr.srcPort,
				typ: hdr.typ, op: opReset,
			}, nil))
		}
		return nil
	}
	if c.handle(hdr, payload) {
		h.forget(c)
		return nil
	}
	return c
}

// Conn is one stream connection with the guest. Read, Write and the
// closing methods may be called from different goroutines.
type Conn struct {
	host       *Host
	key        connKey
	guestCID   uint64
	maxPayload int

	mu   sync.Mutex
	cond *sync.Cond
	// established is closed when the guest answered the request, with
	// err set when it refused.
	established chan struct{}
	connected   bool
	err         error // why the connection ended; nil while it lives

	// Receiving: rx holds what the guest sent and Read has not taken,
	// stored as a ring buffer grown lazily up to receiveWindow and
	// released back to rxRingPools when drained.
	rxBP         *[]byte
	rx           []byte
	rxHead       int
	rxLen        int
	fwdCnt       atomic.Uint32 // bytes Read has taken
	fwdCntSent   atomic.Uint32 // fwdCnt as the guest last saw it
	peerSendDone bool          // the guest sends no more

	// Sending: the guest's credit.
	txCnt        uint32
	peerBufAlloc uint32
	peerFwdCnt   uint32
	peerRecvDone bool // the guest receives no more
	sendDone     bool // CloseWrite was called
	closed       bool // Close was called
	closeTimer   *time.Timer

	// The times after which Read and Write give up waiting, zero for
	// never, each with the timer that wakes the waiting at its time.
	readDeadline, writeDeadline deadline

	// For lockstep: members are the goroutines that act on the
	// connection (see Join), parked those waiting in Read, Write or
	// Dial that nothing has woken yet. dialed says the host dialed the
	// connection; it counts in the host's waiting until it ends.
	members, parked int
	dialed          bool
}

// Join counts the calling goroutine, or one it is about to start, as a
// member of the connection: a goroutine that the guest's packets wake
// and that may send to the guest in turn. A guest in lockstep with the
// host takes no packet and fires no timer while a member neither waits
// in Read, Write or Dial nor has left. Leave ends the membership; the
// end of the connection ends them all.
func (c *Conn) Join() {
	c.mu.Lock()
	if c.err == nil && !c.closed {
		c.setCounts(c.members+1, c.parked)
	}
	c.mu.Unlock()
}

// Leave ends a membership that Join, Dial or the accepting of the
// connection began.
func (c *Conn) Leave() {
	c.mu.Lock()
	if c.members > 0 {
		c.setCounts(c.members-1, c.parked)
	}
	c.mu.Unlock()
}

// setCounts changes members and parked and the host's sum of busy
// members. c.mu is held.
func (c *Conn) setCounts(members, parked int) {
	before := max(0, c.members-c.parked)
	c.members, c.parked = members, parked
	if d := max(0, members-parked) - before; d != 0 && c.host.changed != nil {
		c.host.busy.Add(int64(d))
		c.host.changed()
	}
}

// wait waits, c.mu held, for something to change: a packet of the
// guest, a deadline, a call of another goroutine.
func (c *Conn) wait() {
	c.setCounts(c.members, c.parked+1)
	c.cond.Wait()
}

// wake wakes every goroutine that waits on the connection. c.mu is
// held.
func (c *Conn) wake() {
	c.setCounts(c.members, 0)
	c.cond.Broadcast()
}

// end ends the memberships of a connection that is over or that the
// host closed, and its count in the host's waiting. c.mu is held.
func (c *Conn) end() {
	c.setCounts(0, 0)
	if c.dialed {
		c.dialed = false
		c.host.addWaiting(-1)
	}
}

// deadline is a time after which an operation of a connection gives up
// waiting.
type deadline struct {
	at    time.Time
	timer *time.Timer
}

// passed reports whether the deadline is set and over.
func (d *deadline) passed() bool { return !d.at.IsZero() && !time.Now().Before(d.at) }

// set changes the deadline of a connection, whose mu is held, and has
// those that wait look at it again when it comes.
func (d *deadline) set(c *Conn, at time.Time) {
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	d.at = at
	if !at.IsZero() {
		d.timer = time.AfterFunc(time.Until(at), func() {
			c.mu.Lock()
			c.wake()
			c.mu.Unlock()
		})
	}
	c.wake()
}

// SetReadDeadline sets the time after which a Read that waits for the
// guest fails with os.ErrDeadlineExceeded. The zero time is never.
func (c *Conn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readDeadline.set(c, t)
	return nil
}

// SetWriteDeadline sets the time after which a Write that waits for
// the guest fails with os.ErrDeadlineExceeded. The zero time is never.
func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writeDeadline.set(c, t)
	return nil
}

// SetDeadline sets both deadlines.
func (c *Conn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readDeadline.set(c, t)
	c.writeDeadline.set(c, t)
	return nil
}

// send queues one packet of the connection for the guest. c.mu is held.
func (c *Conn) send(op uint16, flags uint32, payload []byte) {
	fwdCnt := c.fwdCnt.Load()
	if c.host.changed == nil {
		// A host in lockstep tells the guest at admission (see Order).
		c.fwdCntSent.Store(fwdCnt)
	}
	c.host.deliver(encodePacket(header{
		srcCID: HostCID, dstCID: c.guestCID,
		srcPort: c.key.hostPort, dstPort: c.key.guestPort,
		typ: typeStream, op: op, flags: flags,
		bufAlloc: receiveWindow, fwdCnt: fwdCnt,
	}, payload))
}

// fail ends the connection with err and wakes everything waiting on
// it. c.mu is held. The first reason is kept.
func (c *Conn) fail(err error) {
	if c.err == nil {
		c.err = err
	}
	if c.closeTimer != nil {
		c.closeTimer.Stop()
		c.closeTimer = nil
	}
	if !c.connected {
		c.connected = true
		close(c.established)
	}
	c.wake()
	c.end()
}

var rxRingPools [rxRingMaxShift - rxRingMinShift + 1]sync.Pool

func init() {
	for i := range rxRingPools {
		size := 1 << (rxRingMinShift + i)
		rxRingPools[i] = sync.Pool{
			New: func() any {
				b := make([]byte, size)
				return &b
			},
		}
	}
}

func rxPoolIndex(size int) int {
	idx := 0
	for s := rxRingMin; s < size; s <<= 1 {
		idx++
	}
	return idx
}

// rxPush appends payload to the connection's ring buffer, growing it
// lazily up to receiveWindow. Caller has checked c.rxLen+len(payload) <= receiveWindow.
func (c *Conn) rxPush(payload []byte) {
	if len(payload) == 0 {
		return
	}
	need := c.rxLen + len(payload)
	if need > len(c.rx) {
		newCap := max(len(c.rx)*2, rxRingMin)
		for newCap < need {
			newCap *= 2
		}
		if newCap > receiveWindow {
			newCap = receiveWindow
		}
		nbp := rxRingPools[rxPoolIndex(newCap)].Get().(*[]byte)
		nbuf := *nbp
		if c.rxLen > 0 {
			first := min(c.rxLen, len(c.rx)-c.rxHead)
			copy(nbuf, c.rx[c.rxHead:c.rxHead+first])
			if first < c.rxLen {
				copy(nbuf[first:], c.rx[:c.rxLen-first])
			}
		}
		if c.rxBP != nil {
			rxRingPools[rxPoolIndex(len(c.rx))].Put(c.rxBP)
		}
		c.rxBP = nbp
		c.rx = nbuf
		c.rxHead = 0
	}
	tail := (c.rxHead + c.rxLen) % len(c.rx)
	first := min(len(payload), len(c.rx)-tail)
	copy(c.rx[tail:], payload[:first])
	if first < len(payload) {
		copy(c.rx, payload[first:])
	}
	c.rxLen += len(payload)
}

// rxPop copies up to len(p) bytes out of the ring buffer and releases
// the backing slice back to rxRingPools once the ring drains.
func (c *Conn) rxPop(p []byte) int {
	n := min(len(p), c.rxLen)
	if n == 0 {
		return 0
	}
	first := min(n, len(c.rx)-c.rxHead)
	copy(p, c.rx[c.rxHead:c.rxHead+first])
	if first < n {
		copy(p[first:], c.rx[:n-first])
	}
	c.rxHead = (c.rxHead + n) % len(c.rx)
	c.rxLen -= n
	if c.rxLen == 0 {
		c.rxRelease()
	}
	return n
}

func (c *Conn) rxRelease() {
	if c.rxBP != nil {
		rxRingPools[rxPoolIndex(len(c.rx))].Put(c.rxBP)
		c.rxBP = nil
	}
	c.rx = nil
	c.rxHead = 0
	c.rxLen = 0
}

// handle takes one packet of the connection and reports whether the
// connection is over and can be forgotten. One that is not over has its
// waiters woken by the caller.
func (c *Conn) handle(hdr header, payload []byte) (over bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.peerBufAlloc = hdr.bufAlloc
	c.peerFwdCnt = hdr.fwdCnt

	switch hdr.op {
	case opResponse:
		if !c.connected {
			c.connected = true
			close(c.established)
		}
	case opReset:
		if !c.connected {
			c.fail(ErrRefused)
		} else {
			c.fail(ErrReset)
		}
		return true
	case opReadWrite:
		// The guest keeps to the credit it was given; data beyond the
		// window is a protocol error and ends the connection.
		if c.rxLen+len(payload) > receiveWindow {
			c.send(opReset, 0, nil)
			c.fail(ErrReset)
			return true
		}
		c.rxPush(payload)
	case opShutdown:
		if hdr.flags&shutdownSend != 0 {
			c.peerSendDone = true
		}
		if hdr.flags&shutdownReceive != 0 {
			c.peerRecvDone = true
		}
		if c.peerSendDone && c.peerRecvDone {
			// The guest closed its socket: the reset completes the
			// close on its side. What it sent stays readable here.
			c.send(opReset, 0, nil)
			c.fail(io.EOF)
			return true
		}
	case opCreditRequest:
		c.send(opCreditUpdate, 0, nil)
	case opCreditUpdate:
	}
	return false
}

// Read takes bytes the guest sent. It returns io.EOF once the guest has
// shut down its sending side or closed, and everything was read.
func (c *Conn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.rxLen == 0 {
		switch {
		case c.closed:
			return 0, ErrClosed
		case c.err != nil:
			return 0, c.err
		case c.peerSendDone:
			return 0, io.EOF
		case c.readDeadline.passed():
			return 0, os.ErrDeadlineExceeded
		}
		c.wait()
	}
	n := c.rxPop(p)
	fwdCnt := c.fwdCnt.Add(uint32(n))
	// Tell the guest about the room once a quarter of the window was
	// taken since it last heard, so a stream costs few updates.
	if c.err == nil && fwdCnt-c.fwdCntSent.Load() >= receiveWindow/4 {
		c.send(opCreditUpdate, 0, nil)
		c.fwdCntSent.Store(fwdCnt)
	}
	return n, nil
}

// Write sends p to the guest, waiting for the guest's credit as needed.
func (c *Conn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	written := 0
	for len(p) > 0 {
		switch {
		case c.closed || c.sendDone:
			return written, ErrClosed
		case c.err != nil:
			if errors.Is(c.err, io.EOF) {
				return written, ErrPeerClosedReceive
			}
			return written, c.err
		case c.peerRecvDone:
			return written, ErrPeerClosedReceive
		case c.writeDeadline.passed():
			return written, os.ErrDeadlineExceeded
		}
		credit := c.peerBufAlloc - (c.txCnt - c.peerFwdCnt)
		if int32(credit) <= 0 {
			c.waitForCredit()
			continue
		}
		n := min(len(p), c.maxPayload, int(credit))
		c.txCnt += uint32(n)
		c.send(opReadWrite, 0, p[:n])
		p = p[n:]
		written += n
	}
	return written, nil
}

// waitForCredit waits until a packet of the guest arrives, asking for
// its counters again every creditRetry. c.mu is held.
func (c *Conn) waitForCredit() {
	c.send(opCreditRequest, 0, nil)
	retry := time.AfterFunc(creditRetry, func() {
		c.mu.Lock()
		c.wake()
		c.mu.Unlock()
	})
	c.wait()
	retry.Stop()
}

// CloseWrite tells the guest that the host sends no more: the guest's
// reader sees end of file. Reading goes on.
func (c *Conn) CloseWrite() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.sendDone {
		return ErrClosed
	}
	c.sendDone = true
	if c.err == nil {
		c.send(opShutdown, shutdownSend, nil)
	}
	c.wake()
	return nil
}

// Close ends the connection in both directions. The guest answers a
// full shutdown with a reset; one that does not within closeTimeout is
// reset by the host.
func (c *Conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	c.closed = true
	alive := c.err == nil
	if alive {
		c.send(opShutdown, shutdownReceive|shutdownSend, nil)
		c.closeTimer = time.AfterFunc(closeTimeout, func() {
			c.mu.Lock()
			if c.err == nil {
				c.send(opReset, 0, nil)
				c.fail(ErrClosed)
			}
			c.mu.Unlock()
			c.host.forget(c)
		})
	}
	c.wake()
	c.end()
	c.mu.Unlock()
	if !alive {
		c.host.forget(c)
	}
	return nil
}

// Reset ends the connection at once, without the guest's consent: its
// reads and writes fail with a reset.
func (c *Conn) Reset() {
	c.mu.Lock()
	if c.err == nil {
		c.send(opReset, 0, nil)
		c.fail(ErrClosed)
	}
	c.closed = true
	c.mu.Unlock()
	c.host.forget(c)
}

// LocalPort returns the host's port for this connection.
func (c *Conn) LocalPort() uint32 { return c.key.hostPort }

// RemotePort returns the guest's port for this connection.
func (c *Conn) RemotePort() uint32 { return c.key.guestPort }

// GuestCID returns the guest's context identifier.
func (c *Conn) GuestCID() uint64 { return c.guestCID }

// String names the connection for messages.
func (c *Conn) String() string {
	return fmt.Sprintf("vsock host:%d <-> guest:%d", c.key.hostPort, c.key.guestPort)
}
