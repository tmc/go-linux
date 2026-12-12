package vsock

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

const testGuestCID = 3

// guest is the guest's end of the protocol as a test drives it: it
// records the host's packets and sends the ones the test asks for.
type guest struct {
	t    *testing.T
	host *Host

	mu      sync.Mutex
	packets []packet
	arrived chan struct{}
}

type packet struct {
	header  header
	payload []byte
}

func newGuest(t *testing.T) *guest {
	g := &guest{t: t, arrived: make(chan struct{}, 1)}
	g.host = NewHost(func(pkt []byte) {
		g.mu.Lock()
		g.packets = append(g.packets, packet{decodeHeader(pkt), append([]byte(nil), pkt[HeaderSize:]...)})
		g.mu.Unlock()
		select {
		case g.arrived <- struct{}{}:
		default:
		}
	})
	g.host.GuestReady(testGuestCID, HeaderSize+1024)
	return g
}

// next waits for the host's next packet.
func (g *guest) next() packet {
	g.t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		g.mu.Lock()
		if len(g.packets) > 0 {
			p := g.packets[0]
			g.packets = g.packets[1:]
			g.mu.Unlock()
			return p
		}
		g.mu.Unlock()
		select {
		case <-g.arrived:
		case <-deadline:
			g.t.Fatal("the host sent no packet")
		}
	}
}

// expect waits for the host's next packet and checks its operation.
func (g *guest) expect(op uint16) packet {
	g.t.Helper()
	p := g.next()
	if p.header.op != op {
		g.t.Fatalf("the host sent op %d, want %d", p.header.op, op)
	}
	return p
}

// send hands the host one packet of the connection the host opened with
// the request req.
func (g *guest) send(req packet, op uint16, flags, bufAlloc, fwdCnt uint32, payload []byte) {
	g.host.HandlePacket(encodePacket(header{
		srcCID: testGuestCID, dstCID: HostCID,
		srcPort: req.header.dstPort, dstPort: req.header.srcPort,
		typ: typeStream, op: op, flags: flags, bufAlloc: bufAlloc, fwdCnt: fwdCnt,
	}, payload))
}

// dial has the host connect to port and the guest accept with the given
// receive buffer.
func (g *guest) dial(port, bufAlloc uint32) (*Conn, packet) {
	g.t.Helper()
	type result struct {
		conn *Conn
		err  error
	}
	done := make(chan result, 1)
	go func() {
		c, err := g.host.Dial(context.Background(), port)
		done <- result{c, err}
	}()
	req := g.expect(opRequest)
	if req.header.dstPort != port || req.header.srcCID != HostCID || req.header.dstCID != testGuestCID {
		g.t.Fatalf("request header %+v", req.header)
	}
	g.send(req, opResponse, 0, bufAlloc, 0, nil)
	r := <-done
	if r.err != nil {
		g.t.Fatalf("dial: %v", r.err)
	}
	return r.conn, req
}

func TestDialIsRefusedByAReset(t *testing.T) {
	g := newGuest(t)
	done := make(chan error, 1)
	go func() {
		_, err := g.host.Dial(context.Background(), 7)
		done <- err
	}()
	req := g.expect(opRequest)
	g.send(req, opReset, 0, 0, 0, nil)
	if err := <-done; !errors.Is(err, ErrRefused) {
		t.Fatalf("dial = %v, want ErrRefused", err)
	}
}

func TestDialWaitsForTheDriverAndHonorsItsContext(t *testing.T) {
	host := NewHost(func([]byte) {})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := host.Dial(ctx, 7); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("dial before the driver is up = %v, want a deadline error", err)
	}
}

// A host closed before the driver came up refuses a Dial that waits for
// the driver, and one made after.
func TestCloseBeforeTheDriverRefusesDial(t *testing.T) {
	h := NewHost(func([]byte) {})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	waiting := make(chan error, 1)
	go func() {
		_, err := h.Dial(ctx, 7)
		waiting <- err
	}()
	h.Close()
	h.Close()
	if err := <-waiting; !errors.Is(err, ErrClosed) {
		t.Errorf("a Dial waiting when the host closed: %v, want ErrClosed", err)
	}
	if _, err := h.Dial(ctx, 7); !errors.Is(err, ErrClosed) {
		t.Errorf("a Dial after the close: %v, want ErrClosed", err)
	}
	// The driver that comes up after the close changes nothing.
	h.GuestReady(3, 4096)
	if _, err := h.Dial(ctx, 7); !errors.Is(err, ErrClosed) {
		t.Errorf("a Dial after the close and the driver: %v, want ErrClosed", err)
	}
}

func TestDataFlowsBothWaysWithinCredit(t *testing.T) {
	g := newGuest(t)
	// The guest takes 10 bytes at a time.
	conn, req := g.dial(7, 10)

	written := make(chan error, 1)
	go func() {
		_, err := conn.Write([]byte("0123456789abcdefghij"))
		written <- err
	}()
	first := g.expect(opReadWrite)
	if string(first.payload) != "0123456789" {
		t.Fatalf("first packet %q, want the 10 bytes of credit", first.payload)
	}
	// Without credit the host asks for the guest's counters and waits.
	g.expect(opCreditRequest)
	select {
	case err := <-written:
		t.Fatalf("write finished without credit: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	g.send(req, opCreditUpdate, 0, 10, 10, nil)
	second := g.expect(opReadWrite)
	if string(second.payload) != "abcdefghij" {
		t.Fatalf("second packet %q", second.payload)
	}
	if err := <-written; err != nil {
		t.Fatalf("write: %v", err)
	}

	g.send(req, opReadWrite, 0, 10, 20, []byte("hello "))
	g.send(req, opReadWrite, 0, 10, 20, []byte("host"))
	g.send(req, opShutdown, shutdownSend, 10, 20, nil)
	got, err := io.ReadAll(conn)
	if err != nil || string(got) != "hello host" {
		t.Fatalf("read %q, %v; want %q then end of file", got, err, "hello host")
	}
}

func TestPacketsStayWithinTheDriversMaximum(t *testing.T) {
	g := newGuest(t)
	conn, _ := g.dial(7, 1<<20)
	data := bytes.Repeat([]byte{'x'}, 3000)
	wrote := make(chan error, 1)
	go func() {
		_, err := conn.Write(data)
		wrote <- err
	}()
	var got []byte
	for len(got) < len(data) {
		p := g.expect(opReadWrite)
		if len(p.payload) > 1024 {
			t.Fatalf("a packet carries %d bytes, the driver takes 1024", len(p.payload))
		}
		got = append(got, p.payload...)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("the packets do not add up to what was written")
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
}

func TestReaderGrantsCreditAsItReads(t *testing.T) {
	g := newGuest(t)
	conn, req := g.dial(7, 1<<20)
	chunk := bytes.Repeat([]byte{'y'}, receiveWindow/4)
	g.send(req, opReadWrite, 0, 1<<20, 0, chunk)
	if _, err := io.ReadFull(conn, make([]byte, len(chunk))); err != nil {
		t.Fatal(err)
	}
	update := g.expect(opCreditUpdate)
	if update.header.fwdCnt != uint32(len(chunk)) || update.header.bufAlloc != receiveWindow {
		t.Fatalf("credit update %+v, want fwd_cnt %d of a %d window", update.header, len(chunk), receiveWindow)
	}
}

func TestDataBeyondTheWindowResetsTheConnection(t *testing.T) {
	g := newGuest(t)
	conn, req := g.dial(7, 1<<20)
	g.send(req, opReadWrite, 0, 1<<20, 0, make([]byte, receiveWindow))
	g.send(req, opReadWrite, 0, 1<<20, 0, []byte{1})
	g.expect(opReset)
	if _, err := conn.Write([]byte("x")); !errors.Is(err, ErrReset) {
		t.Fatalf("write after the reset = %v, want ErrReset", err)
	}
}

func TestGuestResetEndsReadsAndWrites(t *testing.T) {
	g := newGuest(t)
	conn, req := g.dial(7, 100)
	g.send(req, opReset, 0, 0, 0, nil)
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, ErrReset) {
		t.Errorf("read = %v, want ErrReset", err)
	}
	if _, err := conn.Write([]byte("x")); !errors.Is(err, ErrReset) {
		t.Errorf("write = %v, want ErrReset", err)
	}
}

func TestGuestCloseKeepsItsDataReadable(t *testing.T) {
	g := newGuest(t)
	conn, req := g.dial(7, 100)
	g.send(req, opReadWrite, 0, 100, 0, []byte("last words"))
	g.send(req, opShutdown, shutdownReceive|shutdownSend, 100, 0, nil)
	// The host completes the guest's close with a reset.
	g.expect(opReset)
	got, err := io.ReadAll(conn)
	if err != nil || string(got) != "last words" {
		t.Fatalf("read %q, %v", got, err)
	}
	if _, err := conn.Write([]byte("x")); !errors.Is(err, ErrPeerClosedReceive) {
		t.Errorf("write to a closed peer = %v, want ErrPeerClosedReceive", err)
	}
}

func TestCloseShutsDownAndUnblocksAReader(t *testing.T) {
	g := newGuest(t)
	conn, req := g.dial(7, 100)
	read := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 1))
		read <- err
	}()
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if p := g.expect(opShutdown); p.header.flags != shutdownSend {
		t.Fatalf("CloseWrite sent flags %d", p.header.flags)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if p := g.expect(opShutdown); p.header.flags != shutdownReceive|shutdownSend {
		t.Fatalf("Close sent flags %d", p.header.flags)
	}
	if err := <-read; !errors.Is(err, ErrClosed) {
		t.Errorf("blocked read after Close = %v, want ErrClosed", err)
	}
	g.send(req, opReset, 0, 0, 0, nil)
	if err := conn.Close(); !errors.Is(err, ErrClosed) {
		t.Errorf("second Close = %v, want ErrClosed", err)
	}
}

func TestPacketForAnUnknownConnectionIsReset(t *testing.T) {
	g := newGuest(t)
	g.host.HandlePacket(encodePacket(header{
		srcCID: testGuestCID, dstCID: HostCID, srcPort: 1234, dstPort: 564,
		typ: typeStream, op: opRequest,
	}, nil))
	rst := g.expect(opReset)
	if rst.header.srcPort != 564 || rst.header.dstPort != 1234 {
		t.Fatalf("reset header %+v", rst.header)
	}
	// A reset is never answered.
	g.host.HandlePacket(encodePacket(header{
		srcCID: testGuestCID, dstCID: HostCID, srcPort: 1234, dstPort: 564,
		typ: typeStream, op: opReset,
	}, nil))
	g.host.HandlePacket([]byte{1, 2, 3}) // shorter than a header: dropped
	g.mu.Lock()
	n := len(g.packets)
	g.mu.Unlock()
	if n != 0 {
		t.Fatalf("the host answered a reset or a malformed packet with %d packets", n)
	}
}

func TestHostCloseEndsConnectionsAndDials(t *testing.T) {
	g := newGuest(t)
	conn, _ := g.dial(7, 100)
	g.host.Close()
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, ErrClosed) {
		t.Errorf("read after the host closed = %v, want ErrClosed", err)
	}
	if _, err := g.host.Dial(context.Background(), 7); !errors.Is(err, ErrClosed) {
		t.Errorf("dial after the host closed = %v, want ErrClosed", err)
	}
}

func TestListenAcceptsTheGuestsConnection(t *testing.T) {
	g := newGuest(t)
	accepted := make(chan *Conn, 1)
	stop, err := g.host.Listen(564, func(c *Conn) { accepted <- c })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.host.Listen(564, func(*Conn) {}); !errors.Is(err, ErrPortInUse) {
		t.Fatalf("second Listen = %v, want ErrPortInUse", err)
	}
	g.host.HandlePacket(encodePacket(header{
		srcCID: testGuestCID, dstCID: HostCID, srcPort: 1234, dstPort: 564,
		typ: typeStream, op: opRequest, bufAlloc: 100,
	}, nil))
	resp := g.expect(opResponse)
	if resp.header.srcPort != 564 || resp.header.dstPort != 1234 || resp.header.dstCID != testGuestCID {
		t.Fatalf("response header %+v", resp.header)
	}
	conn := <-accepted
	// The request and its answer stand for the host's Dial: req names
	// the connection from the host's side.
	req := packet{header: header{srcPort: 564, dstPort: 1234}}
	g.send(req, opReadWrite, 0, 100, 0, []byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("read %q, %v", buf, err)
	}
	if _, err := conn.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	if p := g.expect(opReadWrite); string(p.payload) != "pong" {
		t.Fatalf("payload %q", p.payload)
	}
	conn.Reset()
	g.expect(opReset)

	stop()
	g.host.HandlePacket(encodePacket(header{
		srcCID: testGuestCID, dstCID: HostCID, srcPort: 1235, dstPort: 564,
		typ: typeStream, op: opRequest,
	}, nil))
	g.expect(opReset)
}

func TestConnRxRingWrapAround(t *testing.T) {
	g := newGuest(t)
	conn, req := g.dial(7, 100)
	defer conn.Reset()

	sendParts := func(payload []byte) {
		head := encodePacket(header{
			srcCID: testGuestCID, dstCID: HostCID,
			srcPort: req.header.dstPort, dstPort: req.header.srcPort,
			typ: typeStream, op: opReadWrite, bufAlloc: 100,
			length: uint32(len(payload)),
		}, nil)
		// Pass disjoint header and payload slices to exercise HandlePacketParts.
		binary.LittleEndian.PutUint32(head[24:], uint32(len(payload)))
		g.host.HandlePacketParts(head[:HeaderSize], payload)
	}

	makePattern := func(n int, seed byte) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(i*17+int(seed)) ^ 0x5a
		}
		return b
	}

	// 1. Fill past half of rxRingMin (4096), then read 2000 bytes so rxHead advances.
	part1 := makePattern(3000, 1)
	sendParts(part1)
	got1 := make([]byte, 2000)
	if _, err := io.ReadFull(conn, got1); err != nil {
		t.Fatalf("read part1 prefix: %v", err)
	}
	if !bytes.Equal(got1, part1[:2000]) {
		t.Fatal("part1 prefix mismatch")
	}

	// 2. Push 2500 bytes: wraps around index 0 without growing past rxRingMin.
	part2 := makePattern(2500, 2)
	sendParts(part2)
	conn.mu.Lock()
	if len(conn.rx) != rxRingMin {
		t.Fatalf("cap after wrapped push = %d, want %d", len(conn.rx), rxRingMin)
	}
	if conn.rxHead != 2000 || conn.rxLen != 3500 {
		t.Fatalf("after wrapped push: head=%d len=%d, want 2000, 3500", conn.rxHead, conn.rxLen)
	}
	conn.mu.Unlock()

	// 3. Push 3000 more bytes: forces growth while wrapped.
	part3 := makePattern(3000, 3)
	sendParts(part3)
	conn.mu.Lock()
	if len(conn.rx) != rxRingMin*2 {
		t.Fatalf("cap after growth = %d, want %d", len(conn.rx), rxRingMin*2)
	}
	conn.mu.Unlock()

	// 4. Drain everything and verify logical order and release.
	var want []byte
	want = append(want, part1[2000:]...)
	want = append(want, part2...)
	want = append(want, part3...)
	got := make([]byte, len(want))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read remaining: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("wrapped ring bytes did not match expected data")
	}
	conn.mu.Lock()
	if conn.rx != nil || conn.rxBP != nil || conn.rxLen != 0 || conn.rxHead != 0 {
		t.Fatalf("after drain: rx=%v bp=%v len=%d head=%d, want nil/nil/0/0",
			conn.rx != nil, conn.rxBP != nil, conn.rxLen, conn.rxHead)
	}
	conn.mu.Unlock()
}

func TestConnRxReleasedWhenDrained(t *testing.T) {
	g := newGuest(t)
	conn, req := g.dial(7, 100)
	defer conn.Reset()

	// Grow Conn.rx all the way to receiveWindow (256 KiB).
	chunk := bytes.Repeat([]byte("a"), 32<<10)
	for sent := 0; sent < receiveWindow; sent += len(chunk) {
		g.send(req, opReadWrite, 0, 100, 0, chunk)
	}
	conn.mu.Lock()
	if len(conn.rx) != receiveWindow || conn.rxLen != receiveWindow {
		t.Fatalf("after burst: cap=%d len=%d, want %d, %d", len(conn.rx), conn.rxLen, receiveWindow, receiveWindow)
	}
	conn.mu.Unlock()

	// Drain while keeping the connection open and idle.
	buf := make([]byte, 32<<10)
	for read := 0; read < receiveWindow; {
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("read after burst: %v", err)
		}
		read += n
	}
	conn.mu.Lock()
	if conn.rx != nil || conn.rxBP != nil || conn.rxLen != 0 || conn.rxHead != 0 {
		t.Fatalf("idle conn retained rx buffer: rx=%v bp=%v len=%d head=%d",
			conn.rx != nil, conn.rxBP != nil, conn.rxLen, conn.rxHead)
	}
	conn.mu.Unlock()

	// Subsequent traffic on the same idle connection still works and releases again.
	g.send(req, opReadWrite, 0, 100, 0, []byte("keepalive"))
	got := make([]byte, len("keepalive"))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read keepalive: %v", err)
	}
	if string(got) != "keepalive" {
		t.Fatalf("got %q, want %q", got, "keepalive")
	}
	conn.mu.Lock()
	if conn.rx != nil || conn.rxBP != nil {
		t.Fatalf("conn retained rx buffer after second drain: rx=%v bp=%v", conn.rx != nil, conn.rxBP != nil)
	}
	conn.mu.Unlock()
}

// A host in lockstep is busy from the guest's packet that wakes a member
// of a connection until the member waits for the guest again or leaves,
// and waits for the guest while a connection it dialed is open.
func TestLockstep(t *testing.T) {
	g := newGuest(t)
	g.host.Lockstep(func() {})
	settled := func() bool {
		s, _ := g.host.Settled()
		return s
	}
	waiting := func() bool {
		_, w := g.host.Settled()
		return w
	}
	eventually := func(what string, f func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !f(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: not within 10s", what)
			}
		}
	}

	conns := make(chan *Conn)
	go func() {
		c, err := g.host.Dial(context.Background(), 5)
		if err != nil {
			t.Error(err)
		}
		conns <- c
	}()
	req := g.expect(opRequest)
	eventually("settled while Dial waits for the answer", settled)
	if !waiting() {
		t.Error("not waiting for the guest during a Dial")
	}
	g.send(req, opResponse, 0, 1<<16, 0, nil)
	if settled() {
		t.Error("settled right after the guest's answer to a Dial")
	}
	c := <-conns
	if settled() {
		t.Error("settled while the Dial's caller, a member, neither waits nor has left")
	}

	read := make(chan string)
	go func() {
		b := make([]byte, 5)
		if _, err := io.ReadFull(c, b); err != nil {
			t.Errorf("ReadFull: %v", err)
		}
		read <- string(b)
	}()
	eventually("settled while Read waits for the guest", settled)
	g.send(req, opReadWrite, 0, 1<<16, 0, []byte("hello"))
	if settled() {
		t.Error("settled right after the guest's data woke a Read")
	}
	if got := <-read; got != "hello" {
		t.Fatalf("read %q", got)
	}
	c.Leave()
	if !settled() {
		t.Error("busy after the only member left")
	}
	if !waiting() {
		t.Error("not waiting for the guest with a dialed connection open")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if waiting() {
		t.Error("waiting for the guest after the dialed connection closed")
	}
}

func TestOrder(t *testing.T) {
	pkt := func(hostPort, guestPort uint32, op uint16) []byte {
		return encodePacket(header{srcPort: hostPort, dstPort: guestPort, op: op}, nil)
	}
	pkts := [][]byte{pkt(9, 1, opReadWrite), pkt(7, 1, opShutdown), pkt(7, 1, opCreditUpdate), pkt(9, 1, opShutdown), pkt(7, 1, opReadWrite), pkt(8, 2, opRequest), pkt(7, 1, opCreditRequest)}
	newGuest(t).host.Order(pkts)
	var got []header
	for _, p := range pkts {
		got = append(got, decodeHeader(p))
	}
	want := []struct {
		port uint32
		op   uint16
	}{{7, opReadWrite}, {7, opCreditRequest}, {7, opCreditUpdate}, {7, opShutdown}, {8, opRequest}, {9, opReadWrite}, {9, opShutdown}}
	for i, w := range want {
		if got[i].srcPort != w.port || got[i].op != w.op {
			t.Errorf("packet %d is port %d op %d, want port %d op %d", i, got[i].srcPort, got[i].op, w.port, w.op)
		}
	}
}
