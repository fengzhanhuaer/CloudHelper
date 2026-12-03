package routewire

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/webtransport-go"
)

const (
	QUICTransport      = "quic-webtransport"
	quicOpenTimeout    = 2 * time.Second
	webTransportProto  = "cloudhelper-vroute/1"
	carrierStreamOpen  = byte(1)
	carrierStreamReady = byte(2)
	CarrierAuto        = "auto"
	CarrierHTTP2       = "http2"
	CarrierHTTP3       = "http3"
)

func CarrierMode(layer string) string {
	switch strings.ToLower(strings.TrimSpace(layer)) {
	case "http2", "h2", "http", "https", "websocket", "ws", "wss", DirectTransport:
		return CarrierHTTP2
	case "http3", "h3", "quic", "websocket-h3", "ws-h3", "h3-websocket", "h3-ws", QUICTransport:
		return CarrierHTTP3
	default:
		return CarrierAuto
	}
}

var ErrQUICCarrierUnauthorized = errors.New("QUIC carrier authorization rejected")
var errRecentTLSFallback = errors.New("endpoint recently required TCP/TLS fallback")

var quicFallback = struct {
	sync.Mutex
	until map[string]time.Time
}{until: make(map[string]time.Time)}

// RememberTLSFallback is called after TCP/TLS successfully connects.
func RememberTLSFallback(endpoint string, quicErr error) {
	if endpoint == "" || quicErr == nil || errors.Is(quicErr, errRecentTLSFallback) {
		return
	}
	quicFallback.Lock()
	defer quicFallback.Unlock()
	now := time.Now()
	if len(quicFallback.until) >= 256 {
		for key, expires := range quicFallback.until {
			if !now.Before(expires) {
				delete(quicFallback.until, key)
			}
		}
	}
	if len(quicFallback.until) < 256 {
		quicFallback.until[endpoint] = now.Add(time.Minute)
	}
}

func WebTransportRequest(r *http.Request) bool {
	return r.TLS != nil && r.TLS.Version == tls.VersionTLS13 && r.Method == http.MethodConnect && r.Proto == "webtransport-h3"
}

type webTransportQUICConnKey struct{}

func ConfigureWebTransportServer(server *webtransport.Server) {
	server.ApplicationProtocols = []string{webTransportProto}
	server.ReorderingTimeout = quicOpenTimeout
	previous := server.H3.ConnContext
	server.H3.ConnContext = func(ctx context.Context, conn *quic.Conn) context.Context {
		if previous != nil {
			ctx = previous(ctx, conn)
		}
		return context.WithValue(ctx, webTransportQUICConnKey{}, conn)
	}
	webtransport.ConfigureHTTP3Server(server.H3)
}

// OpenWebTransport establishes the authenticated HTTP/3 session before
// opening a separate, reliable QUIC stream for carrier data.
func OpenWebTransport(ctx context.Context, endpoint string, request *http.Request, tlsConfig *tls.Config, quicConfig *quic.Config, dial func(context.Context, string, *tls.Config, *quic.Config) (*quic.Conn, error)) (net.Conn, error) {
	quicFallback.Lock()
	retryAt := quicFallback.until[endpoint]
	quicFallback.Unlock()
	if time.Now().Before(retryAt) {
		return nil, errRecentTLSFallback
	}
	ctx, cancel := context.WithTimeout(ctx, quicOpenTimeout)
	defer cancel()
	quicConfig = quicConfig.Clone()
	quicConfig.EnableDatagrams = true
	quicConfig.EnableStreamResetPartialDelivery = true
	var stopTimeout func() bool
	var quicConn *quic.Conn
	dialer := &webtransport.Dialer{
		TLSClientConfig:         tlsConfig,
		QUICConfig:              quicConfig,
		ApplicationProtocols:    []string{webTransportProto},
		StreamReorderingTimeout: quicOpenTimeout,
		DialAddr: func(ctx context.Context, addr string, tlsConfig *tls.Config, quicConfig *quic.Config) (*quic.Conn, error) {
			conn, err := dial(ctx, addr, tlsConfig, quicConfig)
			if err == nil {
				quicConn = conn
				// Bound HTTP/3 response reads as well as the initial UDP dial.
				stopTimeout = context.AfterFunc(ctx, func() { _ = conn.CloseWithError(0, "carrier open timed out") })
			}
			return conn, err
		},
	}
	resp, session, err := dialer.Dial(ctx, request.URL.String(), request.Header.Clone())
	if stopTimeout != nil {
		defer stopTimeout()
	}
	if err != nil {
		_ = dialer.Close()
		if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return nil, fmt.Errorf("%w: HTTP %d", ErrQUICCarrierUnauthorized, resp.StatusCode)
		}
		return nil, err
	}
	conn := &webTransportCarrier{session: session, dialer: dialer, quicConn: quicConn}
	if session.SessionState().ApplicationProtocol != webTransportProto {
		conn.Close()
		return nil, errors.New("QUIC carrier protocol was not negotiated")
	}
	if conn.Stream, err = session.OpenStreamSync(ctx); err == nil {
		err = exchangeCarrierStreamMarker(ctx, conn.Stream, carrierStreamOpen, carrierStreamReady, true)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func AcceptWebTransport(w http.ResponseWriter, r *http.Request, server *webtransport.Server) (net.Conn, error) {
	session, err := server.Upgrade(w, r)
	if err != nil {
		return nil, err
	}
	quicConn, _ := r.Context().Value(webTransportQUICConnKey{}).(*quic.Conn)
	conn := &webTransportCarrier{session: session, quicConn: quicConn}
	if session.SessionState().ApplicationProtocol != webTransportProto {
		conn.Close()
		return nil, errors.New("QUIC carrier protocol was not negotiated")
	}
	ctx, cancel := context.WithTimeout(session.Context(), quicOpenTimeout)
	defer cancel()
	if conn.Stream, err = session.AcceptStream(ctx); err == nil {
		err = exchangeCarrierStreamMarker(ctx, conn.Stream, carrierStreamReady, carrierStreamOpen, false)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func exchangeCarrierStreamMarker(ctx context.Context, stream *webtransport.Stream, send, expect byte, client bool) error {
	deadline, _ := ctx.Deadline()
	if err := stream.SetDeadline(deadline); err != nil {
		return err
	}
	if client {
		if _, err := stream.Write([]byte{send}); err != nil {
			return err
		}
	}
	var marker [1]byte
	if _, err := io.ReadFull(stream, marker[:]); err != nil {
		return err
	}
	if marker[0] != expect {
		return errors.New("invalid QUIC carrier stream marker")
	}
	if !client {
		if _, err := stream.Write([]byte{send}); err != nil {
			return err
		}
	}
	return stream.SetDeadline(time.Time{})
}

type webTransportCarrier struct {
	*webtransport.Stream
	session  *webtransport.Session
	dialer   *webtransport.Dialer
	quicConn *quic.Conn
}

func (c *webTransportCarrier) LocalAddr() net.Addr      { return c.session.LocalAddr() }
func (c *webTransportCarrier) RemoteAddr() net.Addr     { return c.session.RemoteAddr() }
func (c *webTransportCarrier) CarrierTransport() string { return QUICTransport }

func (c *webTransportCarrier) CarrierRTTMS() int64 {
	if c.quicConn == nil {
		return 0
	}
	rtt := c.quicConn.ConnectionStats().SmoothedRTT
	if rtt <= 0 {
		return 0
	}
	return max(1, rtt.Milliseconds())
}

func CarrierRTTMS(conn net.Conn) int64 {
	if carrier, ok := conn.(interface{ CarrierRTTMS() int64 }); ok {
		return carrier.CarrierRTTMS()
	}
	return 0
}

func (c *webTransportCarrier) Close() error {
	err := c.session.CloseWithError(0, "")
	if c.dialer != nil {
		_ = c.dialer.Close()
	}
	return err
}

func CarrierTransport(conn net.Conn) string {
	if carrier, ok := conn.(interface{ CarrierTransport() string }); ok {
		return carrier.CarrierTransport()
	}
	return DirectTransport
}
