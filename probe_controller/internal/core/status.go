package core

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudhelper/probe_controller/internal/dashboard"
)

var serverStartTime time.Time

type dashboardRenderedJSON struct {
	body []byte
	etag string
}

type dashboardFlightCall struct {
	wg  sync.WaitGroup
	res dashboardRenderedJSON
}

var dashboardFlight = struct {
	mu    sync.Mutex
	calls map[string]*dashboardFlightCall
}{
	calls: map[string]*dashboardFlightCall{},
}

func renderDashboardSnapshotCoalesced(key string, build func() interface{}) dashboardRenderedJSON {
	dashboardFlight.mu.Lock()
	if existing, ok := dashboardFlight.calls[key]; ok {
		dashboardFlight.mu.Unlock()
		existing.wg.Wait()
		return existing.res
	}
	call := &dashboardFlightCall{}
	call.wg.Add(1)
	dashboardFlight.calls[key] = call
	dashboardFlight.mu.Unlock()

	defer func() {
		dashboardFlight.mu.Lock()
		delete(dashboardFlight.calls, key)
		dashboardFlight.mu.Unlock()
		call.wg.Done()
	}()

	raw, err := json.Marshal(build())
	if err != nil {
		raw = []byte("{}")
	}
	sum := sha256.Sum256(raw)
	call.res = dashboardRenderedJSON{
		body: raw,
		etag: `W/"` + hex.EncodeToString(sum[:16]) + `"`,
	}
	return call.res
}

func dashboardETagMatches(headerValue, currentETag string) bool {
	if strings.TrimSpace(headerValue) == "" || currentETag == "" {
		return false
	}
	normalize := func(tag string) string {
		tag = strings.TrimSpace(tag)
		tag = strings.TrimPrefix(tag, "W/")
		tag = strings.TrimPrefix(tag, "w/")
		return strings.TrimSpace(tag)
	}
	target := normalize(currentETag)
	for _, candidate := range strings.Split(headerValue, ",") {
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "*" || normalize(trimmed) == target {
			return true
		}
	}
	return false
}

func writeDashboardJSONSnapshot(w http.ResponseWriter, r *http.Request, snapshot dashboardRenderedJSON) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Vary", "Accept-Encoding")
	if snapshot.etag != "" {
		w.Header().Set("ETag", snapshot.etag)
		if dashboardETagMatches(r.Header.Get("If-None-Match"), snapshot.etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if strings.Contains(strings.ToLower(r.Header.Get("Accept-Encoding")), "gzip") && len(snapshot.body) >= 512 {
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		gz, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
		if err == nil {
			_, _ = gz.Write(snapshot.body)
			_ = gz.Close()
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(snapshot.body)
}

func PingHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, statusPayload())
}

func dashboardStatusHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/dashboard/status" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, statusPayload())
}

func dashboardProbesHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/dashboard/probes" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	snapshot := renderDashboardSnapshotCoalesced("probes", func() interface{} {
		return map[string]interface{}{
			"items": publicDashboardProbeMetrics(),
		}
	})
	writeDashboardJSONSnapshot(w, r, snapshot)
}

func dashboardNetworkHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/dashboard/network" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	scale := normalizeDashboardNetworkScale(r.URL.Query().Get("scale"))
	snapshot := renderDashboardSnapshotCoalesced("network:"+scale, func() interface{} {
		return map[string]interface{}{
			"scale": scale,
			"items": publicDashboardNetworkMetrics(scale),
		}
	})
	writeDashboardJSONSnapshot(w, r, snapshot)
}

func dashboardMeshHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/dashboard/mesh" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	period := normalizeDashboardMeshPeriod(r.URL.Query().Get("period"))
	snapshot := renderDashboardSnapshotCoalesced("mesh:"+period, func() interface{} {
		return publicDashboardMeshMetrics(period)
	})
	writeDashboardJSONSnapshot(w, r, snapshot)
}

type dashboardPublicProbeItem struct {
	NodeNo               int                           `json:"node_no"`
	NodeName             string                        `json:"node_name"`
	VendorName           string                        `json:"vendor_name,omitempty"`
	VendorURL            string                        `json:"vendor_url,omitempty"`
	Locations            []string                      `json:"locations,omitempty"`
	IPv4Carrier          string                        `json:"ipv4_carrier,omitempty"`
	IPv6Carrier          string                        `json:"ipv6_carrier,omitempty"`
	Online               bool                          `json:"online"`
	LastSeen             string                        `json:"last_seen"`
	MachineUptimeSeconds int64                         `json:"machine_uptime_seconds,omitempty"`
	MachineBootTime      string                        `json:"machine_boot_time,omitempty"`
	Traffic              probeTrafficUsage             `json:"traffic"`
	System               probeSystemMetrics            `json:"system"`
	Network              []dashboardPublicProbeNetwork `json:"network"`
}

// Only public task metadata and measurements belong in this DTO. In particular,
// do not copy targets, resolved addresses or raw diagnostic errors here.
type dashboardPublicProbeNetwork struct {
	TaskID       string  `json:"task_id"`
	TaskName     string  `json:"task_name"`
	Available    bool    `json:"available"`
	Stale        bool    `json:"stale"`
	Timestamp    string  `json:"timestamp,omitempty"`
	LatencyAvgMS float64 `json:"latency_avg_ms"`
	LossPercent  float64 `json:"loss_percent"`
}

type dashboardPublicNetworkPoint struct {
	Timestamp    string  `json:"timestamp"`
	LatencyAvgMS float64 `json:"latency_avg_ms"`
	LossPercent  float64 `json:"loss_percent"`
	OK           bool    `json:"ok"`
}

type dashboardPublicNetworkSeries struct {
	TaskID   string                        `json:"task_id"`
	TaskName string                        `json:"task_name"`
	Points   []dashboardPublicNetworkPoint `json:"points"`
}

type dashboardPublicNetworkProbeItem struct {
	NodeNo      int                            `json:"node_no"`
	NodeName    string                         `json:"node_name"`
	VendorName  string                         `json:"vendor_name,omitempty"`
	VendorURL   string                         `json:"vendor_url,omitempty"`
	Locations   []string                       `json:"locations,omitempty"`
	IPv4Carrier string                         `json:"ipv4_carrier,omitempty"`
	IPv6Carrier string                         `json:"ipv6_carrier,omitempty"`
	Scale       string                         `json:"scale"`
	Series      []dashboardPublicNetworkSeries `json:"series"`
}

type dashboardNetworkWeightedPoint struct {
	Timestamp    string
	LatencySum   float64
	LatencyCount int64
	LossSum      float64
	LossCount    int64
	OKCount      int64
	ResultCount  int64
}

func publicDashboardProbeMetrics() []dashboardPublicProbeItem {
	// Security note: /dashboard/* is public. Do not expose node_id/ip/version here.
	runtimes := listProbeRuntimes()
	type nodeMeta struct {
		no              int
		name            string
		vendor          string
		vendorURL       string
		trafficStartDay int
	}
	metaMap := map[string]nodeMeta{}
	var networkTasks []probeNetworkMonitorTaskRecord
	if ProbeStore != nil {
		ProbeStore.mu.RLock()
		for _, node := range loadProbeNodesLocked() {
			if !isDashboardVisibleProbeNode(node) {
				continue
			}
			normalizedID := normalizeProbeNodeID(strconv.Itoa(node.NodeNo))
			metaMap[normalizedID] = nodeMeta{
				no:              node.NodeNo,
				name:            strings.TrimSpace(node.NodeName),
				vendor:          strings.TrimSpace(node.VendorName),
				vendorURL:       strings.TrimSpace(node.VendorURL),
				trafficStartDay: normalizeMonthlyTrafficStartDay(node.MonthlyTrafficStartDay),
			}
		}
		networkTasks = loadProbeNetworkMonitorTasksLocked()
		ProbeStore.mu.RUnlock()
	}

	now := time.Now().UTC()
	tasksByNode := indexEnabledDashboardNetworkTasks(networkTasks)
	out := make([]dashboardPublicProbeItem, 0, len(runtimes))
	for _, rt := range runtimes {
		normalizedID := normalizeProbeNodeID(rt.NodeID)
		meta, ok := metaMap[normalizedID]
		if !ok {
			continue
		}
		nodeNo := meta.no
		nodeName := meta.name
		if nodeNo <= 0 {
			if n, err := strconv.Atoi(normalizedID); err == nil && n > 0 {
				nodeNo = n
			}
		}
		machineUptimeSeconds := normalizeProbeMachineUptimeSeconds(rt.MachineUptimeSeconds)
		machineBootTime := ""
		if machineUptimeSeconds > 0 {
			machineBootTime = now.Add(-time.Duration(machineUptimeSeconds) * time.Second).Format(time.RFC3339)
		}
		traffic, trafficErr := loadProbeTrafficUsage(normalizedID, meta.trafficStartDay, now)
		if trafficErr != nil {
			logControllerWarnf("failed to load probe traffic: node=%s err=%v", normalizedID, trafficErr)
			traffic = probeTrafficUsage{StartDay: meta.trafficStartDay}
		}
		v4Carrier, v6Carrier := dashboardProbeRuntimeCarriers(rt)
		out = append(out, dashboardPublicProbeItem{
			NodeNo:               nodeNo,
			NodeName:             nodeName,
			VendorName:           meta.vendor,
			VendorURL:            meta.vendorURL,
			Locations:            dashboardProbeRuntimeLocations(rt),
			IPv4Carrier:          v4Carrier,
			IPv6Carrier:          v6Carrier,
			Online:               rt.Online,
			LastSeen:             strings.TrimSpace(rt.LastSeen),
			MachineUptimeSeconds: machineUptimeSeconds,
			MachineBootTime:      machineBootTime,
			Traffic:              traffic,
			System:               rt.System,
			Network:              dashboardProbeNetworkFromIndexedTasks(normalizedID, tasksByNode[normalizedID], rt.Online, now),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		leftNo := out[i].NodeNo
		rightNo := out[j].NodeNo
		switch {
		case leftNo > 0 && rightNo > 0 && leftNo != rightNo:
			return leftNo < rightNo
		case leftNo > 0 && rightNo <= 0:
			return true
		case leftNo <= 0 && rightNo > 0:
			return false
		}
		if out[i].NodeName != out[j].NodeName {
			return out[i].NodeName < out[j].NodeName
		}
		return i < j
	})
	return out
}

func indexEnabledDashboardNetworkTasks(tasks []probeNetworkMonitorTaskRecord) map[string][]probeNetworkMonitorTaskRecord {
	indexed := make(map[string][]probeNetworkMonitorTaskRecord)
	for _, task := range tasks {
		if !task.Enabled {
			continue
		}
		seen := make(map[string]struct{}, len(task.NodeIDs))
		for _, id := range task.NodeIDs {
			normalized := normalizeProbeNodeID(id)
			if normalized == "" {
				continue
			}
			if _, dup := seen[normalized]; dup {
				continue
			}
			seen[normalized] = struct{}{}
			indexed[normalized] = append(indexed[normalized], task)
		}
	}
	return indexed
}

func dashboardProbeNetwork(nodeID string, tasks []probeNetworkMonitorTaskRecord, online bool, now time.Time) []dashboardPublicProbeNetwork {
	matched := make([]probeNetworkMonitorTaskRecord, 0, len(tasks))
	for _, task := range tasks {
		if !task.Enabled {
			continue
		}
		for _, id := range task.NodeIDs {
			if normalizeProbeNodeID(id) == nodeID {
				matched = append(matched, task)
				break
			}
		}
	}
	return dashboardProbeNetworkFromIndexedTasks(nodeID, matched, online, now)
}

func dashboardProbeNetworkFromIndexedTasks(nodeID string, matched []probeNetworkMonitorTaskRecord, online bool, now time.Time) []dashboardPublicProbeNetwork {
	if len(matched) == 0 {
		return []dashboardPublicProbeNetwork{}
	}
	out := make([]dashboardPublicProbeNetwork, 0, len(matched))
	windows := make(map[string]time.Duration, len(matched))
	for _, task := range matched {
		name := normalizeProbeNetworkMonitorTaskName(task.Name)
		if name == "" {
			name = task.ID
		}
		out = append(out, dashboardPublicProbeNetwork{
			TaskID: task.ID, TaskName: name,
			LatencyAvgMS: -1, LossPercent: -1,
		})
		windows[task.ID] = time.Duration(2*normalizeProbeNetworkMonitorCycleSec(task.CycleSec))*time.Second +
			time.Duration(normalizeProbeNetworkMonitorCount(task.Count)*normalizeProbeNetworkMonitorTimeoutMS(task.TimeoutMS))*time.Millisecond
	}
	latest := map[string]probeNetworkMonitorResultRecord{}
	for _, result := range loadProbeNetworkMonitorLatestResultsForNode(nodeID) {
		current, exists := latest[result.TaskID]
		if !exists || probeNetworkMonitorResultTimestamp(result).After(probeNetworkMonitorResultTimestamp(current)) {
			latest[result.TaskID] = result
		}
	}
	for i := range out {
		item := &out[i]
		result, exists := latest[item.TaskID]
		if !exists {
			continue
		}
		ts := parseDashboardNetworkTimestamp(firstNonEmptyNetworkMonitor(result.FinishedAt, result.Timestamp, result.StartedAt))
		if ts.IsZero() || ts.After(now.Add(time.Minute)) {
			continue
		}
		item.LatencyAvgMS, item.LossPercent = summarizeDashboardNetworkResult(result.Results)
		item.Available = item.LatencyAvgMS >= 0 || item.LossPercent >= 0
		item.Timestamp = ts.Format(time.RFC3339)
		if window, ok := windows[item.TaskID]; ok {
			item.Stale = !online || now.Sub(ts) > window
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TaskName != out[j].TaskName {
			return out[i].TaskName < out[j].TaskName
		}
		return out[i].TaskID < out[j].TaskID
	})
	return out
}

func dashboardProbeRuntimeLocations(rt probeRuntimeStatus) []string {
	values := make([]string, 0, len(rt.IPLocations))
	seen := map[string]struct{}{}
	candidates := append(append([]string{}, rt.IPv4...), rt.IPv6...)
	if wan := strings.TrimSpace(rt.WANIP); wan != "" {
		candidates = append(candidates, wan)
	}
	for _, rawIP := range candidates {
		ip := strings.TrimSpace(rawIP)
		if !isPublicIPString(ip) {
			continue
		}
		label := strings.TrimSpace(rt.IPLocations[ip])
		if isLocalOrUnknownProbeLocationLabel(label) {
			continue
		}
		if _, ok := seen[label]; ok {
			continue
		}
		seen[label] = struct{}{}
		values = append(values, label)
	}
	sort.Strings(values)
	return values
}

func dashboardProbeRuntimeLocationsByFamily(rt probeRuntimeStatus) ([]string, []string) {
	if len(rt.IPLocations) == 0 {
		return nil, nil
	}
	groups := collectCloudflareIPs(rt.IPv4, rt.IPv6)
	v4Candidates := append([]string{}, groups.PublicIPv4...)
	v6Candidates := append([]string{}, groups.PublicIPv6...)
	if wan := strings.TrimSpace(rt.WANIP); wan != "" && isPublicIPString(wan) {
		if strings.Contains(wan, ":") {
			v6Candidates = append(v6Candidates, wan)
		} else {
			v4Candidates = append(v4Candidates, wan)
		}
	}
	collect := func(ips []string) []string {
		out := make([]string, 0, len(ips))
		seen := make(map[string]struct{}, len(ips))
		for _, ip := range ips {
			label := strings.TrimSpace(rt.IPLocations[strings.TrimSpace(ip)])
			if isLocalOrUnknownProbeLocationLabel(label) {
				continue
			}
			if _, ok := seen[label]; ok {
				continue
			}
			seen[label] = struct{}{}
			out = append(out, label)
		}
		sort.Strings(out)
		return out
	}
	return collect(v4Candidates), collect(v6Candidates)
}

func dashboardProbeRuntimeCarriers(rt probeRuntimeStatus) (string, string) {
	if len(rt.IPCarriers) == 0 {
		return "", ""
	}
	groups := collectCloudflareIPs(rt.IPv4, rt.IPv6)
	var v4Carrier, v6Carrier string
	for _, ip := range groups.PublicIPv4 {
		if c := strings.TrimSpace(rt.IPCarriers[ip]); c != "" {
			v4Carrier = c
			break
		}
	}
	for _, ip := range groups.PublicIPv6 {
		if c := strings.TrimSpace(rt.IPCarriers[ip]); c != "" {
			v6Carrier = c
			break
		}
	}
	if wan := strings.TrimSpace(rt.WANIP); wan != "" && isPublicIPString(wan) {
		if c := strings.TrimSpace(rt.IPCarriers[wan]); c != "" {
			if strings.Contains(wan, ":") {
				if v6Carrier == "" {
					v6Carrier = c
				}
			} else if v4Carrier == "" {
				v4Carrier = c
			}
		}
	}
	return v4Carrier, v6Carrier
}

func publicDashboardNetworkMetrics(scale string) []dashboardPublicNetworkProbeItem {
	const maxDashboardNetworkPointsPerProbe = 1440
	scale = normalizeDashboardNetworkScale(scale)
	now := time.Now().UTC()
	window := 24 * time.Hour
	if scale == "hour" {
		window = 30 * 24 * time.Hour
	} else if scale == "day" {
		window = 180 * 24 * time.Hour
	}
	var windowStart time.Time
	if scale == "hour24" {
		windowStart = now.Truncate(time.Hour).Add(-23 * time.Hour)
	} else {
		windowStart = truncateDashboardNetworkTime(now.Add(-window), scale)
	}

	type nodeMeta struct {
		no        int
		name      string
		vendor    string
		vendorURL string
	}
	metaMap := map[string]nodeMeta{}
	taskNameMap := map[string]string{}
	allowedTaskIDsByNode := map[string]map[string]struct{}{}
	if ProbeStore != nil {
		ProbeStore.mu.RLock()
		for _, node := range loadProbeNodesLocked() {
			if !isDashboardVisibleProbeNode(node) {
				continue
			}
			normalizedID := normalizeProbeNodeID(strconv.Itoa(node.NodeNo))
			metaMap[normalizedID] = nodeMeta{
				no:        node.NodeNo,
				name:      strings.TrimSpace(node.NodeName),
				vendor:    strings.TrimSpace(node.VendorName),
				vendorURL: strings.TrimSpace(node.VendorURL),
			}
		}
		for _, task := range loadProbeNetworkMonitorTasksLocked() {
			taskID := strings.TrimSpace(task.ID)
			if taskID == "" {
				continue
			}
			taskNameMap[taskID] = normalizeProbeNetworkMonitorTaskName(task.Name)
			if !task.Enabled {
				continue
			}
			for _, id := range task.NodeIDs {
				normalizedNodeID := normalizeProbeNodeID(id)
				if normalizedNodeID == "" {
					continue
				}
				if allowedTaskIDsByNode[normalizedNodeID] == nil {
					allowedTaskIDsByNode[normalizedNodeID] = map[string]struct{}{}
				}
				allowedTaskIDsByNode[normalizedNodeID][taskID] = struct{}{}
			}
		}
		ProbeStore.mu.RUnlock()
	}

	type nodeAccumulator struct {
		item   *dashboardPublicNetworkProbeItem
		points map[string][]dashboardNetworkWeightedPoint
	}
	byNode := map[string]*nodeAccumulator{}
	for _, nodeID := range listProbeNetworkMonitorResultNodeIDs() {
		meta, ok := metaMap[nodeID]
		if !ok {
			continue
		}
		allowedTasks := allowedTaskIDsByNode[nodeID]
		if len(allowedTasks) == 0 {
			continue
		}
		nodeNo := 0
		nodeName := ""
		if meta.no > 0 {
			nodeNo = meta.no
		}
		if meta.name != "" {
			nodeName = meta.name
		}
		if nodeNo <= 0 {
			if n, err := strconv.Atoi(nodeID); err == nil && n > 0 {
				nodeNo = n
			}
		}
		rt, _ := getProbeRuntime(nodeID)
		v4Carrier, v6Carrier := dashboardProbeRuntimeCarriers(rt)
		results, history := loadProbeNetworkMonitorChartHistoryForNode(nodeID)
		acc := &nodeAccumulator{
			item: &dashboardPublicNetworkProbeItem{
				NodeNo:      nodeNo,
				NodeName:    nodeName,
				VendorName:  meta.vendor,
				VendorURL:   meta.vendorURL,
				Locations:   dashboardProbeRuntimeLocations(rt),
				IPv4Carrier: v4Carrier,
				IPv6Carrier: v6Carrier,
				Scale:       scale,
				Series:      []dashboardPublicNetworkSeries{},
			},
			points: map[string][]dashboardNetworkWeightedPoint{},
		}
		appendPoint := func(taskID string, point dashboardNetworkWeightedPoint) {
			if taskID == "" {
				taskID = "default"
			}
			if _, allowed := allowedTasks[taskID]; !allowed {
				return
			}
			if _, exists := acc.points[taskID]; !exists {
				acc.points[taskID] = []dashboardNetworkWeightedPoint{}
			}
			acc.points[taskID] = append(acc.points[taskID], point)
		}
		for _, result := range results {
			timestamp := strings.TrimSpace(firstNonEmptyNetworkMonitor(result.FinishedAt, result.Timestamp, result.StartedAt))
			ts := parseDashboardNetworkTimestamp(timestamp)
			if ts.IsZero() || ts.Before(windowStart) {
				continue
			}
			if watermark, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(history.CompactedThrough)); err == nil && ts.Before(watermark) {
				continue
			}
			latencyAvgMS, lossPercent := summarizeDashboardNetworkResult(result.Results)
			if latencyAvgMS < 0 && lossPercent < 0 {
				continue
			}
			if nodeNo <= 0 && result.NodeNo > 0 {
				nodeNo = result.NodeNo
				acc.item.NodeNo = nodeNo
			}
			if nodeName == "" {
				nodeName = strings.TrimSpace(result.NodeName)
				acc.item.NodeName = nodeName
			}
			taskID, _ := dashboardNetworkTaskIdentity(result, taskNameMap)
			weighted := dashboardNetworkWeightedPoint{Timestamp: ts.UTC().Format(time.RFC3339), ResultCount: 1}
			if latencyAvgMS >= 0 {
				weighted.LatencySum, weighted.LatencyCount = latencyAvgMS, 1
			}
			if lossPercent >= 0 {
				weighted.LossSum, weighted.LossCount = lossPercent, 1
			}
			if result.OK {
				weighted.OKCount = 1
			}
			appendPoint(taskID, weighted)
		}
		appendArchived := func(buckets []probeNetworkMonitorHistoryBucket) {
			for _, bucket := range buckets {
				ts := parseDashboardNetworkTimestamp(bucket.Timestamp)
				if ts.IsZero() || ts.Before(windowStart) {
					continue
				}
				appendPoint(bucket.TaskID, dashboardNetworkWeightedPoint{
					Timestamp:    ts.UTC().Format(time.RFC3339),
					LatencySum:   bucket.LatencySum,
					LatencyCount: bucket.LatencyCount,
					LossSum:      bucket.LossSum,
					LossCount:    bucket.LossCount,
					OKCount:      bucket.OKCount,
					ResultCount:  bucket.ResultCount,
				})
			}
		}
		if scale == "hour" || scale == "hour24" || scale == "day" {
			appendArchived(history.Hourly)
		}
		if scale == "day" {
			appendArchived(history.Daily)
		}
		byNode[nodeID] = acc
	}

	out := make([]dashboardPublicNetworkProbeItem, 0, len(byNode))
	for _, acc := range byNode {
		seriesList := make([]dashboardPublicNetworkSeries, 0, len(acc.points))
		for taskID, points := range acc.points {
			taskName := strings.TrimSpace(taskNameMap[taskID])
			if taskName == "" {
				if taskID == "default" {
					taskName = "未命名任务"
				} else {
					taskName = taskID
				}
			}
			series := dashboardPublicNetworkSeries{TaskID: taskID, TaskName: taskName, Points: bucketDashboardWeightedNetworkPoints(points, scale)}
			if len(series.Points) > maxDashboardNetworkPointsPerProbe {
				series.Points = downsampleDashboardNetworkPoints(series.Points, maxDashboardNetworkPointsPerProbe)
			}
			if len(series.Points) == 0 {
				continue
			}
			seriesList = append(seriesList, series)
		}
		sort.Slice(seriesList, func(i, j int) bool {
			if seriesList[i].TaskName != seriesList[j].TaskName {
				return seriesList[i].TaskName < seriesList[j].TaskName
			}
			return seriesList[i].TaskID < seriesList[j].TaskID
		})
		if len(seriesList) == 0 {
			continue
		}
		acc.item.Series = seriesList
		out = append(out, *acc.item)
	}
	sort.Slice(out, func(i, j int) bool {
		leftNo := out[i].NodeNo
		rightNo := out[j].NodeNo
		switch {
		case leftNo > 0 && rightNo > 0 && leftNo != rightNo:
			return leftNo < rightNo
		case leftNo > 0 && rightNo <= 0:
			return true
		case leftNo <= 0 && rightNo > 0:
			return false
		}
		if out[i].NodeName != out[j].NodeName {
			return out[i].NodeName < out[j].NodeName
		}
		return i < j
	})
	return out
}

func parseDashboardNetworkTimestamp(raw string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, strings.TrimSpace(raw)); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}

func bucketDashboardWeightedNetworkPoints(points []dashboardNetworkWeightedPoint, scale string) []dashboardPublicNetworkPoint {
	type aggregate struct {
		ts           time.Time
		latencySum   float64
		latencyCount int64
		lossSum      float64
		lossCount    int64
		okCount      int64
		resultCount  int64
	}
	buckets := map[string]*aggregate{}
	for _, point := range points {
		ts := parseDashboardNetworkTimestamp(point.Timestamp)
		if ts.IsZero() {
			continue
		}
		bucketTime := truncateDashboardNetworkTime(ts, scale)
		key := bucketTime.Format(time.RFC3339)
		bucket := buckets[key]
		if bucket == nil {
			bucket = &aggregate{ts: bucketTime}
			buckets[key] = bucket
		}
		bucket.latencySum += point.LatencySum
		bucket.latencyCount += point.LatencyCount
		bucket.lossSum += point.LossSum
		bucket.lossCount += point.LossCount
		bucket.okCount += point.OKCount
		bucket.resultCount += point.ResultCount
	}
	keys := make([]string, 0, len(buckets))
	for key := range buckets {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]dashboardPublicNetworkPoint, 0, len(keys))
	for _, key := range keys {
		bucket := buckets[key]
		if bucket.resultCount == 0 {
			continue
		}
		latencyAvg, lossAvg := -1.0, -1.0
		if bucket.latencyCount > 0 {
			latencyAvg = bucket.latencySum / float64(bucket.latencyCount)
		}
		if bucket.lossCount > 0 {
			lossAvg = bucket.lossSum / float64(bucket.lossCount)
		}
		out = append(out, dashboardPublicNetworkPoint{
			Timestamp:    bucket.ts.Format(time.RFC3339),
			LatencyAvgMS: latencyAvg,
			LossPercent:  lossAvg,
			OK:           bucket.okCount == bucket.resultCount,
		})
	}
	return out
}

func isDashboardVisibleProbeNode(node probeNodeRecord) bool {
	return supportsProbeDashboard(node) && (node.ShowOnDashboard == nil || *node.ShowOnDashboard)
}

func supportsProbeDashboard(node probeNodeRecord) bool {
	return node.NodeNo > 0 && !strings.EqualFold(strings.TrimSpace(node.TargetSystem), "android")
}

func dashboardNetworkTaskIdentity(result probeNetworkMonitorResultRecord, taskNameMap map[string]string) (string, string) {
	taskID := strings.TrimSpace(result.TaskID)
	if taskID == "" {
		taskID = "default"
	}
	taskName := ""
	if taskNameMap != nil {
		taskName = strings.TrimSpace(taskNameMap[taskID])
	}
	if taskName == "" {
		if taskID != "default" {
			taskName = taskID
		} else {
			taskName = "未命名任务"
		}
	}
	return taskID, taskName
}

func normalizeDashboardNetworkScale(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "minute", "minutes", "min":
		return "minute"
	case "hour24", "24h":
		return "hour24"
	case "hour", "hours":
		return "hour"
	case "day", "days":
		return "day"
	default:
		return "minute"
	}
}

func bucketDashboardNetworkPoints(points []dashboardPublicNetworkPoint, scale string) []dashboardPublicNetworkPoint {
	if len(points) == 0 {
		return []dashboardPublicNetworkPoint{}
	}
	scale = normalizeDashboardNetworkScale(scale)
	type bucketValue struct {
		ts           time.Time
		latencyTotal float64
		lossTotal    float64
		count        int
		okCount      int
	}
	buckets := make(map[string]*bucketValue)
	keys := make([]string, 0)
	for _, point := range points {
		ts, err := time.Parse(time.RFC3339, strings.TrimSpace(point.Timestamp))
		if err != nil {
			continue
		}
		bucketTS := truncateDashboardNetworkTime(ts.UTC(), scale)
		key := bucketTS.Format(time.RFC3339)
		bucket, ok := buckets[key]
		if !ok {
			bucket = &bucketValue{ts: bucketTS}
			buckets[key] = bucket
			keys = append(keys, key)
		}
		bucket.latencyTotal += math.Max(0, point.LatencyAvgMS)
		bucket.lossTotal += math.Max(0, point.LossPercent)
		bucket.count++
		if point.OK {
			bucket.okCount++
		}
	}
	sort.Strings(keys)
	out := make([]dashboardPublicNetworkPoint, 0, len(keys))
	for _, key := range keys {
		bucket := buckets[key]
		if bucket == nil || bucket.count == 0 {
			continue
		}
		out = append(out, dashboardPublicNetworkPoint{
			Timestamp:    bucket.ts.Format(time.RFC3339),
			LatencyAvgMS: bucket.latencyTotal / float64(bucket.count),
			LossPercent:  bucket.lossTotal / float64(bucket.count),
			OK:           bucket.okCount == bucket.count,
		})
	}
	return out
}

func truncateDashboardNetworkTime(ts time.Time, scale string) time.Time {
	switch normalizeDashboardNetworkScale(scale) {
	case "day":
		return time.Date(ts.Year(), ts.Month(), ts.Day(), 0, 0, 0, 0, time.UTC)
	case "hour", "hour24":
		return ts.Truncate(time.Hour)
	default:
		return ts.Truncate(time.Minute)
	}
}

func downsampleDashboardNetworkPoints(points []dashboardPublicNetworkPoint, maxPoints int) []dashboardPublicNetworkPoint {
	if maxPoints <= 0 || len(points) <= maxPoints {
		return points
	}
	out := make([]dashboardPublicNetworkPoint, 0, maxPoints)
	for i := 0; i < maxPoints; i++ {
		index := int(math.Round(float64(i) * float64(len(points)-1) / float64(maxPoints-1)))
		if index < 0 {
			index = 0
		}
		if index >= len(points) {
			index = len(points) - 1
		}
		out = append(out, points[index])
	}
	return out
}

func summarizeDashboardNetworkResult(results []probeNetworkMonitorTargetResult) (float64, float64) {
	latencyTotal := 0.0
	latencyCount := 0
	lossTotal := 0.0
	lossCount := 0
	for _, item := range results {
		if item.LatencyAvgMS > 0 && !math.IsNaN(item.LatencyAvgMS) && !math.IsInf(item.LatencyAvgMS, 0) {
			latencyTotal += item.LatencyAvgMS
			latencyCount++
		}
		if item.LossPercent >= 0 && !math.IsNaN(item.LossPercent) && !math.IsInf(item.LossPercent, 0) {
			lossTotal += item.LossPercent
			lossCount++
		}
	}
	latencyAvgMS := -1.0
	if latencyCount > 0 {
		latencyAvgMS = latencyTotal / float64(latencyCount)
	}
	lossPercent := -1.0
	if lossCount > 0 {
		lossPercent = lossTotal / float64(lossCount)
	}
	return latencyAvgMS, lossPercent
}

func rootHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, "/dashboard", http.StatusFound)
}

func dashboardHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/dashboard" {
		http.NotFound(w, r)
		return
	}
	dashboard.Handler(w, r)
}

func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func statusPayload() map[string]interface{} {
	return map[string]interface{}{
		"uptime":     int(time.Since(serverStartTime).Seconds()),
		"started_at": serverStartTime.UTC().Format(time.RFC3339),
	}
}

func SetServerStartTimeForTest(ts time.Time) {
	serverStartTime = ts
}
