//go:build windows

package main

import "testing"

func TestWindowsProcessCountAvailable(t *testing.T) {
	procCount, procOK := readProcessCount()
	if !procOK || procCount <= 0 {
		t.Fatalf("unexpected process count: count=%d ok=%t", procCount, procOK)
	}
	tcpCount, tcpOK, udpCount, udpOK := readConnectionCounts()
	if tcpOK && tcpCount < 0 {
		t.Fatalf("unexpected negative TCP count: %d", tcpCount)
	}
	if udpOK && udpCount < 0 {
		t.Fatalf("unexpected negative UDP count: %d", udpCount)
	}
	t.Logf("windows telemetry: tcp=(%d,%t) udp=(%d,%t) procs=%d", tcpCount, tcpOK, udpCount, udpOK, procCount)
}
