package core

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type mngMonitorProbeOverviewItem struct {
	NodeID               string             `json:"node_id"`
	NodeNo               int                `json:"node_no"`
	NodeName             string             `json:"node_name"`
	NodeKind             string             `json:"node_kind"`
	TargetSystem         string             `json:"target_system"`
	VendorName           string             `json:"vendor_name,omitempty"`
	VendorURL            string             `json:"vendor_url,omitempty"`
	Locations            []string           `json:"locations,omitempty"`
	IPv4Locations        []string           `json:"ipv4_locations,omitempty"`
	IPv6Locations        []string           `json:"ipv6_locations,omitempty"`
	IPv4                 []string           `json:"ipv4,omitempty"`
	IPv6                 []string           `json:"ipv6,omitempty"`
	IPLocations          map[string]string  `json:"ip_locations,omitempty"`
	IPCarriers           map[string]string  `json:"ip_carriers,omitempty"`
	IPv4Carrier          string             `json:"ipv4_carrier,omitempty"`
	IPv6Carrier          string             `json:"ipv6_carrier,omitempty"`
	Online               bool               `json:"online"`
	LastSeen             string             `json:"last_seen,omitempty"`
	Version              string             `json:"version,omitempty"`
	Platform             string             `json:"platform,omitempty"`
	OS                   string             `json:"os,omitempty"`
	Arch                 string             `json:"arch,omitempty"`
	MachineUptimeSeconds int64              `json:"machine_uptime_seconds,omitempty"`
	MachineBootTime      string             `json:"machine_boot_time,omitempty"`
	Traffic              probeTrafficUsage  `json:"traffic"`
	System               probeSystemMetrics `json:"system"`
}

type mngMonitorNetworkTargetMeta struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Protocol  string   `json:"protocol"`
	Target    string   `json:"target"`
	Targets   []string `json:"targets"`
	Count     int      `json:"count"`
	TimeoutMS int      `json:"timeout_ms"`
	CycleSec  int      `json:"cycle_sec"`
	Enabled   bool     `json:"enabled"`
	NodeIDs   []string `json:"node_ids"`
}

type mngMonitorNetworkMatrixNode struct {
	NodeID       string   `json:"node_id"`
	NodeNo       int      `json:"node_no"`
	NodeName     string   `json:"node_name"`
	NodeKind     string   `json:"node_kind"`
	TargetSystem string   `json:"target_system"`
	Online       bool     `json:"online"`
	Locations    []string `json:"locations,omitempty"`
	IPv4Carrier  string   `json:"ipv4_carrier,omitempty"`
	IPv6Carrier  string   `json:"ipv6_carrier,omitempty"`
}

type mngMonitorNetworkMatrixCell struct {
	NodeID       string                        `json:"node_id"`
	TaskID       string                        `json:"task_id"`
	Enabled      bool                          `json:"enabled"`
	Available    bool                          `json:"available"`
	Stale        bool                          `json:"stale"`
	Timestamp    string                        `json:"timestamp,omitempty"`
	LatencyAvgMS float64                       `json:"latency_avg_ms"`
	LossPercent  float64                       `json:"loss_percent"`
	Error        string                        `json:"error,omitempty"`
	Points       []dashboardPublicNetworkPoint `json:"points"`
}

type mngMonitorNetworkMatrixPayload struct {
	GeneratedAt string                        `json:"generated_at"`
	Targets     []mngMonitorNetworkTargetMeta `json:"targets"`
	Nodes       []mngMonitorNetworkMatrixNode `json:"nodes"`
	Cells       []mngMonitorNetworkMatrixCell `json:"cells"`
}

type mngMonitorRouteProbeTargetMeta struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Target    string   `json:"target"`
	MaxHops   int      `json:"max_hops"`
	TimeoutMS int      `json:"timeout_ms"`
	CycleSec  int      `json:"cycle_sec"`
	Enabled   bool     `json:"enabled"`
	NodeIDs   []string `json:"node_ids"`
}

type mngMonitorRouteProbeCell struct {
	NodeID         string                       `json:"node_id"`
	TaskID         string                       `json:"task_id"`
	Enabled        bool                         `json:"enabled"`
	Available      bool                         `json:"available"`
	Stale          bool                         `json:"stale"`
	OK             bool                         `json:"ok"`
	Reached        bool                         `json:"reached"`
	Target         string                       `json:"target,omitempty"`
	ResolvedIP     string                       `json:"resolved_ip,omitempty"`
	IPFamily       string                       `json:"ip_family,omitempty"`
	Method         string                       `json:"method,omitempty"`
	HopCount       int                          `json:"hop_count"`
	TotalLatencyMS float64                      `json:"total_latency_ms"`
	Timestamp      string                       `json:"timestamp,omitempty"`
	Error          string                       `json:"error,omitempty"`
	ASNPath        []probeRouteProbeASNPathItem `json:"asn_path,omitempty"`
	Hops           []probeRouteProbeHop         `json:"hops,omitempty"`
}

type mngMonitorRouteProbePayload struct {
	GeneratedAt string                           `json:"generated_at"`
	Targets     []mngMonitorRouteProbeTargetMeta `json:"targets"`
	Nodes       []mngMonitorNetworkMatrixNode    `json:"nodes"`
	Cells       []mngMonitorRouteProbeCell       `json:"cells"`
}

func mngMonitorPageHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/mng/monitor" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeMngPageHTML(w, r, mngMonitorPageHTML)
}

func mngMonitorOverviewHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"generated_at": time.Now().UTC().Format(time.RFC3339),
		"items":        buildMngMonitorOverviewItems(),
	})
}

func mngMonitorMeshHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	period := normalizeDashboardMeshPeriod(r.URL.Query().Get("period"))
	writeJSON(w, http.StatusOK, publicDashboardMeshMetrics(period))
}

func mngMonitorNetworkMatrixHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, buildMngMonitorNetworkMatrix())
}

func mngMonitorRouteProbeHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, buildMngMonitorRouteProbePayload())
}

func buildMngMonitorOverviewItems() []mngMonitorProbeOverviewItem {
	now := time.Now().UTC()
	var nodes []probeNodeRecord
	if ProbeStore != nil {
		ProbeStore.mu.RLock()
		nodes = loadProbeNodesLocked()
		ProbeStore.mu.RUnlock()
	}

	out := make([]mngMonitorProbeOverviewItem, 0, len(nodes))
	for _, node := range nodes {
		nodeID := normalizeProbeNodeID(strconv.Itoa(node.NodeNo))
		if nodeID == "" {
			continue
		}
		rt, hasRT := getProbeRuntime(nodeID)
		v4Carrier, v6Carrier := dashboardProbeRuntimeCarriers(rt)
		v4Locations, v6Locations := dashboardProbeRuntimeLocationsByFamily(rt)
		startDay := normalizeMonthlyTrafficStartDay(node.MonthlyTrafficStartDay)
		traffic, err := loadProbeTrafficUsage(nodeID, startDay, now)
		if err != nil {
			traffic = probeTrafficUsage{StartDay: startDay}
		}
		uptime := normalizeProbeMachineUptimeSeconds(rt.MachineUptimeSeconds)
		bootTime := ""
		if uptime > 0 {
			bootTime = now.Add(-time.Duration(uptime) * time.Second).Format(time.RFC3339)
		}
		sys := rt.System
		if !hasRT {
			sys = probeSystemMetrics{
				CPUPercent:        -1,
				MemoryUsedPercent: -1,
				SwapUsedPercent:   -1,
				DiskUsedPercent:   -1,
			}
		}
		out = append(out, mngMonitorProbeOverviewItem{
			NodeID:               nodeID,
			NodeNo:               node.NodeNo,
			NodeName:             strings.TrimSpace(node.NodeName),
			NodeKind:             normalizeProbeNodeKind(node.NodeKind),
			TargetSystem:         strings.TrimSpace(node.TargetSystem),
			VendorName:           strings.TrimSpace(node.VendorName),
			VendorURL:            strings.TrimSpace(node.VendorURL),
			Locations:            dashboardProbeRuntimeLocations(rt),
			IPv4Locations:        v4Locations,
			IPv6Locations:        v6Locations,
			IPv4:                 append([]string{}, rt.IPv4...),
			IPv6:                 append([]string{}, rt.IPv6...),
			IPLocations:          cloneMonitorStringMap(rt.IPLocations),
			IPCarriers:           cloneMonitorStringMap(rt.IPCarriers),
			IPv4Carrier:          v4Carrier,
			IPv6Carrier:          v6Carrier,
			Online:               rt.Online,
			LastSeen:             strings.TrimSpace(rt.LastSeen),
			Version:              strings.TrimSpace(rt.Version),
			Platform:             strings.TrimSpace(rt.Platform),
			OS:                   strings.TrimSpace(rt.OS),
			Arch:                 strings.TrimSpace(rt.Arch),
			MachineUptimeSeconds: uptime,
			MachineBootTime:      bootTime,
			Traffic:              traffic,
			System:               sys,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].NodeNo != out[j].NodeNo {
			return out[i].NodeNo < out[j].NodeNo
		}
		return out[i].NodeName < out[j].NodeName
	})
	return out
}

func buildMngMonitorNetworkMatrix() mngMonitorNetworkMatrixPayload {
	now := time.Now().UTC()
	windowStart := now.Truncate(time.Hour).Add(-23 * time.Hour)
	out := mngMonitorNetworkMatrixPayload{
		GeneratedAt: now.Format(time.RFC3339),
		Targets:     []mngMonitorNetworkTargetMeta{},
		Nodes:       []mngMonitorNetworkMatrixNode{},
		Cells:       []mngMonitorNetworkMatrixCell{},
	}
	if ProbeStore == nil {
		return out
	}

	ProbeStore.mu.RLock()
	rawNodes := loadProbeNodesLocked()
	rawTasks := loadProbeNetworkMonitorTasksLocked()
	ProbeStore.mu.RUnlock()

	taskByID := make(map[string]probeNetworkMonitorTaskRecord, len(rawTasks))
	taskStaleWindow := make(map[string]time.Duration, len(rawTasks))
	taskAssignedNodes := make(map[string]map[string]bool, len(rawTasks))
	enabledNodeIDs := make(map[string]bool)
	for _, task := range rawTasks {
		taskID := strings.TrimSpace(task.ID)
		if taskID == "" || isProbeMeshTaskID(taskID) {
			continue
		}
		taskByID[taskID] = task
		proto := normalizeProbeNetworkMonitorProtocol(task.Protocol)
		primaryTarget := ""
		if len(task.Targets) > 0 {
			primaryTarget = task.Targets[0]
		}
		assigned := make(map[string]bool, len(task.NodeIDs))
		for _, id := range task.NodeIDs {
			if clean := normalizeProbeNodeID(id); clean != "" {
				assigned[clean] = true
				if task.Enabled {
					enabledNodeIDs[clean] = true
				}
			}
		}
		taskAssignedNodes[taskID] = assigned
		taskStaleWindow[taskID] = time.Duration(2*normalizeProbeNetworkMonitorCycleSec(task.CycleSec))*time.Second +
			time.Duration(normalizeProbeNetworkMonitorCount(task.Count)*normalizeProbeNetworkMonitorTimeoutMS(task.TimeoutMS))*time.Millisecond
		out.Targets = append(out.Targets, mngMonitorNetworkTargetMeta{
			ID:        taskID,
			Name:      normalizeProbeNetworkMonitorTaskName(task.Name),
			Protocol:  proto,
			Target:    primaryTarget,
			Targets:   append([]string{}, task.Targets...),
			Count:     normalizeProbeNetworkMonitorCount(task.Count),
			TimeoutMS: normalizeProbeNetworkMonitorTimeoutMS(task.TimeoutMS),
			CycleSec:  normalizeProbeNetworkMonitorCycleSec(task.CycleSec),
			Enabled:   task.Enabled,
			NodeIDs:   append([]string{}, task.NodeIDs...),
		})
	}
	sort.Slice(out.Targets, func(i, j int) bool {
		if out.Targets[i].Name != out.Targets[j].Name {
			return out.Targets[i].Name < out.Targets[j].Name
		}
		return out.Targets[i].ID < out.Targets[j].ID
	})

	for _, node := range rawNodes {
		nodeID := normalizeProbeNodeID(strconv.Itoa(node.NodeNo))
		if nodeID == "" || !enabledNodeIDs[nodeID] {
			continue
		}
		rt, _ := getProbeRuntime(nodeID)
		v4Carrier, v6Carrier := dashboardProbeRuntimeCarriers(rt)
		out.Nodes = append(out.Nodes, mngMonitorNetworkMatrixNode{
			NodeID:       nodeID,
			NodeNo:       node.NodeNo,
			NodeName:     strings.TrimSpace(node.NodeName),
			NodeKind:     normalizeProbeNodeKind(node.NodeKind),
			TargetSystem: strings.TrimSpace(node.TargetSystem),
			Online:       rt.Online,
			Locations:    dashboardProbeRuntimeLocations(rt),
			IPv4Carrier:  v4Carrier,
			IPv6Carrier:  v6Carrier,
		})
	}
	sort.Slice(out.Nodes, func(i, j int) bool {
		if out.Nodes[i].NodeNo != out.Nodes[j].NodeNo {
			return out.Nodes[i].NodeNo < out.Nodes[j].NodeNo
		}
		return out.Nodes[i].NodeName < out.Nodes[j].NodeName
	})

	if len(out.Targets) == 0 || len(out.Nodes) == 0 {
		return out
	}

	for _, node := range out.Nodes {
		results, history := loadProbeNetworkMonitorChartHistoryForNode(node.NodeID)
		latestByTask := make(map[string]probeNetworkMonitorResultRecord)
		for _, rec := range loadProbeNetworkMonitorLatestResultsForNode(node.NodeID) {
			tid := strings.TrimSpace(rec.TaskID)
			if _, ok := taskByID[tid]; !ok {
				continue
			}
			if cur, exists := latestByTask[tid]; !exists || probeNetworkMonitorResultTimestamp(rec).After(probeNetworkMonitorResultTimestamp(cur)) {
				latestByTask[tid] = rec
			}
		}

		weightedByTask := make(map[string][]dashboardNetworkWeightedPoint)
		watermark, hasWatermark := time.Time{}, false
		if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(history.CompactedThrough)); err == nil {
			watermark = parsed
			hasWatermark = true
		}
		for _, result := range results {
			tid := strings.TrimSpace(result.TaskID)
			if _, ok := taskByID[tid]; !ok {
				continue
			}
			ts := parseDashboardNetworkTimestamp(firstNonEmptyNetworkMonitor(result.FinishedAt, result.Timestamp, result.StartedAt))
			if ts.IsZero() || ts.Before(windowStart) {
				continue
			}
			if hasWatermark && ts.Before(watermark) {
				continue
			}
			lat, loss := summarizeDashboardNetworkResult(result.Results)
			if lat < 0 && loss < 0 {
				continue
			}
			pt := dashboardNetworkWeightedPoint{Timestamp: ts.UTC().Format(time.RFC3339), ResultCount: 1}
			if lat >= 0 {
				pt.LatencySum, pt.LatencyCount = lat, 1
			}
			if loss >= 0 {
				pt.LossSum, pt.LossCount = loss, 1
			}
			if result.OK {
				pt.OKCount = 1
			}
			weightedByTask[tid] = append(weightedByTask[tid], pt)
		}
		for _, bucket := range history.Hourly {
			tid := strings.TrimSpace(bucket.TaskID)
			if _, ok := taskByID[tid]; !ok {
				continue
			}
			ts := parseDashboardNetworkTimestamp(bucket.Timestamp)
			if ts.IsZero() || ts.Before(windowStart) {
				continue
			}
			weightedByTask[tid] = append(weightedByTask[tid], dashboardNetworkWeightedPoint{
				Timestamp:    ts.UTC().Format(time.RFC3339),
				LatencySum:   bucket.LatencySum,
				LatencyCount: bucket.LatencyCount,
				LossSum:      bucket.LossSum,
				LossCount:    bucket.LossCount,
				OKCount:      bucket.OKCount,
				ResultCount:  bucket.ResultCount,
			})
		}

		for _, target := range out.Targets {
			assigned := taskAssignedNodes[target.ID][node.NodeID] && target.Enabled
			if !assigned {
				continue
			}
			latestRec, hasLatest := latestByTask[target.ID]
			pts := bucketDashboardWeightedNetworkPoints(weightedByTask[target.ID], "hour24")
			cell := mngMonitorNetworkMatrixCell{
				NodeID:       node.NodeID,
				TaskID:       target.ID,
				Enabled:      assigned,
				LatencyAvgMS: -1,
				LossPercent:  -1,
				Points:       pts,
			}
			if hasLatest {
				ts := parseDashboardNetworkTimestamp(firstNonEmptyNetworkMonitor(latestRec.FinishedAt, latestRec.Timestamp, latestRec.StartedAt))
				if !ts.IsZero() && !ts.After(now.Add(time.Minute)) {
					cell.LatencyAvgMS, cell.LossPercent = summarizeDashboardNetworkResult(latestRec.Results)
					cell.Available = cell.LatencyAvgMS >= 0 || cell.LossPercent >= 0
					cell.Timestamp = ts.Format(time.RFC3339)
					cell.Error = strings.TrimSpace(latestRec.Error)
					if cell.Error == "" && len(latestRec.Results) > 0 {
						cell.Error = strings.TrimSpace(latestRec.Results[0].Error)
					}
					if window, ok := taskStaleWindow[target.ID]; ok {
						cell.Stale = !node.Online || now.Sub(ts) > window
					}
				}
			}
			out.Cells = append(out.Cells, cell)
		}
	}

	return out
}

func buildMngMonitorRouteProbePayload() mngMonitorRouteProbePayload {
	now := time.Now().UTC()
	out := mngMonitorRouteProbePayload{
		GeneratedAt: now.Format(time.RFC3339),
		Targets:     []mngMonitorRouteProbeTargetMeta{},
		Nodes:       []mngMonitorNetworkMatrixNode{},
		Cells:       []mngMonitorRouteProbeCell{},
	}
	if ProbeStore == nil {
		return out
	}

	ProbeStore.mu.RLock()
	rawNodes := loadProbeNodesLocked()
	rawTasks := loadProbeRouteProbeTasksLocked()
	ProbeStore.mu.RUnlock()

	taskStaleWindow := make(map[string]time.Duration, len(rawTasks))
	taskAssignedNodes := make(map[string]map[string]bool, len(rawTasks))
	enabledRouteNodeIDs := make(map[string]bool)
	for _, task := range rawTasks {
		taskID := strings.TrimSpace(task.ID)
		if taskID == "" {
			continue
		}
		assigned := make(map[string]bool, len(task.NodeIDs))
		for _, id := range task.NodeIDs {
			if clean := normalizeProbeNodeID(id); clean != "" {
				assigned[clean] = true
				if task.Enabled {
					enabledRouteNodeIDs[clean] = true
				}
			}
		}
		taskAssignedNodes[taskID] = assigned
		taskStaleWindow[taskID] = time.Duration(2*normalizeProbeRouteProbeCycleSec(task.CycleSec))*time.Second + 2*time.Minute
		out.Targets = append(out.Targets, mngMonitorRouteProbeTargetMeta{
			ID:        taskID,
			Name:      firstNonEmptyNetworkMonitor(normalizeProbeRouteProbeTaskName(task.Name), task.Target),
			Target:    task.Target,
			MaxHops:   normalizeProbeRouteProbeMaxHops(task.MaxHops),
			TimeoutMS: normalizeProbeRouteProbeTimeoutMS(task.TimeoutMS),
			CycleSec:  normalizeProbeRouteProbeCycleSec(task.CycleSec),
			Enabled:   task.Enabled,
			NodeIDs:   append([]string{}, task.NodeIDs...),
		})
	}
	sort.Slice(out.Targets, func(i, j int) bool {
		if out.Targets[i].Name != out.Targets[j].Name {
			return out.Targets[i].Name < out.Targets[j].Name
		}
		return out.Targets[i].ID < out.Targets[j].ID
	})

	for _, node := range rawNodes {
		nodeID := normalizeProbeNodeID(strconv.Itoa(node.NodeNo))
		if nodeID == "" || !enabledRouteNodeIDs[nodeID] {
			continue
		}
		rt, _ := getProbeRuntime(nodeID)
		v4Carrier, v6Carrier := dashboardProbeRuntimeCarriers(rt)
		out.Nodes = append(out.Nodes, mngMonitorNetworkMatrixNode{
			NodeID:       nodeID,
			NodeNo:       node.NodeNo,
			NodeName:     strings.TrimSpace(node.NodeName),
			NodeKind:     normalizeProbeNodeKind(node.NodeKind),
			TargetSystem: strings.TrimSpace(node.TargetSystem),
			Online:       rt.Online,
			Locations:    dashboardProbeRuntimeLocations(rt),
			IPv4Carrier:  v4Carrier,
			IPv6Carrier:  v6Carrier,
		})
	}
	sort.Slice(out.Nodes, func(i, j int) bool {
		if out.Nodes[i].NodeNo != out.Nodes[j].NodeNo {
			return out.Nodes[i].NodeNo < out.Nodes[j].NodeNo
		}
		return out.Nodes[i].NodeName < out.Nodes[j].NodeName
	})

	if len(out.Targets) == 0 || len(out.Nodes) == 0 {
		return out
	}

	latestList := loadProbeRouteProbeLatestResultsByNodeTask()
	latestByKey := make(map[string]probeRouteProbeResultRecord, len(latestList))
	for _, rec := range latestList {
		key := normalizeProbeNodeID(rec.NodeID) + "|" + strings.TrimSpace(rec.TaskID)
		latestByKey[key] = rec
	}

	for _, node := range out.Nodes {
		for _, target := range out.Targets {
			assigned := taskAssignedNodes[target.ID][node.NodeID] && target.Enabled
			if !assigned {
				continue
			}
			rec, hasLatest := latestByKey[node.NodeID+"|"+target.ID]
			cell := mngMonitorRouteProbeCell{
				NodeID:         node.NodeID,
				TaskID:         target.ID,
				Enabled:        assigned,
				Target:         target.Target,
				TotalLatencyMS: -1,
			}
			if hasLatest {
				ts := probeRouteProbeResultTimestamp(rec)
				cell.Available = len(rec.Hops) > 0 || strings.TrimSpace(rec.Error) != ""
				cell.OK = rec.OK
				cell.Reached = rec.Reached
				cell.ResolvedIP = strings.TrimSpace(rec.ResolvedIP)
				cell.IPFamily = strings.TrimSpace(rec.IPFamily)
				cell.Method = strings.TrimSpace(rec.Method)
				cell.HopCount = len(rec.Hops)
				cell.TotalLatencyMS = rec.TotalLatencyMS
				cell.Error = strings.TrimSpace(rec.Error)
				cell.Hops = rec.Hops
				if len(rec.ASNPath) > 0 {
					cell.ASNPath = rec.ASNPath
				} else if len(rec.Hops) > 0 {
					cell.ASNPath = buildProbeRouteProbeASNPath(rec.Hops)
				}
				if !ts.IsZero() {
					cell.Timestamp = ts.UTC().Format(time.RFC3339)
					if window, ok := taskStaleWindow[target.ID]; ok {
						cell.Stale = !node.Online || now.Sub(ts) > window
					}
				}
			}
			out.Cells = append(out.Cells, cell)
		}
	}

	return out
}

func cloneMonitorStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
