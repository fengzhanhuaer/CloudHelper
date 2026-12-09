package core

import (
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultProbeNetworkMeshCycleSec = 900 // 15 minutes
	probeNetworkMeshPacketCount     = 10
	probeNetworkMeshTimeoutMS       = 1000
	probeNetworkMeshTaskPrefix      = "mesh:"
)

type probeNetworkMeshConfig struct {
	CycleSec        int                    `json:"cycle_sec"`
	Count           int                    `json:"count"`
	TimeoutMS       int                    `json:"timeout_ms"`
	ExcludedNodeIDs []string               `json:"excluded_node_ids,omitempty"`
	Links           []probeNetworkMeshLink `json:"links"`
	UpdatedAt       string                 `json:"updated_at,omitempty"`
}

type probeNetworkMeshLink struct {
	SourceNodeID string `json:"source_node_id"`
	TargetNodeID string `json:"target_node_id"`
	IPv4         bool   `json:"ipv4"`
	IPv6         bool   `json:"ipv6"`
}

func probeMeshTaskID(targetNodeID string, family string) string {
	cleanTarget := normalizeProbeNodeID(targetNodeID)
	cleanFamily := strings.ToLower(strings.TrimSpace(family))
	if cleanTarget == "" || (cleanFamily != "ipv4" && cleanFamily != "ipv6") {
		return ""
	}
	return probeNetworkMeshTaskPrefix + cleanTarget + ":" + cleanFamily
}

func isProbeMeshTaskID(taskID string) bool {
	return strings.HasPrefix(strings.TrimSpace(taskID), probeNetworkMeshTaskPrefix)
}

func parseProbeMeshTaskID(taskID string) (string, string, bool) {
	trimmed := strings.TrimSpace(taskID)
	if !strings.HasPrefix(trimmed, probeNetworkMeshTaskPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(trimmed, probeNetworkMeshTaskPrefix)
	parts := strings.Split(rest, ":")
	if len(parts) != 2 {
		return "", "", false
	}
	targetID := normalizeProbeNodeID(parts[0])
	family := strings.ToLower(strings.TrimSpace(parts[1]))
	if targetID == "" || (family != "ipv4" && family != "ipv6") {
		return "", "", false
	}
	return targetID, family, true
}

func normalizeProbeNetworkMeshCycleSec(raw int) int {
	if raw <= 0 {
		return defaultProbeNetworkMeshCycleSec
	}
	if raw < 60 {
		return 60
	}
	if raw > 86400 {
		return 86400
	}
	return raw
}

func normalizeProbeNetworkMeshConfig(raw probeNetworkMeshConfig) probeNetworkMeshConfig {
	out := probeNetworkMeshConfig{
		CycleSec:        normalizeProbeNetworkMeshCycleSec(raw.CycleSec),
		Count:           probeNetworkMeshPacketCount,
		TimeoutMS:       normalizeProbeNetworkMonitorTimeoutMS(raw.TimeoutMS),
		ExcludedNodeIDs: []string{},
		Links:           []probeNetworkMeshLink{},
		UpdatedAt:       strings.TrimSpace(raw.UpdatedAt),
	}
	if raw.Count >= 1 && raw.Count <= 10 {
		out.Count = raw.Count
	}
	if raw.TimeoutMS <= 0 {
		out.TimeoutMS = probeNetworkMeshTimeoutMS
	}

	excludedSet := make(map[string]bool, len(raw.ExcludedNodeIDs))
	for _, rawID := range raw.ExcludedNodeIDs {
		cleanID := normalizeProbeNodeID(rawID)
		if cleanID == "" || excludedSet[cleanID] {
			continue
		}
		excludedSet[cleanID] = true
		out.ExcludedNodeIDs = append(out.ExcludedNodeIDs, cleanID)
	}
	sort.Slice(out.ExcludedNodeIDs, func(i, j int) bool {
		return compareProbeNodeIDOrder(out.ExcludedNodeIDs[i], out.ExcludedNodeIDs[j])
	})

	merged := make(map[string]probeNetworkMeshLink, len(raw.Links))
	for _, link := range raw.Links {
		src := normalizeProbeNodeID(link.SourceNodeID)
		dst := normalizeProbeNodeID(link.TargetNodeID)
		if src == "" || dst == "" || src == dst {
			continue
		}
		if excludedSet[src] || excludedSet[dst] {
			continue
		}
		if !link.IPv4 && !link.IPv6 {
			continue
		}
		key := src + "->" + dst
		existing := merged[key]
		existing.SourceNodeID = src
		existing.TargetNodeID = dst
		existing.IPv4 = existing.IPv4 || link.IPv4
		existing.IPv6 = existing.IPv6 || link.IPv6
		merged[key] = existing
	}

	out.Links = make([]probeNetworkMeshLink, 0, len(merged))
	for _, link := range merged {
		out.Links = append(out.Links, link)
	}
	sort.Slice(out.Links, func(i, j int) bool {
		if out.Links[i].SourceNodeID != out.Links[j].SourceNodeID {
			return compareProbeNodeIDOrder(out.Links[i].SourceNodeID, out.Links[j].SourceNodeID)
		}
		return compareProbeNodeIDOrder(out.Links[i].TargetNodeID, out.Links[j].TargetNodeID)
	})
	return out
}

func compareProbeNodeIDOrder(a, b string) bool {
	ai, aErr := strconv.Atoi(a)
	bi, bErr := strconv.Atoi(b)
	if aErr == nil && bErr == nil && ai != bi {
		return ai < bi
	}
	return a < b
}

func loadProbeNetworkMeshConfigLocked() probeNetworkMeshConfig {
	if ProbeStore == nil {
		return normalizeProbeNetworkMeshConfig(probeNetworkMeshConfig{})
	}
	return normalizeProbeNetworkMeshConfig(ProbeStore.data.NetworkMesh)
}

func isProbeMeshEligibleNode(node probeNodeRecord) bool {
	if !supportsProbeDashboard(node) {
		return false
	}
	nodeID := normalizeProbeNodeID(strconv.Itoa(node.NodeNo))
	if rt, ok := getProbeRuntime(nodeID); ok {
		if strings.EqualFold(strings.TrimSpace(rt.Platform), "android") ||
			strings.EqualFold(strings.TrimSpace(rt.OS), "android") {
			return false
		}
	}
	return true
}

func resolveProbePublicIPs(rt probeRuntimeStatus) (string, string) {
	groups := collectCloudflareIPs(rt.IPv4, rt.IPv6)
	var publicV4, publicV6 string
	if len(groups.PublicIPv4) > 0 {
		publicV4 = groups.PublicIPv4[0]
	}
	if len(groups.PublicIPv6) > 0 {
		publicV6 = groups.PublicIPv6[0]
	}
	if wan := strings.TrimSpace(rt.WANIP); wan != "" {
		if ip := net.ParseIP(wan); ip != nil {
			if ip4 := ip.To4(); ip4 != nil {
				if publicV4 == "" && isPublicIPv4(ip4) {
					publicV4 = ip4.String()
				}
			} else if publicV6 == "" && isPublicIPv6(ip) {
				publicV6 = ip.String()
			}
		}
	}
	return publicV4, publicV6
}

func resolveProbePublicIPsFromSlices(ipv4 []string, ipv6 []string) (string, string) {
	groups := collectCloudflareIPs(ipv4, ipv6)
	var publicV4, publicV6 string
	if len(groups.PublicIPv4) > 0 {
		publicV4 = groups.PublicIPv4[0]
	}
	if len(groups.PublicIPv6) > 0 {
		publicV6 = groups.PublicIPv6[0]
	}
	return publicV4, publicV6
}

func resolveProbePublicIPsByNodeID(nodeID string) (string, string) {
	rt, ok := getProbeRuntime(normalizeProbeNodeID(nodeID))
	if !ok {
		return "", ""
	}
	return resolveProbePublicIPs(rt)
}

func compileProbeMeshTasksForNodeLocked(sourceNodeID string) []probeNetworkMonitorTaskRecord {
	cleanSource := normalizeProbeNodeID(sourceNodeID)
	if cleanSource == "" || ProbeStore == nil {
		return nil
	}
	cfg := loadProbeNetworkMeshConfigLocked()
	if len(cfg.Links) == 0 {
		return nil
	}

	eligibleNodes := make(map[string]probeNodeRecord)
	for _, node := range loadProbeNodesLocked() {
		if !isProbeMeshEligibleNode(node) {
			continue
		}
		id := normalizeProbeNodeID(strconv.Itoa(node.NodeNo))
		if id != "" {
			eligibleNodes[id] = node
		}
	}
	if _, ok := eligibleNodes[cleanSource]; !ok {
		return nil
	}

	out := make([]probeNetworkMonitorTaskRecord, 0)
	for _, link := range cfg.Links {
		if link.SourceNodeID != cleanSource {
			continue
		}
		targetNode, ok := eligibleNodes[link.TargetNodeID]
		if !ok {
			continue
		}
		targetName := strings.TrimSpace(targetNode.NodeName)
		if targetName == "" {
			targetName = "节点 #" + strconv.Itoa(targetNode.NodeNo)
		}
		publicV4, publicV6 := resolveProbePublicIPsByNodeID(link.TargetNodeID)
		if link.IPv4 && publicV4 != "" {
			out = append(out, probeNetworkMonitorTaskRecord{
				ID:        probeMeshTaskID(link.TargetNodeID, "ipv4"),
				Name:      fmt.Sprintf("互联 %s (IPv4)", targetName),
				NodeIDs:   []string{cleanSource},
				Targets:   []string{publicV4},
				Count:     cfg.Count,
				TimeoutMS: cfg.TimeoutMS,
				CycleSec:  cfg.CycleSec,
				Enabled:   true,
				UpdatedAt: cfg.UpdatedAt,
			})
		}
		if link.IPv6 && publicV6 != "" {
			out = append(out, probeNetworkMonitorTaskRecord{
				ID:        probeMeshTaskID(link.TargetNodeID, "ipv6"),
				Name:      fmt.Sprintf("互联 %s (IPv6)", targetName),
				NodeIDs:   []string{cleanSource},
				Targets:   []string{publicV6},
				Count:     cfg.Count,
				TimeoutMS: cfg.TimeoutMS,
				CycleSec:  cfg.CycleSec,
				Enabled:   true,
				UpdatedAt: cfg.UpdatedAt,
			})
		}
	}
	return out
}

func meshAllSourceNodeIDsLocked() []string {
	cfg := loadProbeNetworkMeshConfigLocked()
	seen := make(map[string]bool)
	out := make([]string, 0)
	for _, link := range cfg.Links {
		if link.SourceNodeID == "" || seen[link.SourceNodeID] {
			continue
		}
		seen[link.SourceNodeID] = true
		out = append(out, link.SourceNodeID)
	}
	return out
}

func notifyProbeMeshRuntimeChanged(targetNodeID string, previousIPv4 []string, previousIPv6 []string, currentIPv4 []string, currentIPv6 []string) {
	if ProbeStore == nil {
		return
	}
	cleanTarget := normalizeProbeNodeID(targetNodeID)
	if cleanTarget == "" {
		return
	}
	prevV4, prevV6 := resolveProbePublicIPsFromSlices(previousIPv4, previousIPv6)
	currV4, currV6 := resolveProbePublicIPsFromSlices(currentIPv4, currentIPv6)
	v4Changed := prevV4 != currV4
	v6Changed := prevV6 != currV6
	if !v4Changed && !v6Changed {
		return
	}

	ProbeStore.mu.RLock()
	cfg := loadProbeNetworkMeshConfigLocked()
	affectedSources := make([]string, 0)
	for _, link := range cfg.Links {
		if link.TargetNodeID != cleanTarget {
			continue
		}
		if (v4Changed && link.IPv4) || (v6Changed && link.IPv6) {
			affectedSources = append(affectedSources, link.SourceNodeID)
		}
	}
	ProbeStore.mu.RUnlock()

	if len(affectedSources) > 0 {
		dispatchProbeNetworkMonitorTaskUpdates(affectedSources)
	}
}

func updateProbeNetworkMeshConfigLocked(req mngProbeMeshUpdateRequest) (probeNetworkMeshConfig, []string, error) {
	if ProbeStore == nil {
		return probeNetworkMeshConfig{}, nil, fmt.Errorf("probe store is not initialized")
	}
	prevCfg := loadProbeNetworkMeshConfigLocked()
	eligible := make(map[string]bool)
	allEligibleIDs := make([]string, 0)
	for _, node := range loadProbeNodesLocked() {
		if !isProbeMeshEligibleNode(node) {
			continue
		}
		id := normalizeProbeNodeID(strconv.Itoa(node.NodeNo))
		if id != "" {
			eligible[id] = true
			allEligibleIDs = append(allEligibleIDs, id)
		}
	}

	excludedSet := make(map[string]bool, len(req.ExcludedNodeIDs))
	filteredExcluded := make([]string, 0, len(req.ExcludedNodeIDs))
	for _, rawID := range req.ExcludedNodeIDs {
		id := normalizeProbeNodeID(rawID)
		if id == "" || !eligible[id] || excludedSet[id] {
			continue
		}
		excludedSet[id] = true
		filteredExcluded = append(filteredExcluded, id)
	}

	filteredLinks := make([]probeNetworkMeshLink, 0, len(req.Links))
	for _, link := range req.Links {
		src := normalizeProbeNodeID(link.SourceNodeID)
		dst := normalizeProbeNodeID(link.TargetNodeID)
		if src == "" || dst == "" || src == dst {
			continue
		}
		if !eligible[src] || !eligible[dst] || excludedSet[src] || excludedSet[dst] {
			continue
		}
		if !link.IPv4 && !link.IPv6 {
			continue
		}
		filteredLinks = append(filteredLinks, probeNetworkMeshLink{
			SourceNodeID: src,
			TargetNodeID: dst,
			IPv4:         link.IPv4,
			IPv6:         link.IPv6,
		})
	}

	next := normalizeProbeNetworkMeshConfig(probeNetworkMeshConfig{
		CycleSec:        req.CycleSec,
		Count:           probeNetworkMeshPacketCount,
		TimeoutMS:       probeNetworkMeshTimeoutMS,
		ExcludedNodeIDs: filteredExcluded,
		Links:           filteredLinks,
		UpdatedAt:       time.Now().UTC().Format(time.RFC3339),
	})
	ProbeStore.data.NetworkMesh = next

	affected := make([]string, 0)
	if prevCfg.CycleSec != next.CycleSec || prevCfg.Count != next.Count || prevCfg.TimeoutMS != next.TimeoutMS {
		affected = append(affected, allEligibleIDs...)
	} else {
		prevBySource := make(map[string]map[string]probeNetworkMeshLink)
		for _, link := range prevCfg.Links {
			if prevBySource[link.SourceNodeID] == nil {
				prevBySource[link.SourceNodeID] = make(map[string]probeNetworkMeshLink)
			}
			prevBySource[link.SourceNodeID][link.TargetNodeID] = link
		}
		nextBySource := make(map[string]map[string]probeNetworkMeshLink)
		for _, link := range next.Links {
			if nextBySource[link.SourceNodeID] == nil {
				nextBySource[link.SourceNodeID] = make(map[string]probeNetworkMeshLink)
			}
			nextBySource[link.SourceNodeID][link.TargetNodeID] = link
		}
		seenSrc := make(map[string]bool)
		for src := range prevBySource {
			seenSrc[src] = true
		}
		for src := range nextBySource {
			seenSrc[src] = true
		}
		for src := range seenSrc {
			if !meshSourceLinksEqual(prevBySource[src], nextBySource[src]) {
				affected = append(affected, src)
			}
		}
	}
	return next, affected, nil
}

func meshSourceLinksEqual(a, b map[string]probeNetworkMeshLink) bool {
	if len(a) != len(b) {
		return false
	}
	for dst, la := range a {
		lb, ok := b[dst]
		if !ok || la.IPv4 != lb.IPv4 || la.IPv6 != lb.IPv6 {
			return false
		}
	}
	return true
}

type mngProbeMeshUpdateRequest struct {
	CycleSec        int                    `json:"cycle_sec"`
	ExcludedNodeIDs []string               `json:"excluded_node_ids,omitempty"`
	Links           []probeNetworkMeshLink `json:"links"`
}

type mngProbeMeshNodeItem struct {
	NodeID      string   `json:"node_id"`
	NodeNo      int      `json:"node_no"`
	NodeName    string   `json:"node_name"`
	Online      bool     `json:"online"`
	Locations   []string `json:"locations,omitempty"`
	PublicIPv4  string   `json:"public_ipv4,omitempty"`
	PublicIPv6  string   `json:"public_ipv6,omitempty"`
	IPv4Carrier string   `json:"ipv4_carrier,omitempty"`
	IPv6Carrier string   `json:"ipv6_carrier,omitempty"`
}

type mngProbeMeshLatestItem struct {
	SourceNodeID string  `json:"source_node_id"`
	TargetNodeID string  `json:"target_node_id"`
	IPFamily     string  `json:"ip_family"`
	Available    bool    `json:"available"`
	Stale        bool    `json:"stale"`
	Timestamp    string  `json:"timestamp,omitempty"`
	LatencyAvgMS float64 `json:"latency_avg_ms"`
	LossPercent  float64 `json:"loss_percent"`
	Sent         int     `json:"sent,omitempty"`
	Received     int     `json:"received,omitempty"`
	Target       string  `json:"target,omitempty"`
	Error        string  `json:"error,omitempty"`
}

type mngProbeMeshOverview struct {
	Config probeNetworkMeshConfig   `json:"config"`
	Nodes  []mngProbeMeshNodeItem   `json:"nodes"`
	Latest []mngProbeMeshLatestItem `json:"latest"`
}

func buildMngProbeMeshOverview() mngProbeMeshOverview {
	if ProbeStore == nil {
		return mngProbeMeshOverview{
			Config: normalizeProbeNetworkMeshConfig(probeNetworkMeshConfig{}),
			Nodes:  []mngProbeMeshNodeItem{},
			Latest: []mngProbeMeshLatestItem{},
		}
	}

	ProbeStore.mu.RLock()
	cfg := loadProbeNetworkMeshConfigLocked()
	rawNodes := loadProbeNodesLocked()
	ProbeStore.mu.RUnlock()

	now := time.Now().UTC()
	nodes := make([]mngProbeMeshNodeItem, 0, len(rawNodes))
	onlineByID := make(map[string]bool, len(rawNodes))
	for _, node := range rawNodes {
		if !isProbeMeshEligibleNode(node) {
			continue
		}
		nodeID := normalizeProbeNodeID(strconv.Itoa(node.NodeNo))
		if nodeID == "" {
			continue
		}
		rt, _ := getProbeRuntime(nodeID)
		pubV4, pubV6 := resolveProbePublicIPs(rt)
		v4Carrier, v6Carrier := dashboardProbeRuntimeCarriers(rt)
		onlineByID[nodeID] = rt.Online
		nodes = append(nodes, mngProbeMeshNodeItem{
			NodeID:      nodeID,
			NodeNo:      node.NodeNo,
			NodeName:    strings.TrimSpace(node.NodeName),
			Online:      rt.Online,
			Locations:   dashboardProbeRuntimeLocations(rt),
			PublicIPv4:  pubV4,
			PublicIPv6:  pubV6,
			IPv4Carrier: v4Carrier,
			IPv6Carrier: v6Carrier,
		})
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].NodeNo != nodes[j].NodeNo {
			return nodes[i].NodeNo < nodes[j].NodeNo
		}
		return nodes[i].NodeName < nodes[j].NodeName
	})

	staleWindow := time.Duration(2*cfg.CycleSec)*time.Second + time.Duration(cfg.Count*cfg.TimeoutMS)*time.Millisecond
	latestBySource := make(map[string]map[string]probeNetworkMonitorResultRecord)
	loadLatestForSource := func(srcID string) map[string]probeNetworkMonitorResultRecord {
		if existing, ok := latestBySource[srcID]; ok {
			return existing
		}
		byTask := make(map[string]probeNetworkMonitorResultRecord)
		for _, rec := range loadProbeNetworkMonitorLatestResultsForNode(srcID) {
			if !isProbeMeshTaskID(rec.TaskID) {
				continue
			}
			cur, exists := byTask[rec.TaskID]
			if !exists || probeNetworkMonitorResultTimestamp(rec).After(probeNetworkMonitorResultTimestamp(cur)) {
				byTask[rec.TaskID] = rec
			}
		}
		latestBySource[srcID] = byTask
		return byTask
	}

	latestItems := make([]mngProbeMeshLatestItem, 0, len(cfg.Links)*2)
	appendLatest := func(srcID, dstID, family string) {
		taskID := probeMeshTaskID(dstID, family)
		item := mngProbeMeshLatestItem{
			SourceNodeID: srcID,
			TargetNodeID: dstID,
			IPFamily:     family,
			LatencyAvgMS: -1,
			LossPercent:  -1,
		}
		rec, ok := loadLatestForSource(srcID)[taskID]
		if !ok {
			latestItems = append(latestItems, item)
			return
		}
		ts := parseDashboardNetworkTimestamp(firstNonEmptyNetworkMonitor(rec.FinishedAt, rec.Timestamp, rec.StartedAt))
		if !ts.IsZero() && !ts.After(now.Add(time.Minute)) {
			lat, loss := summarizeDashboardNetworkResult(rec.Results)
			item.LatencyAvgMS = lat
			item.LossPercent = loss
			item.Available = lat >= 0 || loss >= 0
			item.Timestamp = ts.Format(time.RFC3339)
			item.Stale = !onlineByID[srcID] || now.Sub(ts) > staleWindow
			if len(rec.Results) > 0 {
				item.Sent = rec.Results[0].Sent
				item.Received = rec.Results[0].Received
				item.Target = rec.Results[0].Target
				item.Error = strings.TrimSpace(rec.Results[0].Error)
			}
			if item.Error == "" {
				item.Error = strings.TrimSpace(rec.Error)
			}
		}
		latestItems = append(latestItems, item)
	}
	for _, link := range cfg.Links {
		if link.IPv4 {
			appendLatest(link.SourceNodeID, link.TargetNodeID, "ipv4")
		}
		if link.IPv6 {
			appendLatest(link.SourceNodeID, link.TargetNodeID, "ipv6")
		}
	}

	return mngProbeMeshOverview{
		Config: cfg,
		Nodes:  nodes,
		Latest: latestItems,
	}
}

// Public dashboard mesh DTOs. Security note: /dashboard/* is public.
// Never expose node_id, IP addresses, version, or raw diagnostic errors here.
type dashboardPublicMeshNode struct {
	NodeNo      int      `json:"node_no"`
	NodeName    string   `json:"node_name"`
	Locations   []string `json:"locations,omitempty"`
	IPv4Carrier string   `json:"ipv4_carrier,omitempty"`
	IPv6Carrier string   `json:"ipv6_carrier,omitempty"`
	Online      bool     `json:"online"`
}

type dashboardPublicMeshSeries struct {
	Enabled      bool                          `json:"enabled"`
	Available    bool                          `json:"available"`
	Stale        bool                          `json:"stale"`
	Timestamp    string                        `json:"timestamp,omitempty"`
	LatencyAvgMS float64                       `json:"latency_avg_ms"`
	LossPercent  float64                       `json:"loss_percent"`
	Points       []dashboardPublicNetworkPoint `json:"points"`
}

type dashboardPublicMeshCell struct {
	SourceNodeNo int                        `json:"source_node_no"`
	TargetNodeNo int                        `json:"target_node_no"`
	IPv4         *dashboardPublicMeshSeries `json:"ipv4,omitempty"`
	IPv6         *dashboardPublicMeshSeries `json:"ipv6,omitempty"`
}

type dashboardPublicMeshPayload struct {
	Period      string                    `json:"period"`
	CycleSec    int                       `json:"cycle_sec"`
	Count       int                       `json:"count"`
	Nodes       []dashboardPublicMeshNode `json:"nodes"`
	SourceNodes []dashboardPublicMeshNode `json:"source_nodes"`
	TargetNodes []dashboardPublicMeshNode `json:"target_nodes"`
	Cells       []dashboardPublicMeshCell `json:"cells"`
}

func normalizeDashboardMeshPeriod(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "30d", "day30", "month", "hour", "hours":
		return "30d"
	case "180d", "day180", "halfyear", "day", "days":
		return "180d"
	default:
		return "24h"
	}
}

func publicDashboardMeshMetrics(period string) dashboardPublicMeshPayload {
	period = normalizeDashboardMeshPeriod(period)
	now := time.Now().UTC()
	var (
		bucketScale string
		windowStart time.Time
	)
	switch period {
	case "30d":
		bucketScale = "day"
		windowStart = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -29)
	case "180d":
		bucketScale = "day"
		windowStart = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -179)
	default:
		bucketScale = "hour24"
		windowStart = now.Truncate(time.Hour).Add(-23 * time.Hour)
	}

	if ProbeStore == nil {
		return dashboardPublicMeshPayload{
			Period:      period,
			CycleSec:    defaultProbeNetworkMeshCycleSec,
			Count:       probeNetworkMeshPacketCount,
			Nodes:       []dashboardPublicMeshNode{},
			SourceNodes: []dashboardPublicMeshNode{},
			TargetNodes: []dashboardPublicMeshNode{},
			Cells:       []dashboardPublicMeshCell{},
		}
	}

	ProbeStore.mu.RLock()
	cfg := loadProbeNetworkMeshConfigLocked()
	rawNodes := loadProbeNodesLocked()
	ProbeStore.mu.RUnlock()

	type eligibleMeta struct {
		nodeID      string
		nodeNo      int
		nodeName    string
		locations   []string
		ipv4Carrier string
		ipv6Carrier string
		online      bool
	}
	metaByID := make(map[string]eligibleMeta, len(rawNodes))
	for _, node := range rawNodes {
		if !isDashboardVisibleProbeNode(node) || !isProbeMeshEligibleNode(node) {
			continue
		}
		nodeID := normalizeProbeNodeID(strconv.Itoa(node.NodeNo))
		if nodeID == "" {
			continue
		}
		rt, _ := getProbeRuntime(nodeID)
		v4Carrier, v6Carrier := dashboardProbeRuntimeCarriers(rt)
		metaByID[nodeID] = eligibleMeta{
			nodeID:      nodeID,
			nodeNo:      node.NodeNo,
			nodeName:    strings.TrimSpace(node.NodeName),
			locations:   dashboardProbeRuntimeLocations(rt),
			ipv4Carrier: v4Carrier,
			ipv6Carrier: v6Carrier,
			online:      rt.Online,
		}
	}

	participatingIDs := make(map[string]bool)
	sourceIDs := make(map[string]bool)
	targetIDs := make(map[string]bool)
	activeLinks := make([]probeNetworkMeshLink, 0, len(cfg.Links))
	allowedTasksBySource := make(map[string]map[string]bool)
	for _, link := range cfg.Links {
		if _, ok := metaByID[link.SourceNodeID]; !ok {
			continue
		}
		if _, ok := metaByID[link.TargetNodeID]; !ok {
			continue
		}
		if !link.IPv4 && !link.IPv6 {
			continue
		}
		activeLinks = append(activeLinks, link)
		participatingIDs[link.SourceNodeID] = true
		participatingIDs[link.TargetNodeID] = true
		sourceIDs[link.SourceNodeID] = true
		targetIDs[link.TargetNodeID] = true
		if allowedTasksBySource[link.SourceNodeID] == nil {
			allowedTasksBySource[link.SourceNodeID] = make(map[string]bool)
		}
		if link.IPv4 {
			allowedTasksBySource[link.SourceNodeID][probeMeshTaskID(link.TargetNodeID, "ipv4")] = true
		}
		if link.IPv6 {
			allowedTasksBySource[link.SourceNodeID][probeMeshTaskID(link.TargetNodeID, "ipv6")] = true
		}
	}

	buildPublicNodeList := func(idSet map[string]bool) []dashboardPublicMeshNode {
		list := make([]dashboardPublicMeshNode, 0, len(idSet))
		for id := range idSet {
			meta := metaByID[id]
			list = append(list, dashboardPublicMeshNode{
				NodeNo:      meta.nodeNo,
				NodeName:    meta.nodeName,
				Locations:   meta.locations,
				IPv4Carrier: meta.ipv4Carrier,
				IPv6Carrier: meta.ipv6Carrier,
				Online:      meta.online,
			})
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].NodeNo != list[j].NodeNo {
				return list[i].NodeNo < list[j].NodeNo
			}
			return list[i].NodeName < list[j].NodeName
		})
		return list
	}
	nodes := buildPublicNodeList(participatingIDs)
	sourceNodes := buildPublicNodeList(sourceIDs)
	targetNodes := buildPublicNodeList(targetIDs)

	type sourceHistoryBundle struct {
		pointsByTask map[string][]dashboardPublicNetworkPoint
		latestByTask map[string]probeNetworkMonitorResultRecord
	}
	sourceBundles := make(map[string]sourceHistoryBundle, len(allowedTasksBySource))
	for srcID, allowedTasks := range allowedTasksBySource {
		rawResults, history := loadProbeNetworkMonitorChartHistoryForNode(srcID)
		weightedByTask := make(map[string][]dashboardNetworkWeightedPoint, len(allowedTasks))
		latestByTask := make(map[string]probeNetworkMonitorResultRecord, len(allowedTasks))

		recordLatest := func(rec probeNetworkMonitorResultRecord) {
			if !allowedTasks[rec.TaskID] {
				return
			}
			cur, exists := latestByTask[rec.TaskID]
			if !exists || probeNetworkMonitorResultTimestamp(rec).After(probeNetworkMonitorResultTimestamp(cur)) {
				latestByTask[rec.TaskID] = rec
			}
		}
		for _, rec := range history.Latest {
			recordLatest(rec)
		}

		watermark, hasWatermark := time.Time{}, false
		if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(history.CompactedThrough)); err == nil {
			watermark, hasWatermark = parsed.UTC(), true
		}
		for _, result := range rawResults {
			recordLatest(result)
			if !allowedTasks[result.TaskID] {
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
			wp := dashboardNetworkWeightedPoint{Timestamp: ts.UTC().Format(time.RFC3339), ResultCount: 1}
			if lat >= 0 {
				wp.LatencySum, wp.LatencyCount = lat, 1
			}
			if loss >= 0 {
				wp.LossSum, wp.LossCount = loss, 1
			}
			if result.OK {
				wp.OKCount = 1
			}
			weightedByTask[result.TaskID] = append(weightedByTask[result.TaskID], wp)
		}

		appendBuckets := func(buckets []probeNetworkMonitorHistoryBucket) {
			for _, bucket := range buckets {
				if !allowedTasks[bucket.TaskID] {
					continue
				}
				ts := parseDashboardNetworkTimestamp(bucket.Timestamp)
				if ts.IsZero() || ts.Before(windowStart) {
					continue
				}
				weightedByTask[bucket.TaskID] = append(weightedByTask[bucket.TaskID], dashboardNetworkWeightedPoint{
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
		appendBuckets(history.Hourly)
		if bucketScale == "day" {
			appendBuckets(history.Daily)
		}

		pointsByTask := make(map[string][]dashboardPublicNetworkPoint, len(weightedByTask))
		for taskID, pts := range weightedByTask {
			pointsByTask[taskID] = bucketDashboardWeightedNetworkPoints(pts, bucketScale)
		}
		sourceBundles[srcID] = sourceHistoryBundle{
			pointsByTask: pointsByTask,
			latestByTask: latestByTask,
		}
	}

	staleWindow := time.Duration(2*cfg.CycleSec)*time.Second + time.Duration(cfg.Count*cfg.TimeoutMS)*time.Millisecond
	buildSeries := func(srcMeta eligibleMeta, dstID string, family string) *dashboardPublicMeshSeries {
		taskID := probeMeshTaskID(dstID, family)
		bundle := sourceBundles[srcMeta.nodeID]
		series := &dashboardPublicMeshSeries{
			Enabled:      true,
			LatencyAvgMS: -1,
			LossPercent:  -1,
			Points:       bundle.pointsByTask[taskID],
		}
		if series.Points == nil {
			series.Points = []dashboardPublicNetworkPoint{}
		}
		if rec, ok := bundle.latestByTask[taskID]; ok {
			ts := parseDashboardNetworkTimestamp(firstNonEmptyNetworkMonitor(rec.FinishedAt, rec.Timestamp, rec.StartedAt))
			if !ts.IsZero() && !ts.After(now.Add(time.Minute)) {
				lat, loss := summarizeDashboardNetworkResult(rec.Results)
				series.LatencyAvgMS = lat
				series.LossPercent = loss
				series.Available = lat >= 0 || loss >= 0
				series.Timestamp = ts.Format(time.RFC3339)
				series.Stale = !srcMeta.online || now.Sub(ts) > staleWindow
			}
		}
		return series
	}

	cells := make([]dashboardPublicMeshCell, 0, len(activeLinks))
	for _, link := range activeLinks {
		srcMeta := metaByID[link.SourceNodeID]
		dstMeta := metaByID[link.TargetNodeID]
		cell := dashboardPublicMeshCell{
			SourceNodeNo: srcMeta.nodeNo,
			TargetNodeNo: dstMeta.nodeNo,
		}
		if link.IPv4 {
			cell.IPv4 = buildSeries(srcMeta, link.TargetNodeID, "ipv4")
		}
		if link.IPv6 {
			cell.IPv6 = buildSeries(srcMeta, link.TargetNodeID, "ipv6")
		}
		cells = append(cells, cell)
	}
	sort.Slice(cells, func(i, j int) bool {
		if cells[i].SourceNodeNo != cells[j].SourceNodeNo {
			return cells[i].SourceNodeNo < cells[j].SourceNodeNo
		}
		return cells[i].TargetNodeNo < cells[j].TargetNodeNo
	})

	return dashboardPublicMeshPayload{
		Period:      period,
		CycleSec:    cfg.CycleSec,
		Count:       cfg.Count,
		Nodes:       nodes,
		SourceNodes: sourceNodes,
		TargetNodes: targetNodes,
		Cells:       cells,
	}
}
