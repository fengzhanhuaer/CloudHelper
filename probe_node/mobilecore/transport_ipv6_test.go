package mobilecore

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudhelper/probe_node/internal/routewire"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
)

func TestMobileIPv6CarrierAuthSlotsAndPayload(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonce := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mac := buildMobileVRouteHMAC("fixture-secret", "vrouter-ipv6", nonce, r.Method, r.URL.Path, "7", mobileVRouteBridgeRoleToNext)
		slot, err := strconv.Atoi(r.Header.Get(mobileVRouteCodexCarrierSlotHeader))
		if !routewire.DirectRequest(r) || err != nil || slot < 0 || slot >= routewire.DirectCarrierSlots || nonce == "" || r.Header.Get(mobileVRouteCodexMACHeader) != mac || r.Header.Get(mobileVRouteCodexAuthTicketHeader) != "fixture-ticket" || r.TLS.ServerName != "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, _, err := routewire.AcceptDirect(w)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.Copy(conn, conn)
	}))
	server.Listener.Close()
	server.Listener = listener
	server.StartTLS()
	defer server.Close()
	plan := mobileVRouteForwardPlan{LocalNode: "7", RouteID: "vrouter-ipv6", Layer: routewire.CarrierAuto, RelayHost: "::1", RelayPort: listener.Addr().(*net.TCPAddr).Port, BridgeRole: mobileVRouteBridgeRoleToNext, Rule: mobileVRouteTopology{Secret: "fixture-secret", AuthTicket: "fixture-ticket"}}
	for slot := range routewire.DirectCarrierSlots {
		plan.CarrierSlot = slot
		conn, err := dialMobileVRouteCarrier(plan)
		if err != nil {
			t.Fatalf("slot %d: %v", slot, err)
		}
		if routewire.CarrierTransport(conn) != routewire.DirectTransport {
			t.Fatal("TCP-only node should use tls-direct")
		}
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := conn.Write([]byte("carrier")); err != nil {
			conn.Close()
			t.Fatal(err)
		}
		data := make([]byte, 7)
		_, err = io.ReadFull(conn, data)
		conn.Close()
		if err != nil || string(data) != "carrier" {
			t.Fatalf("payload=%q err=%v", data, err)
		}
	}
	plan.Layer = routewire.CarrierHTTP3
	if conn, err := dialMobileVRouteCarrier(plan); err == nil {
		_ = conn.Close()
		t.Fatal("explicit HTTP/3 must report failure when UDP is unavailable")
	}
}

func TestMobileQUICCarrierAuthAndBinaryStream(t *testing.T) {
	socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	cert := fixture.TLS.Certificates[0]
	fixture.Close()
	h3 := &http3.Server{TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{http3.NextProtoH3}}}
	server := &webtransport.Server{H3: h3}
	routewire.ConfigureWebTransportServer(server)
	h3.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/" {
			_, _ = io.WriteString(w, "public response")
			return
		}
		nonce := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mac := buildMobileVRouteHMAC("fixture-secret", "vrouter-quic", nonce, r.Method, r.URL.Path, "7", mobileVRouteBridgeRoleToNext)
		if !routewire.WebTransportRequest(r) || nonce == "" || r.Header.Get(mobileVRouteCodexMACHeader) != mac || r.Header.Get(mobileVRouteCodexAuthTicketHeader) != "fixture-ticket" || r.Header.Get(mobileVRouteCodexCarrierSlotHeader) != "1" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := routewire.AcceptWebTransport(w, r, server)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.Copy(conn, conn)
	})
	go func() { _ = server.Serve(socket) }()
	defer server.Close()
	publicTransport := &http3.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	defer publicTransport.Close()
	client := &http.Client{Transport: publicTransport, Timeout: 2 * time.Second}
	publicResponse, err := client.Get("https://" + socket.LocalAddr().String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	publicBody, err := io.ReadAll(publicResponse.Body)
	_ = publicResponse.Body.Close()
	if err != nil || publicResponse.StatusCode != http.StatusOK || string(publicBody) != "public response" {
		t.Fatalf("public HTTP/3 response: %q, %v", publicBody, err)
	}
	plan := mobileVRouteForwardPlan{LocalNode: "7", RouteID: "vrouter-quic", Layer: routewire.CarrierHTTP3, RelayHost: "127.0.0.1", RelayPort: socket.LocalAddr().(*net.UDPAddr).Port, CarrierSlot: 1, BridgeRole: mobileVRouteBridgeRoleToNext, Rule: mobileVRouteTopology{Secret: "fixture-secret", AuthTicket: "fixture-ticket"}}
	conn, err := dialMobileVRouteCarrier(plan)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if routewire.CarrierTransport(conn) != routewire.QUICTransport {
		t.Fatal("authenticated link did not use the QUIC data stream")
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	payload := []byte{0x56, 0x52, 0, 1, 3, 0, 0xff}
	if _, err := conn.Write(payload); err != nil {
		t.Fatal(err)
	}
	echo := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, echo); err != nil || string(echo) != string(payload) {
		t.Fatalf("QUIC binary echo = %x, %v", echo, err)
	}
	plan.Rule.AuthTicket = "invalid-ticket"
	if _, err := dialMobileVRouteCarrier(plan); err == nil || !strings.Contains(err.Error(), routewire.ErrQUICCarrierUnauthorized.Error()) {
		t.Fatalf("invalid ticket should be rejected, got %v", err)
	}
}
