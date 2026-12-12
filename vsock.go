package linux

import (
	"errors"
	"fmt"
	stdnet "net"

	"github.com/goccy/go-linux/internal/hostprog/wire"
	"github.com/goccy/go-linux/internal/p9"
	"github.com/goccy/go-linux/internal/session"
	"github.com/goccy/go-linux/internal/vsock"
)

func validateVsockPort(port uint32) error {
	switch port {
	case 0:
		return errors.New("linux: vsock port 0 is invalid")
	case p9.Port, wire.Port, session.Port:
		return fmt.Errorf("linux: vsock port %d is reserved", port)
	}
	return nil
}

type vsockAddr struct {
	cid  uint64
	port uint32
}

func (a vsockAddr) Network() string { return "vsock" }
func (a vsockAddr) String() string  { return fmt.Sprintf("vsock(%d:%d)", a.cid, a.port) }

type vsockConn struct {
	*vsock.Conn
}

var _ stdnet.Conn = (*vsockConn)(nil)

func (c *vsockConn) LocalAddr() stdnet.Addr {
	return vsockAddr{cid: vsock.HostCID, port: c.LocalPort()}
}

func (c *vsockConn) RemoteAddr() stdnet.Addr {
	return vsockAddr{cid: c.GuestCID(), port: c.RemotePort()}
}

func wrapVsockHandler(fn func(stdnet.Conn)) func(*vsock.Conn) {
	return func(c *vsock.Conn) {
		fn(&vsockConn{Conn: c})
	}
}

// ListenVsock registers fn to handle incoming AF_VSOCK stream connections from
// the guest to the host's port (VMADDR_CID_HOST = 2). Each accepted connection
// invokes fn in its own goroutine.
//
// Registered listeners persist across Machine.Reset and are re-attached to the
// new kernel before it begins executing. System ports 564 (9P mounts), 1019
// (host programs), and 1022 (guest session) are reserved and refused.
// ListenVsock is safe for concurrent use.
func (vm *Machine) ListenVsock(port uint32, fn func(stdnet.Conn)) error {
	if err := validateVsockPort(port); err != nil {
		return err
	}
	if fn == nil {
		return fmt.Errorf("linux: vsock port %d: nil handler", port)
	}
	vm.vsockMu.Lock()
	if vm.closed.Load() {
		vm.vsockMu.Unlock()
		return ErrStopped
	}
	if _, exists := vm.vsockListeners[port]; exists {
		vm.vsockMu.Unlock()
		return fmt.Errorf("linux: vsock port %d: %w", port, vsock.ErrPortInUse)
	}
	if err := vm.kernel.ListenVsock(port, wrapVsockHandler(fn)); err != nil {
		vm.vsockMu.Unlock()
		if errors.Is(err, vsock.ErrClosed) {
			return vm.stopped()
		}
		return fmt.Errorf("linux: vsock port %d: %w", port, err)
	}
	if vm.vsockListeners == nil {
		vm.vsockListeners = make(map[uint32]func(stdnet.Conn))
	}
	vm.vsockListeners[port] = fn
	vm.vsockMu.Unlock()
	return nil
}

// UnlistenVsock stops accepting new AF_VSOCK connections on port and removes it
// from the set of listeners re-attached across Machine.Reset. Connections
// already accepted stay open. It is a no-op if port is not registered.
// UnlistenVsock is safe for concurrent use.
func (vm *Machine) UnlistenVsock(port uint32) {
	vm.vsockMu.Lock()
	defer vm.vsockMu.Unlock()
	if _, exists := vm.vsockListeners[port]; !exists {
		return
	}
	delete(vm.vsockListeners, port)
	if vm.kernel != nil {
		vm.kernel.UnlistenVsock(port)
	}
}
