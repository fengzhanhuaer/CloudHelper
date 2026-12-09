package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestProbeExitTrafficSamplesTCPAndUDPForSameTarget(t *testing.T) {
	store := newProbeExitTrafficStore(4)
	for _, network := range []string{"tcp", "udp"} {
		key := probeExitTrafficDestination(probeVirtualRouterExitTarget{Host: "Example.NET.", IsDomain: true}, exitTrafficTestAddress(network))
		if key.domain != "example.net" || key.ip != "192.0.2.4" {
			t.Fatalf("destination = %+v", key)
		}
		row := store.open(key)
		up := probeExitTrafficWriter{Writer: io.Discard, counter: &row.up}
		down := probeExitTrafficWriter{Writer: io.Discard, counter: &row.down}
		_, _ = io.Copy(up, bytes.NewReader(make([]byte, 64)))
		_, _ = down.Write(make([]byte, 128))
		store.close(row)
	}
	store.sample(2 * time.Second)
	items := store.snapshot()
	if len(items) != 1 {
		t.Fatalf("items = %+v, want one target", items)
	}
	got := items[0]
	if got.DownBytes != 256 || got.UpBytes != 128 || got.DownBytesPerSec != 128 || got.UpBytesPerSec != 64 {
		t.Fatalf("unexpected sample: %+v", got)
	}
	store.sample(2 * time.Second)
	got = store.snapshot()[0]
	if got.UpBytesPerSec != 0 || got.DownBytesPerSec != 0 || got.DownBytes != 256 || got.UpBytes != 128 {
		t.Fatalf("idle period changed totals or left stale rates: %+v", got)
	}
}

func TestProbeExitTrafficKeepsTotalsWhenCapacityIsReached(t *testing.T) {
	store := newProbeExitTrafficStore(1)
	first := store.open(probeExitTrafficKey{domain: "first.test"})
	first.down.Add(100)
	store.sample(time.Second)
	overflow := store.open(probeExitTrafficKey{domain: "second.test"})
	overflow.up.Add(50)
	store.close(overflow)
	store.close(first)
	next := store.open(probeExitTrafficKey{ip: "192.0.2.5"})
	next.down.Add(40)
	store.sample(time.Second)
	items := store.snapshot()
	if len(items) != 2 || items[0].IP != "192.0.2.5" || items[0].DownBytes != 40 {
		t.Fatalf("unexpected tracked destinations: %+v", items)
	}
	other := items[1]
	if !other.Other || other.DownBytes != 100 || other.UpBytes != 50 || other.DownBytesPerSec != 0 || other.UpBytesPerSec != 50 {
		t.Fatalf("overflow counters or rates are incorrect: %+v", other)
	}
}

func TestProbeExitTrafficCountsBothTCPRelayDirections(t *testing.T) {
	client, inbound := net.Pipe()
	outbound, remote := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = inbound.Close()
		_ = outbound.Close()
		_ = remote.Close()
	})
	for _, conn := range []net.Conn{client, inbound, outbound, remote} {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	}
	entry := &probeExitTrafficEntry{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		relayProbeVirtualRouterExitTCPConns(inbound, outbound, entry)
	}()
	transfer := func(from, to net.Conn, data string) {
		t.Helper()
		written := make(chan error, 1)
		go func() {
			_, err := io.WriteString(from, data)
			written <- err
		}()
		got := make([]byte, len(data))
		if _, err := io.ReadFull(to, got); err != nil || string(got) != data {
			t.Fatalf("relay returned %q, error %v", got, err)
		}
		if err := <-written; err != nil {
			t.Fatal(err)
		}
	}
	transfer(client, remote, "request")
	transfer(remote, client, "response")
	_ = client.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("relay did not stop after the connection closed")
	}
	if got := entry.row(); got.UpBytes != 7 || got.DownBytes != 8 {
		t.Fatalf("relay counters = %+v, want up=7 down=8", got)
	}
}

func TestProbeExitTrafficEndpointRequiresSession(t *testing.T) {
	mux := setupProbeLocalConsoleTest(t)
	const path = "/local/api/virtual_router/exit_traffic"
	if resp := doProbeLocalRequest(t, mux, http.MethodGet, path, nil); resp.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", resp.Code)
	}
	cookie := registerAndLoginProbeLocal(t, mux, "admin", "secret1234")
	resp := doProbeLocalRequest(t, mux, http.MethodGet, path, nil, cookie)
	if resp.Code != http.StatusOK || resp.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("authenticated status = %d, headers = %v", resp.Code, resp.Header())
	}
	if _, ok := decodeProbeLocalJSON(t, resp)["items"].([]any); !ok {
		t.Fatalf("items array missing: %s", resp.Body)
	}
}

func exitTrafficTestAddress(network string) net.Addr {
	ip := net.IPv4(192, 0, 2, 4)
	if network == "tcp" {
		return &net.TCPAddr{IP: ip, Port: 443}
	}
	return &net.UDPAddr{IP: ip, Port: 443}
}
