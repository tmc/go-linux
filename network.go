package linux

import (
	"context"
	"errors"
	"fmt"
	"io"
	stdnet "net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goccy/go-linux/internal/netstack"
)

// Network is a network of machines, as a docker network is one of
// containers: the machines whose NetworkConfig names it reach each
// other by their names, on every TCP port. Its zero value is a network
// without machines.
//
//	var backend linux.Network
//	db, err := linux.New(linux.Config{Image: postgres,
//		Network: linux.NetworkConfig{Join: &backend, Name: "db"}})
//	app, err := linux.New(linux.Config{Image: application,
//		Network: linux.NetworkConfig{Join: &backend, Name: "app"}})
//	// A program of app connects to db:5432.
//
// To a program a machine of the network is a name that resolves to an
// address, and a connection to that address arrives in the other
// machine at the same port of its loopback interface: a server that
// listens on all of its machine's addresses, or on 127.0.0.1, gets it.
// The network carries nothing else, and its machines reach nothing
// through it but each other; what they reach outside is still what
// their Allow and Deny rules say. A machine leaves the network when it
// is closed.
//
// Servers of this process can be on the network too, as docker
// compose's services are on theirs: Listen gives one a name the
// machines resolve and connect to, and Dial connects this process to a
// machine, or to such a server, by name.
type Network struct {
	mu sync.Mutex
	// members are the machines and the servers of this process by
	// name, each with the address its name resolves to; assigned counts
	// the addresses given out.
	members  map[string]member
	assigned uint32
	// conns are the live connections carried across the network,
	// tracked so Disconnect and Sever can close them.
	conns map[*trackedConn]struct{}
	// intercept, if non-nil, wraps or refuses every connection made
	// between members of the network.
	intercept func(ctx context.Context, d NetworkDial, dial func(context.Context) (stdnet.Conn, error)) (stdnet.Conn, error)
}

// NetworkDial describes an outbound connection on a Network passed to
// the hook installed by [Network.SetIntercept].
type NetworkDial struct {
	// From and To are the canonical member names. From is "" for host
	// [Network.Dial].
	From, To string
	// Network is "tcp" or "udp".
	Network string
	// Addr is "to:port".
	Addr string
}

// SetIntercept sets (or clears, when fn is nil) a hook that wraps or
// refuses every connection made between members of the network
// (machine-to-machine, machine-to-service, and host [Network.Dial] with
// d.From == ""). It is safe to call concurrently with active dials.
func (n *Network) SetIntercept(fn func(ctx context.Context, d NetworkDial, dial func(context.Context) (stdnet.Conn, error)) (stdnet.Conn, error)) {
	n.mu.Lock()
	n.intercept = fn
	n.mu.Unlock()
}

// member is a machine, or the listeners of servers of this process by
// port.
type member struct {
	vm   *Machine
	addr netip.Addr
	// disconnected is a machine Disconnect took off the network: its
	// name, aliases and address lead nowhere until Connect. It is the
	// caller's to say (a docker container's stop), not the machine's.
	disconnected bool
	services     map[uint16]*serviceListener
}

// backlog is how many connections a server of this process may have
// waiting for Accept; a connection past it waits for a place.
const backlog = 64

// The addresses of a network's machines are taken from 198.18.0.0/15,
// which is set aside for tests of network devices and belongs to no
// host of the Internet (RFC 2544).
var memberAddresses = netip.MustParsePrefix("198.18.0.0/15")

// memberName is the form of a machine's name in which names are
// compared: lower case, without the dot that ends a full name.
func memberName(name string) string { return strings.ToLower(strings.TrimSuffix(name, ".")) }

// validAlias reports why name cannot be a machine's alias on a network:
// it has letters, digits, '-', '_' and '.', as docker's network aliases
// do, and is at most a host name's length.
func validAlias(name string) error {
	if name == "" || len(name) > 253 || name[0] == '.' || name[len(name)-1] == '.' {
		return fmt.Errorf("linux: %q cannot be a machine's alias on a network", name)
	}
	for _, c := range []byte(name) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return fmt.Errorf("linux: %q cannot be a machine's alias on a network", name)
		}
	}
	return nil
}

// validMemberName reports why name cannot be a machine's name on a
// network: it has what an alias has (docker's container names do:
// compose's have "_" in a project's name), and is no longer than the
// host name it also is (Linux's are 64 bytes at most), which begins
// with a letter or a digit (as docker's container names do), not with
// what a program would take for an option.
func validMemberName(name string) error {
	if len(name) > 63 || validAlias(name) != nil || !(name[0] >= 'a' && name[0] <= 'z' || name[0] >= 'A' && name[0] <= 'Z' || name[0] >= '0' && name[0] <= '9') {
		return fmt.Errorf("linux: %q cannot be a machine's name on a network", name)
	}
	return nil
}

// join puts a machine on the network under a name.
func (n *Network) join(name string, disconnected bool, vm *Machine) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	name = memberName(name)
	if _, taken := n.members[name]; taken {
		return fmt.Errorf("linux: the network has a member named %q already", name)
	}
	addr, err := n.assign()
	if err != nil {
		return err
	}
	n.members[name] = member{vm: vm, addr: addr, disconnected: disconnected}
	return nil
}

// Disconnect takes a machine of the network off it for a while, as
// docker does a container that stops: its name and aliases resolve no
// more, nothing on the network reaches its address, and active
// connections to or from it on the network are closed, until Connect
// puts it back. It keeps its name and address meanwhile, and its own
// programs still reach the network.
func (n *Network) Disconnect(vm *Machine) error { return n.setConnected(vm, false) }

// Connect puts a machine Disconnect took off the network back. A
// machine whose NetworkConfig joins the network is on it from its
// start.
func (n *Network) Connect(vm *Machine) error { return n.setConnected(vm, true) }

// Sever closes every live connection on the network to or from vm,
// leaving vm connected for new dials, and returns how many connections
// were closed.
func (n *Network) Sever(vm *Machine) int {
	n.mu.Lock()
	var name string
	for k, m := range n.members {
		if vm != nil && m.vm == vm {
			name = k
			break
		}
	}
	n.mu.Unlock()
	if name == "" {
		return 0
	}
	return n.severName(name)
}

func (n *Network) setConnected(vm *Machine, connected bool) error {
	n.mu.Lock()
	var found string
	for name, m := range n.members {
		if vm != nil && m.vm == vm {
			m.disconnected = !connected
			n.members[name] = m
			found = name
			break
		}
	}
	n.mu.Unlock()
	if found == "" {
		return errors.New("linux: the machine is not on the network")
	}
	if !connected {
		n.severName(found)
	}
	return nil
}

func (n *Network) severName(name string) int {
	n.mu.Lock()
	var victims []*trackedConn
	for c := range n.conns {
		if c.from == name || c.to == name {
			delete(n.conns, c)
			victims = append(victims, c)
		}
	}
	n.mu.Unlock()
	for _, c := range victims {
		c.Close() //nolint:errcheck // best-effort severance
	}
	return len(victims)
}

// connectedLocked reports whether name is an attached, connected member
// of the network. n.mu is held.
func (n *Network) connectedLocked(name string) bool {
	m, ok := n.members[name]
	return ok && !m.disconnected
}

func (n *Network) track(from, to string, c stdnet.Conn) (stdnet.Conn, error) {
	tc := &trackedConn{Conn: c, network: n, from: from, to: to}
	n.mu.Lock()
	var gone string
	switch {
	case !n.connectedLocked(to):
		gone = to
	case from != "" && !n.connectedLocked(from):
		gone = from
	}
	if gone != "" {
		n.mu.Unlock()
		return nil, errors.Join(fmt.Errorf("linux: member %q is not connected to the network", gone), c.Close())
	}
	if n.conns == nil {
		n.conns = map[*trackedConn]struct{}{}
	}
	n.conns[tc] = struct{}{}
	n.mu.Unlock()
	return tc, nil
}

func (n *Network) untrack(c *trackedConn) {
	n.mu.Lock()
	delete(n.conns, c)
	n.mu.Unlock()
}

func (n *Network) dialMember(ctx context.Context, from, to, network, addr string, dial func(context.Context) (stdnet.Conn, error)) (stdnet.Conn, error) {
	n.mu.Lock()
	fn := n.intercept
	n.mu.Unlock()
	var (
		c   stdnet.Conn
		err error
	)
	if fn != nil {
		c, err = fn(ctx, NetworkDial{From: from, To: to, Network: network, Addr: addr}, dial)
	} else {
		c, err = dial(ctx)
	}
	if err != nil {
		return nil, err
	}
	return n.track(from, to, c)
}

type trackedConn struct {
	stdnet.Conn
	network *Network
	from    string
	to      string
	once    sync.Once
}

func (c *trackedConn) Close() error {
	var err error
	c.once.Do(func() {
		c.network.untrack(c)
		err = c.Conn.Close()
	})
	return err
}

func (c *trackedConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}

// assign gives out the next address of the range, the range's own left
// out. n.mu is held.
func (n *Network) assign() (netip.Addr, error) {
	if n.members == nil {
		n.members = map[string]member{}
	}
	n.assigned++
	first := memberAddresses.Addr().As4()
	number := uint32(first[0])<<24 | uint32(first[1])<<16 | uint32(first[2])<<8 | uint32(first[3])
	number += n.assigned
	addr := netip.AddrFrom4([4]byte{byte(number >> 24), byte(number >> 16), byte(number >> 8), byte(number)})
	if !memberAddresses.Contains(addr) {
		return netip.Addr{}, errors.New("linux: the network has given out all of its addresses")
	}
	return addr, nil
}

// Listen puts a server of this process on the network: the machines
// resolve the name of address ("name:port") as they do a machine's
// name, and their TCP connections to that port arrive at the returned
// listener, with the connecting machine's address as RemoteAddr. Only
// "tcp" is carried. Several ports may share a name, which a machine
// cannot have at the same time; the name leaves the network with the
// Close of its last listener.
func (n *Network) Listen(network, address string) (stdnet.Listener, error) {
	if network != "tcp" {
		return nil, fmt.Errorf("linux: a network carries tcp to the servers of the process, not %q", network)
	}
	host, port, err := memberAddress(address)
	if err != nil {
		return nil, err
	}
	// A server's name is a member's, as a machine's is: not an alias's.
	if err := validMemberName(host); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	name := memberName(host)
	m, ok := n.members[name]
	switch {
	case ok && m.vm != nil:
		return nil, fmt.Errorf("linux: %q is the name of a machine of the network", name)
	case !ok:
		addr, err := n.assign()
		if err != nil {
			return nil, err
		}
		m = member{addr: addr, services: map[uint16]*serviceListener{}}
		n.members[name] = m
	}
	if _, taken := m.services[port]; taken {
		return nil, fmt.Errorf("linux: the network has a server at %s:%d already", name, port)
	}
	l := &serviceListener{
		network: n, name: name, port: port,
		addr:  &stdnet.TCPAddr{IP: m.addr.AsSlice(), Port: int(port)},
		conns: make(chan stdnet.Conn, backlog), done: make(chan struct{}),
	}
	m.services[port] = l
	return l, nil
}

// Dial connects this process to a member of the network by name
// (address is "name:port"): to a machine, at that port of its loopback
// interface, as its fellow machines connect to it, over "tcp" or
// "udp"; or to a server of this process over "tcp".
func (n *Network) Dial(ctx context.Context, network, address string) (stdnet.Conn, error) {
	host, port, err := memberAddress(address)
	if err != nil {
		return nil, err
	}
	m, toName, ok := n.memberNamed(host)
	var dial func(context.Context) (stdnet.Conn, error)
	switch {
	case !ok:
		return nil, fmt.Errorf("linux: the network has no member named %q", host)
	case m.vm != nil:
		target := stdnet.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
		dial = func(ctx context.Context) (stdnet.Conn, error) {
			return m.vm.Dial(ctx, network, target)
		}
	case network != "tcp":
		return nil, fmt.Errorf("linux: a network carries tcp to the servers of the process, not %q", network)
	default:
		dial = func(ctx context.Context) (stdnet.Conn, error) {
			return n.connectService(ctx, m, port, &stdnet.TCPAddr{})
		}
	}
	return n.dialMember(ctx, "", toName, network, stdnet.JoinHostPort(toName, strconv.Itoa(int(port))), dial)
}

// connectService connects to the server of member m at port, as from
// remote.
func (n *Network) connectService(ctx context.Context, m member, port uint16, remote stdnet.Addr) (stdnet.Conn, error) {
	n.mu.Lock()
	l := m.services[port]
	n.mu.Unlock()
	if l == nil {
		return nil, fmt.Errorf("linux: no server of the network listens at %v port %d", m.addr, port)
	}
	client, server := connPair(remote, l.addr)
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
	case <-ctx.Done():
	}
	closed := errors.Join(client.Close(), server.Close())
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, closed)
	}
	return nil, errors.Join(fmt.Errorf("linux: the server at %s:%d is closed", l.name, port), closed)
}

// memberAddress is the name and port of "name:port".
func memberAddress(address string) (string, uint16, error) {
	host, portText, err := stdnet.SplitHostPort(address)
	if err != nil {
		return "", 0, fmt.Errorf("linux: %q is not name:port: %w", address, err)
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return "", 0, fmt.Errorf("linux: %q has no port", address)
	}
	// A name to look up: a machine's, a server's, or an alias.
	if err := validAlias(host); err != nil {
		return "", 0, err
	}
	return host, uint16(port), nil
}

// serviceListener is a server of this process on a network, at a name
// and a port.
type serviceListener struct {
	network *Network
	name    string
	port    uint16
	addr    stdnet.Addr
	conns   chan stdnet.Conn
	done    chan struct{}
	once    sync.Once
}

func (l *serviceListener) Accept() (stdnet.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, stdnet.ErrClosed
	}
}

// Close takes the server off the network; connections waiting for
// Accept are refused.
func (l *serviceListener) Close() error {
	var err error
	l.once.Do(func() {
		n := l.network
		n.mu.Lock()
		if m, ok := n.members[l.name]; ok && m.services[l.port] == l {
			delete(m.services, l.port)
			if len(m.services) == 0 {
				delete(n.members, l.name)
			}
		}
		n.mu.Unlock()
		close(l.done)
		for {
			select {
			case c := <-l.conns:
				err = errors.Join(err, c.Close())
			default:
				return
			}
		}
	})
	return err
}

func (l *serviceListener) Addr() stdnet.Addr { return l.addr }

// connPair is the two ends of a connection inside this process: each
// direction is a pipe of its own, so that an end can finish sending
// (CloseWrite) and still read, as TCP's can, and has deadlines.
func connPair(clientAddr, serverAddr stdnet.Addr) (client, server *pipeConn) {
	toServerW, toServerR := stdnet.Pipe()
	toClientW, toClientR := stdnet.Pipe()
	client = &pipeConn{r: toClientR, w: toServerW, local: clientAddr, remote: serverAddr}
	server = &pipeConn{r: toServerR, w: toClientW, local: serverAddr, remote: clientAddr}
	return client, server
}

// pipeConn is one end of connPair.
type pipeConn struct {
	r, w          stdnet.Conn
	local, remote stdnet.Addr
	// closed is set by Close: a half that ended by a CloseWrite, the
	// other end's or this one's, is a closed pipe all the same, which
	// takes a deadline, as a TCP connection's half does.
	closed atomic.Bool
}

func (c *pipeConn) Read(b []byte) (int, error)  { return c.r.Read(b) }
func (c *pipeConn) Write(b []byte) (int, error) { return c.w.Write(b) }

// CloseWrite finishes sending: the other end reads to the end of what
// was sent, then io.EOF.
func (c *pipeConn) CloseWrite() error { return c.w.Close() }

func (c *pipeConn) Close() error {
	c.closed.Store(true)
	return errors.Join(c.w.Close(), c.r.Close())
}

func (c *pipeConn) LocalAddr() stdnet.Addr  { return c.local }
func (c *pipeConn) RemoteAddr() stdnet.Addr { return c.remote }

// deadline sets the deadline of a half. A half whose direction has
// ended (a closed pipe) has nothing left to wait for, and takes it
// without failing, as a TCP connection's half does; a connection that
// was closed fails.
func (c *pipeConn) deadline(set func(time.Time) error, t time.Time) error {
	if c.closed.Load() {
		return stdnet.ErrClosed
	}
	if err := set(t); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return err
	}
	return nil
}

func (c *pipeConn) SetDeadline(t time.Time) error {
	return errors.Join(c.deadline(c.r.SetDeadline, t), c.deadline(c.w.SetDeadline, t))
}
func (c *pipeConn) SetReadDeadline(t time.Time) error  { return c.deadline(c.r.SetReadDeadline, t) }
func (c *pipeConn) SetWriteDeadline(t time.Time) error { return c.deadline(c.w.SetWriteDeadline, t) }

// leave takes a machine off the network.
func (n *Network) leave(vm *Machine) {
	n.mu.Lock()
	var left []string
	for name, m := range n.members {
		if m.vm == vm {
			delete(n.members, name)
			left = append(left, name)
		}
	}
	n.mu.Unlock()
	for _, name := range left {
		n.severName(name)
	}
}

// named is the addresses a name resolves to: of the member of that
// name, or else of each machine of that alias.
func (n *Network) named(name string) ([]netip.Addr, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	name = memberName(name)
	if m, ok := n.members[name]; ok && !m.disconnected {
		return []netip.Addr{m.addr}, true
	}
	held := n.holders(name)
	addrs := make([]netip.Addr, len(held))
	for i, m := range held {
		addrs[i] = m.addr
	}
	return addrs, len(addrs) > 0
}

// holders are the connected machines that have an alias, in the order
// they joined (that of their addresses, which are given out in turn).
// n.mu is held.
func (n *Network) holders(alias string) []member {
	var held []member
	for _, m := range n.members {
		if m.vm == nil || m.disconnected {
			continue
		}
		if slices.ContainsFunc(m.vm.config.Network.Aliases, func(a string) bool { return memberName(a) == alias }) {
			held = append(held, m)
		}
	}
	slices.SortFunc(held, func(a, b member) int { return a.addr.Compare(b.addr) })
	return held
}

// own is the address of the machine of a name, connected or not: a
// machine's own, which an alias does not stand for.
func (n *Network) own(name string) (netip.Addr, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	m, ok := n.members[memberName(name)]
	return m.addr, ok
}

// memberNamed is the member of a name: of that name, or else the first
// machine of that alias, along with its canonical member name.
func (n *Network) memberNamed(name string) (member, string, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	name = memberName(name)
	if m, ok := n.members[name]; ok && !m.disconnected {
		return m, name, true
	}
	if held := n.holders(name); len(held) > 0 {
		for k, m := range n.members {
			if m.addr == held[0].addr {
				return held[0], k, true
			}
		}
	}
	return member{}, "", false
}

// at is the member of an address and its canonical member name.
func (n *Network) at(addr netip.Addr) (member, string, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for name, m := range n.members {
		if m.addr == addr && !m.disconnected {
			return m, name, true
		}
	}
	return member{}, "", false
}

// networkBackend is what carries the traffic of a machine on a
// Network: to the network's members itself, and everything else as
// the machine's rules have it. name is the machine's own.
type networkBackend struct {
	netstack.Backend
	network *Network
	name    string
}

func (b *networkBackend) Lookup(ctx context.Context, name string) ([]netip.Addr, error) {
	if addrs, ok := b.network.named(name); ok {
		return addrs, nil
	}
	return b.Backend.Lookup(ctx, name)
}

func (b *networkBackend) DialTCP(ctx context.Context, addr netip.AddrPort) (netstack.Conn, error) {
	if memberAddresses.Contains(addr.Addr()) {
		// An address of the network is a member of it or nothing: it is
		// never looked for outside.
		m, toName, ok := b.network.at(addr.Addr())
		if !ok {
			return nil, netstack.ErrDenied
		}
		var dial func(context.Context) (stdnet.Conn, error)
		if m.vm != nil {
			target := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), addr.Port()).String()
			dial = func(ctx context.Context) (stdnet.Conn, error) {
				return m.vm.Dial(ctx, "tcp", target)
			}
		} else {
			var from stdnet.Addr = &stdnet.TCPAddr{}
			if self, ok := b.network.own(b.name); ok {
				from = &stdnet.TCPAddr{IP: self.AsSlice()}
			}
			dial = func(ctx context.Context) (stdnet.Conn, error) {
				return b.network.connectService(ctx, m, addr.Port(), from)
			}
		}
		targetAddr := stdnet.JoinHostPort(toName, strconv.Itoa(int(addr.Port())))
		return b.network.dialMember(ctx, memberName(b.name), toName, "tcp", targetAddr, dial)
	}
	return b.Backend.DialTCP(ctx, addr)
}

func (b *networkBackend) DialUDP(ctx context.Context, addr netip.AddrPort) (netstack.Conn, error) {
	if memberAddresses.Contains(addr.Addr()) {
		return nil, netstack.ErrDenied
	}
	return b.Backend.DialUDP(ctx, addr)
}
