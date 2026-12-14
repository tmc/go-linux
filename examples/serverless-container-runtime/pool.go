package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"

	linux "github.com/goccy/go-linux"
)

// errPoolClosed is returned by machinePool.acquire after the pool has
// been closed (for example, when a space sleeps or deploys a new
// generation).
var errPoolClosed = errors.New("machine pool is closed")

// pooledMachine is one CoW-cloned machine managed by a machinePool,
// paired with an HTTP transport that dials its loopback app server.
type pooledMachine struct {
	vm        *linux.Machine
	transport *http.Transport
}

func newPooledMachine(vm *linux.Machine) *pooledMachine {
	return &pooledMachine{
		vm:        vm,
		transport: machineTransport(vm),
	}
}

func (pm *pooledMachine) close() error {
	if pm == nil {
		return nil
	}
	if pm.transport != nil {
		pm.transport.CloseIdleConnections()
	}
	if pm.vm != nil {
		return pm.vm.Close()
	}
	return nil
}

// poolStats reports activity counters for a machinePool.
type poolStats struct {
	Idle     int
	InUse    int
	Restores int
	Resets   int
	Reuses   int
	Discards int
}

// machinePool serves requests for one immutable deployment snapshot
// using copy-on-write restores (Snapshot.PrepareCoW) and in-place
// recycling via Machine.Reset.
//
// Up to maxConcurrency machines may be checked out simultaneously.
// When a machine is released, up to poolSize warm machines are kept
// idle for instant reuse; burst machines beyond poolSize are closed.
// When a request fails, hits StepLimit, or requests rollback, release
// calls Machine.Reset(snap) so the machine reuses its BasicBlockJIT
// arena and function table (T0) instead of cold-restoring from disk.
type machinePool struct {
	snap           *linux.Snapshot
	cfg            linux.Config
	poolSize       int
	maxConcurrency int

	// sem bounds the number of concurrently checked-out machines.
	sem chan struct{}
	// closedCh is closed by close() to immediately unblock waiters in acquire.
	closedCh chan struct{}

	mu       sync.Mutex
	idle     []*pooledMachine
	inUse    int
	closed   bool
	restores int
	resets   int
	reuses   int
	discards int
}

// newMachinePool prepares snap for copy-on-write restores and creates a
// pool that keeps up to poolSize warm machines and allows up to
// maxConcurrency concurrent checkouts.
func newMachinePool(snap *linux.Snapshot, cfg linux.Config, poolSize, maxConcurrency int) (*machinePool, error) {
	if snap == nil {
		return nil, errors.New("pool: nil snapshot")
	}
	if err := snap.PrepareCoW(); err != nil {
		return nil, fmt.Errorf("pool: prepare CoW snapshot: %w", err)
	}
	if poolSize < 1 {
		poolSize = defaultPoolSize
	}
	if maxConcurrency < poolSize {
		maxConcurrency = poolSize
	}
	return &machinePool{
		snap:           snap,
		cfg:            cfg,
		poolSize:       poolSize,
		maxConcurrency: maxConcurrency,
		sem:            make(chan struct{}, maxConcurrency),
		closedCh:       make(chan struct{}),
		idle:           make([]*pooledMachine, 0, poolSize),
	}, nil
}

// acquire returns a warm idle machine if one is available, or restores
// a new CoW clone from the immutable deployment snapshot. It blocks if
// maxConcurrency machines are already checked out, respecting ctx.
func (p *machinePool) acquire(ctx context.Context) (*pooledMachine, error) {
	select {
	case <-p.closedCh:
		return nil, errPoolClosed
	default:
	}
	select {
	case <-p.closedCh:
		return nil, errPoolClosed
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-p.sem
		return nil, errPoolClosed
	}
	if n := len(p.idle); n > 0 {
		pm := p.idle[n-1]
		p.idle[n-1] = nil
		p.idle = p.idle[:n-1]
		p.inUse++
		p.reuses++
		p.mu.Unlock()
		return pm, nil
	}
	p.inUse++
	p.restores++
	p.mu.Unlock()

	vm, err := linux.Restore(p.snap, p.cfg)
	if err != nil {
		p.mu.Lock()
		p.inUse--
		p.mu.Unlock()
		<-p.sem
		return nil, fmt.Errorf("pool: restore CoW machine: %w", err)
	}
	p.mu.Lock()
	closed := p.closed
	if closed {
		p.inUse--
	}
	p.mu.Unlock()
	if closed {
		if closeErr := vm.Close(); closeErr != nil {
			log.Printf("pool: closing machine restored after close: %v", closeErr)
		}
		<-p.sem
		return nil, errPoolClosed
	}
	return newPooledMachine(vm), nil
}

// release returns pm to the pool. When dirty is true, or when the pool
// enforces a per-request StepLimit, pm is reset in place to the
// immutable snapshot via Machine.Reset (reusing its BasicBlockJIT arena
// and T0 table) before being placed back on the idle list. If Reset
// fails, the pool is closed, or the idle list already holds poolSize
// machines, pm is closed.
func (p *machinePool) release(pm *pooledMachine, dirty bool) {
	if pm == nil {
		return
	}
	defer func() {
		p.mu.Lock()
		p.inUse--
		p.mu.Unlock()
		<-p.sem
	}()

	p.mu.Lock()
	closed := p.closed
	shouldKeep := !closed && len(p.idle) < p.poolSize
	p.mu.Unlock()

	if !shouldKeep {
		if err := pm.close(); err != nil {
			log.Printf("pool: closing burst/retired machine: %v", err)
		}
		return
	}

	if pm.transport != nil {
		pm.transport.CloseIdleConnections()
	}

	needReset := dirty || p.cfg.Limits.StepLimit > 0
	if needReset {
		if err := pm.vm.Reset(p.snap); err != nil {
			log.Printf("pool: reset machine failed (%v); discarding", err)
			if closeErr := pm.close(); closeErr != nil {
				log.Printf("pool: closing failed machine: %v", closeErr)
			}
			p.mu.Lock()
			p.discards++
			p.mu.Unlock()
			return
		}
	}

	p.mu.Lock()
	if p.closed || len(p.idle) >= p.poolSize {
		p.mu.Unlock()
		if err := pm.close(); err != nil {
			log.Printf("pool: closing excess machine: %v", err)
		}
		return
	}
	if needReset {
		p.resets++
	}
	p.idle = append(p.idle, pm)
	p.mu.Unlock()
}

// close closes all idle machines and prevents future acquisitions.
// Machines currently checked out are closed when released.
func (p *machinePool) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	close(p.closedCh)
	idle := p.idle
	p.idle = nil
	p.mu.Unlock()

	for _, pm := range idle {
		if err := pm.close(); err != nil {
			log.Printf("pool: closing idle machine: %v", err)
		}
	}
}

// stats returns a snapshot of the pool's counters.
func (p *machinePool) stats() poolStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return poolStats{
		Idle:     len(p.idle),
		InUse:    p.inUse,
		Restores: p.restores,
		Resets:   p.resets,
		Reuses:   p.reuses,
		Discards: p.discards,
	}
}
