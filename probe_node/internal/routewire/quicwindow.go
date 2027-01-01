package routewire

import (
	"context"
	"sync"
	"time"

	"github.com/cloudhelper/probe_node/internal/tcpwindow"
	"github.com/quic-go/quic-go"
)

const initialQUICConnectionWindow = 256 << 10

// QUICWindows bounds the aggregate receive window across the process's QUIC sockets.
type QUICWindows struct {
	mu          sync.Mutex
	used        uint64
	connections map[*quic.Conn]uint64
	initial     uint64
	limit       uint64
}

func NewQUICWindows(initial, limit uint64) *QUICWindows {
	return &QUICWindows{initial: initial, limit: limit}
}

func (p *QUICWindows) limits() (uint64, uint64) {
	if p.limit != 0 {
		return p.initial, p.limit
	}
	return initialQUICConnectionWindow, tcpwindow.Payload
}

func (p *QUICWindows) Config(maxIncomingStreams int64) *quic.Config {
	initial, limit := p.limits()
	return &quic.Config{
		InitialStreamReceiveWindow:     min(128<<10, initial),
		MaxStreamReceiveWindow:         limit,
		InitialConnectionReceiveWindow: initial,
		MaxConnectionReceiveWindow:     limit,
		AllowConnectionWindowIncrease:  p.grow,
		MaxIncomingStreams:             maxIncomingStreams,
		EnableDatagrams:                true,
		KeepAlivePeriod:                15 * time.Second,
		MaxIdleTimeout:                 2 * time.Minute,
	}
}

func (p *QUICWindows) reserve(conn *quic.Conn, bytes uint64, opening bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	allocated, exists := p.connections[conn]
	if opening && exists {
		return true
	}
	_, limit := p.limits()
	if (!opening && !exists) || bytes > limit-p.used {
		return false
	}
	if p.connections == nil {
		p.connections = make(map[*quic.Conn]uint64)
	}
	p.used += bytes
	p.connections[conn] = allocated + bytes
	return true
}

func (p *QUICWindows) grow(conn *quic.Conn, bytes uint64) bool {
	return p.reserve(conn, bytes, false)
}

func (p *QUICWindows) release(conn *quic.Conn) {
	p.mu.Lock()
	p.used -= p.connections[conn]
	delete(p.connections, conn)
	p.mu.Unlock()
}

func (p *QUICWindows) Register(conn *quic.Conn) bool {
	initial, _ := p.limits()
	if !p.reserve(conn, initial, true) {
		return false
	}
	context.AfterFunc(conn.Context(), func() { p.release(conn) })
	return true
}
