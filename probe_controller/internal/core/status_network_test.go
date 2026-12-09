package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDashboardProbeVisibilityHidesPublicViewsWithoutStoppingMonitoring(t *testing.T) {
	t.Cleanup(SetProbeNodesAndNetworkMonitorTasksForTest(map[int]string{1: "private-probe", 2: "public-probe"}, map[string]string{"latency": "外网"}))
	t.Cleanup(SetProbeNetworkMonitorResultStorePathForTest(filepath.Join(t.TempDir(), "results")))
	t.Cleanup(setProbeTrafficStoreDirForTest(t.TempDir()))
	ResetProbeRuntimeStoreForTest()
	t.Cleanup(ResetProbeRuntimeStoreForTest)
	ProbeStore.path = filepath.Join(t.TempDir(), "probe.json")
	ProbeStore.data.NetworkMesh = probeNetworkMeshConfig{
		Links: []probeNetworkMeshLink{{SourceNodeID: "1", TargetNodeID: "2", IPv4: true}},
	}
	UpdateProbeRuntimeReportForTest("1", 10)
	UpdateProbeRuntimeReportForTest("2", 11)
	timestamp := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	if err := AppendProbeNetworkMonitorResultForTest("1", "latency", timestamp, 12, 0); err != nil {
		t.Fatal(err)
	}

	checkDashboard := func(visible bool) {
		t.Helper()
		for _, view := range []struct {
			path    string
			handler http.HandlerFunc
		}{
			{"/dashboard/probes", dashboardProbesHandler},
			{"/dashboard/network?scale=minute", dashboardNetworkHandler},
			{"/dashboard/mesh", dashboardMeshHandler},
		} {
			rr := httptest.NewRecorder()
			view.handler(rr, httptest.NewRequest(http.MethodGet, view.path, nil))
			if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "private-probe") != visible {
				t.Fatalf("%s: expected visibility %t, got HTTP %d body %s", view.path, visible, rr.Code, rr.Body.String())
			}
		}
	}
	edit := func(field string) {
		t.Helper()
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mng/api/probe/node/update",
			strings.NewReader(`{"node_no":1,"node_name":"private-probe","target_system":"linux"`+field+`}`))
		mngProbeNodeUpdateHandler(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("update HTTP %d: %s", rr.Code, rr.Body.String())
		}
	}

	checkDashboard(true)
	edit(`,"show_on_dashboard":false`)
	checkDashboard(false)
	if node := loadProbeNodesLocked()[0]; !isProbeMeshEligibleNode(node) {
		t.Fatal("hiding the probe should leave it eligible for mesh monitoring")
	}
	edit("")
	data, err := os.ReadFile(ProbeStore.path)
	if err != nil {
		t.Fatal(err)
	}
	var stored probeConfigData
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	if node := stored.ProbeNodes[0]; node.ShowOnDashboard == nil || *node.ShowOnDashboard {
		t.Fatalf("update with omitted visibility reset the stored preference: %+v", node.ShowOnDashboard)
	}
	edit(`,"show_on_dashboard":true`)
	checkDashboard(true)
}

func TestDashboardProbeNetworkLatestAndPublicContract(t *testing.T) {
	restore := SetProbeNodesAndNetworkMonitorTasksForTest(map[int]string{1: "probe"}, map[string]string{"a": "外网", "b": "待采样", "c": "停用", "d": "其他节点"})
	t.Cleanup(restore)
	t.Cleanup(SetProbeNetworkMonitorResultStorePathForTest(filepath.Join(t.TempDir(), "results")))
	t.Cleanup(setProbeTrafficStoreDirForTest(t.TempDir()))
	ResetProbeRuntimeStoreForTest()
	t.Cleanup(ResetProbeRuntimeStoreForTest)
	for i := range ProbeStore.data.NetworkMonitorTasks {
		task := &ProbeStore.data.NetworkMonitorTasks[i]
		if task.ID == "c" {
			task.Enabled = false
		}
		if task.ID == "d" {
			task.NodeIDs = []string{"2"}
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := AppendProbeNetworkMonitorResultForTest("1", "a", now.Add(-time.Minute).Format(time.RFC3339), 12, 0); err != nil {
		t.Fatal(err)
	}
	// A newer total-loss result must replace the previous healthy latency.
	_, err := appendProbeNetworkMonitorResult(probeNetworkMonitorResultRecord{
		ID: "legacy-result", NodeID: "1", TaskID: "a", Timestamp: now.Format(time.RFC3339),
		Error: "private-error-token", Results: []probeNetworkMonitorTargetResult{{
			Target: "private-target-token", Sent: 5, Received: 0, LossPercent: 100,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Late delivery of an older sample must not replace the latest snapshot.
	if err := AppendProbeNetworkMonitorResultForTest("1", "a", now.Add(-2*time.Minute).Format(time.RFC3339), 99, 0); err != nil {
		t.Fatal(err)
	}
	UpdateProbeRuntimeReportForTest("1", 10)
	rr := httptest.NewRecorder()
	dashboardProbesHandler(rr, httptest.NewRequest(http.MethodGet, "/dashboard/probes", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	for _, secret := range []string{"private-target-token", "private-error-token", "node_id", "targets"} {
		if strings.Contains(rr.Body.String(), secret) {
			t.Fatalf("public response leaked %q", secret)
		}
	}
	var response struct{ Items []dashboardPublicProbeItem }
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Items) != 1 || len(response.Items[0].Network) != 2 {
		t.Fatalf("unexpected public items: %+v", response.Items)
	}
	byID := map[string]dashboardPublicProbeNetwork{}
	for _, item := range response.Items[0].Network {
		byID[item.TaskID] = item
	}
	a, b := byID["a"], byID["b"]
	if !a.Available || a.Stale || a.LossPercent != 100 || a.LatencyAvgMS != -1 || a.Timestamp != now.Format(time.RFC3339) {
		t.Fatalf("latest total-loss result=%+v", a)
	}
	if b.Available || b.Timestamp != "" || b.LatencyAvgMS != -1 || b.LossPercent != -1 {
		t.Fatalf("missing measurements must not become zero: %+v", b)
	}
	// Chart points must agree with the latest card: a total-loss sample has
	// no RTT, rather than an artificial drop of the latency line to 0 ms.
	rr = httptest.NewRecorder()
	dashboardNetworkHandler(rr, httptest.NewRequest(http.MethodGet, "/dashboard/network?scale=minute", nil))
	var chart struct {
		Items []dashboardPublicNetworkProbeItem
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &chart); err != nil {
		t.Fatal(err)
	}
	if len(chart.Items) != 1 || len(chart.Items[0].Series) != 1 {
		t.Fatalf("unexpected chart: %+v", chart.Items)
	}
	points := chart.Items[0].Series[0].Points
	latest := points[len(points)-1]
	if latest.LatencyAvgMS != -1 || latest.LossPercent != 100 {
		t.Fatalf("total-loss chart point fabricated latency: %+v", latest)
	}
}

func TestDashboardNetworkWeightedMetricsKeepMissingSeparateFromZero(t *testing.T) {
	points := []dashboardNetworkWeightedPoint{
		{Timestamp: "2026-11-12T01:00:00Z", LossSum: 100, LossCount: 1, ResultCount: 1},
		{Timestamp: "2026-11-12T01:01:00Z", LatencyCount: 1, LossCount: 1, ResultCount: 1},
		{Timestamp: "2026-11-12T01:02:00Z", LatencySum: 80, LatencyCount: 1, ResultCount: 1},
	}
	minute := bucketDashboardWeightedNetworkPoints(points, "minute")
	if len(minute) != 3 || minute[0].LatencyAvgMS != -1 || minute[0].LossPercent != 100 ||
		minute[1].LatencyAvgMS != 0 || minute[1].LossPercent != 0 || minute[2].LossPercent != -1 {
		t.Fatalf("missing metrics became zero: %+v", minute)
	}
	hour := bucketDashboardWeightedNetworkPoints(points, "hour")
	if len(hour) != 1 || hour[0].LatencyAvgMS != 40 || hour[0].LossPercent != 50 {
		t.Fatalf("missing metrics diluted averages: %+v", hour)
	}
}

func TestDashboardProbeNetworkFreshnessAndLegacyStore(t *testing.T) {
	t.Cleanup(SetProbeNetworkMonitorResultStorePathForTest(filepath.Join(t.TempDir(), "results")))
	now := time.Now().UTC().Truncate(time.Second)
	tasks := []probeNetworkMonitorTaskRecord{{ID: "a", Name: "A", NodeIDs: []string{"1"}, CycleSec: 60, Count: 1, TimeoutMS: 1000, Enabled: true}}
	// Exercise legacy raw-only stores without history.Latest or chart rollups.
	err := saveProbeNetworkMonitorResultsForNodeToDiskLocked("1", []probeNetworkMonitorResultRecord{{
		ID: "legacy-raw", NodeID: "1", TaskID: "a", Timestamp: now.Format(time.RFC3339),
		Results: []probeNetworkMonitorTargetResult{{Sent: 5, Received: 4, LatencyAvgMS: 23.5, LossPercent: 20}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		online bool
		now    time.Time
		stale  bool
	}{
		{"fresh", true, now, false},
		{"overdue", true, now.Add(3 * time.Minute), true},
		{"offline", false, now, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := dashboardProbeNetwork("1", tasks, tc.online, tc.now)
			if len(items) != 1 || !items[0].Available || items[0].Stale != tc.stale || items[0].LatencyAvgMS != 23.5 || items[0].LossPercent != 20 {
				t.Fatalf("unexpected summary: %+v", items)
			}
		})
	}
	if got := dashboardProbeNetwork("2", tasks, true, now); len(got) != 0 {
		t.Fatalf("other node must not inherit tasks: %+v", got)
	}
}

func TestDashboardJSONEndpointsSupportETag304(t *testing.T) {
	restore := SetProbeNodesAndNetworkMonitorTasksForTest(map[int]string{1: "probe-etag"}, map[string]string{"a": "电信"})
	t.Cleanup(restore)
	t.Cleanup(SetProbeNetworkMonitorResultStorePathForTest(filepath.Join(t.TempDir(), "results")))
	t.Cleanup(setProbeTrafficStoreDirForTest(t.TempDir()))
	ResetProbeRuntimeStoreForTest()
	t.Cleanup(ResetProbeRuntimeStoreForTest)
	now := time.Now().UTC().Truncate(time.Second)
	if err := AppendProbeNetworkMonitorResultForTest("1", "a", now.Add(-time.Minute).Format(time.RFC3339), 18.5, 0); err != nil {
		t.Fatal(err)
	}
	UpdateProbeRuntimeReportForTest("1", 120)

	rr1 := httptest.NewRecorder()
	dashboardProbesHandler(rr1, httptest.NewRequest(http.MethodGet, "/dashboard/probes", nil))
	if rr1.Code != http.StatusOK {
		t.Fatalf("probes status=%d", rr1.Code)
	}
	etag := rr1.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("expected ETag on /dashboard/probes")
	}

	req2 := httptest.NewRequest(http.MethodGet, "/dashboard/probes", nil)
	req2.Header.Set("If-None-Match", etag)
	rr2 := httptest.NewRecorder()
	dashboardProbesHandler(rr2, req2)
	if rr2.Code != http.StatusNotModified {
		t.Fatalf("expected 304 on /dashboard/probes with matching ETag, got %d", rr2.Code)
	}

	rrNet1 := httptest.NewRecorder()
	dashboardNetworkHandler(rrNet1, httptest.NewRequest(http.MethodGet, "/dashboard/network?scale=minute", nil))
	if rrNet1.Code != http.StatusOK {
		t.Fatalf("network status=%d", rrNet1.Code)
	}
	netETag := rrNet1.Header().Get("ETag")
	if netETag == "" {
		t.Fatalf("expected ETag on /dashboard/network")
	}
	reqNet2 := httptest.NewRequest(http.MethodGet, "/dashboard/network?scale=minute", nil)
	reqNet2.Header.Set("If-None-Match", netETag)
	rrNet2 := httptest.NewRecorder()
	dashboardNetworkHandler(rrNet2, reqNet2)
	if rrNet2.Code != http.StatusNotModified {
		t.Fatalf("expected 304 on /dashboard/network with matching ETag, got %d", rrNet2.Code)
	}
}

func TestDashboardNetworkHour24ScaleReturnsPast24HoursHourly(t *testing.T) {
	restore := SetProbeNodesAndNetworkMonitorTasksForTest(map[int]string{1: "probe-24h"}, map[string]string{"a": "电信"})
	t.Cleanup(restore)
	t.Cleanup(SetProbeNetworkMonitorResultStorePathForTest(filepath.Join(t.TempDir(), "results")))
	now := time.Now().UTC().Truncate(time.Hour)
	if err := AppendProbeNetworkMonitorResultForTest("1", "a", now.Add(-26*time.Hour).Format(time.RFC3339), 50, 0); err != nil {
		t.Fatal(err)
	}
	if err := AppendProbeNetworkMonitorResultForTest("1", "a", now.Add(-3*time.Hour).Add(10*time.Minute).Format(time.RFC3339), 20, 0); err != nil {
		t.Fatal(err)
	}
	if err := AppendProbeNetworkMonitorResultForTest("1", "a", now.Add(-3*time.Hour).Add(30*time.Minute).Format(time.RFC3339), 30, 10); err != nil {
		t.Fatal(err)
	}
	if err := AppendProbeNetworkMonitorResultForTest("1", "a", now.Add(5*time.Minute).Format(time.RFC3339), 25, 0); err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	dashboardNetworkHandler(rr, httptest.NewRequest(http.MethodGet, "/dashboard/network?scale=hour24", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var payload struct {
		Scale string                            `json:"scale"`
		Items []dashboardPublicNetworkProbeItem `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Scale != "hour24" {
		t.Fatalf("scale=%q want hour24", payload.Scale)
	}
	if len(payload.Items) != 1 || len(payload.Items[0].Series) != 1 {
		t.Fatalf("unexpected items: %+v", payload.Items)
	}
	pts := payload.Items[0].Series[0].Points
	if len(pts) != 2 {
		t.Fatalf("expected 2 hourly buckets within 24h (excluding 26h old), got %d: %+v", len(pts), pts)
	}
	if pts[0].LatencyAvgMS != 25 || pts[0].LossPercent != 5 {
		t.Fatalf("unexpected aggregated hourly bucket[0]: %+v", pts[0])
	}
	if pts[1].LatencyAvgMS != 25 || pts[1].LossPercent != 0 {
		t.Fatalf("unexpected current hourly bucket[1]: %+v", pts[1])
	}
}

func TestDashboardNetworkSkipsProbesWithoutEnabledMonitorTasks(t *testing.T) {
	restore := SetProbeNodesAndNetworkMonitorTasksForTest(
		map[int]string{1: "probe-with-task", 2: "probe-without-task"},
		map[string]string{"a": "电信", "c": "已停用"},
	)
	t.Cleanup(restore)
	t.Cleanup(SetProbeNetworkMonitorResultStorePathForTest(filepath.Join(t.TempDir(), "results")))
	for i := range ProbeStore.data.NetworkMonitorTasks {
		task := &ProbeStore.data.NetworkMonitorTasks[i]
		if task.ID == "c" {
			task.Enabled = false
		}
	}
	sampleAt := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	if err := AppendProbeNetworkMonitorResultForTest("1", "a", sampleAt, 20, 0); err != nil {
		t.Fatal(err)
	}
	if err := AppendProbeNetworkMonitorResultForTest("1", "c", sampleAt, 30, 0); err != nil {
		t.Fatal(err)
	}
	// Node 2 has old historical data on disk but no assigned enabled monitor task.
	if err := AppendProbeNetworkMonitorResultForTest("2", "a", sampleAt, 40, 0); err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	dashboardNetworkHandler(rr, httptest.NewRequest(http.MethodGet, "/dashboard/network?scale=minute", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var payload struct {
		Items []dashboardPublicNetworkProbeItem `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Items) != 1 || payload.Items[0].NodeNo != 1 {
		t.Fatalf("expected only node 1 with enabled task, got %+v", payload.Items)
	}
	if len(payload.Items[0].Series) != 1 || payload.Items[0].Series[0].TaskID != "a" {
		t.Fatalf("expected only enabled task a on node 1, got %+v", payload.Items[0].Series)
	}
}
