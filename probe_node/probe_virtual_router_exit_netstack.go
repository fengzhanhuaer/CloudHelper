package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudhelper/probe_node/internal/tcpwindow"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

const (
	probeVirtualRouterExitNetstackNICID        = tcpip.NICID(1)
	probeVirtualRouterExitNetstackQueueSize    = 4096
	probeVirtualRouterExitNetstackMTU          = 1500
	probeVirtualRouterExitNetstackTCPWindow    = 1 << 20
	probeVirtualRouterExitNetstackTCPInflight  = 512
	probeVirtualRouterExitNetstackOutputShards = 8
	// Each TCP flow stays on one shard, so capacity must absorb a slow carrier
	// write while preserving per-flow packet order.
	probeVirtualRouterExitNetstackOutputShardQueuePackets   = 1024
	probeVirtualRouterExitNetstackOutputShardInitialPackets = 32
	probeVirtualRouterExitNetstackTCPBufferDefault          = tcpwindow.InitialBuffer
	probeVirtualRouterExitNetstackTCPBufferMax              = tcpwindow.MaxBuffer
	probeVirtualRouterExitTCPRelayCopyBufferBytes           = 64 << 10
	probeVirtualRouterExitDialTimeout                       = 12 * time.Second
	probeVirtualRouterExitUDPIdleTimeout                    = 90 * time.Second
	probeVirtualRouterExitICMPTimeout                       = 5 * time.Second
)

type probeVirtualRouterExitNetstack struct {
	gateway              bool
	stack                *stack.Stack
	linkEP               *channel.Endpoint
	outputDispatch       []*probeAdaptiveQueue[probeVirtualRouterExitNetstackOutputPacket]
	cancel               context.CancelFunc
	doneCh               chan struct{}
	closeOnce            sync.Once
	closed               atomic.Bool
	outputEnqueued       atomic.Uint64
	outputForwarded      atomic.Uint64
	outputDropped        atomic.Uint64
	outputQueueFull      atomic.Uint64
	outputQueueWaits     atomic.Uint64
	outputQueueRecovered atomic.Uint64
	outputPacingPauses   atomic.Uint64
	peerPressureApplied  atomic.Uint64
}

type probeVirtualRouterExitNetstackOutputPacket struct {
	payload []byte
	dstIP   string
	path    []string
	control []byte
}

type probeVirtualRouterExitNetstackSnapshot struct {
	Running                  bool
	MTU                      int
	OutputShards             int
	OutputQueueDepth         int
	OutputQueueCapacity      int
	OutputShardPeakDepth     int
	OutputShardCapacityLimit int
	OutputEnqueued           uint64
	OutputForwarded          uint64
	OutputDropped            uint64
	OutputQueueFull          uint64
	OutputQueueWaits         uint64
	OutputQueueRecovered     uint64
	OutputPacingPauses       uint64
	PeerPressureApplied      uint64
	TCPNoDelay               bool
	TCPBufferDefault         int
	TCPBufferMax             int
}

var probeVirtualRouterExitNetstackState = struct {
	mu     sync.Mutex
	runner *probeVirtualRouterExitNetstack
}{}

var probeVirtualRouterExitNetstackRunner atomic.Pointer[probeVirtualRouterExitNetstack]

var errProbeVirtualRouterExitNetstackOutputQueueFull = errors.New("exit response dispatch queue full")

var probeVirtualRouterSendICMPEcho = sendProbeVirtualRouterICMPEcho
var probeVirtualRouterExitLookupIPv4 = lookupProbeVirtualRouterExitSystemIPv4s
var probeVirtualRouterExitDialTargetTCP = dialProbeVirtualRouterProductExitTCP
var probeVirtualRouterExitDialTargetUDP = dialProbeVirtualRouterProductExitUDP

func probeVirtualRouterIPv4HasTransportPort(packet []byte) bool {
	if len(packet) < 24 || packet[0]>>4 != 4 {
		return false
	}
	ihl := int(packet[0]&0x0F) * 4
	if ihl < 20 || len(packet) < ihl+4 {
		return false
	}
	proto := packet[9]
	if proto != 6 && proto != 17 {
		return false
	}
	return binary.BigEndian.Uint16(packet[ihl+2:ihl+4]) != 0
}

func handleProbeVirtualRouterFakeIPExitPacket(runtime *probeVirtualRouterRuntime, link *probeVirtualRouterFrameLink, packet []byte, path []string) bool {
	dstIP := probeVirtualRouterIPv4Destination(packet)
	entry, fakeIP, ok := currentProbeVirtualRouterExitEntryForDestinationIP(dstIP, runtime)
	if !ok && probeVirtualRouterGenericExitPath(runtime, path) {
		if probeVirtualRouterIPInCurrentFakeCIDR(dstIP) {
			entry, ok = currentProbeVirtualRouterStoredFakeIPEntryByIPWithControllerRefresh(dstIP)
			fakeIP = true
		} else if probeVirtualRouterGenericExitIP(dstIP) {
			entry = probeVirtualRouterFakeIPEntry{Domain: dstIP, FakeIP: dstIP, Action: "probe_exit", ExitNodeID: currentProbeVirtualRouterLocalNodeIDForRuntime(runtime)}
			ok = true
		}
	}
	if !ok {
		return false
	}
	if fakeIP && len(packet) >= 28 && packet[9] == 1 && handleProbeVirtualRouterFakeIPExitICMPEchoRequest(runtime, link, packet, path, entry) {
		return true
	}
	if !probeVirtualRouterIPv4HasTransportPort(packet) {
		return false
	}
	runner, err := currentProbeVirtualRouterExitNetstack()
	if err != nil {
		recordProbeVirtualRouterRuntimeDeliveryError(runtime, err)
		log.Printf("probe virtual router fake ip exit netstack unavailable: route=%s dst=%s err=%v", probeVirtualRouterRuntimeLogRouteID(runtime), dstIP, err)
		return false
	}
	if err := runner.InjectOwned(packet); err != nil {
		recordProbeVirtualRouterRuntimeDeliveryError(runtime, err)
		info, _ := probeVirtualRouterParseTCPUDPLogInfo(packet)
		log.Printf("probe virtual router fake ip exit inject failed: route=%s proto=%s src=%s:%d dst=%s:%d domain=%s err=%v", probeVirtualRouterRuntimeLogRouteID(runtime), info.Protocol, info.SourceIP, info.SourcePort, info.DestinationIP, info.DestinationPort, strings.TrimSpace(entry.Domain), err)
		return false
	}
	return true
}

func currentProbeVirtualRouterExitEntryForDestinationIP(dstIP string, runtime *probeVirtualRouterRuntime) (probeVirtualRouterFakeIPEntry, bool, bool) {
	localNodeID := currentProbeVirtualRouterLocalNodeIDForRuntime(runtime)
	if probeVirtualRouterIPInCurrentFakeCIDR(dstIP) {
		if entry, ok := currentProbeVirtualRouterFakeIPEntryByIPWithControllerRefresh(dstIP); ok {
			return entry, true, probeVirtualRouterFakeIPEntryAllowsExitNode(entry, localNodeID)
		}
	}
	rule, ok := currentProbeVirtualRouterRouteRuleForIP(dstIP)
	if !ok || !probeVirtualRouterRuleAllowsExitNode(rule, localNodeID) {
		return probeVirtualRouterFakeIPEntry{}, false, false
	}
	return probeVirtualRouterFakeIPEntry{
		Domain:     strings.TrimSpace(dstIP),
		FakeIP:     strings.TrimSpace(dstIP),
		Action:     "probe_exit",
		ExitNodeID: localNodeID,
		RuleID:     strings.TrimSpace(rule.ID),
	}, false, true
}

func currentProbeVirtualRouterExitNetstack() (*probeVirtualRouterExitNetstack, error) {
	if runner := probeVirtualRouterExitNetstackRunner.Load(); runner != nil && !runner.closed.Load() {
		return runner, nil
	}
	probeVirtualRouterExitNetstackState.mu.Lock()
	defer probeVirtualRouterExitNetstackState.mu.Unlock()
	if probeVirtualRouterExitNetstackState.runner != nil && !probeVirtualRouterExitNetstackState.runner.closed.Load() {
		probeVirtualRouterExitNetstackRunner.Store(probeVirtualRouterExitNetstackState.runner)
		return probeVirtualRouterExitNetstackState.runner, nil
	}
	runner, err := newProbeVirtualRouterExitNetstack()
	if err != nil {
		return nil, err
	}
	probeVirtualRouterExitNetstackState.runner = runner
	probeVirtualRouterExitNetstackRunner.Store(runner)
	return runner, nil
}

func resetProbeVirtualRouterExitNetstackForTest() {
	probeVirtualRouterExitNetstackState.mu.Lock()
	runner := probeVirtualRouterExitNetstackState.runner
	probeVirtualRouterExitNetstackState.runner = nil
	probeVirtualRouterExitNetstackRunner.Store(nil)
	probeVirtualRouterExitNetstackState.mu.Unlock()
	if runner != nil {
		_ = runner.Close()
	}
}

func handleProbeVirtualRouterFakeIPExitICMPEchoRequest(runtime *probeVirtualRouterRuntime, link *probeVirtualRouterFrameLink, packet []byte, path []string, entry probeVirtualRouterFakeIPEntry) bool {
	info, ok := probeVirtualRouterParseICMPEchoLogInfo(packet)
	if !ok || info.Kind != "echo_request" {
		return false
	}
	if entry.Action != "gateway_proxy" && !probeProductAllowsPhysicalICMPExit() {
		err := errors.New("icmp is unsupported by mihomo exit and physical fallback is disabled")
		recordProbeVirtualRouterRuntimeDeliveryError(runtime, err)
		log.Printf("probe virtual router fake ip icmp exit rejected: route=%s fake_ip=%s domain=%s err=%v", probeVirtualRouterRuntimeLogRouteID(runtime), info.DestinationIP, strings.TrimSpace(entry.Domain), err)
		return true
	}
	targetIPs, err := probeVirtualRouterFakeIPRealIPs(strings.TrimSpace(entry.Domain))
	if err != nil {
		recordProbeVirtualRouterRuntimeDeliveryError(runtime, err)
		log.Printf("probe virtual router fake ip icmp exit resolve failed: route=%s fake_ip=%s domain=%s err=%v", probeVirtualRouterRuntimeLogRouteID(runtime), info.DestinationIP, strings.TrimSpace(entry.Domain), err)
		return true
	}
	request := append([]byte(nil), packet...)
	ingressPath := append([]string(nil), path...)
	go func() {
		reply, targetIP, err := probeVirtualRouterSendFakeIPICMPEcho(request, targetIPs)
		if err != nil {
			recordProbeVirtualRouterRuntimeDeliveryError(runtime, err)
			log.Printf("probe virtual router fake ip icmp exit failed: route=%s fake_ip=%s domain=%s targets=%s id=%d seq=%d err=%v", probeVirtualRouterRuntimeLogRouteID(runtime), info.DestinationIP, strings.TrimSpace(entry.Domain), strings.Join(targetIPs, ","), info.ID, info.Sequence, err)
			return
		}
		if entry.Action == "gateway_proxy" {
			gateway := currentProbeGatewayConfig()
			if gateway == nil || !probeGatewayPacketAllowed(*gateway, request, ingressPath, currentProbeVirtualRouterLocalNodeIDForRuntime(runtime), currentProbeVirtualRouterConfig()) {
				return
			}
		}
		dstIP := probeVirtualRouterIPv4Destination(reply)
		replyPath := probeVirtualRouterReversePath(ingressPath)
		if len(replyPath) < 2 {
			replyPath = currentProbeVirtualRouterPathForPacket(reply, dstIP)
		}
		if len(replyPath) < 2 {
			log.Printf("probe virtual router fake ip icmp exit reply path unavailable: route=%s dst=%s target=%s", probeVirtualRouterRuntimeLogRouteID(runtime), dstIP, targetIP)
			return
		}
		trace := appendProbeVirtualRouterICMPTrace(nil, runtime, "fake_exit_echo_reply", "", "")
		if link != nil {
			if err := writeProbeVirtualRouterIPFrame(link, reply, replyPath, trace); err != nil {
				recordProbeVirtualRouterRuntimeOpenError(probeVirtualRouterRuntimeLogRouteID(runtime), err)
				log.Printf("probe virtual router fake ip icmp exit reply write failed: route=%s dst=%s target=%s path=%s err=%v", probeVirtualRouterRuntimeLogRouteID(runtime), dstIP, targetIP, strings.Join(replyPath, ">"), err)
				return
			}
			recordProbeVirtualRouterRuntimeFrameSent(runtime, len(reply))
			recordProbeVirtualRouterRuntimePacketForwarded(runtime, len(reply))
		} else if err := forwardProbeVirtualRouterPacketAlongPath(reply, dstIP, replyPath, trace); err != nil {
			log.Printf("probe virtual router fake ip icmp exit reply forward failed: route=%s dst=%s target=%s path=%s err=%v", probeVirtualRouterRuntimeLogRouteID(runtime), dstIP, targetIP, strings.Join(replyPath, ">"), err)
			return
		}
		if replyInfo, ok := probeVirtualRouterParseICMPEchoLogInfo(reply); ok {
			log.Printf("probe virtual router fake ip icmp exit ok: route=%s fake_ip=%s target=%s src=%s dst=%s id=%d seq=%d path=%s", probeVirtualRouterRuntimeLogRouteID(runtime), info.DestinationIP, targetIP, replyInfo.SourceIP, replyInfo.DestinationIP, replyInfo.ID, replyInfo.Sequence, strings.Join(replyPath, ">"))
		}
		recordProbeVirtualRouterFakeIPExitHit(entry.Domain)
		if probeVirtualRouterIPInCurrentFakeCIDR(entry.FakeIP) {
			recordProbeVirtualRouterFakeIPDomainTraffic(entry.Domain, entry.FakeIP, uint64(len(packet)), uint64(len(reply)))
		}
	}()
	log.Printf("probe virtual router fake ip icmp exit start: route=%s src=%s fake_ip=%s domain=%s targets=%s id=%d seq=%d path=%s", probeVirtualRouterRuntimeLogRouteID(runtime), info.SourceIP, info.DestinationIP, strings.TrimSpace(entry.Domain), strings.Join(targetIPs, ","), info.ID, info.Sequence, strings.Join(path, ">"))
	return true
}

type probeVirtualRouterCountingLinkEndpoint struct {
	*channel.Endpoint
	dropped   *atomic.Uint64
	queueFull *atomic.Uint64
}

func (e *probeVirtualRouterCountingLinkEndpoint) WritePackets(pkts stack.PacketBufferList) (int, tcpip.Error) {
	total := pkts.Len()
	n, err := e.Endpoint.WritePackets(pkts)
	if n < total {
		short := uint64(total - n)
		if e.dropped != nil {
			e.dropped.Add(short)
		}
		if e.queueFull != nil {
			e.queueFull.Add(short)
		}
	}
	return n, err
}

func newProbeVirtualRouterExitNetstack() (*probeVirtualRouterExitNetstack, error) {
	gStack := stack.New(stack.Options{
		NetworkProtocols: []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		// The inner TCP segments travel over an already congestion-controlled
		// carrier. ACK batches from that carrier can trip CUBIC HyStart even
		// with no packet loss. Reno avoids that ACK-train heuristic while
		// retaining congestion handling for losses in the overlay.
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	if err := configureProbeVirtualRouterExitNetstackTCP(gStack); err != nil {
		gStack.Destroy()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	linkEP := channel.New(probeVirtualRouterExitNetstackQueueSize, probeVirtualRouterExitNetstackMTU, "")
	runner := &probeVirtualRouterExitNetstack{
		stack:          gStack,
		linkEP:         linkEP,
		outputDispatch: makeProbeVirtualRouterExitNetstackOutputDispatchShards(),
		cancel:         cancel,
		doneCh:         make(chan struct{}),
	}
	countingEP := &probeVirtualRouterCountingLinkEndpoint{
		Endpoint:  linkEP,
		dropped:   &runner.outputDropped,
		queueFull: &runner.outputQueueFull,
	}
	if err := tcpipErrorToError(gStack.CreateNIC(probeVirtualRouterExitNetstackNICID, countingEP)); err != nil {
		gStack.Destroy()
		return nil, err
	}
	if err := tcpipErrorToError(gStack.SetPromiscuousMode(probeVirtualRouterExitNetstackNICID, true)); err != nil {
		gStack.Destroy()
		return nil, err
	}
	if err := tcpipErrorToError(gStack.SetSpoofing(probeVirtualRouterExitNetstackNICID, true)); err != nil {
		gStack.Destroy()
		return nil, err
	}
	gStack.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: probeVirtualRouterExitNetstackNICID}})
	tcpForwarder := tcp.NewForwarder(gStack, probeVirtualRouterExitNetstackTCPWindow, probeVirtualRouterExitNetstackTCPInflight, runner.handleTCPForwarder)
	udpForwarder := udp.NewForwarder(gStack, runner.handleUDPForwarder)
	gStack.SetTransportProtocolHandler(tcp.ProtocolNumber, tcpForwarder.HandlePacket)
	gStack.SetTransportProtocolHandler(udp.ProtocolNumber, udpForwarder.HandlePacket)
	for shardID, shard := range runner.outputDispatch {
		go runner.outputForwardWorker(ctx, shardID, shard)
	}
	go runner.outputLoop(ctx)
	return runner, nil
}

func configureProbeVirtualRouterExitNetstackTCP(gStack *stack.Stack) error {
	if gStack == nil {
		return errors.New("exit netstack is nil")
	}
	noDelay := tcpip.TCPDelayEnabled(false)
	if err := tcpipErrorToError(gStack.SetTransportProtocolOption(tcp.ProtocolNumber, &noDelay)); err != nil {
		return fmt.Errorf("set tcp no delay: %w", err)
	}
	sack := tcpip.TCPSACKEnabled(true)
	if err := tcpipErrorToError(gStack.SetTransportProtocolOption(tcp.ProtocolNumber, &sack)); err != nil {
		return fmt.Errorf("set tcp sack: %w", err)
	}
	// Keep SACK recovery for overlay drops and let the outer TCP handle wire loss.
	// RACK scans the inner flight on ACK batches, competing with exit forwarding.
	recovery := tcpip.TCPRecovery(0)
	if err := tcpipErrorToError(gStack.SetTransportProtocolOption(tcp.ProtocolNumber, &recovery)); err != nil {
		return fmt.Errorf("set tcp loss recovery: %w", err)
	}
	return tcpwindow.ConfigureStack(gStack)
}

func makeProbeVirtualRouterExitNetstackOutputDispatchShards() []*probeAdaptiveQueue[probeVirtualRouterExitNetstackOutputPacket] {
	shards := make([]*probeAdaptiveQueue[probeVirtualRouterExitNetstackOutputPacket], 0, probeVirtualRouterExitNetstackOutputShards)
	for i := 0; i < probeVirtualRouterExitNetstackOutputShards; i++ {
		shards = append(shards, newProbeAdaptiveQueue[probeVirtualRouterExitNetstackOutputPacket](probeAdaptiveQueueOptions{
			ID:              fmt.Sprintf("exit_netstack.output.%d", i),
			Stage:           "exit_netstack_output",
			Direction:       "tx",
			Shard:           i,
			HasShard:        true,
			InitialCapacity: probeVirtualRouterExitNetstackOutputShardInitialPackets,
			MaxCapacity:     probeVirtualRouterExitNetstackOutputShardQueuePackets,
		}, probeAdaptiveQueueByteAccounting[probeVirtualRouterExitNetstackOutputPacket]{
			budget: &probeVirtualRouterCarrierBudget,
			measure: func(packet probeVirtualRouterExitNetstackOutputPacket) (int, bool) {
				return len(packet.payload), false
			},
		}))
	}
	return shards
}

func probeVirtualRouterExitTCPRetransmits() *uint64 {
	probeVirtualRouterExitNetstackState.mu.Lock()
	runner := probeVirtualRouterExitNetstackState.runner
	probeVirtualRouterExitNetstackState.mu.Unlock()
	if runner == nil || runner.closed.Load() || runner.stack == nil {
		return nil
	}
	retransmits := runner.stack.Stats().TCP.Retransmits.Value()
	return &retransmits
}

func snapshotProbeVirtualRouterExitNetstack() probeVirtualRouterExitNetstackSnapshot {
	probeVirtualRouterExitNetstackState.mu.Lock()
	runner := probeVirtualRouterExitNetstackState.runner
	probeVirtualRouterExitNetstackState.mu.Unlock()
	snapshot := probeVirtualRouterExitNetstackSnapshot{
		MTU:              probeVirtualRouterExitNetstackMTU,
		TCPNoDelay:       true,
		TCPBufferDefault: probeVirtualRouterExitNetstackTCPBufferDefault,
		TCPBufferMax:     probeVirtualRouterExitNetstackTCPBufferMax,
	}
	if runner == nil {
		return snapshot
	}
	snapshot.Running = !runner.closed.Load()
	snapshot.OutputShards = len(runner.outputDispatch)
	for _, shard := range runner.outputDispatch {
		if shard == nil {
			continue
		}
		depth, capacity, peak := shard.watermarks()
		snapshot.OutputQueueDepth += depth
		snapshot.OutputQueueCapacity += capacity
		snapshot.OutputShardPeakDepth = max(snapshot.OutputShardPeakDepth, peak)
		snapshot.OutputShardCapacityLimit = max(snapshot.OutputShardCapacityLimit, shard.MaxCapacity())
	}
	snapshot.OutputEnqueued = runner.outputEnqueued.Load()
	snapshot.OutputForwarded = runner.outputForwarded.Load()
	snapshot.OutputDropped = runner.outputDropped.Load()
	snapshot.OutputQueueFull = runner.outputQueueFull.Load()
	snapshot.OutputQueueWaits = runner.outputQueueWaits.Load()
	snapshot.OutputQueueRecovered = runner.outputQueueRecovered.Load()
	snapshot.OutputPacingPauses = runner.outputPacingPauses.Load()
	snapshot.PeerPressureApplied = runner.peerPressureApplied.Load()
	return snapshot
}

func (n *probeVirtualRouterExitNetstack) Inject(packet []byte) error {
	if len(packet) == 0 {
		return nil
	}
	return n.InjectOwned(append([]byte(nil), packet...))
}

// InjectOwned takes ownership of packet (must not be mutated by caller afterwards)
// to avoid an extra full-packet copy on the carrier RX hot path.
func (n *probeVirtualRouterExitNetstack) InjectOwned(packet []byte) error {
	if n == nil || n.closed.Load() {
		return io.ErrClosedPipe
	}
	if len(packet) == 0 {
		return nil
	}
	protocol, err := probeVirtualRouterNetstackProtocolFromPacket(packet)
	if err != nil {
		return err
	}
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
		Payload: buffer.MakeWithData(packet),
	})
	defer pkt.DecRef()
	n.linkEP.InjectInbound(protocol, pkt)
	return nil
}

type probeExitOutputRouteCacheEntry struct {
	dstIP     string
	path      []string
	control   []byte
	expiresAt time.Time
}

const (
	probeExitOutputBatchMax      = 64
	probeExitOutputRouteCacheMax = 1024
	probeExitOutputRouteCacheTTL = 2 * time.Second
)

func (n *probeVirtualRouterExitNetstack) outputLoop(ctx context.Context) {
	defer close(n.doneCh)
	routeCache := make(map[uint32]probeExitOutputRouteCacheEntry, 64)
	cacheGen := probeVirtualRouterRouteGeneration.Load()

	resolveOutputRoute := func(payload []byte, now time.Time) (string, []string, []byte) {
		gen := probeVirtualRouterRouteGeneration.Load()
		if gen != cacheGen {
			clear(routeCache)
			cacheGen = gen
		}
		if len(payload) >= 20 && payload[0]>>4 == 4 {
			dstKey := binary.BigEndian.Uint32(payload[16:20])
			if entry, ok := routeCache[dstKey]; ok && now.Before(entry.expiresAt) {
				return entry.dstIP, entry.path, entry.control
			}
			dstIP := probeVirtualRouterIPv4Destination(payload)
			path := currentProbeVirtualRouterPathForPacket(payload, dstIP)
			if len(path) < 2 {
				return dstIP, nil, nil
			}
			control, err := marshalProbeVirtualRouterFrameControl(path, nil)
			if err != nil {
				control = nil
			}
			if len(routeCache) >= probeExitOutputRouteCacheMax {
				clear(routeCache)
			}
			routeCache[dstKey] = probeExitOutputRouteCacheEntry{
				dstIP:     dstIP,
				path:      path,
				control:   control,
				expiresAt: now.Add(probeExitOutputRouteCacheTTL),
			}
			return dstIP, path, control
		}
		dstIP := probeVirtualRouterIPv4Destination(payload)
		path := currentProbeVirtualRouterPathForPacket(payload, dstIP)
		return dstIP, path, nil
	}

	dispatchPacket := func(packet *stack.PacketBuffer, now time.Time) bool {
		payload := make([]byte, 0, packet.Size())
		views, offset := packet.AsViewList()
		for view := views.Front(); view != nil; view = view.Next() {
			data := view.AsSlice()
			if offset >= len(data) {
				offset -= len(data)
				continue
			}
			payload = append(payload, data[offset:]...)
			offset = 0
		}
		packet.DecRef()
		if len(payload) == 0 {
			return true
		}
		dstIP, path, control := resolveOutputRoute(payload, now)
		if len(path) < 2 {
			n.outputDropped.Add(1)
			log.Printf("probe virtual router fake ip exit response drop: dst=%s reason=path_unavailable", dstIP)
			return true
		}
		if err := n.enqueueOutputPacketWithControl(ctx, payload, dstIP, path, control); err != nil {
			if ctx.Err() != nil || n.closed.Load() {
				return false
			}
			n.outputDropped.Add(1)
			if errors.Is(err, errProbeVirtualRouterExitNetstackOutputQueueFull) {
				n.outputQueueFull.Add(1)
			}
			log.Printf("probe virtual router fake ip exit response drop: dst=%s path=%s err=%v", dstIP, strings.Join(path, ">"), err)
		}
		return true
	}

	for {
		packet := n.linkEP.ReadContext(ctx)
		if packet == nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		now := time.Now()
		if !dispatchPacket(packet, now) {
			return
		}
		for drained := 1; drained < probeExitOutputBatchMax; drained++ {
			next := n.linkEP.Read()
			if next == nil {
				break
			}
			if !dispatchPacket(next, now) {
				return
			}
		}
	}
}

// The caller transfers ownership of the packet's byte slice.
func (n *probeVirtualRouterExitNetstack) enqueueOutputPacket(ctx context.Context, payload []byte, dstIP string, path []string) error {
	return n.enqueueOutputPacketWithControl(ctx, payload, dstIP, path, nil)
}

func (n *probeVirtualRouterExitNetstack) enqueueOutputPacketWithControl(ctx context.Context, payload []byte, dstIP string, path []string, control []byte) error {
	if n == nil || n.closed.Load() {
		return io.ErrClosedPipe
	}
	if len(n.outputDispatch) == 0 {
		if err := forwardProbeVirtualRouterExitNetstackPacketWithControl(payload, dstIP, path, control); err != nil {
			return err
		}
		n.outputForwarded.Add(1)
		return nil
	}
	shardID := probeVirtualRouterPacketDispatchShard(payload, len(n.outputDispatch))
	shard := n.outputDispatch[shardID]
	pathSlice := path
	if len(control) == 0 {
		pathSlice = append([]string(nil), path...)
	}
	item := probeVirtualRouterExitNetstackOutputPacket{
		payload: payload,
		dstIP:   strings.TrimSpace(dstIP),
		path:    pathSlice,
		control: control,
	}
	if !shard.TryPush(item) {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Absorb a short burst without holding up the other shards indefinitely.
		n.outputQueueWaits.Add(1)
		if err := shard.PushUntil(item, time.Now().Add(probeVirtualRouterQueueBackpressureWait), ctx.Done()); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, errProbeAdaptiveQueueFull) {
				return fmt.Errorf("%w: shard=%d depth=%d capacity=%d limit=%d", errProbeVirtualRouterExitNetstackOutputQueueFull, shardID, shard.Len(), shard.Capacity(), shard.MaxCapacity())
			}
			return err
		}
		n.outputQueueRecovered.Add(1)
	}
	n.outputEnqueued.Add(1)
	return nil
}

func (n *probeVirtualRouterExitNetstack) outputForwardWorker(ctx context.Context, shardID int, shard *probeAdaptiveQueue[probeVirtualRouterExitNetstackOutputPacket]) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-shard.Ready():
			item, ok := shard.TryPop()
			if !ok {
				continue
			}
			if len(item.payload) == 0 {
				continue
			}
			if err := forwardProbeVirtualRouterExitNetstackPacketWithControl(item.payload, item.dstIP, item.path, item.control); err != nil {
				n.outputDropped.Add(1)
				continue
			}
			n.outputForwarded.Add(1)
		}
	}
}

func forwardProbeVirtualRouterExitNetstackPacket(payload []byte, dstIP string, path []string) error {
	return forwardProbeVirtualRouterExitNetstackPacketWithControl(payload, dstIP, path, nil)
}

func forwardProbeVirtualRouterExitNetstackPacketWithControl(payload []byte, dstIP string, path []string, control []byte) error {
	if err := forwardProbeVirtualRouterPacketWithControl(payload, dstIP, path, control, nil, nil, true); err != nil {
		log.Printf("probe virtual router fake ip exit response forward failed: dst=%s path=%s err=%v", dstIP, strings.Join(path, ">"), err)
		return err
	}
	return nil
}

func (n *probeVirtualRouterExitNetstack) Close() error {
	if n == nil {
		return nil
	}
	n.closeOnce.Do(func() {
		n.closed.Store(true)
		for _, shard := range n.outputDispatch {
			if shard != nil {
				shard.Close()
			}
		}
		if n.cancel != nil {
			n.cancel()
		}
		if n.linkEP != nil {
			n.linkEP.Close()
		}
		select {
		case <-n.doneCh:
		case <-time.After(2 * time.Second):
		}
		if n.stack != nil {
			n.stack.Destroy()
		}
	})
	return nil
}

func (n *probeVirtualRouterExitNetstack) handleTCPForwarder(req *tcp.ForwarderRequest) {
	if req == nil {
		return
	}
	id := req.ID()
	var wq waiter.Queue
	ep, createErr := req.CreateEndpoint(&wq)
	if createErr != nil {
		req.Complete(true)
		return
	}
	req.Complete(false)
	inbound := tcpwindow.Endpoint(gonet.NewTCPConn(&wq, ep), ep)
	release := probeExitTCPObservation.register(ep, net.JoinHostPort(id.RemoteAddress.String(), strconv.Itoa(int(id.RemotePort))), net.JoinHostPort(id.LocalAddress.String(), strconv.Itoa(int(id.LocalPort))))
	if n.gateway {
		go func() { defer release(); relayProbeGatewayTCP(inbound, id.LocalAddress, id.LocalPort) }()
	} else {
		inbound = n.paceTCPReply(inbound, ep, id)
		go func() { defer release(); relayProbeVirtualRouterExitTCP(inbound, id.LocalAddress, id.LocalPort) }()
	}
}

func relayProbeVirtualRouterExitTCP(inbound net.Conn, localAddress tcpip.Address, localPort uint16) {
	target, entry, err := probeVirtualRouterFakeIPTargetFromTransportID(localAddress, localPort)
	if err != nil {
		log.Printf("probe virtual router fake ip tcp exit resolve failed: fake_ip=%s port=%d err=%v", strings.TrimSpace(localAddress.String()), localPort, err)
		_ = inbound.Close()
		return
	}
	outbound, err := probeVirtualRouterExitDialTargetTCP(target)
	if err != nil {
		log.Printf("probe virtual router fake ip tcp exit open failed: target=%s err=%v", target.Address(), err)
		_ = inbound.Close()
		return
	}
	if tcpConn, ok := outbound.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}
	log.Printf("probe virtual router fake ip tcp exit open ok: target=%s remote=%s", target.Address(), outbound.RemoteAddr())
	recordProbeVirtualRouterFakeIPExitHit(entry.Domain)
	traffic := trackProbeExitTraffic(target, outbound.RemoteAddr())
	defer probeExitTraffic.close(traffic)
	fakeDomain, fakeIP := "", ""
	if probeVirtualRouterIPInCurrentFakeCIDR(entry.FakeIP) {
		fakeDomain, fakeIP = entry.Domain, entry.FakeIP
	}
	relayProbeVirtualRouterExitTCPConnsWithDomain(inbound, outbound, traffic, fakeDomain, fakeIP)
}

func (n *probeVirtualRouterExitNetstack) handleUDPForwarder(req *udp.ForwarderRequest) {
	if req == nil {
		return
	}
	id := req.ID()
	var wq waiter.Queue
	ep, createErr := req.CreateEndpoint(&wq)
	if createErr != nil {
		return
	}
	inbound := gonet.NewUDPConn(&wq, ep)
	if n.gateway {
		go relayProbeGatewayUDP(inbound, id.LocalAddress, id.LocalPort)
	} else {
		go relayProbeVirtualRouterExitUDP(inbound, id.LocalAddress, id.LocalPort)
	}
}

func relayProbeVirtualRouterExitUDP(inbound *gonet.UDPConn, localAddress tcpip.Address, localPort uint16) {
	target, entry, err := probeVirtualRouterFakeIPTargetFromTransportID(localAddress, localPort)
	if err != nil {
		log.Printf("probe virtual router fake ip udp exit resolve failed: fake_ip=%s port=%d err=%v", strings.TrimSpace(localAddress.String()), localPort, err)
		_ = inbound.Close()
		return
	}
	outbound, err := probeVirtualRouterExitDialTargetUDP(target)
	if err != nil {
		log.Printf("probe virtual router fake ip udp exit open failed: target=%s err=%v", target.Address(), err)
		_ = inbound.Close()
		return
	}
	log.Printf("probe virtual router fake ip udp exit open ok: target=%s remote=%s", target.Address(), outbound.RemoteAddr())
	recordProbeVirtualRouterFakeIPExitHit(entry.Domain)
	traffic := trackProbeExitTraffic(target, outbound.RemoteAddr())
	defer probeExitTraffic.close(traffic)
	fakeDomain, fakeIP := "", ""
	if probeVirtualRouterIPInCurrentFakeCIDR(entry.FakeIP) {
		fakeDomain, fakeIP = entry.Domain, entry.FakeIP
	}
	relayProbeVirtualRouterExitUDPConnsWithDomain(inbound, outbound, traffic, fakeDomain, fakeIP)
}

func probeVirtualRouterFakeIPTargetsFromTransportID(addr tcpip.Address, port uint16) ([]string, probeVirtualRouterFakeIPEntry, error) {
	if port == 0 {
		return nil, probeVirtualRouterFakeIPEntry{}, errors.New("transport target port is empty")
	}
	host := strings.TrimSpace(addr.String())
	var entry probeVirtualRouterFakeIPEntry
	ok := false
	if probeVirtualRouterIPInCurrentFakeCIDR(host) {
		entry, ok = currentProbeVirtualRouterStoredFakeIPEntryByIPWithControllerRefresh(host)
	}
	if !ok {
		rule, ruleOK := currentProbeVirtualRouterRouteRuleForIP(host)
		if (!ruleOK || !probeVirtualRouterRuleAllowsExitNode(rule, currentProbeVirtualRouterLocalNodeID())) && !probeVirtualRouterGenericExitIP(host) {
			return nil, probeVirtualRouterFakeIPEntry{}, errors.New("fake ip mapping is unavailable")
		}
		targets := buildProbeLocalTunnelRouteTargetCandidates([]string{host}, strconv.Itoa(int(port)))
		if len(targets) == 0 {
			return nil, probeVirtualRouterFakeIPEntry{}, fmt.Errorf("cidr route target is invalid: ip=%s", host)
		}
		return targets, probeVirtualRouterFakeIPEntry{
			Domain:     host,
			FakeIP:     host,
			Action:     "probe_exit",
			ExitNodeID: currentProbeVirtualRouterLocalNodeID(),
			RuleID:     strings.TrimSpace(rule.ID),
		}, nil
	}
	domain := normalizeProbeVirtualRouterDomain(entry.Domain)
	if domain == "" {
		return nil, probeVirtualRouterFakeIPEntry{}, errors.New("fake ip mapping domain is empty")
	}
	ips, err := resolveProbeVirtualRouterFakeIPExitRealIPs(domain)
	if err != nil {
		return nil, probeVirtualRouterFakeIPEntry{}, err
	}
	targets := buildProbeLocalTunnelRouteTargetCandidates(ips, strconv.Itoa(int(port)))
	if len(targets) == 0 {
		return nil, probeVirtualRouterFakeIPEntry{}, fmt.Errorf("resolve fake ip domain returned no usable ipv4: domain=%s", domain)
	}
	return targets, entry, nil
}

func currentProbeVirtualRouterFakeIPEntryByIPWithAsyncRefresh(ip string) (probeVirtualRouterFakeIPEntry, bool) {
	if entry, ok := currentProbeVirtualRouterFakeIPEntryByIP(ip); ok {
		return entry, true
	}
	if !probeVirtualRouterIPCanBeFakeIP(ip) {
		return probeVirtualRouterFakeIPEntry{}, false
	}
	scheduleProbeVirtualRouterFakeIPItemRefreshByIP(ip)
	return probeVirtualRouterFakeIPEntry{}, false
}

func currentProbeVirtualRouterFakeIPEntryByIPWithControllerRefresh(ip string) (probeVirtualRouterFakeIPEntry, bool) {
	if entry, ok := currentProbeVirtualRouterFakeIPEntryByIP(ip); ok {
		return entry, true
	}
	if !probeVirtualRouterIPCanBeFakeIP(ip) {
		return probeVirtualRouterFakeIPEntry{}, false
	}
	identity, controllerBaseURL, ok := currentProbeVirtualRouterController()
	if !ok {
		return probeVirtualRouterFakeIPEntry{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeRouteConfigSyncFetchTimeout)
	item, err := probeRequestRouteFakeIPByIP(ctx, controllerBaseURL, identity, ip)
	cancel()
	if err != nil {
		logProbeWarnf("probe virtual router fake ip item refresh failed: fake_ip=%s err=%v", strings.TrimSpace(ip), err)
		return probeVirtualRouterFakeIPEntry{}, false
	}
	if !applyProbeVirtualRouterFakeIPEntry(item) {
		return probeVirtualRouterFakeIPEntry{}, false
	}
	return item, true
}

// Exit-side lookup ignores this probe's own origin-routing preferences. The
// shared mapping is domain identity, not an assignment to a particular exit.
func currentProbeVirtualRouterStoredFakeIPEntryByIPWithControllerRefresh(ip string) (probeVirtualRouterFakeIPEntry, bool) {
	if entry, ok := currentProbeVirtualRouterStoredFakeIPEntryByIP(ip); ok {
		return entry, true
	}
	if !probeVirtualRouterIPCanBeFakeIP(ip) {
		return probeVirtualRouterFakeIPEntry{}, false
	}
	identity, base, ok := currentProbeVirtualRouterController()
	if !ok {
		return probeVirtualRouterFakeIPEntry{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeRouteConfigSyncFetchTimeout)
	defer cancel()
	entry, err := probeRequestRouteFakeIPByIP(ctx, base, identity, ip)
	if err != nil || !applyProbeVirtualRouterFakeIPEntry(entry) {
		return probeVirtualRouterFakeIPEntry{}, false
	}
	return currentProbeVirtualRouterStoredFakeIPEntryByIP(ip)
}

func probeVirtualRouterFakeIPRealIPs(domain string) ([]string, error) {
	cleanDomain := normalizeProbeVirtualRouterDomain(domain)
	if cleanDomain == "" {
		return nil, errors.New("fake ip mapping domain is empty")
	}
	ips, err := resolveProbeVirtualRouterFakeIPExitRealIPs(cleanDomain)
	if err != nil {
		return nil, err
	}
	ips = filterProbeLocalIPv4StringsFromList(ips)
	if len(ips) == 0 {
		return nil, fmt.Errorf("resolve fake ip domain returned no usable ipv4: domain=%s", cleanDomain)
	}
	return ips, nil
}

func resolveProbeVirtualRouterFakeIPExitRealIPs(domain string) ([]string, error) {
	cleanDomain := normalizeProbeVirtualRouterDomain(domain)
	if cleanDomain == "" {
		return nil, errors.New("fake ip mapping domain is empty")
	}
	ips, err := probeVirtualRouterExitLookupIPv4(cleanDomain)
	if err != nil {
		return nil, fmt.Errorf("resolve fake ip domain failed: domain=%s err=%w", cleanDomain, err)
	}
	ips = filterProbeLocalIPv4StringsFromList(ips)
	if len(ips) == 0 {
		return nil, fmt.Errorf("resolve fake ip domain returned no usable ipv4: domain=%s", cleanDomain)
	}
	return ips, nil
}

func lookupProbeVirtualRouterExitSystemIPv4s(domain string) ([]string, error) {
	cleanDomain := normalizeProbeVirtualRouterDomain(domain)
	if cleanDomain == "" {
		return nil, errors.New("fake ip mapping domain is empty")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, cleanDomain)
	if err != nil {
		return nil, err
	}
	ips := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		if ip := addr.IP.To4(); ip != nil {
			ips = append(ips, ip.String())
		}
	}
	return filterProbeLocalIPv4StringsFromList(ips), nil
}

func dialProbeVirtualRouterExitTCP(targetAddrs []string) (net.Conn, error) {
	var lastErr error
	for _, targetAddr := range probeVirtualRouterExitTargetCandidates(targetAddrs) {
		if err := probeVirtualRouterEnsureDirectBypass(targetAddr); err != nil {
			logProbeWarnf("probe virtual router fake ip tcp exit direct bypass failed: target=%s err=%v", targetAddr, err)
		}
		dialer := applyProbeRouteEgressDialer(&net.Dialer{Timeout: probeVirtualRouterExitDialTimeout, Control: tcpwindow.Control})
		conn, err := dialer.Dial(probeRouteEgressDialNetwork("tcp", targetAddr), targetAddr)
		if err != nil {
			lastErr = err
			continue
		}
		return tcpwindow.Egress(conn), nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("tcp exit target is empty")
}

func dialProbeVirtualRouterExitUDP(targetAddrs []string) (*net.UDPConn, error) {
	var lastErr error
	for _, targetAddr := range probeVirtualRouterExitTargetCandidates(targetAddrs) {
		if err := probeVirtualRouterEnsureDirectBypass(targetAddr); err != nil {
			logProbeWarnf("probe virtual router fake ip udp exit direct bypass failed: target=%s err=%v", targetAddr, err)
		}
		udpAddr, err := net.ResolveUDPAddr(probeRouteEgressDialNetwork("udp", targetAddr), targetAddr)
		if err != nil {
			lastErr = err
			continue
		}
		conn, err := net.DialUDP(probeRouteEgressDialNetwork("udp", targetAddr), nil, udpAddr)
		if err != nil {
			lastErr = err
			continue
		}
		return conn, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("udp exit target is empty")
}

func probeVirtualRouterExitTargetCandidates(targetAddrs []string) []string {
	if len(targetAddrs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(targetAddrs))
	out := make([]string, 0, len(targetAddrs))
	for _, raw := range targetAddrs {
		target := strings.TrimSpace(raw)
		if target == "" {
			continue
		}
		key := strings.ToLower(target)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, target)
	}
	return out
}

func probeVirtualRouterSendFakeIPICMPEcho(request []byte, targetIPs []string) ([]byte, string, error) {
	icmpPayload, err := probeVirtualRouterICMPEchoPayload(request)
	if err != nil {
		return nil, "", err
	}
	var lastErr error
	for _, targetIP := range probeVirtualRouterExitIPCandidates(targetIPs) {
		if err := probeVirtualRouterEnsureDirectBypass(net.JoinHostPort(targetIP, "0")); err != nil {
			logProbeWarnf("probe virtual router fake ip icmp exit direct bypass failed: target=%s err=%v", targetIP, err)
		}
		replyPayload, err := probeVirtualRouterSendICMPEcho(targetIP, icmpPayload, probeVirtualRouterExitICMPTimeout)
		if err != nil {
			lastErr = err
			continue
		}
		reply, err := buildProbeVirtualRouterFakeIPICMPEchoReplyPacket(request, replyPayload)
		if err != nil {
			lastErr = err
			continue
		}
		return reply, targetIP, nil
	}
	if lastErr != nil {
		return nil, "", lastErr
	}
	return nil, "", errors.New("icmp exit target is empty")
}

func sendProbeVirtualRouterICMPEcho(targetIP string, icmpPayload []byte, timeout time.Duration) ([]byte, error) {
	target := net.ParseIP(strings.TrimSpace(targetIP)).To4()
	if target == nil {
		return nil, fmt.Errorf("invalid icmp target ip: %s", targetIP)
	}
	if len(icmpPayload) < 8 || icmpPayload[0] != 8 || icmpPayload[1] != 0 {
		return nil, errors.New("icmp echo request payload is invalid")
	}
	conn, err := net.DialTimeout("ip4:icmp", target.String(), timeout)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	deadline := time.Now().Add(timeout)
	_ = conn.SetDeadline(deadline)
	if _, err := conn.Write(icmpPayload); err != nil {
		return nil, err
	}
	wantID := binary.BigEndian.Uint16(icmpPayload[4:6])
	wantSeq := binary.BigEndian.Uint16(icmpPayload[6:8])
	buf := make([]byte, 1500)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return nil, err
		}
		reply := normalizeProbeVirtualRouterICMPPayload(buf[:n])
		if len(reply) < 8 || reply[0] != 0 || reply[1] != 0 {
			continue
		}
		if binary.BigEndian.Uint16(reply[4:6]) != wantID || binary.BigEndian.Uint16(reply[6:8]) != wantSeq {
			continue
		}
		return append([]byte(nil), reply...), nil
	}
}

func probeVirtualRouterICMPEchoPayload(packet []byte) ([]byte, error) {
	if len(packet) < 28 || packet[0]>>4 != 4 {
		return nil, errors.New("icmp packet is not ipv4")
	}
	ihl := int(packet[0]&0x0F) * 4
	if ihl < 20 || len(packet) < ihl+8 {
		return nil, errors.New("icmp packet header is invalid")
	}
	totalLen := int(binary.BigEndian.Uint16(packet[2:4]))
	if totalLen <= 0 || totalLen > len(packet) || totalLen < ihl+8 {
		return nil, errors.New("icmp packet length is invalid")
	}
	if packet[9] != 1 {
		return nil, errors.New("packet is not icmp")
	}
	icmp := append([]byte(nil), packet[ihl:totalLen]...)
	if len(icmp) < 8 || icmp[0] != 8 || icmp[1] != 0 {
		return nil, errors.New("icmp packet is not echo request")
	}
	return icmp, nil
}

func buildProbeVirtualRouterFakeIPICMPEchoReplyPacket(request []byte, replyPayload []byte) ([]byte, error) {
	info, ok := probeVirtualRouterParseICMPEchoLogInfo(request)
	if !ok || info.Kind != "echo_request" {
		return nil, errors.New("request is not icmp echo request")
	}
	replyICMP := append([]byte(nil), normalizeProbeVirtualRouterICMPPayload(replyPayload)...)
	if len(replyICMP) < 8 || replyICMP[0] != 0 || replyICMP[1] != 0 {
		return nil, errors.New("reply is not icmp echo reply")
	}
	if binary.BigEndian.Uint16(replyICMP[4:6]) != info.ID || binary.BigEndian.Uint16(replyICMP[6:8]) != info.Sequence {
		return nil, errors.New("icmp echo reply id or sequence mismatch")
	}
	fakeIP := net.ParseIP(info.DestinationIP).To4()
	dstIP := net.ParseIP(info.SourceIP).To4()
	if fakeIP == nil || dstIP == nil {
		return nil, errors.New("icmp reply address is invalid")
	}
	replyICMP[2], replyICMP[3] = 0, 0
	binary.BigEndian.PutUint16(replyICMP[2:4], probeVirtualRouterChecksum(replyICMP))

	packet := make([]byte, 20+len(replyICMP))
	packet[0] = 0x45
	binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
	binary.BigEndian.PutUint16(packet[4:6], binary.BigEndian.Uint16(request[4:6]))
	packet[8] = 64
	packet[9] = 1
	copy(packet[12:16], fakeIP)
	copy(packet[16:20], dstIP)
	copy(packet[20:], replyICMP)
	binary.BigEndian.PutUint16(packet[10:12], probeVirtualRouterChecksum(packet[:20]))
	return packet, nil
}

func normalizeProbeVirtualRouterICMPPayload(packet []byte) []byte {
	if len(packet) >= 28 && packet[0]>>4 == 4 {
		ihl := int(packet[0]&0x0F) * 4
		totalLen := int(binary.BigEndian.Uint16(packet[2:4]))
		if ihl >= 20 && totalLen >= ihl+8 && totalLen <= len(packet) && packet[9] == 1 {
			return packet[ihl:totalLen]
		}
	}
	return packet
}

func probeVirtualRouterExitIPCandidates(ips []string) []string {
	if len(ips) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(ips))
	out := make([]string, 0, len(ips))
	for _, raw := range ips {
		ip := net.ParseIP(strings.TrimSpace(raw)).To4()
		if ip == nil {
			continue
		}
		target := ip.String()
		if _, ok := seen[target]; ok {
			continue
		}
		seen[target] = struct{}{}
		out = append(out, target)
	}
	return out
}

var probeVirtualRouterExitActiveTCPRelays atomic.Int64

func relayProbeVirtualRouterExitTCPConns(inbound net.Conn, outbound net.Conn, traffic *probeExitTrafficEntry) {
	relayProbeVirtualRouterExitTCPConnsWithDomain(inbound, outbound, traffic, "", "")
}

func relayProbeVirtualRouterExitTCPConnsWithDomain(inbound net.Conn, outbound net.Conn, traffic *probeExitTrafficEntry, fakeDomain, fakeIP string) {
	probeVirtualRouterExitActiveTCPRelays.Add(1)
	defer probeVirtualRouterExitActiveTCPRelays.Add(-1)
	defer inbound.Close()
	defer outbound.Close()
	done := make(chan error, 2)
	var up, down *atomic.Uint64
	if traffic != nil {
		up, down = &traffic.up, &traffic.down
	}
	var onUp, onDown func(uint64)
	if strings.TrimSpace(fakeDomain) != "" {
		onUp = func(n uint64) { recordProbeVirtualRouterFakeIPDomainTraffic(fakeDomain, fakeIP, n, 0) }
		onDown = func(n uint64) { recordProbeVirtualRouterFakeIPDomainTraffic(fakeDomain, fakeIP, 0, n) }
	}
	go func() {
		done <- pipeProbeVirtualRouterExitConnHalfWithHook(outbound, inbound, up, onUp)
	}()
	go func() {
		done <- pipeProbeVirtualRouterExitConnHalfWithHook(inbound, outbound, down, onDown)
	}()
	// io.CopyBuffer returns nil on EOF. Any error requires a full close to
	// interrupt the other direction, which may still be blocked on a read.
	logRelayErr := func(err error) {
		if err == nil || isProbeVirtualRouterClosedLinkError(err) {
			return
		}
		remote := ""
		if outbound != nil && outbound.RemoteAddr() != nil {
			remote = outbound.RemoteAddr().String()
		}
		log.Printf("probe virtual router fake ip tcp relay closed with error: target=%s remote=%s err=%v", strings.TrimSpace(fakeDomain), remote, err)
	}
	if firstErr := <-done; firstErr != nil {
		logRelayErr(firstErr)
		_ = inbound.Close()
		_ = outbound.Close()
		<-done
		return
	}
	logRelayErr(<-done)
}

func pipeProbeVirtualRouterExitConnHalf(dst net.Conn, src net.Conn, counter *atomic.Uint64) error {
	return pipeProbeVirtualRouterExitConnHalfWithHook(dst, src, counter, nil)
}

func pipeProbeVirtualRouterExitConnHalfWithHook(dst net.Conn, src net.Conn, counter *atomic.Uint64, onBytes func(uint64)) error {
	buf := make([]byte, probeVirtualRouterExitTCPRelayCopyBufferBytes)
	writer := io.Writer(dst)
	if counter != nil || onBytes != nil {
		writer = probeExitTrafficWriter{Writer: dst, counter: counter, onBytes: onBytes}
	}
	_, err := io.CopyBuffer(writer, src, buf)
	if err != nil {
		return err
	}
	shutdownProbeVirtualRouterExitConnWrite(dst)
	shutdownProbeVirtualRouterExitConnRead(src)
	return nil
}

func shutdownProbeVirtualRouterExitConnWrite(conn net.Conn) {
	if conn == nil {
		return
	}
	if closer, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = closer.CloseWrite()
		return
	}
	_ = conn.Close()
}

func shutdownProbeVirtualRouterExitConnRead(conn net.Conn) {
	if conn == nil {
		return
	}
	if closer, ok := conn.(interface{ CloseRead() error }); ok {
		_ = closer.CloseRead()
	}
}

func relayProbeVirtualRouterExitUDPConns(inbound *gonet.UDPConn, outbound net.Conn, traffic *probeExitTrafficEntry) {
	relayProbeVirtualRouterExitUDPConnsWithDomain(inbound, outbound, traffic, "", "")
}

func relayProbeVirtualRouterExitUDPConnsWithDomain(inbound *gonet.UDPConn, outbound net.Conn, traffic *probeExitTrafficEntry, fakeDomain, fakeIP string) {
	done := make(chan struct{}, 2)
	up, down := io.Writer(outbound), io.Writer(inbound)
	var upCounter, downCounter *atomic.Uint64
	if traffic != nil {
		upCounter, downCounter = &traffic.up, &traffic.down
	}
	var onUp, onDown func(uint64)
	if strings.TrimSpace(fakeDomain) != "" {
		onUp = func(n uint64) { recordProbeVirtualRouterFakeIPDomainTraffic(fakeDomain, fakeIP, n, 0) }
		onDown = func(n uint64) { recordProbeVirtualRouterFakeIPDomainTraffic(fakeDomain, fakeIP, 0, n) }
	}
	if upCounter != nil || onUp != nil {
		up = probeExitTrafficWriter{Writer: outbound, counter: upCounter, onBytes: onUp}
	}
	if downCounter != nil || onDown != nil {
		down = probeExitTrafficWriter{Writer: inbound, counter: downCounter, onBytes: onDown}
	}
	go func() {
		_, _ = io.Copy(up, inbound)
		done <- struct{}{}
	}()
	go func() {
		buf := make([]byte, 64*1024)
		for {
			_ = outbound.SetReadDeadline(time.Now().Add(probeVirtualRouterExitUDPIdleTimeout))
			n, err := outbound.Read(buf)
			if n > 0 {
				_, _ = down.Write(buf[:n])
			}
			if err != nil {
				done <- struct{}{}
				return
			}
		}
	}()
	<-done
	_ = inbound.Close()
	_ = outbound.Close()
	<-done
}

func probeVirtualRouterNetstackProtocolFromPacket(packet []byte) (tcpip.NetworkProtocolNumber, error) {
	if len(packet) == 0 {
		return 0, errors.New("empty packet")
	}
	switch packet[0] >> 4 {
	case 4:
		return ipv4.ProtocolNumber, nil
	default:
		return 0, errors.New("unsupported ip version")
	}
}

func tcpipErrorToError(err tcpip.Error) error {
	if err == nil {
		return nil
	}
	return errors.New(err.String())
}
