package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNetworkMonitorStandaloneTargetsProtocolsAndToggleNodes(t *testing.T) {
	oldStore := ProbeStore
	ProbeStore = &probeConfigStore{data: probeConfigData{}}
	t.Cleanup(func() { ProbeStore = oldStore })

	cases := []struct {
		name     string
		proto    string
		target   string
		wantProt string
		wantAddr string
	}{
		{"icmp ip", "icmp", "1.1.1.1", "icmp", "1.1.1.1"},
		{"icmp host", "", "Example.COM", "icmp", "example.com"},
		{"tcp ping", "tcp", "tcp://1.1.1.1:443", "tcp", "1.1.1.1:443"},
		{"udp ping", "udp", "8.8.8.8:53", "udp", "8.8.8.8:53"},
		{"http ping", "http", "example.com/health", "http", "https://example.com/health"},
	}

	var createdIDs []string
	for _, tc := range cases {
		created, err := upsertProbeNetworkMonitorTaskLocked(mngProbeNetworkMonitorTaskUpsertRequest{
			Name:     tc.name,
			Protocol: tc.proto,
			Target:   tc.target,
			NodeIDs:  []string{},
			CycleSec: 300,
			Enabled:  true,
		})
		if err != nil {
			t.Fatalf("%s create failed: %v", tc.name, err)
		}
		if created.Protocol != tc.wantProt || len(created.Targets) != 1 || created.Targets[0] != tc.wantAddr {
			t.Fatalf("%s got proto=%q targets=%v want %q [%q]", tc.name, created.Protocol, created.Targets, tc.wantProt, tc.wantAddr)
		}
		if len(created.NodeIDs) != 0 {
			t.Fatalf("%s expected empty node_ids initially, got %v", tc.name, created.NodeIDs)
		}
		createdIDs = append(createdIDs, created.ID)
	}

	// TCP target without port defaults to :443 (both IPv4/domain and IPv6).
	tcpDefault, err := upsertProbeNetworkMonitorTaskLocked(mngProbeNetworkMonitorTaskUpsertRequest{
		Name:     "tcp default 443",
		Protocol: "tcp",
		Target:   "1.1.1.1",
		Enabled:  true,
	})
	if err != nil || len(tcpDefault.Targets) != 1 || tcpDefault.Targets[0] != "1.1.1.1:443" {
		t.Fatalf("expected tcp target without port to default to 1.1.1.1:443, got task=%+v err=%v", tcpDefault, err)
	}
	tcpDefaultV6, err := upsertProbeNetworkMonitorTaskLocked(mngProbeNetworkMonitorTaskUpsertRequest{
		Name:     "tcp v6 default 443",
		Protocol: "tcp",
		Target:   "2606:4700::1111",
		Enabled:  true,
	})
	if err != nil || len(tcpDefaultV6.Targets) != 1 || tcpDefaultV6.Targets[0] != "[2606:4700::1111]:443" {
		t.Fatalf("expected ipv6 tcp target without port to default to [2606:4700::1111]:443, got task=%+v err=%v", tcpDefaultV6, err)
	}
	// UDP target without port should still be rejected.
	if _, err := upsertProbeNetworkMonitorTaskLocked(mngProbeNetworkMonitorTaskUpsertRequest{
		Name:     "bad udp",
		Protocol: "udp",
		Target:   "1.1.1.1",
		Enabled:  true,
	}); err == nil {
		t.Fatal("expected udp target without port to be rejected")
	}

	// Toggle node 1 and node 2 on for the TCP target.
	task, affected, err := toggleProbeNetworkMonitorTaskNodesLocked(createdIDs[2], []string{"1", "2"}, true)
	if err != nil {
		t.Fatalf("toggle on failed: %v", err)
	}
	if len(task.NodeIDs) != 2 || len(affected) != 2 {
		t.Fatalf("toggle on task=%+v affected=%v", task, affected)
	}

	// Editing target metadata with nil NodeIDs preserves existing checked probes.
	edited, err := upsertProbeNetworkMonitorTaskLocked(mngProbeNetworkMonitorTaskUpsertRequest{
		ID:       createdIDs[2],
		Name:     "TCP 443 Edited",
		Protocol: "tcp",
		Target:   "1.0.0.1:443",
		CycleSec: 120,
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("edit failed: %v", err)
	}
	if len(edited.NodeIDs) != 2 || edited.CycleSec != 120 || edited.Targets[0] != "1.0.0.1:443" {
		t.Fatalf("edit did not preserve node_ids or update fields: %+v", edited)
	}

	// Toggle node 1 off leaves node 2 enabled.
	taskAfterOff, affectedOff, err := toggleProbeNetworkMonitorTaskNodesLocked(createdIDs[2], []string{"1"}, false)
	if err != nil {
		t.Fatalf("toggle off failed: %v", err)
	}
	if len(taskAfterOff.NodeIDs) != 1 || taskAfterOff.NodeIDs[0] != "2" || len(affectedOff) != 1 || affectedOff[0] != "1" {
		t.Fatalf("toggle off got nodes=%v affected=%v", taskAfterOff.NodeIDs, affectedOff)
	}
}

func TestMngMonitorAPIsRequireAuthAndServeOverviewAnd24hMatrix(t *testing.T) {
	mux := NewMux()
	for _, path := range []string{"/mng/monitor", "/mng/api/monitor/overview", "/mng/api/monitor/mesh", "/mng/api/monitor/network-matrix"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized && rr.Code != http.StatusFound {
			t.Fatalf("expected auth guard on %s, got %d", path, rr.Code)
		}
	}

	ResetProbeRuntimeStoreForTest()
	t.Cleanup(ResetProbeRuntimeStoreForTest)
	restorePath := SetProbeNetworkMonitorResultStorePathForTest(filepath.Join(t.TempDir(), "network_monitor_results"))
	t.Cleanup(restorePath)
	t.Cleanup(setProbeTrafficStoreDirForTest(t.TempDir()))

	oldStore := ProbeStore
	ProbeStore = &probeConfigStore{data: probeConfigData{
		ProbeNodes: []probeNodeRecord{
			{NodeNo: 1, NodeName: "hk-node", TargetSystem: "linux"},
			{NodeNo: 2, NodeName: "idle-node", TargetSystem: "linux"},
		},
		NetworkMonitorTasks: []probeNetworkMonitorTaskRecord{
			{
				ID:        "task-tcp-1",
				Name:      "CF 443",
				Protocol:  "tcp",
				NodeIDs:   []string{"1"},
				Targets:   []string{"1.1.1.1:443"},
				Count:     4,
				TimeoutMS: 1000,
				CycleSec:  600,
				Enabled:   true,
			},
		},
	}}
	t.Cleanup(func() { ProbeStore = oldStore })

	tcp, udp, procs := 64, 12, 140
	UpdateProbeRuntimeReportWithSystemTelemetryForTest("1", 8192, 4096, true, &tcp, &udp, &procs)
	sampleAt := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	if err := AppendProbeNetworkMonitorResultForTest("1", "task-tcp-1", sampleAt, 18.4, 0); err != nil {
		t.Fatalf("seed result failed: %v", err)
	}

	// Overview handler
	ovReq := httptest.NewRequest(http.MethodGet, "/mng/api/monitor/overview", nil)
	ovRR := httptest.NewRecorder()
	mngMonitorOverviewHandler(ovRR, ovReq)
	if ovRR.Code != http.StatusOK {
		t.Fatalf("overview status=%d", ovRR.Code)
	}
	var ovPayload struct {
		Items []mngMonitorProbeOverviewItem `json:"items"`
	}
	if err := json.Unmarshal(ovRR.Body.Bytes(), &ovPayload); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if len(ovPayload.Items) != 2 || ovPayload.Items[0].System.TCPConnections == nil || *ovPayload.Items[0].System.TCPConnections != 64 || ovPayload.Items[0].System.ProcessCount == nil || *ovPayload.Items[0].System.ProcessCount != 140 {
		t.Fatalf("unexpected overview payload: %+v", ovPayload.Items)
	}

	// 24h Network Matrix handler
	matReq := httptest.NewRequest(http.MethodGet, "/mng/api/monitor/network-matrix", nil)
	matRR := httptest.NewRecorder()
	mngMonitorNetworkMatrixHandler(matRR, matReq)
	if matRR.Code != http.StatusOK {
		t.Fatalf("network matrix status=%d", matRR.Code)
	}
	var matPayload mngMonitorNetworkMatrixPayload
	if err := json.Unmarshal(matRR.Body.Bytes(), &matPayload); err != nil {
		t.Fatalf("decode matrix: %v", err)
	}
	if len(matPayload.Targets) != 1 || matPayload.Targets[0].Protocol != "tcp" || matPayload.Targets[0].Target != "1.1.1.1:443" {
		t.Fatalf("unexpected matrix targets: %+v", matPayload.Targets)
	}
	if len(matPayload.Nodes) != 1 || matPayload.Nodes[0].NodeID != "1" || len(matPayload.Cells) != 1 || !matPayload.Cells[0].Available || len(matPayload.Cells[0].Points) == 0 {
		t.Fatalf("unexpected matrix cells (disabled node 2 should be excluded): nodes=%+v cells=%+v", matPayload.Nodes, matPayload.Cells)
	}
}

func TestMngMonitorAndProbeGridPagesIncludeExpectedMarkers(t *testing.T) {
	for _, want := range []string{
		`id="tile-monitor"`,
		`href="/mng/monitor"`,
	} {
		if !strings.Contains(mngPanelPageHTML, want) {
			t.Fatalf("panel page missing %q", want)
		}
	}
	for _, want := range []string{
		`data-tab="resources"`,
		`data-tab="netproc"`,
		`data-tab="network"`,
		`data-tab="mesh"`,
		`/mng/api/monitor/overview`,
		`/mng/api/monitor/network-matrix`,
		`/mng/api/monitor/mesh`,
		`hour24-strip`,
	} {
		if !strings.Contains(mngMonitorPageHTML, want) {
			t.Fatalf("monitor page missing %q", want)
		}
	}
	for _, want := range []string{
		`id="network-matrix-wrap"`,
		`id="btn-network-add-target"`,
		`id="net-target-protocol"`,
		`value="icmp"`,
		`value="tcp"`,
		`value="udp"`,
		`value="http"`,
		`/mng/api/probe/network-monitor/task/toggle-nodes`,
	} {
		if !strings.Contains(mngProbePageHTML, want) {
			t.Fatalf("probe page missing %q", want)
		}
	}
}
