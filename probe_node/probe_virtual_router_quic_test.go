package main

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudhelper/probe_node/internal/routewire"
	"github.com/quic-go/quic-go/http3"
)

func TestProbeVirtualRouterQUICCarrierAndPublicHTTP3(t *testing.T) {
	resetProbeVirtualRouterStateForTest()
	t.Cleanup(resetProbeVirtualRouterStateForTest)
	resetProbeRouteAuthTicketStoreForTest()
	t.Cleanup(resetProbeRouteAuthTicketStoreForTest)
	resetProbeRouteAuthIPStateForTest()
	t.Cleanup(resetProbeRouteAuthIPStateForTest)
	t.Setenv("PROBE_NODE_DATA_DIR", t.TempDir())
	writeProbeVirtualRouterTestTLSCertificate(t)

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const routeID, secret = "vrouter-quic-test", "fixture-route-secret"
	rawKey := base64.RawURLEncoding.EncodeToString(publicKey)
	ticket := buildProbeRouteUserAuthTicketForTest(t, privateKey, routeID, rawKey, "1", "2")
	probeRouteAuthTicketStore.mu.Lock()
	probeRouteAuthTicketStore.items[routeID] = ticket
	probeRouteAuthTicketStore.mu.Unlock()

	probeVirtualRouterState.mu.Lock()
	probeVirtualRouterState.localNodeID = "1"
	probeVirtualRouterState.mu.Unlock()
	_, err = startProbeVirtualRouterRuntime(probeVirtualRouterRuntimeConfig{
		routeID: routeID, secret: secret, userPublicKey: publicKey, rawPublicKey: rawKey, authTicket: ticket,
		localNodeID: "2", peerNodeID: "1", fromNodeID: "1", toNodeID: "2", identity: nodeIdentity{NodeID: "2"},
		listenHost: "127.0.0.1", listenPort: port,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopProbeVirtualRouterRuntime(routeID, "test cleanup") })

	h3 := &http3.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	defer h3.Close()
	client := &http.Client{Transport: h3, Timeout: 2 * time.Second}
	resp, err := client.Get("https://127.0.0.1:" + strconv.Itoa(port) + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "OpenAI-compatible API endpoint") {
		t.Fatalf("public HTTP/3 response = %q, %v", body, err)
	}

	dial := func(key, mode string, slot int) (net.Conn, error) {
		return openProbeVirtualRouterBridgeRelayNetConnWithResolvedHostAndSlot(routeID, key, "127.0.0.1", port, mode, probeRouteBridgeRoleToNext, "127.0.0.1", "127.0.0.1", 4*time.Second, false, slot)
	}
	connections := make([]net.Conn, 0, routewire.DirectCarrierSlots)
	for slot := range routewire.DirectCarrierSlots {
		conn, err := dial(secret, routewire.CarrierHTTP3, slot)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if routewire.CarrierTransport(conn) != routewire.QUICTransport {
			t.Fatalf("slot %d transport = %s", slot, routewire.CarrierTransport(conn))
		}
		connections = append(connections, conn)
	}
	for slot, conn := range connections {
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		if err := writeProbeVirtualRouterWireFrameRaw(conn, probeVirtualRouterFrame{MainType: routewire.KeepaliveMain, SubType: routewire.KeepalivePing}); err != nil {
			t.Fatal(err)
		}
		frame, err := readProbeVirtualRouterWireFrame(bufio.NewReader(conn))
		if err != nil || frame.MainType != routewire.KeepaliveMain || frame.SubType != routewire.KeepalivePong {
			t.Fatalf("QUIC carrier slot %d pong = %+v, %v", slot, frame, err)
		}
	}
	reported := 0
	for _, report := range snapshotProbeVirtualRouterRelayReports(time.Now().UTC().Format(time.RFC3339)) {
		if report.RouteID != routeID {
			continue
		}
		for _, session := range report.BridgeSessions {
			reported++
			if session.RTTMS <= 0 {
				t.Errorf("server session %s has no measured RTT", session.SessionID)
			}
		}
	}
	if reported != routewire.DirectCarrierSlots {
		t.Fatalf("reported QUIC sessions = %d", reported)
	}
	for slot, conn := range connections {
		carrier, ok := conn.(interface{ CarrierRTTMS() int64 })
		if !ok || carrier.CarrierRTTMS() <= 0 {
			t.Errorf("client slot %d has no measured RTT", slot)
		}
	}
	badConn, err := dial("invalid-key", routewire.CarrierAuto, 1)
	if badConn != nil {
		_ = badConn.Close()
	}
	if !errors.Is(err, routewire.ErrQUICCarrierUnauthorized) {
		t.Fatalf("invalid credential was not rejected: %v", err)
	}
	compat, err := dial(secret, routewire.CarrierHTTP2, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer compat.Close()
	if routewire.CarrierTransport(compat) != routewire.DirectTransport {
		t.Fatal("explicit HTTP/2 selected QUIC despite TCP being available")
	}
}
