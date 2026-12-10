package linux_test

import (
	"context"
	stdnet "net"
	"sync/atomic"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
)

type trackingCloseConn struct {
	stdnet.Conn
	closed       atomic.Bool
	bytesWritten atomic.Int64
	bytesRead    atomic.Int64
}

func (c *trackingCloseConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.bytesRead.Add(int64(n))
	return n, err
}

func (c *trackingCloseConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.bytesWritten.Add(int64(n))
	return n, err
}

func (c *trackingCloseConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// TestNetworkDisconnectInFlightDialRejected verifies that a dial whose
// underlying connection completes while Disconnect(vm) or vm.Close()
// runs concurrently is rejected and immediately closed before returning,
// carrying zero traffic after Disconnect/leave.
func TestNetworkDisconnectInFlightDialRejected(t *testing.T) {
	t.Run("Disconnect", func(t *testing.T) {
		var network linux.Network
		target := boot(t, linux.Config{
			Network: linux.NetworkConfig{Join: &network, Name: "target"},
		})
		serveInGuest(t, target, 7000)

		dialed := make(chan struct{})
		release := make(chan struct{})
		var spy atomic.Pointer[trackingCloseConn]

		network.SetIntercept(func(ctx context.Context, _ linux.NetworkDial, dial func(context.Context) (stdnet.Conn, error)) (stdnet.Conn, error) {
			c, err := dial(ctx)
			if err != nil {
				return nil, err
			}
			sc := &trackingCloseConn{Conn: c}
			spy.Store(sc)
			close(dialed)
			<-release
			return sc, nil
		})

		type dialResult struct {
			conn stdnet.Conn
			err  error
		}
		resCh := make(chan dialResult, 1)
		go func() {
			c, err := network.Dial(context.Background(), "tcp", "target:7000")
			resCh <- dialResult{conn: c, err: err}
		}()

		select {
		case <-dialed:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for in-flight dial to reach intercept hook")
		}

		if err := network.Disconnect(target); err != nil {
			close(release)
			t.Fatalf("Disconnect: %v", err)
		}
		close(release)

		var res dialResult
		select {
		case res = <-resCh:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for Dial to return after Disconnect")
		}

		if res.err == nil {
			if res.conn != nil {
				closeNow(t, res.conn)
			}
			t.Fatal("Dial succeeded after Disconnect completed while dial was in-flight")
		}
		if res.conn != nil {
			t.Fatalf("Dial returned non-nil conn with error %v", res.err)
		}
		sc := spy.Load()
		if sc == nil {
			t.Fatal("intercept hook did not record underlying connection")
		}
		if !sc.closed.Load() {
			t.Fatal("underlying connection was not closed when in-flight dial was rejected")
		}
		if sc.bytesRead.Load() != 0 || sc.bytesWritten.Load() != 0 {
			t.Fatalf("rejected connection carried traffic: read=%d written=%d", sc.bytesRead.Load(), sc.bytesWritten.Load())
		}
		if _, err := sc.Write([]byte("survive\n")); err == nil {
			t.Fatal("Write to rejected underlying connection succeeded after Disconnect")
		}
	})

	t.Run("Close", func(t *testing.T) {
		var network linux.Network
		target := boot(t, linux.Config{
			Network: linux.NetworkConfig{Join: &network, Name: "target"},
		})
		serveInGuest(t, target, 7000)

		dialed := make(chan struct{})
		release := make(chan struct{})
		var spy atomic.Pointer[trackingCloseConn]

		network.SetIntercept(func(ctx context.Context, _ linux.NetworkDial, dial func(context.Context) (stdnet.Conn, error)) (stdnet.Conn, error) {
			c, err := dial(ctx)
			if err != nil {
				return nil, err
			}
			sc := &trackingCloseConn{Conn: c}
			spy.Store(sc)
			close(dialed)
			<-release
			return sc, nil
		})

		type dialResult struct {
			conn stdnet.Conn
			err  error
		}
		resCh := make(chan dialResult, 1)
		go func() {
			c, err := network.Dial(context.Background(), "tcp", "target:7000")
			resCh <- dialResult{conn: c, err: err}
		}()

		select {
		case <-dialed:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for in-flight dial to reach intercept hook")
		}

		if err := target.Close(); err != nil {
			close(release)
			t.Fatalf("target.Close: %v", err)
		}
		close(release)

		var res dialResult
		select {
		case res = <-resCh:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for Dial to return after target.Close")
		}

		if res.err == nil {
			if res.conn != nil {
				closeNow(t, res.conn)
			}
			t.Fatal("Dial succeeded after target.Close completed while dial was in-flight")
		}
		sc := spy.Load()
		if sc == nil {
			t.Fatal("intercept hook did not record underlying connection")
		}
		if !sc.closed.Load() {
			t.Fatal("underlying connection was not closed when in-flight dial was rejected after leave")
		}
		if sc.bytesRead.Load() != 0 || sc.bytesWritten.Load() != 0 {
			t.Fatalf("rejected connection carried traffic: read=%d written=%d", sc.bytesRead.Load(), sc.bytesWritten.Load())
		}
	})
}
