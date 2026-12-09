package tests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudhelper/probe_controller/internal/core"
)

func TestDashboardRouteAndRootRedirect(t *testing.T) {
	mux := core.NewMux()

	reqDashboard := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	rrDashboard := httptest.NewRecorder()
	mux.ServeHTTP(rrDashboard, reqDashboard)

	if rrDashboard.Code != http.StatusOK {
		t.Fatalf("expected GET /dashboard 200, got %d", rrDashboard.Code)
	}

	reqRoot := httptest.NewRequest(http.MethodGet, "/", nil)
	rrRoot := httptest.NewRecorder()
	mux.ServeHTTP(rrRoot, reqRoot)

	if rrRoot.Code != http.StatusFound {
		t.Fatalf("expected GET / 302, got %d", rrRoot.Code)
	}
	if got := rrRoot.Header().Get("Location"); got != "/dashboard" {
		t.Fatalf("expected redirect to /dashboard, got %q", got)
	}
}

func TestDashboardStatusRouteNoAuthRequired(t *testing.T) {
	core.SetServerStartTimeForTest(time.Now().Add(-1 * time.Minute))
	mux := core.NewMux()

	req := httptest.NewRequest(http.MethodGet, "/dashboard/status", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected GET /dashboard/status 200, got %d", rr.Code)
	}

	var payload map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("failed to parse /dashboard/status response: %v", err)
	}
	if _, ok := payload["uptime"]; !ok {
		t.Fatalf("expected uptime field in /dashboard/status response")
	}
}

func TestFaviconRoutesNoAuthRequired(t *testing.T) {
	mux := core.NewMux()

	reqSVG := httptest.NewRequest(http.MethodGet, "/favicon.svg", nil)
	rrSVG := httptest.NewRecorder()
	mux.ServeHTTP(rrSVG, reqSVG)
	if rrSVG.Code != http.StatusOK {
		t.Fatalf("expected GET /favicon.svg 200, got %d", rrSVG.Code)
	}
	if got := rrSVG.Header().Get("Content-Type"); got == "" {
		t.Fatalf("expected content-type for /favicon.svg")
	}

	reqICO := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
	rrICO := httptest.NewRecorder()
	mux.ServeHTTP(rrICO, reqICO)
	if rrICO.Code != http.StatusFound {
		t.Fatalf("expected GET /favicon.ico 302, got %d", rrICO.Code)
	}
	if got := rrICO.Header().Get("Location"); got != "/favicon.svg" {
		t.Fatalf("expected /favicon.ico redirect to /favicon.svg, got %q", got)
	}
}

func TestDashboardProbesExposeMachineUptime(t *testing.T) {
	core.ResetProbeRuntimeStoreForTest()
	t.Cleanup(core.ResetProbeRuntimeStoreForTest)
	restoreStore := core.SetProbeNodesAndNetworkMonitorTasksForTest(map[int]string{1: "probe-a"}, nil)
	t.Cleanup(restoreStore)
	core.UpdateProbeRuntimeReportForTest("1", 3661)
	mux := core.NewMux()

	req := httptest.NewRequest(http.MethodGet, "/dashboard/probes", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected GET /dashboard/probes 200, got %d", rr.Code)
	}
	var payload struct {
		Items []struct {
			MachineUptimeSeconds int64 `json:"machine_uptime_seconds"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("failed to parse /dashboard/probes response: %v", err)
	}
	if len(payload.Items) != 1 {
		t.Fatalf("expected one probe item, got %d", len(payload.Items))
	}
	if payload.Items[0].MachineUptimeSeconds != 3661 {
		t.Fatalf("machine uptime=%d want 3661", payload.Items[0].MachineUptimeSeconds)
	}
}

func TestDashboardProbesExposeRuntimeLocations(t *testing.T) {
	core.ResetProbeRuntimeStoreForTest()
	t.Cleanup(core.ResetProbeRuntimeStoreForTest)
	restoreStore := core.SetProbeNodesAndNetworkMonitorTasksForTest(map[int]string{1: "probe-a"}, nil)
	t.Cleanup(restoreStore)
	t.Cleanup(core.SeedProbeIPMetaCacheForTest("8.8.8.8", "United States California", "Google"))
	t.Cleanup(core.SeedProbeIPMetaCacheForTest("2001:4860:4860::8888", "United States California", "中国电信"))
	core.UpdateProbeRuntimeReportWithIPsForTest(
		"1",
		[]string{"10.0.0.8", "192.168.1.9", "169.254.1.2", "8.8.8.8"},
		[]string{"fe80::1", "fd00::1", "2001:4860:4860::8888"},
	)
	mux := core.NewMux()

	req := httptest.NewRequest(http.MethodGet, "/dashboard/probes", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected GET /dashboard/probes 200, got %d", rr.Code)
	}
	var payload struct {
		Items []struct {
			NodeNo      int      `json:"node_no"`
			Locations   []string `json:"locations"`
			IPv4Carrier string   `json:"ipv4_carrier"`
			IPv6Carrier string   `json:"ipv6_carrier"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("failed to parse /dashboard/probes response: %v", err)
	}
	if len(payload.Items) != 1 || payload.Items[0].NodeNo != 1 {
		t.Fatalf("unexpected probe items: %+v", payload.Items)
	}
	if len(payload.Items[0].Locations) != 1 || payload.Items[0].Locations[0] != "United States California" {
		t.Fatalf("locations=%v, want only public address [United States California] without local/private tags", payload.Items[0].Locations)
	}
	if payload.Items[0].IPv4Carrier != "Google" || payload.Items[0].IPv6Carrier != "中国电信" {
		t.Fatalf("carriers=%q/%q, want Google/中国电信", payload.Items[0].IPv4Carrier, payload.Items[0].IPv6Carrier)
	}
}

func TestDashboardProbesHideDeletedAndAndroidClients(t *testing.T) {
	core.ResetProbeRuntimeStoreForTest()
	t.Cleanup(core.ResetProbeRuntimeStoreForTest)
	restoreStore := core.SetProbeNodeRecordsAndNetworkMonitorTasksForTest([]core.ProbeNodeForTest{
		{NodeNo: 1, NodeName: "probe-a", TargetSystem: "linux"},
		{NodeNo: 2, NodeName: "android-client", TargetSystem: "android"},
		{NodeNo: 3, NodeName: "deleted-probe", TargetSystem: "linux", Deleted: true},
	}, nil)
	t.Cleanup(restoreStore)
	core.UpdateProbeRuntimeReportForTest("1", 100)
	core.UpdateProbeRuntimeReportForTest("2", 200)
	core.UpdateProbeRuntimeReportForTest("3", 300)
	mux := core.NewMux()

	req := httptest.NewRequest(http.MethodGet, "/dashboard/probes", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected GET /dashboard/probes 200, got %d", rr.Code)
	}
	var payload struct {
		Items []struct {
			NodeNo int `json:"node_no"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("failed to parse /dashboard/probes response: %v", err)
	}
	if len(payload.Items) != 1 || payload.Items[0].NodeNo != 1 {
		t.Fatalf("expected only linux active probe 1, got %+v", payload.Items)
	}
}

func TestDashboardNetworkRouteNoAuthRequired(t *testing.T) {
	restorePath := core.SetProbeNetworkMonitorResultStorePathForTest(filepath.Join(t.TempDir(), "network_monitor_results"))
	t.Cleanup(restorePath)
	restoreTasks := core.SetProbeNodesAndNetworkMonitorTasksForTest(map[int]string{1: "probe-a"}, map[string]string{"task-1": "外网测试"})
	t.Cleanup(restoreTasks)
	if err := core.AppendProbeNetworkMonitorResultForTest("1", "task-1", time.Now().UTC().Add(-time.Minute).Format(time.RFC3339), 23.5, 1.5); err != nil {
		t.Fatalf("AppendProbeNetworkMonitorResultForTest failed: %v", err)
	}
	mux := core.NewMux()

	req := httptest.NewRequest(http.MethodGet, "/dashboard/network", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected GET /dashboard/network 200, got %d", rr.Code)
	}
	var payload struct {
		Items []struct {
			NodeNo int `json:"node_no"`
			Series []struct {
				TaskName string `json:"task_name"`
				Points   []struct {
					LatencyAvgMS float64 `json:"latency_avg_ms"`
					LossPercent  float64 `json:"loss_percent"`
				} `json:"points"`
			} `json:"series"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("failed to parse /dashboard/network response: %v", err)
	}
	if len(payload.Items) != 1 || len(payload.Items[0].Series) != 1 || len(payload.Items[0].Series[0].Points) != 1 {
		t.Fatalf("unexpected network payload: %+v", payload)
	}
	if payload.Items[0].NodeNo != 1 {
		t.Fatalf("node_no=%d want 1", payload.Items[0].NodeNo)
	}
	if payload.Items[0].Series[0].TaskName != "外网测试" {
		t.Fatalf("task_name=%q want 外网测试", payload.Items[0].Series[0].TaskName)
	}
	if payload.Items[0].Series[0].Points[0].LatencyAvgMS != 23.5 || payload.Items[0].Series[0].Points[0].LossPercent != 1.5 {
		t.Fatalf("point=%+v", payload.Items[0].Series[0].Points[0])
	}
}

func TestDashboardNetworkExposesLocationsAndVendor(t *testing.T) {
	core.ResetProbeRuntimeStoreForTest()
	t.Cleanup(core.ResetProbeRuntimeStoreForTest)
	restorePath := core.SetProbeNetworkMonitorResultStorePathForTest(filepath.Join(t.TempDir(), "network_monitor_results"))
	t.Cleanup(restorePath)
	restoreStore := core.SetProbeNodeRecordsAndNetworkMonitorTasksForTest([]core.ProbeNodeForTest{
		{NodeNo: 1, NodeName: "probe-a", TargetSystem: "linux", VendorName: "Acme", VendorURL: "https://vendor.example.com"},
	}, map[string]string{"task-1": "外网测试"})
	t.Cleanup(restoreStore)
	t.Cleanup(core.SeedProbeIPMetaCacheForTest("1.1.1.1", "Japan Tokyo", "Cloudflare"))
	core.UpdateProbeRuntimeReportWithIPsForTest("1", []string{"10.0.0.8", "1.1.1.1"}, []string{"fe80::1"})
	if err := core.AppendProbeNetworkMonitorResultForTest("1", "task-1", time.Now().UTC().Add(-time.Minute).Format(time.RFC3339), 23.5, 1.5); err != nil {
		t.Fatalf("AppendProbeNetworkMonitorResultForTest failed: %v", err)
	}
	mux := core.NewMux()

	req := httptest.NewRequest(http.MethodGet, "/dashboard/network", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected GET /dashboard/network 200, got %d", rr.Code)
	}
	var payload struct {
		Items []struct {
			NodeNo      int      `json:"node_no"`
			VendorName  string   `json:"vendor_name"`
			VendorURL   string   `json:"vendor_url"`
			Locations   []string `json:"locations"`
			IPv4Carrier string   `json:"ipv4_carrier"`
			IPv6Carrier string   `json:"ipv6_carrier"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("failed to parse /dashboard/network response: %v", err)
	}
	if len(payload.Items) != 1 || payload.Items[0].NodeNo != 1 {
		t.Fatalf("unexpected network items: %+v", payload.Items)
	}
	if payload.Items[0].VendorName != "Acme" || payload.Items[0].VendorURL != "https://vendor.example.com" {
		t.Fatalf("vendor=%q/%q", payload.Items[0].VendorName, payload.Items[0].VendorURL)
	}
	if len(payload.Items[0].Locations) != 1 || payload.Items[0].Locations[0] != "Japan Tokyo" {
		t.Fatalf("locations=%v, want [Japan Tokyo]", payload.Items[0].Locations)
	}
	if payload.Items[0].IPv4Carrier != "Cloudflare" || payload.Items[0].IPv6Carrier != "" {
		t.Fatalf("carriers=%q/%q, want Cloudflare/empty", payload.Items[0].IPv4Carrier, payload.Items[0].IPv6Carrier)
	}
}

func TestDashboardNetworkHideDeletedAndAndroidClients(t *testing.T) {
	restorePath := core.SetProbeNetworkMonitorResultStorePathForTest(filepath.Join(t.TempDir(), "network_monitor_results"))
	t.Cleanup(restorePath)
	restoreStore := core.SetProbeNodeRecordsAndNetworkMonitorTasksForTest([]core.ProbeNodeForTest{
		{NodeNo: 1, NodeName: "probe-a", TargetSystem: "linux"},
		{NodeNo: 2, NodeName: "android-client", TargetSystem: "android"},
		{NodeNo: 3, NodeName: "deleted-probe", TargetSystem: "linux", Deleted: true},
	}, map[string]string{"task-1": "外网测试"})
	t.Cleanup(restoreStore)
	sampleAt := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	for _, nodeID := range []string{"1", "2", "3"} {
		if err := core.AppendProbeNetworkMonitorResultForTest(nodeID, "task-1", sampleAt, 23.5, 1.5); err != nil {
			t.Fatalf("AppendProbeNetworkMonitorResultForTest node %s failed: %v", nodeID, err)
		}
	}
	mux := core.NewMux()

	req := httptest.NewRequest(http.MethodGet, "/dashboard/network", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected GET /dashboard/network 200, got %d", rr.Code)
	}
	var payload struct {
		Items []struct {
			NodeNo int `json:"node_no"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("failed to parse /dashboard/network response: %v", err)
	}
	if len(payload.Items) != 1 || payload.Items[0].NodeNo != 1 {
		t.Fatalf("expected only linux active probe 1, got %+v", payload.Items)
	}
}

func TestDashboardPrefixedFaviconRoutesNoAuthRequired(t *testing.T) {
	mux := core.NewMux()

	reqSVG := httptest.NewRequest(http.MethodGet, "/dashboard/favicon.svg", nil)
	rrSVG := httptest.NewRecorder()
	mux.ServeHTTP(rrSVG, reqSVG)
	if rrSVG.Code != http.StatusOK {
		t.Fatalf("expected GET /dashboard/favicon.svg 200, got %d", rrSVG.Code)
	}
	if got := rrSVG.Header().Get("Content-Type"); got == "" {
		t.Fatalf("expected content-type for /dashboard/favicon.svg")
	}

	reqICO := httptest.NewRequest(http.MethodGet, "/dashboard/favicon.ico", nil)
	rrICO := httptest.NewRecorder()
	mux.ServeHTTP(rrICO, reqICO)
	if rrICO.Code != http.StatusFound {
		t.Fatalf("expected GET /dashboard/favicon.ico 302, got %d", rrICO.Code)
	}
	if got := rrICO.Header().Get("Location"); got != "/dashboard/favicon.svg" {
		t.Fatalf("expected /dashboard/favicon.ico redirect to /dashboard/favicon.svg, got %q", got)
	}
}

func TestDashboardMeshRouteRemoved(t *testing.T) {
	mux := core.NewMux()
	req := httptest.NewRequest(http.MethodGet, "/dashboard/mesh", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected GET /dashboard/mesh 404, got %d", rr.Code)
	}
}

func TestDashboardProbesExposeConnectionsRateAndProcesses(t *testing.T) {
	core.ResetProbeRuntimeStoreForTest()
	t.Cleanup(core.ResetProbeRuntimeStoreForTest)
	restoreStore := core.SetProbeNodesAndNetworkMonitorTasksForTest(map[int]string{1: "probe-a"}, nil)
	t.Cleanup(restoreStore)
	tcp, udp, procs := 58, 14, 132
	core.UpdateProbeRuntimeReportWithSystemTelemetryForTest("1", 4096, 2048, true, &tcp, &udp, &procs)
	mux := core.NewMux()

	req := httptest.NewRequest(http.MethodGet, "/dashboard/probes", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected GET /dashboard/probes 200, got %d", rr.Code)
	}
	var payload struct {
		Items []struct {
			System struct {
				NetworkRateAvailable bool   `json:"network_rate_available"`
				NetworkRXBytesPerSec uint64 `json:"network_rx_bytes_per_sec"`
				NetworkTXBytesPerSec uint64 `json:"network_tx_bytes_per_sec"`
				TCPConnections       *int   `json:"tcp_connections"`
				UDPConnections       *int   `json:"udp_connections"`
				ProcessCount         *int   `json:"process_count"`
			} `json:"system"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("failed to parse /dashboard/probes response: %v", err)
	}
	if len(payload.Items) != 1 {
		t.Fatalf("expected 1 probe item, got %d", len(payload.Items))
	}
	sys := payload.Items[0].System
	if !sys.NetworkRateAvailable || sys.NetworkRXBytesPerSec != 4096 || sys.NetworkTXBytesPerSec != 2048 {
		t.Fatalf("unexpected network rate: %+v", sys)
	}
	if sys.TCPConnections == nil || *sys.TCPConnections != 58 || sys.UDPConnections == nil || *sys.UDPConnections != 14 || sys.ProcessCount == nil || *sys.ProcessCount != 132 {
		t.Fatalf("unexpected connection/process metrics: %+v", sys)
	}
}
