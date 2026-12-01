package core

import (
	"bytes"
	"compress/gzip"
	"encoding/gob"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProbeNetworkMonitorGzipCompressionAnd180DayAutoPruning(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "network_monitor_results")
	restorePath := SetProbeNetworkMonitorResultStorePathForTest(dir)
	t.Cleanup(restorePath)

	now := time.Now().UTC().Truncate(time.Hour)
	oldRawTime := now.Add(-200 * 24 * time.Hour).Format(time.RFC3339)
	recentRawTime := now.Add(-2 * time.Hour).Format(time.RFC3339)
	oldDailyTime := now.Add(-185 * 24 * time.Hour).Truncate(24 * time.Hour).Format(time.RFC3339)
	keptDailyTime := now.Add(-45 * 24 * time.Hour).Truncate(24 * time.Hour).Format(time.RFC3339)
	oldHourlyTime := now.Add(-35 * 24 * time.Hour).Truncate(time.Hour).Format(time.RFC3339)

	// Write a legacy UNCOMPRESSED gob file for node 1 and an expired-only node 9.
	if err := os.MkdirAll(filepath.Join(dir, "history"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeRawGob := func(path string, v any) {
		t.Helper()
		f, err := os.Create(path)
		if err != nil {
			t.Fatalf("create %s: %v", path, err)
		}
		if err := gob.NewEncoder(f).Encode(v); err != nil {
			_ = f.Close()
			t.Fatalf("encode %s: %v", path, err)
		}
		_ = f.Close()
	}

	writeRawGob(filepath.Join(dir, "node_1.gob"), []probeNetworkMonitorResultRecord{
		{
			ID: "r-old", TaskID: "netmon-1", NodeID: "1", OK: true, Timestamp: oldRawTime,
			Results: []probeNetworkMonitorTargetResult{{Target: "1.1.1.1", Sent: 4, Received: 4, LatencyAvgMS: 50, LossPercent: 0}},
		},
		{
			ID: "r-new", TaskID: "netmon-1", NodeID: "1", OK: true, Timestamp: recentRawTime,
			Results: []probeNetworkMonitorTargetResult{{Target: "1.1.1.1", Sent: 4, Received: 4, LatencyAvgMS: 20, LossPercent: 0}},
		},
	})
	writeRawGob(filepath.Join(dir, "history", "node_1.gob"), probeNetworkMonitorHistory{
		Version:          probeNetworkMonitorHistoryVersion,
		CompactedThrough: now.Add(-25 * time.Hour).Format(time.RFC3339Nano),
		Hourly: []probeNetworkMonitorHistoryBucket{
			{TaskID: "netmon-1", Timestamp: oldHourlyTime, LatencySum: 30, LatencyCount: 1, LossSum: 0, LossCount: 1, OKCount: 1, ResultCount: 1},
		},
		Daily: []probeNetworkMonitorHistoryBucket{
			{TaskID: "netmon-1", Timestamp: oldDailyTime, LatencySum: 99, LatencyCount: 1, LossSum: 5, LossCount: 1, OKCount: 1, ResultCount: 1},
			{TaskID: "netmon-1", Timestamp: keptDailyTime, LatencySum: 25, LatencyCount: 1, LossSum: 0, LossCount: 1, OKCount: 1, ResultCount: 1},
		},
		Latest: []probeNetworkMonitorResultRecord{
			{ID: "stale-latest", TaskID: "expired-task", NodeID: "1", OK: true, Timestamp: oldRawTime},
		},
	})
	writeRawGob(filepath.Join(dir, "history", "node_9.gob"), probeNetworkMonitorHistory{
		Version:          probeNetworkMonitorHistoryVersion,
		CompactedThrough: now.Add(-200 * 24 * time.Hour).Format(time.RFC3339Nano),
		Daily: []probeNetworkMonitorHistoryBucket{
			{TaskID: "mesh:2:ipv4", Timestamp: oldDailyTime, LatencySum: 40, LatencyCount: 1, LossSum: 0, LossCount: 1, OKCount: 1, ResultCount: 1},
		},
	})

	compacted, removed := compactAndPruneAllProbeNetworkMonitorData(now)
	if compacted != 2 {
		t.Fatalf("compacted=%d, want 2", compacted)
	}
	if removed < 1 {
		t.Fatalf("expected expired node 9 history file to be removed, removed=%d", removed)
	}
	if fileExistsRegular(filepath.Join(dir, "history", "node_9.gob")) {
		t.Fatal("expired node_9 history file should be deleted")
	}

	// Verify node_1 files are now gzip-compressed on disk.
	if !isGzipFileOnDisk(filepath.Join(dir, "node_1.gob")) {
		t.Fatal("node_1 raw gob should be gzip-compressed")
	}
	if !isGzipFileOnDisk(filepath.Join(dir, "history", "node_1.gob")) {
		t.Fatal("node_1 history gob should be gzip-compressed")
	}

	raw := loadProbeNetworkMonitorResultsForNode("1")
	if len(raw) != 1 || raw[0].ID != "r-new" {
		t.Fatalf("unexpected retained raw records: %+v", raw)
	}
	history, err := loadProbeNetworkMonitorHistoryForNode("1")
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if len(history.Hourly) != 0 {
		t.Fatalf("35d-old hourly bucket should roll into daily, got hourly=%+v", history.Hourly)
	}
	if len(history.Daily) != 2 {
		t.Fatalf("expected 2 daily buckets (45d kept + 35d rolled up, 185d & 200d pruned), got %+v", history.Daily)
	}
	for _, b := range history.Daily {
		if b.Timestamp == oldDailyTime {
			t.Fatalf("185d-old daily bucket should have been pruned: %+v", b)
		}
	}
	for _, latest := range history.Latest {
		if latest.TaskID == "expired-task" {
			t.Fatalf("200d-old latest entry should have been pruned: %+v", latest)
		}
	}
}

func TestProbeNetworkMeshCompileExcludesPhonesAndUsesPublicIPs(t *testing.T) {
	oldStore := ProbeStore
	ProbeStore = &probeConfigStore{
		path: filepath.Join(t.TempDir(), "probe.json"),
		data: probeConfigData{
			ProbeNodes: []probeNodeRecord{
				{NodeNo: 1, NodeName: "HK", TargetSystem: "linux"},
				{NodeNo: 2, NodeName: "JP", TargetSystem: "linux"},
				{NodeNo: 3, NodeName: "Phone", TargetSystem: "android"},
			},
		},
	}
	t.Cleanup(func() { ProbeStore = oldStore })

	probeRuntimeStore.mu.Lock()
	oldRT := probeRuntimeStore.data
	probeRuntimeStore.data = map[string]probeRuntimeStatus{}
	probeRuntimeStore.mu.Unlock()
	t.Cleanup(func() {
		probeRuntimeStore.mu.Lock()
		probeRuntimeStore.data = oldRT
		probeRuntimeStore.mu.Unlock()
	})

	updateProbeRuntimeReportWithPlatform("1", []string{"10.0.0.1", "203.0.113.10"}, []string{"fe80::1", "2001:4860:4860::8888"}, probeSystemMetrics{}, "v1", "linux", "linux", "amd64", 60, nil)
	updateProbeRuntimeReportWithPlatform("2", []string{"192.168.1.2", "198.51.100.20"}, []string{"fd00::2"}, probeSystemMetrics{}, "v1", "linux", "linux", "amd64", 60, nil)
	updateProbeRuntimeReportWithPlatform("3", []string{"8.8.8.8"}, nil, probeSystemMetrics{}, "v1", "android", "android", "arm64", 60, nil)

	ProbeStore.mu.Lock()
	cfg, affected, err := updateProbeNetworkMeshConfigLocked(mngProbeMeshUpdateRequest{
		CycleSec: 0, // default 15 min
		Links: []probeNetworkMeshLink{
			{SourceNodeID: "1", TargetNodeID: "2", IPv4: true, IPv6: true},
			{SourceNodeID: "1", TargetNodeID: "1", IPv4: true},
			{SourceNodeID: "1", TargetNodeID: "3", IPv4: true},
			{SourceNodeID: "3", TargetNodeID: "2", IPv4: true},
		},
	})
	tasks1 := probeNetworkMonitorTasksForNodeLocked("1")
	ProbeStore.mu.Unlock()
	if err != nil {
		t.Fatalf("update mesh config: %v", err)
	}
	if cfg.CycleSec != 900 || cfg.Count != 10 {
		t.Fatalf("cycle=%d count=%d, want 900 / 10", cfg.CycleSec, cfg.Count)
	}
	if len(cfg.Links) != 1 || cfg.Links[0].SourceNodeID != "1" || cfg.Links[0].TargetNodeID != "2" {
		t.Fatalf("expected only non-phone non-self link 1->2, got %+v", cfg.Links)
	}
	if len(affected) != 1 || affected[0] != "1" {
		t.Fatalf("affected=%+v, want [1]", affected)
	}
	// Target node 2 has public IPv4 198.51.100.20 and only ULA fd00::2 (no public IPv6),
	// so only mesh:2:ipv4 should be compiled for source node 1.
	if len(tasks1) != 1 {
		t.Fatalf("compiled tasks=%+v, want 1 ipv4 mesh task", tasks1)
	}
	if tasks1[0].ID != "mesh:2:ipv4" || tasks1[0].Targets[0] != "198.51.100.20" || tasks1[0].Count != 10 || tasks1[0].CycleSec != 900 {
		t.Fatalf("unexpected compiled mesh task: %+v", tasks1[0])
	}

	// Excluding node 2 removes it from active links & persists excluded_node_ids.
	ProbeStore.mu.Lock()
	cfg2, affected2, err := updateProbeNetworkMeshConfigLocked(mngProbeMeshUpdateRequest{
		CycleSec:        900,
		ExcludedNodeIDs: []string{"2", "3"},
		Links: []probeNetworkMeshLink{
			{SourceNodeID: "1", TargetNodeID: "2", IPv4: true},
		},
	})
	tasksAfterExclude := probeNetworkMonitorTasksForNodeLocked("1")
	ProbeStore.mu.Unlock()
	if err != nil {
		t.Fatalf("update excluded mesh config: %v", err)
	}
	if len(cfg2.ExcludedNodeIDs) != 1 || cfg2.ExcludedNodeIDs[0] != "2" {
		t.Fatalf("excluded_node_ids=%+v, want [2]", cfg2.ExcludedNodeIDs)
	}
	if len(cfg2.Links) != 0 || len(tasksAfterExclude) != 0 {
		t.Fatalf("links=%+v tasks=%+v, want empty after excluding node 2", cfg2.Links, tasksAfterExclude)
	}
	if len(affected2) != 1 || affected2[0] != "1" {
		t.Fatalf("affected2=%+v, want [1]", affected2)
	}
}

func TestDashboardMeshHandlerPeriodsDesensitizationAndETag(t *testing.T) {
	restorePath := SetProbeNetworkMonitorResultStorePathForTest(filepath.Join(t.TempDir(), "network_monitor_results"))
	t.Cleanup(restorePath)

	oldStore := ProbeStore
	ProbeStore = &probeConfigStore{
		path: filepath.Join(t.TempDir(), "probe.json"),
		data: probeConfigData{
			ProbeNodes: []probeNodeRecord{
				{NodeNo: 1, NodeName: "HK-Edge", TargetSystem: "linux"},
				{NodeNo: 2, NodeName: "JP-Core", TargetSystem: "linux"},
				{NodeNo: 3, NodeName: "Android-Phone", TargetSystem: "android"},
				{NodeNo: 4, NodeName: "Unused-Idle-Node", TargetSystem: "linux"},
			},
			NetworkMesh: normalizeProbeNetworkMeshConfig(probeNetworkMeshConfig{
				CycleSec: 900,
				Count:    10,
				Links: []probeNetworkMeshLink{
					{SourceNodeID: "1", TargetNodeID: "2", IPv4: true, IPv6: false},
				},
			}),
		},
	}
	t.Cleanup(func() { ProbeStore = oldStore })

	probeRuntimeStore.mu.Lock()
	oldRT := probeRuntimeStore.data
	probeRuntimeStore.data = map[string]probeRuntimeStatus{}
	probeRuntimeStore.mu.Unlock()
	t.Cleanup(func() {
		probeRuntimeStore.mu.Lock()
		probeRuntimeStore.data = oldRT
		probeRuntimeStore.mu.Unlock()
	})

	t.Cleanup(SeedProbeIPMetaCacheForTest("203.0.113.11", "China Hong Kong", "电信 CN2"))
	t.Cleanup(SeedProbeIPMetaCacheForTest("198.51.100.22", "Japan Tokyo", "中国联通"))
	updateProbeRuntimeReportWithPlatform("1", []string{"10.0.0.1", "203.0.113.11"}, []string{"fe80::1"}, probeSystemMetrics{}, "v9.9.9-secret", "linux", "linux", "amd64", 100, nil)
	updateProbeRuntimeReportWithPlatform("2", []string{"192.168.1.2", "198.51.100.22"}, nil, probeSystemMetrics{}, "v9.9.9-secret", "linux", "linux", "amd64", 100, nil)

	now := time.Now().UTC().Truncate(time.Hour)
	// Seed raw records spanning 90d, 10d, 2h, and 10m ago, then compact via retention sweep.
	seedRecords := make([]probeNetworkMonitorResultRecord, 0, 4)
	for i, ts := range []time.Time{
		now.Add(-90 * 24 * time.Hour),
		now.Add(-10 * 24 * time.Hour),
		now.Add(-2 * time.Hour),
		now.Add(-10 * time.Minute),
	} {
		seedRecords = append(seedRecords, probeNetworkMonitorResultRecord{
			ID:        "mesh-seed-" + string(rune('a'+i)),
			TaskID:    "mesh:2:ipv4",
			NodeID:    "1",
			NodeNo:    1,
			NodeName:  "HK-Edge",
			OK:        true,
			Count:     10,
			CycleSec:  900,
			Timestamp: ts.Format(time.RFC3339),
			Results: []probeNetworkMonitorTargetResult{{
				Target:       "198.51.100.22",
				IPFamily:     "ipv4",
				Sent:         10,
				Received:     10,
				LossPercent:  0,
				LatencyAvgMS: 38.5,
				Error:        "raw-internal-diag-secret",
			}},
		})
	}
	probeNetworkMonitorResultStore.mu.Lock()
	if err := saveProbeNetworkMonitorResultsForNodeToDiskLocked("1", seedRecords); err != nil {
		probeNetworkMonitorResultStore.mu.Unlock()
		t.Fatalf("seed mesh records: %v", err)
	}
	probeNetworkMonitorResultStore.mu.Unlock()
	compactAndPruneAllProbeNetworkMonitorData(now)

	// Verify regular /mng/api/probe/network-monitor/results excludes mesh:* results.
	mngReq := httptest.NewRequest(http.MethodGet, "/mng/api/probe/network-monitor/results?latest=1", nil)
	mngRR := httptest.NewRecorder()
	mngProbeNetworkMonitorResultsHandler(mngRR, mngReq)
	if mngRR.Code != http.StatusOK {
		t.Fatalf("mng results status=%d", mngRR.Code)
	}
	if strings.Contains(mngRR.Body.String(), "mesh:2:ipv4") {
		t.Fatalf("regular network monitor results should not include mesh tasks: %s", mngRR.Body.String())
	}

	// Verify /dashboard/mesh across 24h, 30d, 180d + ETag/304 + gzip + strict desensitization.
	for _, tc := range []struct {
		period    string
		minPoints int
	}{
		{"24h", 2},
		{"30d", 2},
		{"180d", 3},
	} {
		req := httptest.NewRequest(http.MethodGet, "/dashboard/mesh?period="+tc.period, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rr := httptest.NewRecorder()
		dashboardMeshHandler(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("period=%s status=%d", tc.period, rr.Code)
		}
		etag := rr.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("period=%s missing ETag", tc.period)
		}

		rawBody := rr.Body.Bytes()
		if rr.Header().Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(bytes.NewReader(rawBody))
			if err != nil {
				t.Fatalf("gzip reader: %v", err)
			}
			rawBody, err = io.ReadAll(gz)
			_ = gz.Close()
			if err != nil {
				t.Fatalf("gzip read: %v", err)
			}
		}
		bodyStr := string(rawBody)
		for _, forbidden := range []string{"198.51.100.22", "203.0.113.11", "v9.9.9-secret", "raw-internal-diag-secret", "node_id", "Android-Phone", "Unused-Idle-Node", "内网", "链路本地"} {
			if strings.Contains(bodyStr, forbidden) {
				t.Fatalf("period=%s leaked forbidden value %q in %s", tc.period, forbidden, bodyStr)
			}
		}

		var payload dashboardPublicMeshPayload
		if err := json.Unmarshal(rawBody, &payload); err != nil {
			t.Fatalf("unmarshal period=%s: %v", tc.period, err)
		}
		if payload.Period != tc.period || payload.CycleSec != 900 || payload.Count != 10 {
			t.Fatalf("period=%s unexpected header: %+v", tc.period, payload)
		}
		if len(payload.Nodes) != 2 || len(payload.SourceNodes) != 1 || payload.SourceNodes[0].NodeNo != 1 || len(payload.TargetNodes) != 1 || payload.TargetNodes[0].NodeNo != 2 || len(payload.Cells) != 1 || payload.Cells[0].IPv4 == nil {
			t.Fatalf("period=%s unexpected nodes/cells: %+v", tc.period, payload)
		}
		if payload.SourceNodes[0].IPv4Carrier != "电信 CN2" || payload.TargetNodes[0].IPv4Carrier != "中国联通" {
			t.Fatalf("period=%s unexpected carriers: src=%+v dst=%+v", tc.period, payload.SourceNodes[0], payload.TargetNodes[0])
		}
		if len(payload.Cells[0].IPv4.Points) < tc.minPoints {
			t.Fatalf("period=%s points=%d, want >= %d: %+v", tc.period, len(payload.Cells[0].IPv4.Points), tc.minPoints, payload.Cells[0].IPv4.Points)
		}

		// Verify 304 Not Modified
		req304 := httptest.NewRequest(http.MethodGet, "/dashboard/mesh?period="+tc.period, nil)
		req304.Header.Set("If-None-Match", etag)
		rr304 := httptest.NewRecorder()
		dashboardMeshHandler(rr304, req304)
		if rr304.Code != http.StatusNotModified {
			t.Fatalf("period=%s expected 304, got %d", tc.period, rr304.Code)
		}
	}
}
