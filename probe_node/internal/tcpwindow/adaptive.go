package tcpwindow

import (
	"net"
	"sync"
	"sync/atomic"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
)

const interval = 300 * time.Millisecond
const quietPeriod = 30 * time.Second
const minimumShare = 32 << 10
const endpointMaxPayload = 4 << 20
const endpointInitialPayload = 512 << 10
const carrierInitialPayload = 1 << 20
const carrierMinimumShare = 1 << 20

type direction struct {
	limit       int
	applied     int
	target      int
	lowSince    time.Time
	activeUntil time.Time
}

func (d *direction) update(bytes uint64, elapsed time.Duration, now time.Time) bool {
	return d.updateWithLimits(bytes, elapsed, now, InitialPayload, Payload, minimumShare)
}

func (d *direction) updateWithLimits(bytes uint64, elapsed time.Duration, now time.Time, initialLimit, maxLimit, minFloor int) bool {
	old := d.limit
	demand := float64(bytes) * float64(interval) / float64(elapsed)
	if demand >= float64(minimumShare)/4 {
		d.activeUntil = now.Add(time.Second)
	}
	switch {
	case demand >= float64(old)/4:
		// Leave headroom for another RTT of growth.
		d.limit = min(maxLimit, max(old*2, int(min(4*demand, float64(maxLimit)))))
		d.lowSince = time.Time{}
	case demand <= float64(old)/8 && old > initialLimit:
		if d.lowSince.IsZero() {
			d.lowSince = now
		} else if now.Sub(d.lowSince) >= quietPeriod {
			d.limit = max(initialLimit, old/2)
			d.lowSince = now
		}
	default:
		d.lowSince = time.Time{}
	}
	return old != d.limit
}

// One sampler per process, no goroutine or timer per idle socket. The read
// and write paths only count bytes; socket options change on budget changes.
type meter struct {
	read, written atomic.Uint64
	rx, tx        direction
	last          time.Time
	set           func(receive bool, payload int)
	pool          *meterPool
}

type meterPool struct {
	sync.Mutex
	items          map[*meter]struct{}
	poolBudget     int // Total payload budget across all sockets in this pool (defaults to Payload).
	connMaxPayload int // Per-direction ceiling for any single socket (defaults to poolBudget).
	initialPayload int
	minShare       int
}

func (p *meterPool) limits() (initialLimit, poolBudget, connMax, minFloor int) {
	initialLimit = p.initialPayload
	if initialLimit <= 0 {
		initialLimit = InitialPayload
	}
	poolBudget = p.poolBudget
	if poolBudget <= 0 {
		poolBudget = Payload
	}
	connMax = p.connMaxPayload
	if connMax <= 0 || connMax > poolBudget {
		connMax = poolBudget
	}
	minFloor = p.minShare
	if minFloor <= 0 {
		minFloor = minimumShare
	}
	return initialLimit, poolBudget, connMax, minFloor
}

var (
	endpointMeters = meterPool{connMaxPayload: endpointMaxPayload, initialPayload: endpointInitialPayload}
	carrierMeters  = meterPool{initialPayload: carrierInitialPayload, minShare: carrierMinimumShare}
	egressMeters   = meterPool{connMaxPayload: endpointMaxPayload, initialPayload: endpointInitialPayload}
)

func newMeter(pool *meterPool, set func(bool, int)) *meter {
	now := time.Now()
	initialLimit, _, _, _ := pool.limits()
	m := &meter{last: now, set: set, pool: pool, rx: direction{limit: initialLimit}, tx: direction{limit: initialLimit}}
	pool.Lock()
	if pool.items == nil {
		pool.items = make(map[*meter]struct{})
		go pool.sample()
	}
	pool.items[m] = struct{}{}
	pool.applyLocked(now)
	pool.Unlock()
	return m
}

func (p *meterPool) sample() {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	initialLimit, _, connMax, minFloor := p.limits()
	for range ticker.C {
		p.Lock()
		if len(p.items) == 0 {
			p.items = nil
			p.Unlock()
			return
		}
		now := time.Now()
		for m := range p.items {
			elapsed := now.Sub(m.last)
			if elapsed < interval/2 {
				continue
			}
			m.rx.updateWithLimits(m.read.Swap(0), elapsed, now, initialLimit, connMax, minFloor)
			m.tx.updateWithLimits(m.written.Swap(0), elapsed, now, initialLimit, connMax, minFloor)
			m.last = now
		}
		p.applyLocked(now)
		p.Unlock()
	}
}

func (p *meterPool) applyLocked(now time.Time) {
	if len(p.items) == 0 {
		return
	}
	_, poolBudget, connMax, minFloor := p.limits()
	// Both directions share the layer's budget. Inactive connections keep a small allowance
	// under contention. Remaining capacity is split proportionally among active directions.
	// Reserve at most half the pool budget for baseline floors so hundreds of
	// idle connections can never starve active downloads of remaining headroom.
	floor := min(minFloor, max(4<<10, poolBudget/(4*len(p.items))))
	if maxPerDir := poolBudget / (2 * len(p.items)); floor > maxPerDir {
		floor = maxPerDir
	}
	var active, idle int64
	for m := range p.items {
		for _, d := range [...]*direction{&m.rx, &m.tx} {
			capped := min(d.limit, connMax)
			extra := int64(max(0, capped-floor))
			if now.Before(d.activeUntil) {
				active += extra
			} else {
				idle += extra
			}
		}
	}
	remaining := int64(poolBudget - (2 * len(p.items) * floor))
	activeShare := min(remaining, active)
	idleShare := min(remaining-activeShare, idle)
	for m := range p.items {
		for _, d := range [...]*direction{&m.rx, &m.tx} {
			capped := min(d.limit, connMax)
			demand, share := idle, idleShare
			if now.Before(d.activeUntil) {
				demand, share = active, activeShare
			}
			d.target = floor
			if demand > 0 {
				d.target += int(int64(max(0, capped-floor)) * share / demand)
			}
		}
	}
	// Shrink before increasing other sockets so reallocating a budget does not create a transient spike.
	for _, shrink := range []bool{true, false} {
		for m := range p.items {
			m.applyDirection(true, &m.rx, shrink)
			m.applyDirection(false, &m.tx, shrink)
		}
	}
}

func (m *meter) applyDirection(receive bool, d *direction, shrink bool) {
	if d.applied != d.target && (d.target < d.applied) == shrink {
		m.set(receive, d.target)
		d.applied = d.target
	}
}

func (m *meter) stop() {
	m.pool.Lock()
	delete(m.pool.items, m)
	m.pool.Unlock()
}

type measuredConn struct {
	net.Conn
	m *meter
}

func (c *measuredConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.m.read.Add(uint64(n))
	return n, err
}
func (c *measuredConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.m.written.Add(uint64(n))
	return n, err
}
func (c *measuredConn) Close() error {
	err := c.Conn.Close()
	c.m.stop()
	return err
}

// Retain half-close support for relay io.Copy loops.
type measuredEndpoint struct {
	*measuredConn
	tcp interface {
		CloseRead() error
		CloseWrite() error
	}
}

func (c *measuredEndpoint) CloseWrite() error { return c.tcp.CloseWrite() }
func (c *measuredEndpoint) CloseRead() error  { return c.tcp.CloseRead() }

func Endpoint(conn *gonet.TCPConn, ep tcpip.Endpoint) net.Conn {
	opts := ep.SocketOptions()
	m := newMeter(&endpointMeters, func(receive bool, payload int) {
		// After scale negotiation the sampler owns the budget. Notify gVisor
		// so growth can reopen the advertised window and wake blocked writers.
		if receive {
			opts.SetReceiveBufferSize(int64(2*payload), true)
		} else {
			opts.SetSendBufferSize(int64(2*payload), true)
		}
	})
	return &measuredEndpoint{&measuredConn{conn, m}, conn}
}

// Egress accounts for native sockets to the final peer separately from the virtual
// endpoint and the carrier. Use Control on the dialer to negotiate window scaling.
func Egress(conn net.Conn) net.Conn {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return conn
	}
	set := nativeSetter(tcp)
	if set == nil {
		return conn
	}
	return &measuredEndpoint{&measuredConn{conn, newMeter(&egressMeters, set)}, tcp}
}

func Carrier(conn, underlying net.Conn) net.Conn {
	for {
		w, ok := underlying.(interface{ NetConn() net.Conn })
		if !ok {
			break
		}
		underlying = w.NetConn()
	}
	tcp, ok := underlying.(*net.TCPConn)
	if !ok {
		return conn
	}
	set := nativeSetter(tcp)
	if set == nil {
		return conn
	}
	return &measuredConn{conn, newMeter(&carrierMeters, set)}
}
