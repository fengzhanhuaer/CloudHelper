//go:build linux

// router-quic adds an outbound WebTransport socket to the ASUS router plugin.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cloudhelper/probe_node/internal/routewire"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"golang.org/x/sys/unix"
)

type dialRequest struct {
	Host    string      `json:"host"`
	Port    int         `json:"port"`
	IPs     []string    `json:"ips"`
	WAN     string      `json:"wan"`
	Pin     string      `json:"pin"`
	Headers http.Header `json:"headers"`
}

var windows = routewire.NewQUICWindows(32<<10, 4<<20)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("cloudhelper-router QUIC carrier")
		return
	}
	if len(os.Args) != 3 {
		os.Exit(2)
	}
	parent, err := strconv.Atoi(os.Args[2])
	if err != nil || parent != os.Getppid() {
		os.Exit(2)
	}
	if err := serve(os.Args[1], parent); err != nil {
		os.Exit(1)
	}
}

func serve(path string, parent int) error {
	runtime.GOMAXPROCS(2)
	debug.SetMemoryLimit(20 << 20)
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if os.Getppid() != parent {
				_ = listener.Close()
				return
			}
		}
	}()
	allowed := make(chan struct{}, 64)
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		select {
		case allowed <- struct{}{}:
			go func() {
				defer func() { <-allowed }()
				defer conn.Close()
				forward(conn)
			}()
		default:
			_ = conn.Close()
		}
	}
}

func forward(conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
	unixConn := conn.(*net.UnixConn)
	if raw, err := unixConn.SyscallConn(); err == nil {
		_ = raw.Control(func(fd uintptr) { _ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF, 32<<10) })
	}
	var input dialRequest
	decoder := json.NewDecoder(io.LimitReader(conn, 16384))
	if err := decoder.Decode(&input); err != nil {
		return
	}
	stream, err := open(input)
	if err != nil {
		fmt.Fprintln(os.Stderr, "router QUIC carrier:", err)
		status := byte(0)
		if errors.Is(err, routewire.ErrQUICCarrierUnauthorized) {
			status = 2
		}
		_, _ = conn.Write([]byte{status})
		return
	}
	defer stream.Close()
	if _, err := conn.Write([]byte{1}); err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.CopyBuffer(stream, struct{ io.Reader }{conn}, make([]byte, 8<<10))
		done <- struct{}{}
	}()
	go func() { _, _ = io.CopyBuffer(conn, stream, make([]byte, 8<<10)); done <- struct{}{} }()
	<-done
	_ = conn.Close()
	_ = stream.Close()
	<-done
}

func open(input dialRequest) (net.Conn, error) {
	if input.Port < 1 || input.Port > 65535 || input.Host == "" || len(input.IPs) == 0 || len(input.IPs) > 4 {
		return nil, errors.New("invalid router QUIC endpoint")
	}
	target := url.URL{Scheme: "https", Host: net.JoinHostPort(input.Host, strconv.Itoa(input.Port)), Path: "/api/node/route/relay"}
	request := &http.Request{Method: http.MethodConnect, URL: &target, Header: input.Headers}
	config, err := clientTLS(input)
	if err != nil {
		return nil, err
	}
	return routewire.OpenWebTransport(context.Background(), "", request, config, windows.Config(-1), func(ctx context.Context, _ string, tlsConfig *tls.Config, config *quic.Config) (*quic.Conn, error) {
		var lastErr error
		for i, ip := range input.IPs {
			attempt := ctx
			cancel := func() {}
			if i+1 < len(input.IPs) {
				attempt, cancel = context.WithTimeout(ctx, 400*time.Millisecond)
			}
			quicConn, err := dial(attempt, input.WAN, ip, input.Port, tlsConfig, config)
			cancel()
			if err == nil {
				return quicConn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	})
}

func clientTLS(input dialRequest) (*tls.Config, error) {
	config := &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{http3.NextProtoH3}, InsecureSkipVerify: true}
	if strings.HasPrefix(strings.ToLower(input.Host), "api_copilot_") {
		config.ServerName = input.Host
	}
	pin, err := hex.DecodeString(input.Pin)
	if err != nil || len(pin) != 0 && len(pin) != sha256.Size {
		return nil, errors.New("invalid router QUIC TLS pin")
	}
	config.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("missing QUIC peer certificate")
		}
		leaf := cs.PeerCertificates[0]
		if len(pin) != 0 {
			digest := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
			if digest != [sha256.Size]byte(pin) {
				return errors.New("QUIC peer key pin mismatch")
			}
			return nil
		}
		opts := x509.VerifyOptions{DNSName: input.Host, Intermediates: x509.NewCertPool()}
		for _, cert := range cs.PeerCertificates[1:] {
			opts.Intermediates.AddCert(cert)
		}
		_, err := leaf.Verify(opts)
		return err
	}
	return config, nil
}

func dial(ctx context.Context, wan, rawIP string, port int, tlsConfig *tls.Config, config *quic.Config) (*quic.Conn, error) {
	ip := net.ParseIP(rawIP)
	if ip == nil || ip.To4() == nil && wan == "" {
		return nil, errors.New("router QUIC WAN address unavailable")
	}
	network := "udp6"
	if ip.To4() != nil {
		network = "udp4"
	}
	listen := net.ListenConfig{Control: func(_, _ string, connection syscall.RawConn) error {
		if wan == "" {
			return nil
		}
		var bindErr error
		if err := connection.Control(func(fd uintptr) { bindErr = unix.BindToDevice(int(fd), wan) }); err != nil {
			return err
		}
		return bindErr
	}}
	udp, err := listen.ListenPacket(ctx, network, ":0")
	if err != nil {
		return nil, err
	}
	connection, err := quic.Dial(ctx, udp, &net.UDPAddr{IP: ip, Port: port}, tlsConfig, config)
	if err != nil {
		_ = udp.Close()
		return nil, err
	}
	context.AfterFunc(connection.Context(), func() { _ = udp.Close() })
	if !windows.Register(connection) {
		_ = connection.CloseWithError(0, "receive window budget exhausted")
		return nil, errors.New("router QUIC receive window budget exhausted")
	}
	return connection, nil
}
