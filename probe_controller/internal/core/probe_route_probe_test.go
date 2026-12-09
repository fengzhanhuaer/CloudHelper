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

func TestRouteProbeTaskCRUDAndToggleNodes(t *testing.T) {
	oldStore := ProbeStore
	ProbeStore = &probeConfigStore{data: probeConfigData{}}
	t.Cleanup(func() { ProbeStore = oldStore })

	created, err := upsertProbeRouteProbeTaskLocked(mngProbeRouteProbeTaskUpsertRequest{
		Name:      "CF Trace",
		Target:    "1.1.1.1",
		NodeIDs:   []string{},
		MaxHops:   25,
		TimeoutMS: 1200,
		CycleSec:  1800,
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if created.Target != "1.1.1.1" || created.MaxHops != 25 || created.CycleSec != 1800 || len(created.NodeIDs) != 0 {
		t.Fatalf("unexpected created task: %+v", created)
	}

	v6Task, err := upsertProbeRouteProbeTaskLocked(mngProbeRouteProbeTaskUpsertRequest{
		Name:    "CF v6",
		Target:  "[2606:4700::1111]",
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("create ipv6 task failed: %v", err)
	}
	if v6Task.Target != "2606:4700::1111" {
		t.Fatalf("unexpected normalized ipv6 target: %q", v6Task.Target)
	}

	if _, err := upsertProbeRouteProbeTaskLocked(mngProbeRouteProbeTaskUpsertRequest{
		Name:    "Invalid",
		Target:  "not a valid host!!",
		Enabled: true,
	}); err == nil {
		t.Fatal("expected invalid target to be rejected")
	}

	toggled, affected, err := toggleProbeRouteProbeTaskNodesLocked(created.ID, []string{"1", "2"}, true)
	if err != nil {
		t.Fatalf("toggle on failed: %v", err)
	}
	if len(toggled.NodeIDs) != 2 || len(affected) != 2 {
		t.Fatalf("unexpected toggle on result: nodes=%v affected=%v", toggled.NodeIDs, affected)
	}

	// Edit metadata with nil NodeIDs preserves existing checked nodes.
	edited, err := upsertProbeRouteProbeTaskLocked(mngProbeRouteProbeTaskUpsertRequest{
		ID:        created.ID,
		Name:      "CF Trace Updated",
		Target:    "one.one.one.one",
		MaxHops:   30,
		TimeoutMS: 1500,
		CycleSec:  900,
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("edit failed: %v", err)
	}
	if len(edited.NodeIDs) != 2 || edited.Target != "one.one.one.one" || edited.CycleSec != 900 {
		t.Fatalf("edit did not preserve nodes or update fields: %+v", edited)
	}

	afterOff, affectedOff, err := toggleProbeRouteProbeTaskNodesLocked(created.ID, []string{"1"}, false)
	if err != nil {
		t.Fatalf("toggle off failed: %v", err)
	}
	if len(afterOff.NodeIDs) != 1 || afterOff.NodeIDs[0] != "2" || len(affectedOff) != 1 || affectedOff[0] != "1" {
		t.Fatalf("unexpected toggle off result: nodes=%v affected=%v", afterOff.NodeIDs, affectedOff)
	}

	if err := deleteProbeRouteProbeTaskLocked(created.ID); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	if tasks := loadProbeRouteProbeTasksLocked(); len(tasks) != 1 || tasks[0].ID != v6Task.ID {
		t.Fatalf("unexpected remaining tasks: %+v", tasks)
	}
}

func TestRouteProbeControllerASNEnrichmentAndMonitorAPI(t *testing.T) {
	mux := NewMux()
	for _, path := range []string{
		"/mng/api/probe/route-probe/tasks",
		"/mng/api/probe/route-probe/results",
		"/mng/api/monitor/route-probe",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized && rr.Code != http.StatusFound {
			t.Fatalf("expected auth guard on %s, got %d", path, rr.Code)
		}
	}

	ResetProbeRuntimeStoreForTest()
	t.Cleanup(ResetProbeRuntimeStoreForTest)
	restorePath := SetProbeRouteProbeResultStorePathForTest(filepath.Join(t.TempDir(), "route_probe_results"))
	t.Cleanup(restorePath)

	oldLookup := probeRouteIPMetaLookup
	probeRouteIPMetaLookup = func(ip string) probeIPMeta {
		switch ip {
		case "192.168.1.1":
			return probeIPMeta{Label: "内网", Carrier: "内网"}
		case "202.97.33.1":
			return probeIPMeta{Label: "China Guangdong Guangzhou", Carrier: "中国电信", ASN: 4134, ASNOrg: "CHINANET-BACKBONE"}
		case "59.43.188.1":
			return probeIPMeta{Label: "China Shanghai", Carrier: "电信 CN2", ASN: 4809, ASNOrg: "CN2-BACKBONE"}
		case "59.43.188.2":
			return probeIPMeta{Label: "Hong Kong", Carrier: "电信 CN2", ASN: 4809, ASNOrg: "CN2-BACKBONE"}
		case "1.1.1.1":
			return probeIPMeta{Label: "Hong Kong", Carrier: "Cloudflare", ASN: 13335, ASNOrg: "Cloudflare, Inc."}
		default:
			return probeIPMeta{Label: "未知"}
		}
	}
	t.Cleanup(func() { probeRouteIPMetaLookup = oldLookup })

	oldStore := ProbeStore
	ProbeStore = &probeConfigStore{data: probeConfigData{
		ProbeNodes: []probeNodeRecord{
			{NodeNo: 1, NodeName: "gz-node", TargetSystem: "linux"},
			{NodeNo: 2, NodeName: "disabled-node", TargetSystem: "linux"},
		},
		RouteProbeTasks: []probeRouteProbeTaskRecord{
			{
				ID:        "rp_cf_1",
				Name:      "Cloudflare",
				Target:    "1.1.1.1",
				NodeIDs:   []string{"1"},
				MaxHops:   30,
				TimeoutMS: 1500,
				CycleSec:  1800,
				Enabled:   true,
			},
		},
	}}
	t.Cleanup(func() { ProbeStore = oldStore })

	// Probe reports only IP + latency (no ASN). Controller resolves ASN/carrier/location.
	saved, err := appendProbeRouteProbeResult(probeRouteProbeResultRecord{
		TaskID:         "rp_cf_1",
		NodeID:         "1",
		NodeNo:         1,
		NodeName:       "gz-node",
		Target:         "1.1.1.1",
		ResolvedIP:     "1.1.1.1",
		IPFamily:       "ipv4",
		Method:         "traceroute-icmp",
		Reached:        true,
		TotalLatencyMS: 32.5,
		OK:             true,
		Timestamp:      time.Now().UTC().Format(time.RFC3339),
		Hops: []probeRouteProbeHop{
			{Hop: 1, IP: "192.168.1.1", LatencyMS: 0.6},
			{Hop: 2, IP: "202.97.33.1", LatencyMS: 8.4},
			{Hop: 3, Timeout: true, LatencyMS: -1, LossPercent: 100},
			{Hop: 4, IP: "59.43.188.1", LatencyMS: 18.2},
			{Hop: 5, IP: "59.43.188.2", LatencyMS: 27.1},
			{Hop: 6, IP: "1.1.1.1", LatencyMS: 32.5},
		},
	})
	if err != nil {
		t.Fatalf("append route probe result failed: %v", err)
	}
	if len(saved.Hops) != 6 || saved.Hops[3].ASN != 4809 || saved.Hops[3].Carrier != "电信 CN2" {
		t.Fatalf("expected controller ASN enrichment on hops, got %+v", saved.Hops)
	}
	// Adjacent duplicate AS4809 should be collapsed in ASNPath: AS4134 -> AS4809 -> AS13335.
	if len(saved.ASNPath) != 3 || saved.ASNPath[0].ASN != 4134 || saved.ASNPath[1].ASN != 4809 || saved.ASNPath[2].ASN != 13335 {
		t.Fatalf("unexpected collapsed ASN path: %+v", saved.ASNPath)
	}

	req := httptest.NewRequest(http.MethodGet, "/mng/api/monitor/route-probe", nil)
	rr := httptest.NewRecorder()
	mngMonitorRouteProbeHandler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("monitor route probe status=%d", rr.Code)
	}
	var payload mngMonitorRouteProbePayload
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode monitor route probe payload: %v", err)
	}
	if len(payload.Targets) != 1 || len(payload.Nodes) != 1 || payload.Nodes[0].NodeID != "1" || len(payload.Cells) != 1 {
		t.Fatalf("unexpected monitor route probe payload (disabled node 2 should be excluded): %+v", payload)
	}
	cell := payload.Cells[0]
	if !cell.Available || !cell.Reached || cell.HopCount != 6 || len(cell.ASNPath) != 3 || cell.Hops[5].ASN != 13335 {
		t.Fatalf("unexpected monitor route probe cell: %+v", cell)
	}
}

func TestCymruDNSTXTParsingAndRouteProbePageMarkers(t *testing.T) {
	asn, cc := parseCymruOriginTXT("4809 | 59.43.0.0/16 | CN | apnic | 2005-01-01")
	if asn != 4809 || cc != "CN" {
		t.Fatalf("unexpected cymru origin parse: asn=%d cc=%q", asn, cc)
	}
	org := parseCymruASNameTXT("4809 | CN | apnic | 2005-01-01 | CHINATELECOM-CORE-WAN-CN2 China Telecom Next Generation Carrier Network, CN")
	if !strings.Contains(org, "CHINATELECOM-CORE-WAN-CN2") {
		t.Fatalf("unexpected cymru as name: %q", org)
	}

	for _, want := range []string{
		`data-tab="route-probe"`,
		`id="route-probe-matrix-wrap"`,
		`id="btn-rp-add-target"`,
		`/mng/api/probe/route-probe/task/toggle-nodes`,
		`/mng/api/probe/route-probe/run`,
	} {
		if !strings.Contains(mngProbePageHTML, want) {
			t.Fatalf("probe page missing route probe marker %q", want)
		}
	}
	for _, want := range []string{
		`data-tab="route-probe"`,
		`/mng/api/monitor/route-probe`,
		`rp-hop-table`,
		`rp-matrix-container`,
	} {
		if !strings.Contains(mngMonitorPageHTML, want) {
			t.Fatalf("monitor page missing route probe marker %q", want)
		}
	}
}

func TestPurgeResultsOnTaskDelete(t *testing.T) {
	restoreNet := SetProbeNetworkMonitorResultStorePathForTest(filepath.Join(t.TempDir(), "nm_res"))
	t.Cleanup(restoreNet)
	restoreRP := SetProbeRouteProbeResultStorePathForTest(filepath.Join(t.TempDir(), "rp_res"))
	t.Cleanup(restoreRP)

	oldLookup := probeRouteIPMetaLookup
	probeRouteIPMetaLookup = func(ip string) probeIPMeta { return probeIPMeta{Label: "Test"} }
	t.Cleanup(func() { probeRouteIPMetaLookup = oldLookup })

	now := time.Now().UTC().Format(time.RFC3339)
	if err := AppendProbeNetworkMonitorResultForTest("1", "task-del", now, 12.3, 0); err != nil {
		t.Fatalf("seed nm task-del: %v", err)
	}
	if err := AppendProbeNetworkMonitorResultForTest("1", "task-keep", now, 20.1, 0); err != nil {
		t.Fatalf("seed nm task-keep: %v", err)
	}
	if err := purgeProbeNetworkMonitorResultsByTaskID("task-del"); err != nil {
		t.Fatalf("purge nm failed: %v", err)
	}
	nmLatest := loadProbeNetworkMonitorLatestResultsForNode("1")
	if len(nmLatest) != 1 || nmLatest[0].TaskID != "task-keep" {
		t.Fatalf("expected only task-keep after purge, got %+v", nmLatest)
	}
	if err := purgeProbeNetworkMonitorResultsByTaskID("task-keep"); err != nil {
		t.Fatalf("purge nm second task failed: %v", err)
	}
	if remain := loadProbeNetworkMonitorLatestResultsForNode("1"); len(remain) != 0 {
		t.Fatalf("expected zero nm records after purging all tasks, got %+v", remain)
	}

	if _, err := appendProbeRouteProbeResult(probeRouteProbeResultRecord{
		TaskID: "rp-del", NodeID: "1", Target: "1.1.1.1", OK: true, Reached: true, TotalLatencyMS: 10, Timestamp: now,
		Hops: []probeRouteProbeHop{{Hop: 1, IP: "1.1.1.1", LatencyMS: 10}},
	}); err != nil {
		t.Fatalf("seed rp-del: %v", err)
	}
	if _, err := appendProbeRouteProbeResult(probeRouteProbeResultRecord{
		TaskID: "rp-keep", NodeID: "1", Target: "8.8.8.8", OK: true, Reached: true, TotalLatencyMS: 15, Timestamp: now,
		Hops: []probeRouteProbeHop{{Hop: 1, IP: "8.8.8.8", LatencyMS: 15}},
	}); err != nil {
		t.Fatalf("seed rp-keep: %v", err)
	}
	if err := purgeProbeRouteProbeResultsByTaskID("rp-del"); err != nil {
		t.Fatalf("purge rp failed: %v", err)
	}
	rpLatest := loadProbeRouteProbeLatestResultsByNodeTask()
	if len(rpLatest) != 1 || rpLatest[0].TaskID != "rp-keep" {
		t.Fatalf("expected only rp-keep after purge, got %+v", rpLatest)
	}
	if err := purgeProbeRouteProbeResultsByTaskID("rp-keep"); err != nil {
		t.Fatalf("purge rp second task failed: %v", err)
	}
	if remain := loadProbeRouteProbeLatestResultsByNodeTask(); len(remain) != 0 {
		t.Fatalf("expected zero rp records after purging all tasks, got %+v", remain)
	}
}
