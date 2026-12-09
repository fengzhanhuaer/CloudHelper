package main

import (
	"testing"
)

func TestParseUnixTracerouteOutput(t *testing.T) {
	sample := `traceroute to 1.1.1.1 (1.1.1.1), 30 hops max, 60 byte packets
 1  192.168.1.1  0.412 ms  0.388 ms
 2  * *
 3  202.97.33.1  10.200 ms  *
 4  59.43.188.1  18.500 ms  19.500 ms
 5  1.1.1.1  32.100 ms  32.300 ms
`
	hops := parseUnixTracerouteOutput(sample)
	if len(hops) != 5 {
		t.Fatalf("expected 5 hops, got %d: %+v", len(hops), hops)
	}
	if hops[0].IP != "192.168.1.1" || hops[0].LatencyMS != 0.4 || hops[0].LossPercent != 0 {
		t.Fatalf("unexpected hop 1: %+v", hops[0])
	}
	if !hops[1].Timeout || hops[1].IP != "" || hops[1].LossPercent != 100 {
		t.Fatalf("unexpected hop 2: %+v", hops[1])
	}
	if hops[2].IP != "202.97.33.1" || hops[2].LossPercent != 50 {
		t.Fatalf("unexpected hop 3: %+v", hops[2])
	}
	finalHops, reached, totalLat := finalizeProbeRouteProbeHops(hops, "1.1.1.1")
	if !reached || len(finalHops) != 5 || totalLat != 32.2 {
		t.Fatalf("unexpected finalized hops: reached=%v len=%d total=%.2f", reached, len(finalHops), totalLat)
	}
}

func TestParseWindowsTracertOutput(t *testing.T) {
	sample := `Tracing route to 1.1.1.1 over a maximum of 30 hops

  1    <1 ms    <1 ms    <1 ms  192.168.1.1
  2     *        *        *     Request timed out.
  3    12 ms    14 ms     *     202.97.33.1
  4    30 ms    32 ms    31 ms  1.1.1.1

Trace complete.
`
	hops := parseWindowsTracertOutput(sample)
	if len(hops) != 4 {
		t.Fatalf("expected 4 hops, got %d: %+v", len(hops), hops)
	}
	if hops[0].IP != "192.168.1.1" || hops[0].LatencyMS != 0.5 {
		t.Fatalf("unexpected hop 1: %+v", hops[0])
	}
	if !hops[1].Timeout || hops[1].LossPercent != 100 {
		t.Fatalf("unexpected hop 2: %+v", hops[1])
	}
	if hops[2].IP != "202.97.33.1" || hops[2].LatencyMS != 13 || hops[2].LossPercent < 33 || hops[2].LossPercent > 34 {
		t.Fatalf("unexpected hop 3: %+v", hops[2])
	}
	if hops[3].IP != "1.1.1.1" || hops[3].LatencyMS != 31 {
		t.Fatalf("unexpected hop 4: %+v", hops[3])
	}
}

func TestParseLinuxTracepathAndMTROutput(t *testing.T) {
	tpSample := ` 1?: [LOCALHOST]                      pmtu 1500
 1:  192.168.1.1                                           0.420ms
 2:  no reply
 3:  1.1.1.1                                              24.800ms reached
`
	tpHops := parseLinuxTracepathOutput(tpSample)
	if len(tpHops) != 3 || tpHops[0].IP != "192.168.1.1" || !tpHops[1].Timeout || tpHops[2].IP != "1.1.1.1" {
		t.Fatalf("unexpected tracepath hops: %+v", tpHops)
	}

	mtrSample := `HOST: node1                      Loss%   Snt   Last   Avg  Best  Wrst StDev
  1.|-- 192.168.1.1               0.0%     2    0.4   0.4   0.4   0.5   0.0
  2.|-- ???                      100.0     2    0.0   0.0   0.0   0.0   0.0
  3.|-- 1.1.1.1                   0.0%     2   22.1  22.5  22.1  22.9   0.4
`
	mtrHops := parseMTROutput(mtrSample)
	if len(mtrHops) != 3 || mtrHops[0].IP != "192.168.1.1" || !mtrHops[1].Timeout || mtrHops[2].LatencyMS != 22.5 {
		t.Fatalf("unexpected mtr hops: %+v", mtrHops)
	}
}

func TestFinalizeRouteProbeTrimsTrailingTimeouts(t *testing.T) {
	hops := []probeRouteProbeHop{
		{Hop: 1, IP: "10.0.0.1", LatencyMS: 1.0},
		{Hop: 2, IP: "202.97.33.1", LatencyMS: 10.0},
		{Hop: 3, Timeout: true, LatencyMS: -1, LossPercent: 100},
		{Hop: 4, Timeout: true, LatencyMS: -1, LossPercent: 100},
		{Hop: 5, Timeout: true, LatencyMS: -1, LossPercent: 100},
		{Hop: 6, Timeout: true, LatencyMS: -1, LossPercent: 100},
		{Hop: 7, Timeout: true, LatencyMS: -1, LossPercent: 100},
	}
	finalHops, reached, totalLat := finalizeProbeRouteProbeHops(hops, "8.8.8.8")
	if reached || len(finalHops) != 5 || totalLat != 10.0 {
		t.Fatalf("expected 5 trimmed hops (2 responding + 3 trailing timeouts), got reached=%v len=%d total=%.2f", reached, len(finalHops), totalLat)
	}
}
