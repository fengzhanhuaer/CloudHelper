package main

import (
	"strings"
	"testing"
	"time"
)

func TestNetworkRateSamplerComputesAndHandlesResets(t *testing.T) {
	var sampler networkRateSampler
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	if rx, tx, ok := sampler.sample(1000, 2000, true, base); ok || rx != 0 || tx != 0 {
		t.Fatalf("first sample=(%d,%d,%t), want (0,0,false)", rx, tx, ok)
	}
	if rx, tx, ok := sampler.sample(6000, 12000, true, base.Add(5*time.Second)); !ok || rx != 1000 || tx != 2000 {
		t.Fatalf("second sample=(%d,%d,%t), want (1000,2000,true)", rx, tx, ok)
	}
	// Very fast subsequent call reuses cached rate without clobbering baseline.
	if rx, tx, ok := sampler.sample(6100, 12100, true, base.Add(5*time.Second+50*time.Millisecond)); !ok || rx != 1000 || tx != 2000 {
		t.Fatalf("fast sample=(%d,%d,%t), want cached (1000,2000,true)", rx, tx, ok)
	}
	// Counter reset clears rate instead of overflowing.
	if rx, tx, ok := sampler.sample(500, 500, true, base.Add(10*time.Second)); ok || rx != 0 || tx != 0 {
		t.Fatalf("reset sample=(%d,%d,%t), want (0,0,false)", rx, tx, ok)
	}
	// Next valid delta resumes reporting.
	if rx, tx, ok := sampler.sample(2500, 4500, true, base.Add(12*time.Second)); !ok || rx != 1000 || tx != 2000 {
		t.Fatalf("post-reset sample=(%d,%d,%t), want (1000,2000,true)", rx, tx, ok)
	}
}

func TestParseProcNetSockstatAndTableFallback(t *testing.T) {
	v4 := strings.NewReader("" +
		"sockets: used 412\n" +
		"TCP: inuse 23 orphan 0 tw 5 alloc 28 mem 2\n" +
		"UDP: inuse 7 mem 1\n" +
		"UDPLITE: inuse 0\n")
	t4, t4OK, u4, u4OK := parseProcNetSockstat(v4)
	if !t4OK || t4 != 23 || !u4OK || u4 != 7 {
		t.Fatalf("v4=(%d,%t,%d,%t), want (23,true,7,true)", t4, t4OK, u4, u4OK)
	}

	v6 := strings.NewReader("" +
		"TCP6: inuse 11\n" +
		"UDP6: inuse 4\n")
	t6, t6OK, u6, u6OK := parseProcNetSockstat(v6)
	if !t6OK || t6 != 11 || !u6OK || u6 != 4 {
		t.Fatalf("v6=(%d,%t,%d,%t), want (11,true,4,true)", t6, t6OK, u6, u6OK)
	}

	table := strings.NewReader("" +
		"  sl  local_address rem_address   st tx_queue rx_queue\n" +
		"   0: 0100007F:1F90 00000000:0000 0A 00000000:00000000\n" +
		"   1: 0100007F:2382 00000000:0000 0A 00000000:00000000\n")
	if count, ok := countProcNetTableLines(table); !ok || count != 2 {
		t.Fatalf("table=(%d,%t), want (2,true)", count, ok)
	}

	if got := countNumericDirNames([]string{"1", "42", "self", "net", "123a", "999"}); got != 3 {
		t.Fatalf("numeric dir count=%d, want 3", got)
	}
}
