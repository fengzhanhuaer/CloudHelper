package core

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMngRoutePageAddVirtualRouterRuleRevealsNewRule(t *testing.T) {
	markers := []string{
		"const newRuleIndex = state.virtualRouter.topology_rules.length;",
		"document.querySelector(`[data-vr-rule-from=\"${newRuleIndex}\"]`)",
		"fromControl.scrollIntoView({ block: 'nearest' });",
		"fromControl.focus();",
		"已添加拓扑规则，请配置后保存",
	}
	for _, marker := range markers {
		if !strings.Contains(mngRoutePageHTML, marker) {
			t.Fatalf("route page missing add-rule reveal behavior marker %q", marker)
		}
	}
}

func TestMngRoutePageKeepsBufferControlsWithFixedCarrierSlots(t *testing.T) {
	if strings.Contains(mngRoutePageHTML, "data-vr-carrier-count") || strings.Contains(mngRoutePageHTML, "carrier_count:") {
		t.Fatal("route page still configures carrier count")
	}
	markers := []string{

		`data-tab="buffers"`,
		`id="btn-vr-buffers-report"`,
		`id="btn-vr-buffers-reset"`,
		`/mng/api/route/virtual_router/buffers`,
	}
	for _, marker := range markers {
		if !strings.Contains(mngRoutePageHTML, marker) {
			t.Fatalf("route page missing buffer marker %q", marker)
		}
	}
}

func TestMngRoutePageBootstrapsOnlyActiveTab(t *testing.T) {
	start := strings.Index(mngRoutePageHTML, "    async function bootstrap() {")
	end := strings.Index(mngRoutePageHTML, "    window.addEventListener('beforeunload'")
	if start < 0 || end <= start {
		t.Fatal("route page bootstrap not found")
	}
	bootstrap := mngRoutePageHTML[start:end]
	for _, marker := range []string{"await loadNodes()", "loadCloudflareDDNSRecords()", "loadVirtualRouter(true)"} {
		if !strings.Contains(bootstrap, marker) {
			t.Fatalf("bootstrap missing active topology load %q", marker)
		}
	}
	for _, marker := range []string{"loadLinuxRouters(", "loadRouteRules(", "loadSpecialExits(", "loadVirtualRouterStatus(", "loadVirtualRouterBuffers(", "loadDoHSettings(", "loadDoHQueries("} {
		if strings.Contains(bootstrap, marker) {
			t.Fatalf("bootstrap eagerly loads another tab: %q", marker)
		}
	}
	if !strings.Contains(mngRoutePageHTML, "'/mng/api/route/virtual_router?omit_fake_ip_library=1'") {
		t.Fatal("topology load does not omit the Fake IP library")
	}
}

func TestMngRouteTopologyMatrixSelectionPersistsAcrossStoreReload(t *testing.T) {
	oldStore := ProbeRouteConfigStore
	t.Cleanup(func() { ProbeRouteConfigStore = oldStore })
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dataDir, probeRouteConfigStoreFile)
	if err := os.WriteFile(path, []byte(`{"virtual_router":{"enabled":false}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	initProbeRouteConfigStore()

	checkSelection := func(want []string) {
		t.Helper()
		result, err := getMngProbeVirtualRouterConfig(false)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := result["topology_matrix_hidden_node_ids"].([]string); !ok || !slices.Equal(got, want) {
			t.Fatalf("hidden nodes = %#v, want %v", result["topology_matrix_hidden_node_ids"], want)
		}
		if result["item"].(map[string]any)["enabled"] != false {
			t.Fatal("matrix selection changed the virtual router configuration")
		}
	}
	putSelection := func(body string, wantStatus int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/mng/api/route/virtual_router/topology_matrix", strings.NewReader(body))
		recorder := httptest.NewRecorder()
		mngRouteVirtualRouterTopologyMatrixHandler(recorder, req)
		if recorder.Code != wantStatus {
			t.Fatalf("status = %d, want %d, body = %s", recorder.Code, wantStatus, recorder.Body.String())
		}
	}
	checkSelection(nil)
	putSelection(`{"hidden_node_ids":["9","25","09"]}`, http.StatusOK)
	initProbeRouteConfigStore()
	checkSelection([]string{"9", "25"})
	putSelection(`{"hidden_node_ids":["0"]}`, http.StatusBadRequest)
	putSelection(`{}`, http.StatusBadRequest)
	checkSelection([]string{"9", "25"})
	putSelection(`{"hidden_node_ids":[]}`, http.StatusOK)
	initProbeRouteConfigStore()
	checkSelection(nil)
}

func TestMngVirtualRouterSideStatsErrorIgnoresStaleErrorAfterBridgeReconnect(t *testing.T) {
	side := mngVirtualRouterRouteSideStatus{
		VirtualRouter: &probeVirtualRouterRuntimeStats{
			LastPingError: "upstream bridge is unavailable",
			LastPingAt:    "2026-06-28T00:12:00Z",
		},
		BridgeStatus: &probeRouteBridgeRuntimeStatus{
			UpstreamActive: 1,
			Sessions: []probeRouteBridgeSessionSnapshot{
				{
					Direction:   "upstream",
					ConnectedAt: "2026-06-28T00:13:23Z",
				},
			},
		},
	}
	if got := mngVirtualRouterSideStatsError(side); got != "" {
		t.Fatalf("stale error=%q, want empty", got)
	}

	side.VirtualRouter.LastPingAt = "2026-06-28T00:14:00Z"
	if got := mngVirtualRouterSideStatsError(side); got != "bridge is unavailable" {
		t.Fatalf("current error=%q, want bridge is unavailable", got)
	}
}

func TestMngLinkVirtualRouterStatusHandlerReturnsRuleRuntimeStatus(t *testing.T) {
	oldRouteStore := ProbeRouteConfigStore
	oldProbeStore := ProbeStore
	probeRuntimeStore.mu.Lock()
	oldRuntimeData := probeRuntimeStore.data
	probeRuntimeStore.data = make(map[string]probeRuntimeStatus)
	probeRuntimeStore.mu.Unlock()
	t.Cleanup(func() {
		ProbeRouteConfigStore = oldRouteStore
		ProbeStore = oldProbeStore
		probeRuntimeStore.mu.Lock()
		probeRuntimeStore.data = oldRuntimeData
		probeRuntimeStore.mu.Unlock()
	})

	tmpDir := t.TempDir()
	rule := probeVirtualRouterTopologyRule{
		ID:              "rule-ab",
		Name:            "A-B",
		FromNodeID:      "1",
		ToNodeID:        "2",
		Direction:       probeVirtualRouterDirectionForward,
		FromServicePort: 12040,
		ToServicePort:   12040,
		Enabled:         true,
	}
	ProbeRouteConfigStore = &probeRouteConfigStore{
		path: filepath.Join(tmpDir, "probe_route_config.json"),
		data: probeRouteConfigStoreData{
			VirtualRouter: probeVirtualRouterConfig{
				Enabled:    true,
				FakeIPCIDR: probeVirtualRouterDefaultCIDR,
				ProbeIPs: []probeVirtualRouterProbeIP{
					{NodeID: "1", IP: "198.18.0.3"},
					{NodeID: "2", IP: "198.18.0.4"},
				},
				TopologyRules: []probeVirtualRouterTopologyRule{rule},
			},
		},
	}
	ProbeStore = &probeConfigStore{
		data: probeConfigData{
			ProbeNodes: []probeNodeRecord{
				{NodeNo: 1, NodeName: "node-1"},
				{NodeNo: 2, NodeName: "node-2"},
			},
		},
	}
	routeID := probeVirtualRouterRuntimeRouteID(rule)
	updateProbeRuntimeReportWithRelay("1", nil, nil, probeSystemMetrics{}, "v1", []probeRelayStatusItem{
		{
			RouteID:        routeID,
			RouteType:      "virtual_router",
			Role:           "relay",
			ListenHost:     "0.0.0.0",
			ListenPort:     12040,
			RouteLayer:     "auto",
			NextHost:       "node-2.local",
			NextPort:       12040,
			NextRouteLayer: "auto",
			ListenState: &probeRelayProtocolStateSnapshot{
				Endpoint: "0.0.0.0:12040",
				ListenerStatuses: []probeRelayListenerStatus{
					{Protocol: "websocket", Status: "listening", Listen: "0.0.0.0:12040"},
				},
			},
			NextState: &probeRelayProtocolStateSnapshot{
				Endpoint:         "node-2.local:12040",
				SelectedProtocol: "websocket",
				ProtocolQualities: []probeRelayProtocolQuality{
					{Protocol: "websocket-h3", Available: false, LastError: "http3 udp socket unavailable"},
					{Protocol: "websocket", Available: true, LatencyMS: 12},
				},
			},
			BridgeSessions: []probeRouteBridgeSessionSnapshot{
				{
					Direction:           "upstream",
					RemoteAddr:          "node-2.local:12040",
					StreamsCurrent:      1,
					FramesSent:          7,
					FrameBytesSent:      700,
					FramesReceived:      8,
					FrameBytesReceived:  800,
					LastFrameSentAt:     "2026-06-27T00:00:03Z",
					LastFrameReceivedAt: "2026-06-27T00:00:04Z",
				},
			},
			VirtualRouter: &probeVirtualRouterRuntimeStats{
				PacketsForwarded:          2,
				BytesForwarded:            200,
				FramesSent:                2,
				FrameBytesSent:            200,
				PingCount:                 1,
				LastPingLatencyMS:         12,
				LastPingAt:                "2026-06-27T00:00:01Z",
				LastOpenError:             "dial cloudflare candidate failed",
				LastOpenAt:                "2026-06-27T00:00:01Z",
				LastPingBridgeConnections: 1,
				LastPacketAt:              "2026-06-27T00:00:01Z",
				LastFrameAt:               "2026-06-27T00:00:01Z",
				TUNDataPlane:              true,
				TUNRXPackets:              11,
				TUNRXBytes:                1100,
				TUNTXPackets:              5,
				TUNTXBytes:                500,
			},
		},
	})
	updateProbeRuntimeReportWithRelay("2", nil, nil, probeSystemMetrics{}, "v1", []probeRelayStatusItem{
		{
			RouteID:    routeID,
			RouteType:  "virtual_router",
			Role:       "relay",
			ListenHost: "0.0.0.0",
			ListenPort: 12040,
			ListenState: &probeRelayProtocolStateSnapshot{
				Endpoint: "0.0.0.0:12040",
				ListenerStatuses: []probeRelayListenerStatus{
					{Protocol: "websocket", Status: "listening", Listen: "0.0.0.0:12040"},
				},
			},
			VirtualRouter: &probeVirtualRouterRuntimeStats{
				PacketsReceived:    3,
				BytesReceived:      300,
				FramesReceived:     3,
				FrameBytesReceived: 300,
				LastPacketAt:       "2026-06-27T00:00:02Z",
				LastFrameAt:        "2026-06-27T00:00:02Z",
			},
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/mng/api/route/virtual_router/status", nil)
	rr := httptest.NewRecorder()
	mngRouteVirtualRouterStatusHandler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var payload struct {
		Items []mngVirtualRouterRouteStatusView `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload failed: %v", err)
	}
	if len(payload.Items) != 1 {
		t.Fatalf("items=%d body=%s", len(payload.Items), rr.Body.String())
	}
	item := payload.Items[0]
	if item.Status != "ready" || item.RouteID != routeID {
		t.Fatalf("unexpected route status: %+v", item)
	}
	if item.LastError != "" {
		t.Fatalf("ready route should not expose stale connection error: %q", item.LastError)
	}
	if item.Direction != "A->B" {
		t.Fatalf("route physical direction=%q, want A->B", item.Direction)
	}
	if item.Packets != 5 || item.Bytes != 500 || item.LastLatencyMS != 12 || item.LastPacketAt != "2026-06-27T00:00:02Z" {
		t.Fatalf("unexpected route stats: %+v", item)
	}
	if item.PacketsForwarded != 2 || item.BytesForwarded != 200 || item.PacketsReceived != 3 || item.BytesReceived != 300 || item.PacketsDelivered != 0 || item.BytesDelivered != 0 {
		t.Fatalf("unexpected route packet lifecycle stats: %+v", item)
	}
	if item.FramesSent != 2 || item.FrameBytesSent != 200 || item.FramesReceived != 3 || item.FrameBytesReceived != 300 || item.LastFrameAt != "2026-06-27T00:00:02Z" {
		t.Fatalf("unexpected route frame stats: %+v", item)
	}
	if item.From.Status != "connected" || item.To.Status != "listening" {
		t.Fatalf("unexpected side status: from=%+v to=%+v", item.From, item.To)
	}
	if item.From.RouteLayer != "auto" || item.From.NextRouteLayer != "auto" || item.From.NextState == nil || item.From.NextState.SelectedProtocol != "websocket" {
		t.Fatalf("unexpected side protocol state: from=%+v", item.From)
	}
	if item.From.VirtualRouter == nil || !item.From.VirtualRouter.TUNDataPlane || item.From.VirtualRouter.TUNRXPackets != 11 || item.From.VirtualRouter.TUNRXBytes != 1100 || item.From.VirtualRouter.TUNTXPackets != 5 || item.From.VirtualRouter.TUNTXBytes != 500 {
		t.Fatalf("unexpected tun data plane stats: %+v", item.From.VirtualRouter)
	}
	if item.From.VirtualRouter.LastPingBridgeConnections != 1 {
		t.Fatalf("unexpected bridge connection count: %+v", item.From.VirtualRouter)
	}
	if len(item.From.BridgeSessions) != 1 ||
		item.From.BridgeSessions[0].FramesSent != 7 ||
		item.From.BridgeSessions[0].FrameBytesSent != 700 ||
		item.From.BridgeSessions[0].FramesReceived != 8 ||
		item.From.BridgeSessions[0].FrameBytesReceived != 800 {
		t.Fatalf("unexpected bridge session frame stats: %+v", item.From.BridgeSessions)
	}
}

func TestMngLinkVirtualRouterStatusHandlerPostDispatchesReportOnce(t *testing.T) {
	oldRouteStore := ProbeRouteConfigStore
	oldProbeStore := ProbeStore
	t.Cleanup(func() {
		ProbeRouteConfigStore = oldRouteStore
		ProbeStore = oldProbeStore
	})

	tmpDir := t.TempDir()
	ProbeRouteConfigStore = &probeRouteConfigStore{
		path: filepath.Join(tmpDir, "probe_route_config.json"),
		data: probeRouteConfigStoreData{
			VirtualRouter: probeVirtualRouterConfig{
				Enabled:    true,
				FakeIPCIDR: probeVirtualRouterDefaultCIDR,
				ProbeIPs:   []probeVirtualRouterProbeIP{{NodeID: "1", IP: "198.18.0.3"}},
			},
		},
	}
	ProbeStore = &probeConfigStore{
		data: probeConfigData{
			ProbeNodes: []probeNodeRecord{{NodeNo: 1, NodeName: "node-1"}},
		},
	}
	commandCh, cleanupSession := attachProbeVirtualRouterTestSession(t, "1")
	defer cleanupSession()

	req := httptest.NewRequest(http.MethodPost, "/mng/api/route/virtual_router/status", nil)
	rr := httptest.NewRecorder()
	mngRouteVirtualRouterStatusHandler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var payload struct {
		Sync probeRouteConfigSyncDispatchResult `json:"sync"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload failed: %v", err)
	}
	if payload.Sync.Total != 1 || payload.Sync.Dispatched != 1 || payload.Sync.Failed != 0 {
		t.Fatalf("sync result=%+v", payload.Sync)
	}
	assertProbeVirtualRouterCommandType(t, commandCh, "report_once")
}

func TestMngVirtualRouterBuffersHandlerStoresReportsAndDispatchesControls(t *testing.T) {
	clearProbeVirtualRouterTestRuntimes(t)
	setProbeVirtualRouterTestProbeStore(t, probeConfigData{ProbeNodes: []probeNodeRecord{{NodeNo: 1, NodeName: "node-1"}}})
	dropped, retries, recovered, carrierRetransmits, netstackRetransmits := uint64(2), uint64(6), uint64(4), uint64(13), uint64(29)
	updateProbeRuntimeReportWithPlatformAndBuffers("1", nil, nil, probeSystemMetrics{}, "v0.5.0", "linux", "linux", "amd64", 30, nil, probeVirtualRouterBufferReport{
		StatsStartedAt:         "2026-08-29T05:00:00Z",
		CollectedAt:            "2026-08-29T05:01:00Z",
		NetstackTCPRetransmits: &netstackRetransmits,
		Items: []probeAdaptiveQueueSnapshot{{
			ID: "frame_link.route.carrier.0.tx", Stage: "carrier_tx", Depth: 3, AllocatedCapacity: 8, MaxCapacity: 64, PeakDepth: 7, PeakAllocatedCapacity: 8,
			Dropped: &dropped, RetryEvents: &retries, RetryRecovered: &recovered, CarrierTCPRetransmits: &carrierRetransmits,
		}},
	})

	getReq := httptest.NewRequest(http.MethodGet, "/mng/api/route/virtual_router/buffers", nil)
	getRR := httptest.NewRecorder()
	mngRouteVirtualRouterBuffersHandler(getRR, getReq)
	if getRR.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", getRR.Code, getRR.Body.String())
	}
	var getPayload struct {
		Items []mngVirtualRouterBufferStatus `json:"items"`
	}
	if err := json.Unmarshal(getRR.Body.Bytes(), &getPayload); err != nil {
		t.Fatalf("decode get payload: %v", err)
	}
	if len(getPayload.Items) != 1 || len(getPayload.Items[0].Buffers.Items) != 1 || getPayload.Items[0].Buffers.Items[0].PeakDepth != 7 {
		t.Fatalf("buffer status=%+v", getPayload.Items)
	}
	buffers := getPayload.Items[0].Buffers
	queue := buffers.Items[0]
	if buffers.NetstackTCPRetransmits == nil || *buffers.NetstackTCPRetransmits != netstackRetransmits ||
		queue.Dropped == nil || *queue.Dropped != dropped || queue.RetryEvents == nil || *queue.RetryEvents != retries ||
		queue.RetryRecovered == nil || *queue.RetryRecovered != recovered || queue.CarrierTCPRetransmits == nil || *queue.CarrierTCPRetransmits != carrierRetransmits {
		t.Fatalf("missing reliability telemetry: %s", getRR.Body.String())
	}

	for _, test := range []struct {
		action      string
		commandType string
	}{{"report", "report_once"}, {"reset", "virtual_router_buffers_reset"}} {
		commandCh, cleanupSession := attachProbeVirtualRouterTestSession(t, "1")
		body := bytes.NewBufferString(`{"action":"` + test.action + `","node_id":"1"}`)
		req := httptest.NewRequest(http.MethodPost, "/mng/api/route/virtual_router/buffers", body)
		rr := httptest.NewRecorder()
		mngRouteVirtualRouterBuffersHandler(rr, req)
		if rr.Code != http.StatusOK {
			cleanupSession()
			t.Fatalf("%s status=%d body=%s", test.action, rr.Code, rr.Body.String())
		}
		assertProbeVirtualRouterCommandType(t, commandCh, test.commandType)
		cleanupSession()
	}
}

func TestLastMngVirtualRouterRouteLatencyUsesNewestPingReport(t *testing.T) {
	oldHigh := &probeVirtualRouterRuntimeStats{
		LastPingLatencyMS: 232,
		LastPingAt:        "2026-06-28T14:30:00Z",
	}
	newLow := &probeVirtualRouterRuntimeStats{
		LastPingLatencyMS: 1,
		LastPingAt:        "2026-06-28T14:31:00Z",
	}
	if got := lastMngVirtualRouterRouteLatency(oldHigh, newLow); got != 1 {
		t.Fatalf("latency=%d, want newest report latency 1", got)
	}
}

func TestMngLinkVirtualRouterHandlerSaveAndGet(t *testing.T) {
	oldStore := ProbeRouteConfigStore
	oldProbeStore := ProbeStore
	t.Cleanup(func() {
		ProbeRouteConfigStore = oldStore
		ProbeStore = oldProbeStore
	})

	tmpDir := t.TempDir()
	ProbeRouteConfigStore = &probeRouteConfigStore{
		path: filepath.Join(tmpDir, "probe_route_config.json"),
		data: probeRouteConfigStoreData{
			VirtualRouter: defaultProbeVirtualRouterConfig(),
		},
	}
	ProbeStore = &probeConfigStore{
		data: probeConfigData{
			ProbeNodes: []probeNodeRecord{
				{NodeNo: 1, NodeName: "node-1"},
				{NodeNo: 2, NodeName: "node-2"},
			},
			ProbeSecrets: map[string]string{},
		},
	}

	body := []byte(`{
  "enabled": true,
  "fake_ip_cidr": "198.18.0.0/15",
  "probe_ips": [
    {"node_id":"1","ip":"198.18.0.3"},
    {"node_id":"2","ip":"198.18.0.4","service_port":12443}
  ],
  "topology_rules": [
    {
      "id":"rule-a",
      "from_node_id":"1",
      "to_node_id":"2",
      "direction":"bidirectional",
      "from_service_domain":"edge-a.example.com",
      "from_service_port":443,
      "to_service_domain":"edge-b.internal.lan",
      "to_service_port":443,
      "route_layer":"http3",
      "enabled":true
    },
    {
      "id":"rule-b",
      "from_node_id":"1",
      "to_node_id":"2",
      "direction":"bidirectional",
      "from_service_domain":"edge-a-alt.example.com",
      "from_service_port":443,
      "to_service_domain":"api6.codex.mg.example.com",
      "to_service_port":443,
      "enabled":true
    }
  ]
}`)
	saveReq := httptest.NewRequest(http.MethodPost, "/mng/api/route/virtual_router", bytes.NewReader(body))
	saveRR := httptest.NewRecorder()
	mngRouteVirtualRouterHandler(saveRR, saveReq)
	if saveRR.Code != http.StatusOK {
		t.Fatalf("save status=%d body=%s", saveRR.Code, saveRR.Body.String())
	}

	getReq := httptest.NewRequest(http.MethodGet, "/mng/api/route/virtual_router", nil)
	getRR := httptest.NewRecorder()
	mngRouteVirtualRouterHandler(getRR, getReq)
	if getRR.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", getRR.Code, getRR.Body.String())
	}
	var payload struct {
		Item probeVirtualRouterConfig `json:"item"`
	}
	if err := json.Unmarshal(getRR.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode get payload failed: %v", err)
	}
	if len(payload.Item.ProbeIPs) != 2 {
		t.Fatalf("probe ips=%+v, want 2", payload.Item.ProbeIPs)
	}
	if payload.Item.ProbeIPs[0].ServicePort != probeVirtualRouterDefaultServicePort || payload.Item.ProbeIPs[1].ServicePort != 12443 {
		t.Fatalf("probe service ports=%+v", payload.Item.ProbeIPs)
	}
	if len(payload.Item.TopologyRules) != 2 || payload.Item.TopologyRules[0].Direction != probeVirtualRouterDirectionForward {
		t.Fatalf("topology rules=%+v", payload.Item.TopologyRules)
	}
	first := payload.Item.TopologyRules[0]
	if first.FromServiceDomain != "edge-a.example.com" || first.FromServicePort != 443 || first.ToServiceDomain != "edge-b.internal.lan" || first.ToServicePort != 0 {
		t.Fatalf("service config not persisted: %+v", first)
	}
	if first.RouteLayer != "http3" || payload.Item.TopologyRules[1].RouteLayer != "auto" {
		t.Fatalf("topology route layers=%+v", payload.Item.TopologyRules)
	}
	if strings.TrimSpace(first.Secret) == "" {
		t.Fatalf("virtual router rule secret should be generated")
	}
	if payload.Item.TopologyRules[1].FromServicePort != 443 || payload.Item.TopologyRules[1].ToServicePort != 0 {
		t.Fatalf("topology rule ports were not normalized: %+v", payload.Item.TopologyRules)
	}
	if payload.Item.TopologyRules[1].ToServiceDomain != "api6.codex.mg.example.com" {
		t.Fatalf("IPv6 DDNS domain was rewritten: %+v", payload.Item.TopologyRules[1])
	}

	raw, err := os.ReadFile(filepath.Join(tmpDir, "probe_route_config.json"))
	if err != nil {
		t.Fatalf("read route config store failed: %v", err)
	}
	var stored probeRouteConfigStoreData
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("decode route config store failed: %v", err)
	}
	if len(stored.VirtualRouter.TopologyRules) != 2 {
		t.Fatalf("route config store topology rules=%+v, want 2", stored.VirtualRouter.TopologyRules)
	}
	if stored.VirtualRouter.TopologyRules[1].ToServiceDomain != "api6.codex.mg.example.com" {
		t.Fatalf("IPv6 DDNS domain not persisted: %+v", stored.VirtualRouter.TopologyRules[1])
	}
}

func TestMngLinkVirtualRouterHandlerCanOmitFakeIPLibrary(t *testing.T) {
	oldStore := ProbeRouteConfigStore
	oldProbeStore := ProbeStore
	t.Cleanup(func() {
		ProbeRouteConfigStore = oldStore
		ProbeStore = oldProbeStore
	})
	ProbeRouteConfigStore = &probeRouteConfigStore{
		data: probeRouteConfigStoreData{
			VirtualRouter: defaultProbeVirtualRouterConfig(),
			VirtualRouterFakeIP: probeVirtualRouterFakeIPLibrary{
				Version: 7,
				Items:   []probeVirtualRouterFakeIPEntry{{Domain: "example.com", FakeIP: "198.18.1.2"}},
			},
		},
	}
	ProbeStore = &probeConfigStore{data: probeConfigData{ProbeSecrets: map[string]string{}}}

	for _, tc := range []struct {
		path        string
		wantLibrary bool
	}{
		{path: "/mng/api/route/virtual_router", wantLibrary: true},
		{path: "/mng/api/route/virtual_router?omit_fake_ip_library=1", wantLibrary: false},
	} {
		rr := httptest.NewRecorder()
		mngRouteVirtualRouterHandler(rr, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", tc.path, rr.Code, rr.Body.String())
		}
		var payload struct {
			Item map[string]json.RawMessage `json:"item"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode GET %s: %v", tc.path, err)
		}
		_, hasLibrary := payload.Item["fake_ip_library"]
		if hasLibrary != tc.wantLibrary {
			t.Fatalf("GET %s fake_ip_library present=%t, want %t", tc.path, hasLibrary, tc.wantLibrary)
		}
		if !tc.wantLibrary {
			if _, ok := payload.Item["topology_rules"]; !ok {
				t.Fatalf("GET %s missing topology_rules", tc.path)
			}
		}
	}
}

func TestMngLinkVirtualRouterHandlerReturnsCloudflareCopilotDomainsWithoutChangingProbePort(t *testing.T) {
	oldStore := ProbeRouteConfigStore
	oldProbeStore := ProbeStore
	oldCloudflareStore := CloudflareStore
	t.Cleanup(func() {
		ProbeRouteConfigStore = oldStore
		ProbeStore = oldProbeStore
		CloudflareStore = oldCloudflareStore
	})

	tmpDir := t.TempDir()
	ProbeRouteConfigStore = &probeRouteConfigStore{
		path: filepath.Join(tmpDir, "probe_route_config.json"),
		data: probeRouteConfigStoreData{
			VirtualRouter: defaultProbeVirtualRouterConfig(),
		},
	}
	ProbeStore = &probeConfigStore{
		data: probeConfigData{
			ProbeNodes: []probeNodeRecord{
				{NodeNo: 1, NodeName: "node-1"},
				{NodeNo: 2, NodeName: "node-2"},
			},
			ProbeSecrets: map[string]string{},
		},
	}
	CloudflareStore = &cloudflareStore{
		data: cloudflareStoreData{ZoneName: "example.com"},
	}
	cfDomain := buildCloudflareCopilotCandidateDomain(2, "example.com")

	body := []byte(`{
  "enabled": true,
  "fake_ip_cidr": "198.18.0.0/15",
  "probe_ips": [
    {"node_id":"1","ip":"198.18.0.3","service_port":12040},
    {"node_id":"2","ip":"198.18.0.4","service_port":12443}
  ],
  "topology_rules": [
    {"id":"rule-a","from_node_id":"1","to_node_id":"2","to_service_domain":"` + cfDomain + `","enabled":true}
  ]
}`)
	saveReq := httptest.NewRequest(http.MethodPost, "/mng/api/route/virtual_router", bytes.NewReader(body))
	saveRR := httptest.NewRecorder()
	mngRouteVirtualRouterHandler(saveRR, saveReq)
	if saveRR.Code != http.StatusOK {
		t.Fatalf("save status=%d body=%s", saveRR.Code, saveRR.Body.String())
	}
	var savePayload struct {
		Item      probeVirtualRouterConfig        `json:"item"`
		CFDomains []mngProbeVirtualRouterCFDomain `json:"cf_domains"`
	}
	if err := json.Unmarshal(saveRR.Body.Bytes(), &savePayload); err != nil {
		t.Fatalf("decode save payload failed: %v", err)
	}
	if len(savePayload.Item.ProbeIPs) != 2 || savePayload.Item.ProbeIPs[1].ServicePort != 12443 {
		t.Fatalf("probe service port should not be rewritten for cf domain: %+v", savePayload.Item.ProbeIPs)
	}
	if len(savePayload.Item.TopologyRules) != 1 || savePayload.Item.TopologyRules[0].ToServiceDomain != cfDomain || savePayload.Item.TopologyRules[0].ToServicePort != 0 {
		t.Fatalf("topology rule should keep cf domain and omit port: %+v", savePayload.Item.TopologyRules)
	}
	found := false
	for _, item := range savePayload.CFDomains {
		if item.NodeID == "2" && item.Domain == cfDomain {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("cf domains=%+v, want node 2 domain %q", savePayload.CFDomains, cfDomain)
	}
}

func TestMngLinkVirtualRouterHandlerRejectsProbeIPOutsideReservedPool(t *testing.T) {
	oldStore := ProbeRouteConfigStore
	t.Cleanup(func() { ProbeRouteConfigStore = oldStore })
	ProbeRouteConfigStore = &probeRouteConfigStore{path: filepath.Join(t.TempDir(), "probe_route_config.json")}

	body := []byte(`{"probe_ips":[{"node_id":"1","ip":"198.18.4.1"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/mng/api/route/virtual_router", bytes.NewReader(body))
	rr := httptest.NewRecorder()
	mngRouteVirtualRouterHandler(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400", rr.Code, rr.Body.String())
	}
}

func TestMngLinkVirtualRouterHandlerRejectsInvalidProbeServicePort(t *testing.T) {
	oldStore := ProbeRouteConfigStore
	t.Cleanup(func() { ProbeRouteConfigStore = oldStore })
	ProbeRouteConfigStore = &probeRouteConfigStore{path: filepath.Join(t.TempDir(), "probe_route_config.json")}

	body := []byte(`{
  "probe_ips":[
    {"node_id":"1","ip":"198.18.0.3"},
    {"node_id":"2","ip":"198.18.0.4","service_port":65536}
  ]
}`)
	req := httptest.NewRequest(http.MethodPost, "/mng/api/route/virtual_router", bytes.NewReader(body))
	rr := httptest.NewRecorder()
	mngRouteVirtualRouterHandler(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400", rr.Code, rr.Body.String())
	}
}

func TestMngLinkVirtualRouterHandlerPreservesExistingTopologyRuleIDWhenPayloadOmitsIt(t *testing.T) {
	oldStore := ProbeRouteConfigStore
	oldProbeStore := ProbeStore
	t.Cleanup(func() {
		ProbeRouteConfigStore = oldStore
		ProbeStore = oldProbeStore
	})

	existingRule := probeVirtualRouterTopologyRule{
		ID:              "rule-stable",
		FromNodeID:      "1",
		ToNodeID:        "2",
		ToServiceDomain: "edge-b.example.test",
		ToServicePort:   12040,
		UserID:          "admin",
		UserPublicKey:   "public-key",
		Secret:          "existing-secret",
		AuthTicket:      "existing-ticket",
		Enabled:         true,
	}
	originalRouteID := probeVirtualRouterRuntimeRouteID(existingRule)
	ProbeRouteConfigStore = &probeRouteConfigStore{
		path: filepath.Join(t.TempDir(), "probe_route_config.json"),
		data: probeRouteConfigStoreData{
			VirtualRouter: probeVirtualRouterConfig{
				Enabled: true,
				TopologyRules: []probeVirtualRouterTopologyRule{
					existingRule,
				},
			},
		},
	}
	ProbeStore = &probeConfigStore{data: probeConfigData{
		ProbeNodes: []probeNodeRecord{
			{NodeNo: 1, NodeName: "node-1"},
			{NodeNo: 2, NodeName: "node-2"},
			{NodeNo: 3, NodeName: "node-3"},
		},
		ProbeSecrets: map[string]string{},
	}}

	body := []byte(`{
  "enabled": true,
  "topology_rules": [
    {"from_node_id":"1","to_node_id":"2","to_service_domain":"edge-b.example.test","enabled":true},
    {"from_node_id":"2","to_node_id":"3","to_service_domain":"edge-c.example.test","enabled":true}
  ]
}`)
	req := httptest.NewRequest(http.MethodPost, "/mng/api/route/virtual_router", bytes.NewReader(body))
	rr := httptest.NewRecorder()
	mngRouteVirtualRouterHandler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var payload struct {
		Item probeVirtualRouterConfig `json:"item"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload failed: %v", err)
	}
	if len(payload.Item.TopologyRules) != 2 {
		t.Fatalf("topology rules=%+v, want 2", payload.Item.TopologyRules)
	}
	kept := payload.Item.TopologyRules[0]
	if kept.ID != existingRule.ID {
		t.Fatalf("existing rule id=%q, want %q", kept.ID, existingRule.ID)
	}
	if probeVirtualRouterRuntimeRouteID(kept) != originalRouteID {
		t.Fatalf("route id changed: got %s want %s", probeVirtualRouterRuntimeRouteID(kept), originalRouteID)
	}
	if kept.Secret != existingRule.Secret || kept.UserID != existingRule.UserID || kept.UserPublicKey != existingRule.UserPublicKey {
		t.Fatalf("existing auth identity should be preserved when payload omits it: %+v", kept)
	}
	if payload.Item.TopologyRules[1].ID == "" || payload.Item.TopologyRules[1].ID == existingRule.ID {
		t.Fatalf("new rule id should be newly allocated: %+v", payload.Item.TopologyRules[1])
	}
}

func TestMngLinkVirtualRouterRouteRulesHandlerSaveSortsAndTopologySavePreserves(t *testing.T) {
	oldStore := ProbeRouteConfigStore
	oldProbeStore := ProbeStore
	t.Cleanup(func() {
		ProbeRouteConfigStore = oldStore
		ProbeStore = oldProbeStore
	})

	tmpDir := t.TempDir()
	ProbeRouteConfigStore = &probeRouteConfigStore{
		path: filepath.Join(tmpDir, "probe_route_config.json"),
		data: probeRouteConfigStoreData{
			VirtualRouter: probeVirtualRouterConfig{
				Enabled:    true,
				FakeIPCIDR: probeVirtualRouterDefaultCIDR,
			},
		},
	}
	ProbeStore = &probeConfigStore{
		data: probeConfigData{
			ProbeNodes: []probeNodeRecord{
				{NodeNo: 1, NodeName: "node-1"},
				{NodeNo: 2, NodeName: "node-2"},
				{NodeNo: 3, NodeName: "node-3"},
			},
			ProbeSecrets: map[string]string{},
		},
	}

	body := []byte(`{
  "items": [
    {
      "name": "media",
      "action": "probe_exit",
      "exit_node_id": "2",
      "backup_exit_node_id": "3",
      "entries": [
        "\"domain_suffix:.Reddit.COM\",",
        "\"cidr:91.108.4.9/22\",",
        "domain_keyword:API.AAAA,",
        "Example.NET",
        "Google.*",
        "*.YouTube.*",
        "203.0.113.9/24",
        "198.51.100.7",
        "\"domain_suffix:reddit.com\"",
        "- DOMAIN-SUFFIX,githubusercontent.com,Github",
        "- 'DOMAIN-SUFFIX,cdn-telegram.org,Telegram'",
        "- 'IP-CIDR,91.108.8.0/22,Telegram'"
      ]
    },
    {
      "name": "alpha",
      "action": "reject",
      "entries": ["- 'DOMAIN-PREFIX,API.AAAA,Test'"]
    }
  ]
}`)
	saveReq := httptest.NewRequest(http.MethodPost, "/mng/api/route/virtual_router/route_rules", bytes.NewReader(body))
	saveRR := httptest.NewRecorder()
	mngRouteVirtualRouterRouteRulesHandler(saveRR, saveReq)
	if saveRR.Code != http.StatusOK {
		t.Fatalf("save status=%d body=%s", saveRR.Code, saveRR.Body.String())
	}
	var savePayload struct {
		Items []probeVirtualRouterRouteRule `json:"items"`
	}
	if err := json.Unmarshal(saveRR.Body.Bytes(), &savePayload); err != nil {
		t.Fatalf("decode save payload failed: %v", err)
	}
	if len(savePayload.Items) != 2 || savePayload.Items[0].Name != "alpha" || savePayload.Items[1].Name != "media" {
		t.Fatalf("groups not sorted by name: %+v", savePayload.Items)
	}
	if savePayload.Items[0].Action != probeVirtualRouterRouteRuleActionReject || savePayload.Items[0].ExitNodeID != "" {
		t.Fatalf("alpha action=%q exit=%q, want reject without exit", savePayload.Items[0].Action, savePayload.Items[0].ExitNodeID)
	}
	media := savePayload.Items[1]
	if media.Action != probeVirtualRouterRouteRuleActionExit || media.ExitNodeID != "2" || media.BackupExitNodeID != "3" {
		t.Fatalf("media action=%q exit=%q backup=%q, want probe_exit nodes 2/3", media.Action, media.ExitNodeID, media.BackupExitNodeID)
	}
	wantEntries := []string{
		"cidr:198.51.100.7/32",
		"cidr:203.0.113.0/24",
		"cidr:91.108.4.0/22",
		"cidr:91.108.8.0/22",
		"domain_keyword:.youtube.",
		"domain_keyword:api.aaaa",
		"domain_prefix:google.",
		"domain_suffix:cdn-telegram.org",
		"domain_suffix:example.net",
		"domain_suffix:githubusercontent.com",
		"domain_suffix:reddit.com",
	}
	if strings.Join(media.Entries, "\n") != strings.Join(wantEntries, "\n") {
		t.Fatalf("entries=%+v, want %+v", media.Entries, wantEntries)
	}

	topologyBody := []byte(`{
  "enabled": true,
  "fake_ip_cidr": "198.18.0.0/15",
  "probe_ips": [
    {"node_id":"1","ip":"198.18.0.3"},
    {"node_id":"2","ip":"198.18.0.4"}
  ],
  "topology_rules": [
    {"id":"rule-a","from_node_id":"1","to_node_id":"2","to_service_port":12040,"enabled":true}
  ]
}`)
	topologyReq := httptest.NewRequest(http.MethodPost, "/mng/api/route/virtual_router", bytes.NewReader(topologyBody))
	topologyRR := httptest.NewRecorder()
	mngRouteVirtualRouterHandler(topologyRR, topologyReq)
	if topologyRR.Code != http.StatusOK {
		t.Fatalf("topology save status=%d body=%s", topologyRR.Code, topologyRR.Body.String())
	}

	getReq := httptest.NewRequest(http.MethodGet, "/mng/api/route/virtual_router/route_rules", nil)
	getRR := httptest.NewRecorder()
	mngRouteVirtualRouterRouteRulesHandler(getRR, getReq)
	if getRR.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", getRR.Code, getRR.Body.String())
	}
	var getPayload struct {
		Items []probeVirtualRouterRouteRule `json:"items"`
	}
	if err := json.Unmarshal(getRR.Body.Bytes(), &getPayload); err != nil {
		t.Fatalf("decode get payload failed: %v", err)
	}
	if len(getPayload.Items) != 2 || getPayload.Items[1].Name != "media" {
		t.Fatalf("route rules should survive topology save: %+v", getPayload.Items)
	}
	if getPayload.Items[0].Action != probeVirtualRouterRouteRuleActionReject || getPayload.Items[1].Action != probeVirtualRouterRouteRuleActionExit || getPayload.Items[1].ExitNodeID != "2" || getPayload.Items[1].BackupExitNodeID != "3" {
		t.Fatalf("route rule actions should survive topology save: %+v", getPayload.Items)
	}
	for _, test := range []struct {
		name string
		rule probeVirtualRouterRouteRule
	}{
		{"same node", probeVirtualRouterRouteRule{Name: "bad", Action: "probe_exit", ExitNodeID: "2", BackupExitNodeID: "2"}},
		{"unknown node", probeVirtualRouterRouteRule{Name: "bad", Action: "probe_exit", ExitNodeID: "2", BackupExitNodeID: "99"}},
		{"direct action", probeVirtualRouterRouteRule{Name: "bad", Action: "direct", BackupExitNodeID: "3"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := validateMngProbeVirtualRouterRouteRule(test.rule, 0); err == nil {
				t.Fatalf("invalid backup exit accepted: %+v", test.rule)
			}
		})
	}
}

func TestMngLinkVirtualRouterRouteRulesHandlerPatchSavesOnlyOneGroup(t *testing.T) {
	oldStore := ProbeRouteConfigStore
	oldProbeStore := ProbeStore
	t.Cleanup(func() {
		ProbeRouteConfigStore = oldStore
		ProbeStore = oldProbeStore
	})

	tmpDir := t.TempDir()
	ProbeRouteConfigStore = &probeRouteConfigStore{
		path: filepath.Join(tmpDir, "probe_route_config.json"),
		data: probeRouteConfigStoreData{
			VirtualRouter: probeVirtualRouterConfig{
				Enabled:    true,
				FakeIPCIDR: probeVirtualRouterDefaultCIDR,
				RouteRules: []probeVirtualRouterRouteRule{
					{
						ID:      "rr-alpha",
						Name:    "alpha",
						Action:  probeVirtualRouterRouteRuleActionDirect,
						Entries: []string{"domain_suffix:alpha.example"},
					},
					{
						ID:         "rr-beta",
						Name:       "beta",
						Action:     probeVirtualRouterRouteRuleActionExit,
						ExitNodeID: "2",
						Entries:    []string{"domain_suffix:beta.example"},
					},
				},
			},
		},
	}
	ProbeStore = &probeConfigStore{
		data: probeConfigData{
			ProbeNodes: []probeNodeRecord{
				{NodeNo: 1, NodeName: "node-1"},
				{NodeNo: 2, NodeName: "node-2"},
			},
			ProbeSecrets: map[string]string{},
		},
	}

	updateBody := []byte(`{
  "item": {
    "id": "rr-beta",
    "name": "beta-updated",
    "action": "reject",
    "entries": ["domain_suffix:updated.example"]
  }
}`)
	updateReq := httptest.NewRequest(http.MethodPatch, "/mng/api/route/virtual_router/route_rules", bytes.NewReader(updateBody))
	updateRR := httptest.NewRecorder()
	mngRouteVirtualRouterRouteRulesHandler(updateRR, updateReq)
	if updateRR.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", updateRR.Code, updateRR.Body.String())
	}
	var updatePayload struct {
		Item probeVirtualRouterRouteRule `json:"item"`
	}
	if err := json.Unmarshal(updateRR.Body.Bytes(), &updatePayload); err != nil {
		t.Fatalf("decode patch payload failed: %v", err)
	}
	if updatePayload.Item.ID != "rr-beta" || updatePayload.Item.Name != "beta-updated" || updatePayload.Item.Action != probeVirtualRouterRouteRuleActionReject {
		t.Fatalf("patched item=%+v", updatePayload.Item)
	}

	ProbeRouteConfigStore.mu.RLock()
	rulesAfterUpdate := normalizeProbeVirtualRouterRouteRules(ProbeRouteConfigStore.data.VirtualRouter.RouteRules)
	ProbeRouteConfigStore.mu.RUnlock()
	if len(rulesAfterUpdate) != 2 {
		t.Fatalf("rules after patch=%+v", rulesAfterUpdate)
	}
	if rulesAfterUpdate[0].ID != "rr-alpha" || strings.Join(rulesAfterUpdate[0].Entries, "\n") != "domain_suffix:alpha.example" {
		t.Fatalf("unpatched rule changed: %+v", rulesAfterUpdate[0])
	}

	createBody := []byte(`{
  "item": {
    "name": "gamma",
    "action": "direct",
    "entries": ["domain_suffix:gamma.example"]
  }
}`)
	createReq := httptest.NewRequest(http.MethodPatch, "/mng/api/route/virtual_router/route_rules", bytes.NewReader(createBody))
	createRR := httptest.NewRecorder()
	mngRouteVirtualRouterRouteRulesHandler(createRR, createReq)
	if createRR.Code != http.StatusOK {
		t.Fatalf("create patch status=%d body=%s", createRR.Code, createRR.Body.String())
	}
	var createPayload struct {
		Item probeVirtualRouterRouteRule `json:"item"`
	}
	if err := json.Unmarshal(createRR.Body.Bytes(), &createPayload); err != nil {
		t.Fatalf("decode create payload failed: %v", err)
	}
	if createPayload.Item.ID == "" || createPayload.Item.Name != "gamma" {
		t.Fatalf("created item=%+v", createPayload.Item)
	}

	ProbeRouteConfigStore.mu.RLock()
	rulesAfterCreate := normalizeProbeVirtualRouterRouteRules(ProbeRouteConfigStore.data.VirtualRouter.RouteRules)
	ProbeRouteConfigStore.mu.RUnlock()
	if len(rulesAfterCreate) != 3 {
		t.Fatalf("rules after create=%+v", rulesAfterCreate)
	}
	if rulesAfterCreate[0].ID != "rr-alpha" || rulesAfterCreate[1].ID != "rr-beta" {
		t.Fatalf("existing rules changed while creating one group: %+v", rulesAfterCreate)
	}
}

func TestMngLinkVirtualRouterTopologyRulesHandlerPatchSavesOnlyOneRule(t *testing.T) {
	oldStore := ProbeRouteConfigStore
	oldProbeStore := ProbeStore
	t.Cleanup(func() {
		ProbeRouteConfigStore = oldStore
		ProbeStore = oldProbeStore
	})

	tmpDir := t.TempDir()
	ProbeRouteConfigStore = &probeRouteConfigStore{
		path: filepath.Join(tmpDir, "probe_route_config.json"),
		data: probeRouteConfigStoreData{
			VirtualRouter: probeVirtualRouterConfig{
				Enabled:    true,
				FakeIPCIDR: probeVirtualRouterDefaultCIDR,
				ProbeIPs: []probeVirtualRouterProbeIP{
					{NodeID: "1", IP: "198.18.0.3"},
					{NodeID: "2", IP: "198.18.0.4"},
					{NodeID: "3", IP: "198.18.0.5"},
				},
				TopologyRules: []probeVirtualRouterTopologyRule{
					{ID: "vr-a", FromNodeID: "1", ToNodeID: "2", Direction: probeVirtualRouterDirectionForward, RouteLayer: "auto", Secret: "secret-a", Enabled: true},
					{ID: "vr-b", FromNodeID: "2", ToNodeID: "3", Direction: probeVirtualRouterDirectionForward, RouteLayer: "websocket", Secret: "secret-b", AuthTicket: "ticket-b", Enabled: true},
				},
				RouteRules: []probeVirtualRouterRouteRule{{
					ID: "rr-direct", Name: "direct", Action: probeVirtualRouterRouteRuleActionDirect, Entries: []string{"domain_suffix:example.com"},
				}},
			},
		},
	}
	ProbeStore = &probeConfigStore{data: probeConfigData{
		ProbeNodes: []probeNodeRecord{{NodeNo: 1}, {NodeNo: 2}, {NodeNo: 3}},
	}}

	updateBody := []byte(`{"item":{"id":"vr-b","from_node_id":"1","to_node_id":"3","direction":"forward","to_service_domain":"node-3.example.com","route_layer":"http3","enabled":true}}`)
	updateReq := httptest.NewRequest(http.MethodPatch, "/mng/api/route/virtual_router/topology_rules", bytes.NewReader(updateBody))
	updateRR := httptest.NewRecorder()
	mngRouteVirtualRouterTopologyRulesHandler(updateRR, updateReq)
	if updateRR.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", updateRR.Code, updateRR.Body.String())
	}
	var updatePayload struct {
		Item probeVirtualRouterTopologyRule `json:"item"`
	}
	if err := json.Unmarshal(updateRR.Body.Bytes(), &updatePayload); err != nil {
		t.Fatalf("decode patch payload failed: %v", err)
	}
	if updatePayload.Item.ID != "vr-b" || updatePayload.Item.FromNodeID != "1" || updatePayload.Item.ToNodeID != "3" || updatePayload.Item.RouteLayer != "http3" {
		t.Fatalf("patched item=%+v", updatePayload.Item)
	}
	if updatePayload.Item.Secret != "secret-b" || updatePayload.Item.AuthTicket != "ticket-b" {
		t.Fatalf("private identity fields were not preserved: %+v", updatePayload.Item)
	}

	ProbeRouteConfigStore.mu.RLock()
	configAfterUpdate := normalizeProbeVirtualRouterConfig(ProbeRouteConfigStore.data.VirtualRouter)
	ProbeRouteConfigStore.mu.RUnlock()
	if len(configAfterUpdate.TopologyRules) != 2 || configAfterUpdate.TopologyRules[0].ID != "vr-a" || configAfterUpdate.TopologyRules[0].Secret != "secret-a" {
		t.Fatalf("unpatched topology rule changed: %+v", configAfterUpdate.TopologyRules)
	}
	if len(configAfterUpdate.RouteRules) != 1 || configAfterUpdate.RouteRules[0].ID != "rr-direct" {
		t.Fatalf("route rules changed while saving topology rule: %+v", configAfterUpdate.RouteRules)
	}

	createBody := []byte(`{"item":{"from_node_id":"3","to_node_id":"1","direction":"forward","route_layer":"auto","enabled":true}}`)
	createReq := httptest.NewRequest(http.MethodPatch, "/mng/api/route/virtual_router/topology_rules", bytes.NewReader(createBody))
	createRR := httptest.NewRecorder()
	mngRouteVirtualRouterTopologyRulesHandler(createRR, createReq)
	if createRR.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", createRR.Code, createRR.Body.String())
	}
	var createPayload struct {
		Item probeVirtualRouterTopologyRule `json:"item"`
	}
	if err := json.Unmarshal(createRR.Body.Bytes(), &createPayload); err != nil {
		t.Fatalf("decode create payload failed: %v", err)
	}
	if strings.TrimSpace(createPayload.Item.ID) == "" || createPayload.Item.FromNodeID != "3" || createPayload.Item.ToNodeID != "1" {
		t.Fatalf("created item=%+v", createPayload.Item)
	}

	ProbeRouteConfigStore.mu.RLock()
	configAfterCreate := normalizeProbeVirtualRouterConfig(ProbeRouteConfigStore.data.VirtualRouter)
	ProbeRouteConfigStore.mu.RUnlock()
	if len(configAfterCreate.TopologyRules) != 3 || configAfterCreate.TopologyRules[0].ID != "vr-a" || configAfterCreate.TopologyRules[1].ID != "vr-b" {
		t.Fatalf("existing topology rules changed while creating one: %+v", configAfterCreate.TopologyRules)
	}
}

func TestMngLinkVirtualRouterRouteRulesHandlerUpdatesFakeIPExit(t *testing.T) {
	oldStore := ProbeRouteConfigStore
	oldProbeStore := ProbeStore
	t.Cleanup(func() {
		ProbeRouteConfigStore = oldStore
		ProbeStore = oldProbeStore
	})

	tmpDir := t.TempDir()
	ProbeRouteConfigStore = &probeRouteConfigStore{
		path: filepath.Join(tmpDir, "probe_route_config.json"),
		data: probeRouteConfigStoreData{
			VirtualRouter: probeVirtualRouterConfig{
				Enabled:    true,
				FakeIPCIDR: probeVirtualRouterDefaultCIDR,
				RouteRules: []probeVirtualRouterRouteRule{{
					ID:         "rr-media",
					Name:       "media",
					Action:     probeVirtualRouterRouteRuleActionExit,
					ExitNodeID: "2",
					Entries:    []string{"domain_suffix:reddit.com"},
				}},
			},
			VirtualRouterFakeIP: probeVirtualRouterFakeIPLibrary{
				Version:   7,
				UpdatedAt: "2026-07-07T00:00:00Z",
				Items: []probeVirtualRouterFakeIPEntry{{
					Domain:     "www.reddit.com",
					FakeIP:     "198.18.4.9",
					RuleID:     "rr-media",
					Action:     probeVirtualRouterRouteRuleActionExit,
					ExitNodeID: "2",
					ExpiresAt:  time.Now().UTC().Add(30 * 24 * time.Hour).Format(time.RFC3339),
					UpdatedAt:  "2026-07-07T00:00:00Z",
				}},
			},
		},
	}
	ProbeStore = &probeConfigStore{
		data: probeConfigData{
			ProbeNodes: []probeNodeRecord{
				{NodeNo: 1, NodeName: "node-1"},
				{NodeNo: 2, NodeName: "node-2"},
				{NodeNo: 3, NodeName: "node-3"},
			},
			ProbeSecrets: map[string]string{},
		},
	}

	body := []byte(`{
  "items": [
    {
      "id": "rr-media",
      "name": "media",
      "action": "probe_exit",
      "exit_node_id": "3",
      "entries": ["domain_suffix:reddit.com"]
    }
  ]
}`)
	saveReq := httptest.NewRequest(http.MethodPost, "/mng/api/route/virtual_router/route_rules", bytes.NewReader(body))
	saveRR := httptest.NewRecorder()
	mngRouteVirtualRouterRouteRulesHandler(saveRR, saveReq)
	if saveRR.Code != http.StatusOK {
		t.Fatalf("save status=%d body=%s", saveRR.Code, saveRR.Body.String())
	}

	ProbeRouteConfigStore.mu.RLock()
	library := normalizeProbeVirtualRouterFakeIPLibrary(ProbeRouteConfigStore.data.VirtualRouterFakeIP)
	ProbeRouteConfigStore.mu.RUnlock()
	if library.Version != 8 || len(library.Items) != 1 {
		t.Fatalf("fake ip library=%+v", library)
	}
	item := library.Items[0]
	if item.Domain != "www.reddit.com" || item.FakeIP != "198.18.4.9" || item.RuleID != "rr-media" || item.ExitNodeID != "3" {
		t.Fatalf("fake ip entry did not follow route exit update: %+v", item)
	}

	getReq := httptest.NewRequest(http.MethodGet, "/mng/api/route/virtual_router", nil)
	getRR := httptest.NewRecorder()
	mngRouteVirtualRouterHandler(getRR, getReq)
	if getRR.Code != http.StatusOK {
		t.Fatalf("get virtual router status=%d body=%s", getRR.Code, getRR.Body.String())
	}
	var getPayload struct {
		Item probeVirtualRouterConfig `json:"item"`
	}
	if err := json.Unmarshal(getRR.Body.Bytes(), &getPayload); err != nil {
		t.Fatalf("decode virtual router payload failed: %v", err)
	}
	if len(getPayload.Item.FakeIPLibrary.Items) != 1 || getPayload.Item.FakeIPLibrary.Items[0].ExitNodeID != "3" {
		t.Fatalf("visible fake ip library did not update: %+v", getPayload.Item.FakeIPLibrary)
	}
}
