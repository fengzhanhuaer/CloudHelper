package main

import (
	"io"
	"net"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
)

func TestProbeExitPacerRespondsToDownstream(t *testing.T) {
	now := time.Unix(100, 0)
	p := probeExitTCPPacer{}
	p.update(now, false, false)
	start := p.bytesPerSecond
	// A small response and an idle flow should not build up unused sending credit.
	p.update(now.Add(time.Second), false, false)
	if p.bytesPerSecond != start {
		t.Fatalf("idle rate=%d, want %d", p.bytesPerSecond, start)
	}
	p.update(now.Add(2*time.Second), false, true)
	fast := p.bytesPerSecond
	if fast <= start {
		t.Fatalf("rate failed to grow with demand: %d (started at %d)", fast, start)
	}
	p.update(now.Add(2*time.Second+time.Millisecond), true, true)
	if p.bytesPerSecond >= fast {
		t.Fatalf("rate failed to slow when downstream backed up: %d (was %d)", p.bytesPerSecond, fast)
	}
	queued := 64 << 10
	p.recordSend(now, queued)
	if wait := p.wait(now.Add(10 * time.Second)); wait != 0 {
		t.Fatalf("an idle flow is still delayed: %s", wait)
	}
	p.recordSend(now.Add(10*time.Second), queued)
	if wait := p.wait(now.Add(10 * time.Second)); wait <= 0 || wait > time.Second {
		t.Fatalf("first write after idle did not limit the next burst: %s", wait)
	}
}

func TestProbeRelayReportsDownstreamQueuedBytesToUpstream(t *testing.T) {
	upRuntime := &probeVirtualRouterRuntime{cfg: probeVirtualRouterRuntimeConfig{localNodeID: "26", peerNodeID: "27"}}
	downRuntime := &probeVirtualRouterRuntime{cfg: probeVirtualRouterRuntimeConfig{localNodeID: "26", peerNodeID: "16"}}
	up := newProbeVirtualRouterFrameLink("relay-26-up", upRuntime, nil, nil)
	a, b := net.Pipe()
	defer b.Close()
	down := newProbeVirtualRouterFrameLink("relay-26-down", downRuntime, a, nil)
	defer stopProbeVirtualRouterFrameLink(up)
	defer stopProbeVirtualRouterFrameLink(down)
	packet := make([]byte, 1500)
	packet[0], packet[9] = 0x45, 6
	now := time.Unix(100, 0)
	reportProbeVirtualRouterRelayPressure(up, down, packet, now)
	if up.txControl.Len() != 0 {
		t.Fatal("empty downstream sent a pressure report")
	}
	for range probeVirtualRouterCarrierTXBufferFrames {
		if !down.carrier.tx.TryPush(probeVirtualRouterFrame{MainType: probeVirtualRouterFrameMainTypeIP, Data: make([]byte, 40)}) {
			t.Fatal("could not populate downstream queue with small packets")
		}
	}
	now = now.Add(probeRelayPressureSampleGap)
	reportProbeVirtualRouterRelayPressure(up, down, packet, now)
	if up.txControl.Len() != 0 {
		t.Fatal("small packets exceeded the pressure threshold by count only")
	}
	down.carrier.tx.Drain(nil)
	for range probeVirtualRouterCarrierTXBufferFrames * 3 / 4 {
		if !down.carrier.tx.TryPush(probeVirtualRouterFrame{MainType: probeVirtualRouterFrameMainTypeIP, Data: packet}) {
			t.Fatal("could not fill the downstream carrier")
		}
	}
	now = now.Add(probeRelayPressureSampleGap)
	reportProbeVirtualRouterRelayPressure(up, down, packet, now)
	frame, ok := up.txControl.TryPop()
	if !ok {
		t.Fatal("congested downstream did not send a report")
	}
	control, err := probeVirtualRouterFrameControl(frame, nil)
	if err != nil || len(control.Path) != 2 || control.Path[0] != "26" || control.Path[1] != "27" {
		t.Fatalf("expected authenticated adjacent path: %+v err=%v", control, err)
	}
	exit := &probeVirtualRouterRuntime{cfg: probeVirtualRouterRuntimeConfig{localNodeID: "27", peerNodeID: "26"}}
	if err := handleProbeVirtualRouterBusinessFrame(exit, nil, frame.MainType, frame.SubType, frame.Data, control.Path); err != nil || exit.peerTUNPressure.Load() == 0 {
		t.Fatalf("exit did not record pressure from node 26: %v", err)
	}
	reportProbeVirtualRouterRelayPressure(up, down, packet, now.Add(time.Millisecond))
	if up.txControl.Len() != 0 {
		t.Fatal("duplicate pressure reports were not rate-limited")
	}
	down.carrier.tx.Drain(nil)
	now = now.Add(probeRelayPressureSampleGap)
	reportProbeVirtualRouterRelayPressure(up, down, packet, now)
	if up.txControl.Len() != 0 {
		t.Fatal("the relay kept reporting after the downstream queue drained")
	}
	downRuntime.recordPeerTUNPressure(now, []string{"16", "26"})
	reportProbeVirtualRouterRelayPressure(up, down, packet, now.Add(probeRelayPressureSampleGap))
	if up.txControl.Len() != 1 {
		t.Fatal("the relay did not propagate a fresh report from the next hop")
	}
}

func TestProbeExitFlowsShareOneRateLimit(t *testing.T) {
	pacer := newProbeExitNodeLimiter()
	now := time.Unix(100, 0)
	if !pacer.AllowN(now, probeExitPacingBatch) || pacer.AllowN(now, probeExitPacingBatch) {
		t.Fatal("concurrent flows had independent burst allowances")
	}
	if pacer.AllowN(now.Add(time.Millisecond/2), probeExitPacingBatch) || !pacer.AllowN(now.Add(2*time.Millisecond), probeExitPacingBatch) {
		t.Fatal("shared budget did not refill at 500 Mbps")
	}
}

func TestProbeExitPacerAdaptsToFreshPeerReports(t *testing.T) {
	now := time.Unix(100, 0)
	p := probeExitTCPPacer{bytesPerSecond: 20_000_000}
	if !p.applyPeerPressure(now, now.UnixNano()) || p.bytesPerSecond != 18_750_000 {
		t.Fatal("fresh peer report must make a modest 6.25% rate reduction")
	}
	reduced := p.bytesPerSecond
	if !p.applyPeerPressure(now.Add(50*time.Millisecond), now.UnixNano()) || p.bytesPerSecond != reduced {
		t.Fatal("one peer report cut the send rate more than once")
	}
	if p.applyPeerPressure(now.Add(probeExitPeerReportTTL+time.Millisecond), now.UnixNano()) || p.bytesPerSecond != reduced {
		t.Fatal("stale peer pressure still affects the flow")
	}
	p.update(now.Add(probeExitPeerReportTTL+time.Millisecond), false, true)
	if p.bytesPerSecond <= reduced {
		t.Fatal("send rate did not recover after remote congestion ended")
	}
	if p.bytesPerSecond > reduced*9/8 {
		t.Fatal("the first recovery step was large enough to recreate a burst")
	}
}

func TestProbeExitPacerSustainedPressureRespectsNonCollapsingFloor(t *testing.T) {
	const floor = probeExitPacingMinimum
	if floor < 125_000 {
		t.Fatalf("pacing floor=%d B/s (< 1 Mbps); must not collapse below 1 Mbps", floor)
	}
	now := time.Unix(100, 0)
	p := probeExitTCPPacer{bytesPerSecond: probeExitPacingInitial}
	p.applyPeerPressure(now, now.UnixNano())
	if p.bytesPerSecond != probeExitPacingInitial {
		t.Fatal("a single report reduced the rate below its starting value")
	}
	for range 160 {
		now = now.Add(250 * time.Millisecond)
		p.applyPeerPressure(now, now.UnixNano())
	}
	if p.bytesPerSecond != floor {
		t.Fatalf("sustained remote pressure stopped at %d B/s, want %d B/s", p.bytesPerSecond, floor)
	}
	p.update(now, true, true)
	if p.bytesPerSecond != floor {
		t.Fatalf("local pressure changed the floor to %d B/s", p.bytesPerSecond)
	}
	recovery := now.Add(probeExitPeerReportTTL + time.Millisecond)
	if p.applyPeerPressure(recovery, now.UnixNano()) {
		t.Fatal("expired pressure still blocks rate recovery")
	}
	p.update(recovery, false, true)
	if p.bytesPerSecond <= floor {
		t.Fatal("rate did not recover after the pressure stopped")
	}
}

func TestProbeExitPacedConnBoundsBatchAtMinimumRate(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	link := channel.New(1, 1500, "")
	defer link.Close()
	c := &probeExitPacedConn{
		Conn:     a,
		netstack: &probeVirtualRouterExitNetstack{linkEP: link},
		closed:   make(chan struct{}),
		pacer:    probeExitTCPPacer{bytesPerSecond: probeExitPacingMinimum},
	}
	defer c.Close()
	if err := b.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 32<<10)
	done := make(chan error, 1)
	go func() {
		_, err := c.Write(payload)
		done <- err
	}()
	received := make([]byte, len(payload))
	n, err := b.Read(received)
	if err != nil || n != 16<<10 {
		t.Fatalf("first write delivered %d bytes, want 16 KiB bounded batch: %v", n, err)
	}
	if _, err := io.ReadFull(b, received[n:]); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestProbeExitPacedConnWaitsForItsOwnBackloggedShard(t *testing.T) {
	endpoint := channel.New(1, 1500, "")
	defer endpoint.Close()
	n := &probeVirtualRouterExitNetstack{linkEP: endpoint, doneCh: make(chan struct{})}
	newFlow := func() (*probeExitPacedConn, net.Conn) {
		a, b := net.Pipe()
		q := newProbeAdaptiveQueue[probeVirtualRouterExitNetstackOutputPacket](probeAdaptiveQueueOptions{
			InitialCapacity: probeExitPacingQueueHigh, MaxCapacity: probeExitPacingQueueHigh,
		})
		c := &probeExitPacedConn{Conn: a, netstack: n, shard: q, closed: make(chan struct{})}
		t.Cleanup(func() { c.Close(); b.Close() })
		return c, b
	}
	blocked, first := newFlow()
	healthy, second := newFlow()
	fill := func() {
		for blocked.shard.Len() < probeExitPacingQueueHigh {
			if !blocked.shard.TryPush(probeVirtualRouterExitNetstackOutputPacket{payload: []byte{1}}) {
				t.Fatal("failed to fill output shard")
			}
		}
	}
	write := func(c *probeExitPacedConn) <-chan error {
		done := make(chan error, 1)
		go func() { _, err := c.Write([]byte{1}); done <- err }()
		return done
	}
	fill()
	blockedDone := write(blocked)
	var b [1]byte
	first.SetReadDeadline(time.Now().Add(15 * time.Millisecond))
	if _, err := first.Read(b[:]); err == nil {
		t.Fatal("backlogged flow wrote before the output shard drained")
	}
	healthyDone := write(healthy)
	second.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := second.Read(b[:]); err != nil || <-healthyDone != nil {
		t.Fatalf("a healthy shard was stalled by the backlogged one: %v", err)
	}
	blocked.shard.Drain(nil)
	first.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := first.Read(b[:]); err != nil || <-blockedDone != nil {
		t.Fatalf("backlogged flow did not resume: %v", err)
	}
	fill()
	closing := write(blocked)
	blocked.Close()
	select {
	case err := <-closing:
		if err == nil {
			t.Fatal("closed connection accepted data")
		}
	case <-time.After(time.Second):
		t.Fatal("closing a flow did not wake the backpressure wait")
	}
}

func TestProbeTUNPressureOnlyAppliesToTheAuthenticatedNeighbor(t *testing.T) {
	now := time.Unix(100, 0)
	rt := &probeVirtualRouterRuntime{cfg: probeVirtualRouterRuntimeConfig{localNodeID: "27", peerNodeID: "26"}}
	record := func(path ...string) { rt.recordPeerTUNPressure(now, path) }
	record("14", "26", "27")
	record("16", "27")
	record("27", "26")
	if rt.peerTUNPressure.Load() != 0 {
		t.Fatal("a report without the direct peer path changed the pacing state")
	}
	record("26", "27")
	if rt.peerTUNPressure.Load() != now.UnixNano() {
		t.Fatal("the authenticated peer's report was lost")
	}
	rt.recordPeerTUNPressure(now.Add(time.Millisecond), []string{"26", "27"})
	if rt.peerTUNPressure.Load() != now.UnixNano() {
		t.Fatal("duplicate rapid reports from the same peer took effect")
	}
}

func TestProbeExitPacerRecoversPromptlyFromLowRate(t *testing.T) {
	now := time.Unix(100, 0)
	p := probeExitTCPPacer{bytesPerSecond: probeExitPacingMinimum, lastPeerReport: now.UnixNano(), nextGrowth: now.Add(probeExitPeerReportTTL)}
	now = now.Add(probeExitPeerReportTTL)
	// Within 1 second (10 growth ticks) of pressure clearing, the flow should recover
	// well past the 10 kbps floor even during the peer-recovery window.
	for range 10 {
		p.update(now, false, true)
		now = now.Add(probeExitPacingGrowth)
	}
	if p.bytesPerSecond < 256<<10 {
		t.Fatalf("throttled flow recovered too slowly: %d B/s after 1s, want >= 256 KB/s", p.bytesPerSecond)
	}
}

func TestProbeExitPacedConnDoesNotCollapseOnHighRTTWriteWait(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	link := channel.New(16, 1500, "")
	defer link.Close()
	q := newProbeAdaptiveQueue[probeVirtualRouterExitNetstackOutputPacket](probeAdaptiveQueueOptions{
		InitialCapacity: probeExitPacingQueueHigh, MaxCapacity: probeExitPacingQueueHigh,
	})
	c := &probeExitPacedConn{
		Conn:     a,
		netstack: &probeVirtualRouterExitNetstack{linkEP: link},
		shard:    q,
		closed:   make(chan struct{}),
	}
	defer c.Close()

	done := make(chan error, 1)
	go func() {
		payload := make([]byte, probeExitPacingBatch*2)
		_, err := c.Write(payload)
		done <- err
	}()
	// Delay draining the first chunk past probeExitWriteBlockedThreshold to
	// simulate normal high-RTT TCP ACK wait while the output queue stays empty.
	time.Sleep(probeExitWriteBlockedThreshold + 20*time.Millisecond)
	buf := make([]byte, probeExitPacingBatch*2)
	if _, err := io.ReadFull(b, buf); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c.pacer.bytesPerSecond < probeExitPacingInitial {
		t.Fatalf("high-RTT TCP write wait slashed pacer to %d B/s, want >= %d B/s", c.pacer.bytesPerSecond, probeExitPacingInitial)
	}
}

func TestSelectCarrierForFramePrefersLessBackloggedSlot(t *testing.T) {
	a0, b0 := net.Pipe()
	defer a0.Close()
	defer b0.Close()
	a1, b1 := net.Pipe()
	defer a1.Close()
	defer b1.Close()
	link := newProbeVirtualRouterFrameLink("test-slot-balance", nil, nil, nil)
	defer stopProbeVirtualRouterFrameLink(link)
	c0 := &probeVirtualRouterPhysicalCarrier{
		slot: 0,
		conn: a0,
		tx:   newProbeVirtualRouterFrameQueue(probeAdaptiveQueueOptions{InitialCapacity: 8, MaxCapacity: 16}),
		done: make(chan struct{}),
	}
	c1 := &probeVirtualRouterPhysicalCarrier{
		slot: 1,
		conn: a1,
		tx:   newProbeVirtualRouterFrameQueue(probeAdaptiveQueueOptions{InitialCapacity: 8, MaxCapacity: 16}),
		done: make(chan struct{}),
	}
	link.mu.Lock()
	link.carriers[0] = c0
	link.carriers[1] = c1
	link.nextFlowSlot = 0
	link.mu.Unlock()
	// Backlog slot 0 so a new flow avoids it even though nextFlowSlot is 0.
	if !c0.tx.TryPush(probeVirtualRouterFrame{MainType: probeVirtualRouterFrameMainTypeIP, Data: []byte{1, 2, 3}}) {
		t.Fatal("failed to backlog carrier slot 0")
	}
	frame := probeVirtualRouterFrame{
		MainType: probeVirtualRouterFrameMainTypeIP,
		SubType:  probeVirtualRouterIPSubTypeIPv4,
		Data:     buildProbeVirtualRouterTestTCPPacket(t, "198.18.0.7", "198.18.4.52", 45123, 80),
	}
	chosen, err := link.selectCarrierForFrame(frame)
	if err != nil {
		t.Fatalf("selectCarrierForFrame: %v", err)
	}
	if chosen.slot != 1 {
		t.Fatalf("chosen slot=%d, want 1 (less backlogged)", chosen.slot)
	}
}

func TestProbeExitPacedConnBackpressuresOnPeerFrameLinkTX(t *testing.T) {
	endpoint := channel.New(16, 1500, "")
	defer endpoint.Close()
	peerLink := newProbeVirtualRouterFrameLink("test-peer-tx-bp", nil, nil, nil)
	defer stopProbeVirtualRouterFrameLink(peerLink)
	rt := &probeVirtualRouterRuntime{}
	rt.activeFrameLink.Store(peerLink)
	a, b := net.Pipe()
	defer b.Close()
	q := newProbeAdaptiveQueue[probeVirtualRouterExitNetstackOutputPacket](probeAdaptiveQueueOptions{
		InitialCapacity: probeExitPacingQueueHigh, MaxCapacity: probeExitPacingQueueHigh,
	})
	c := &probeExitPacedConn{
		Conn:     a,
		netstack: &probeVirtualRouterExitNetstack{linkEP: endpoint, doneCh: make(chan struct{})},
		shard:    q,
		peer:     rt,
		closed:   make(chan struct{}),
	}
	defer c.Close()
	for i := 0; i < probeExitPacingQueueHigh; i++ {
		if !peerLink.tx.TryPush(probeVirtualRouterFrame{MainType: probeVirtualRouterFrameMainTypeIP, Data: []byte{1}}) {
			t.Fatalf("failed to push frame %d into peerLink.tx", i)
		}
	}
	if !c.outputQueueAbove(probeExitPacingQueueHigh - 1) {
		t.Fatal("outputQueueAbove did not detect peer frameLink.tx backlog")
	}
	peerLink.tx.Drain(nil)
	if c.outputQueueAbove(probeExitPacingQueueLow) {
		t.Fatal("outputQueueAbove stayed true after peer frameLink.tx drained")
	}
}

func TestProbeVirtualRouterIPv4HasTransportPort(t *testing.T) {
	tcpPkt := buildProbeVirtualRouterTestTCPPacket(t, "198.18.0.7", "198.18.4.52", 45123, 443)
	if !probeVirtualRouterIPv4HasTransportPort(tcpPkt) {
		t.Fatal("valid TCP packet rejected")
	}
	zeroPort := append([]byte(nil), tcpPkt...)
	zeroPort[22], zeroPort[23] = 0, 0
	if probeVirtualRouterIPv4HasTransportPort(zeroPort) {
		t.Fatal("zero destination port accepted")
	}
	icmp := make([]byte, 28)
	icmp[0], icmp[9] = 0x45, 1
	if probeVirtualRouterIPv4HasTransportPort(icmp) {
		t.Fatal("ICMP packet treated as TCP/UDP transport")
	}
}

func TestProbeExitPacedConnDrainTimeoutMatchesCarrierBudget(t *testing.T) {
	if probeExitPacingDrainTimeout < probeVirtualRouterFrameWriteTimeout {
		t.Fatalf("drain timeout=%s, want >= %s so slow mobile/QUIC links do not abort mid-download", probeExitPacingDrainTimeout, probeVirtualRouterFrameWriteTimeout)
	}
	endpoint := channel.New(1, 1500, "")
	defer endpoint.Close()
	q := newProbeAdaptiveQueue[probeVirtualRouterExitNetstackOutputPacket](probeAdaptiveQueueOptions{
		InitialCapacity: probeExitPacingQueueHigh, MaxCapacity: probeExitPacingQueueHigh,
	})
	for q.Len() < probeExitPacingQueueHigh {
		if !q.TryPush(probeVirtualRouterExitNetstackOutputPacket{payload: []byte{1}}) {
			t.Fatal("failed to fill output shard")
		}
	}
	a, b := net.Pipe()
	defer b.Close()
	c := &probeExitPacedConn{
		Conn:         a,
		netstack:     &probeVirtualRouterExitNetstack{linkEP: endpoint, doneCh: make(chan struct{})},
		shard:        q,
		closed:       make(chan struct{}),
		drainTimeout: 30 * time.Millisecond,
	}
	defer c.Close()
	if _, err := c.Write([]byte{1}); err != errProbeAdaptiveQueueFull {
		t.Fatalf("stuck queue write err=%v, want %v", err, errProbeAdaptiveQueueFull)
	}
}
