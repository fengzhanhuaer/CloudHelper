package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProbeNetworkMonitorLatencyDoesNotParseRunDuration(t *testing.T) {
	for _, output := range []string{
		"1 packets transmitted, 0 received, 100% packet loss, time 0ms",
		"From 192.0.2.1 icmp_seq=1 Destination Host Unreachable\n1 packets transmitted, 0 received, +1 errors, 100% packet loss, time 3000ms",
		"Request timed out.\nPackets: Sent = 1, Received = 0, Lost = 1 (100% loss)",
		"ping: socket: Operation not permitted",
	} {
		if latency, ok := parseProbeNetworkMonitorLatency(output); ok {
			t.Errorf("failed ping became a successful RTT (%v): %q", latency, output)
		}
	}
}

func TestProbeNetworkMonitorLatencyReplyFormats(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		want         float64
	}{
		{"linux", "64 bytes from 192.0.2.1: icmp_seq=1 ttl=64 time=12.3 ms\n1 packets transmitted, 1 received, 0% packet loss, time 0ms", 12.3},
		{"busybox", "64 bytes from 192.0.2.1: seq=0 ttl=64 time=0.123 ms", 0.123},
		{"windows sub-ms", "Reply from 192.0.2.1: bytes=32 time<1ms TTL=64", 1},
		{"localized windows", "来自 192.0.2.1 的回复: 字节=32 时间=18ms TTL=64", 18},
		{"localized summary", "最短 = 1ms，最长 = 3ms，平均 = 2ms", 2},
		{"decimal comma", "64 bytes from 192.0.2.1: time=12,5 ms", 12.5},
		{"zero RTT", "64 bytes from 192.0.2.1: time=0 ms", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if latency, ok := parseProbeNetworkMonitorLatency(tc.output); !ok || latency != tc.want {
				t.Fatalf("latency=%v ok=%v want=%v", latency, ok, tc.want)
			}
		})
	}
}

func TestProbeNetworkMonitorTargetNormalizationByProtocol(t *testing.T) {
	if got, err := normalizeProbeNetworkMonitorTargetsForProtocol("icmp", []string{"1.1.1.1", "Example.COM"}); err != nil || len(got) != 2 || got[1] != "example.com" {
		t.Fatalf("icmp normalize=%v err=%v", got, err)
	}
	if got, err := normalizeProbeNetworkMonitorTargetsForProtocol("tcp", []string{"1.1.1.1:443", "tcp://Example.COM:80"}); err != nil || len(got) != 2 || got[1] != "example.com:80" {
		t.Fatalf("tcp normalize=%v err=%v", got, err)
	}
	if _, err := normalizeProbeNetworkMonitorTargetsForProtocol("tcp", []string{"1.1.1.1"}); err == nil {
		t.Fatal("expected tcp target without port to fail")
	}
	if got, err := normalizeProbeNetworkMonitorTargetsForProtocol("udp", []string{"8.8.8.8:53"}); err != nil || len(got) != 1 || got[0] != "8.8.8.8:53" {
		t.Fatalf("udp normalize=%v err=%v", got, err)
	}
	if got, err := normalizeProbeNetworkMonitorTargetsForProtocol("http", []string{"example.com/health"}); err != nil || len(got) != 1 || got[0] != "https://example.com/health" {
		t.Fatalf("http normalize=%v err=%v", got, err)
	}
}

func TestProbeNetworkMonitorTCPUDPHTTPProbes(t *testing.T) {
	// TCP local listener
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("tcp listen unavailable in sandbox: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = c.Close()
		}
	}()
	tcpRes := probeNetworkMonitorTargetWithProtocol("tcp", ln.Addr().String(), 2, 1000)
	if tcpRes.Protocol != "tcp" || tcpRes.Sent != 2 || tcpRes.Received != 2 || tcpRes.LossPercent != 0 {
		t.Fatalf("unexpected tcp result: %+v", tcpRes)
	}

	// UDP local echo listener
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("udp listen failed: %v", err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 256)
		for {
			n, addr, readErr := pc.ReadFrom(buf)
			if readErr != nil {
				return
			}
			_, _ = pc.WriteTo(buf[:n], addr)
		}
	}()
	udpRes := probeNetworkMonitorTargetWithProtocol("udp", pc.LocalAddr().String(), 2, 1000)
	if udpRes.Protocol != "udp" || udpRes.Sent != 2 || udpRes.Received != 2 || udpRes.LossPercent != 0 {
		t.Fatalf("unexpected udp result: %+v", udpRes)
	}

	// HTTP local test server (rejects HEAD with 405 to test GET fallback too)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	httpRes := probeNetworkMonitorTargetWithProtocol("http", srv.URL, 2, 1000)
	if httpRes.Protocol != "http" || httpRes.Sent != 2 || httpRes.Received != 2 || httpRes.LossPercent != 0 {
		t.Fatalf("unexpected http result: %+v", httpRes)
	}
}
