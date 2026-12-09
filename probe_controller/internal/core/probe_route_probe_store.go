package core

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxProbeRouteProbeTasks         = 200
	maxProbeRouteProbeResultsPerNode = 300
	defaultProbeRouteProbeMaxHops   = 30
	defaultProbeRouteProbeTimeoutMS = 1500
	defaultProbeRouteProbeCycleSec  = 1800
)

var probeRouteProbeResultStore = struct {
	mu  sync.Mutex
	dir string
}{
	dir: filepath.Join(".", "temp", "route_probe_results"),
}

// Hookable in tests for deterministic offline ASN enrichment.
var probeRouteIPMetaLookup = lookupProbeIPMetaWithASN

type probeRouteProbeTaskRecord struct {
	ID        string   `json:"id"`
	Name      string   `json:"name,omitempty"`
	Target    string   `json:"target"`
	NodeIDs   []string `json:"node_ids"`
	MaxHops   int      `json:"max_hops"`
	TimeoutMS int      `json:"timeout_ms"`
	CycleSec  int      `json:"cycle_sec"`
	Enabled   bool     `json:"enabled"`
	CreatedAt string   `json:"created_at"`
	UpdatedAt string   `json:"updated_at"`
}

type probeRouteProbeHop struct {
	Hop         int       `json:"hop"`
	IP          string    `json:"ip,omitempty"`
	Timeout     bool      `json:"timeout"`
	LatencyMS   float64   `json:"latency_ms"`
	LatenciesMS []float64 `json:"latencies_ms,omitempty"`
	LossPercent float64   `json:"loss_percent"`
	ASN         int       `json:"asn,omitempty"`
	ASNOrg      string    `json:"asn_org,omitempty"`
	Carrier     string    `json:"carrier,omitempty"`
	Location    string    `json:"location,omitempty"`
}

type probeRouteProbeASNPathItem struct {
	ASN     int    `json:"asn"`
	Label   string `json:"label"`
	Carrier string `json:"carrier,omitempty"`
	ASNOrg  string `json:"asn_org,omitempty"`
}

type probeRouteProbeResultRecord struct {
	ID             string                       `json:"id"`
	TaskID         string                       `json:"task_id"`
	TaskName       string                       `json:"task_name,omitempty"`
	NodeID         string                       `json:"node_id"`
	NodeNo         int                          `json:"node_no"`
	NodeName       string                       `json:"node_name,omitempty"`
	Target         string                       `json:"target"`
	ResolvedIP     string                       `json:"resolved_ip,omitempty"`
	IPFamily       string                       `json:"ip_family,omitempty"`
	Method         string                       `json:"method,omitempty"`
	Reached        bool                         `json:"reached"`
	HopCount       int                          `json:"hop_count"`
	TotalLatencyMS float64                      `json:"total_latency_ms"`
	Hops           []probeRouteProbeHop         `json:"hops,omitempty"`
	ASNPath        []probeRouteProbeASNPathItem `json:"asn_path,omitempty"`
	OK             bool                         `json:"ok"`
	Error          string                       `json:"error,omitempty"`
	MaxHops        int                          `json:"max_hops,omitempty"`
	TimeoutMS      int                          `json:"timeout_ms,omitempty"`
	CycleSec       int                          `json:"cycle_sec,omitempty"`
	StartedAt      string                       `json:"started_at,omitempty"`
	FinishedAt     string                       `json:"finished_at,omitempty"`
	Timestamp      string                       `json:"timestamp"`
}

type mngProbeRouteProbeTaskUpsertRequest struct {
	ID        string   `json:"id,omitempty"`
	Name      string   `json:"name"`
	Target    string   `json:"target"`
	NodeIDs   []string `json:"node_ids,omitempty"`
	MaxHops   int      `json:"max_hops"`
	TimeoutMS int      `json:"timeout_ms"`
	CycleSec  int      `json:"cycle_sec"`
	Enabled   bool     `json:"enabled"`
}

type mngProbeRouteProbeTaskToggleNodesRequest struct {
	TaskID  string   `json:"task_id"`
	NodeID  string   `json:"node_id,omitempty"`
	NodeIDs []string `json:"node_ids,omitempty"`
	Enabled bool     `json:"enabled"`
}

type mngProbeRouteProbeTaskDeleteRequest struct {
	ID string `json:"id"`
}

type mngProbeRouteProbeRunRequest struct {
	TaskID string `json:"task_id"`
	NodeID string `json:"node_id"`
}

func SetProbeRouteProbeResultStorePathForTest(dir string) func() {
	probeRouteProbeResultStore.mu.Lock()
	prev := probeRouteProbeResultStore.dir
	probeRouteProbeResultStore.dir = dir
	probeRouteProbeResultStore.mu.Unlock()
	return func() {
		probeRouteProbeResultStore.mu.Lock()
		probeRouteProbeResultStore.dir = prev
		probeRouteProbeResultStore.mu.Unlock()
	}
}

func newProbeRouteProbeTaskID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "rp_" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("rp_%d", time.Now().UTC().UnixNano())
}

func newProbeRouteProbeResultID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "rpr_" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("rpr_%d", time.Now().UTC().UnixNano())
}

func normalizeProbeRouteProbeTaskName(raw string) string {
	name := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	runes := []rune(name)
	if len(runes) > 48 {
		return strings.TrimSpace(string(runes[:48]))
	}
	return name
}

func normalizeProbeRouteProbeTarget(raw string) (string, error) {
	target := strings.TrimSpace(raw)
	if target == "" {
		return "", fmt.Errorf("route probe target is required")
	}
	if strings.HasPrefix(target, "[") && strings.HasSuffix(target, "]") {
		target = strings.TrimSuffix(strings.TrimPrefix(target, "["), "]")
	}
	if ip := net.ParseIP(target); ip != nil {
		return ip.String(), nil
	}
	if isValidProbeNetworkMonitorHost(target) {
		return strings.ToLower(target), nil
	}
	return "", fmt.Errorf("invalid route probe target (IP or domain required): %s", raw)
}

func normalizeProbeRouteProbeMaxHops(raw int) int {
	if raw <= 0 {
		return defaultProbeRouteProbeMaxHops
	}
	if raw < 5 {
		return 5
	}
	if raw > 64 {
		return 64
	}
	return raw
}

func normalizeProbeRouteProbeTimeoutMS(raw int) int {
	if raw <= 0 {
		return defaultProbeRouteProbeTimeoutMS
	}
	if raw < 300 {
		return 300
	}
	if raw > 5000 {
		return 5000
	}
	return raw
}

func normalizeProbeRouteProbeCycleSec(raw int) int {
	if raw <= 0 {
		return defaultProbeRouteProbeCycleSec
	}
	if raw < 60 {
		return 60
	}
	if raw > 86400 {
		return 86400
	}
	return raw
}

func normalizeProbeRouteProbeTasks(raw []probeRouteProbeTaskRecord) []probeRouteProbeTaskRecord {
	if len(raw) == 0 {
		return []probeRouteProbeTaskRecord{}
	}
	seen := make(map[string]bool, len(raw))
	out := make([]probeRouteProbeTaskRecord, 0, len(raw))
	for _, item := range raw {
		id := strings.TrimSpace(item.ID)
		if id == "" || seen[id] {
			continue
		}
		target, err := normalizeProbeRouteProbeTarget(item.Target)
		if err != nil {
			continue
		}
		name := normalizeProbeRouteProbeTaskName(item.Name)
		if name == "" {
			name = target
		}
		item.ID = id
		item.Name = name
		item.Target = target
		item.NodeIDs = normalizeMngProbeNetworkMonitorNodeIDs(item.NodeIDs)
		item.MaxHops = normalizeProbeRouteProbeMaxHops(item.MaxHops)
		item.TimeoutMS = normalizeProbeRouteProbeTimeoutMS(item.TimeoutMS)
		item.CycleSec = normalizeProbeRouteProbeCycleSec(item.CycleSec)
		item.CreatedAt = strings.TrimSpace(item.CreatedAt)
		item.UpdatedAt = strings.TrimSpace(item.UpdatedAt)
		seen[id] = true
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func loadProbeRouteProbeTasksLocked() []probeRouteProbeTaskRecord {
	return normalizeProbeRouteProbeTasks(ProbeStore.data.RouteProbeTasks)
}

func probeRouteProbeTasksForNodeLocked(nodeID string) []probeRouteProbeTaskRecord {
	cleanID := normalizeProbeNodeID(nodeID)
	if cleanID == "" {
		return []probeRouteProbeTaskRecord{}
	}
	tasks := loadProbeRouteProbeTasksLocked()
	out := make([]probeRouteProbeTaskRecord, 0)
	for _, task := range tasks {
		if !task.Enabled {
			continue
		}
		for _, assigned := range task.NodeIDs {
			if normalizeProbeNodeID(assigned) == cleanID {
				out = append(out, task)
				break
			}
		}
	}
	return out
}

func routeProbeAllTaskNodeIDsLocked() []string {
	seen := make(map[string]bool)
	out := make([]string, 0)
	for _, node := range ProbeStore.data.ProbeNodes {
		id := normalizeProbeNodeID(strconv.Itoa(node.NodeNo))
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, task := range ProbeStore.data.RouteProbeTasks {
		for _, id := range task.NodeIDs {
			clean := normalizeProbeNodeID(id)
			if clean != "" && !seen[clean] {
				seen[clean] = true
				out = append(out, clean)
			}
		}
	}
	return out
}

func upsertProbeRouteProbeTaskLocked(req mngProbeRouteProbeTaskUpsertRequest) (probeRouteProbeTaskRecord, error) {
	target, err := normalizeProbeRouteProbeTarget(req.Target)
	if err != nil {
		return probeRouteProbeTaskRecord{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	taskID := strings.TrimSpace(req.ID)
	if taskID == "" {
		taskID = newProbeRouteProbeTaskID()
	}
	taskName := normalizeProbeRouteProbeTaskName(req.Name)
	if taskName == "" {
		taskName = target
	}

	items := normalizeProbeRouteProbeTasks(ProbeStore.data.RouteProbeTasks)
	existingIdx := -1
	for i := range items {
		if strings.TrimSpace(items[i].ID) == taskID {
			existingIdx = i
			break
		}
	}

	var nodeIDs []string
	if req.NodeIDs == nil && existingIdx >= 0 {
		nodeIDs = normalizeMngProbeNetworkMonitorNodeIDs(items[existingIdx].NodeIDs)
	} else {
		nodeIDs = normalizeMngProbeNetworkMonitorNodeIDs(req.NodeIDs)
	}
	if len(nodeIDs) > 200 {
		return probeRouteProbeTaskRecord{}, fmt.Errorf("probe node count must be <= 200")
	}

	task := probeRouteProbeTaskRecord{
		ID:        taskID,
		Name:      taskName,
		Target:    target,
		NodeIDs:   nodeIDs,
		MaxHops:   normalizeProbeRouteProbeMaxHops(req.MaxHops),
		TimeoutMS: normalizeProbeRouteProbeTimeoutMS(req.TimeoutMS),
		CycleSec:  normalizeProbeRouteProbeCycleSec(req.CycleSec),
		Enabled:   req.Enabled,
		CreatedAt: now,
		UpdatedAt: now,
	}

	if existingIdx >= 0 {
		task.CreatedAt = firstNonEmptyNetworkMonitor(strings.TrimSpace(items[existingIdx].CreatedAt), now)
		items[existingIdx] = task
	} else {
		if len(items) >= maxProbeRouteProbeTasks {
			return probeRouteProbeTaskRecord{}, fmt.Errorf("route probe task count exceeded limit (%d)", maxProbeRouteProbeTasks)
		}
		items = append(items, task)
	}
	ProbeStore.data.RouteProbeTasks = normalizeProbeRouteProbeTasks(items)
	return task, nil
}

func toggleProbeRouteProbeTaskNodesLocked(taskID string, rawNodeIDs []string, enabled bool) (probeRouteProbeTaskRecord, []string, error) {
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" {
		return probeRouteProbeTaskRecord{}, nil, fmt.Errorf("task id is required")
	}
	targetNodes := normalizeMngProbeNetworkMonitorNodeIDs(rawNodeIDs)
	if len(targetNodes) == 0 {
		return probeRouteProbeTaskRecord{}, nil, fmt.Errorf("at least one probe node is required")
	}
	items := normalizeProbeRouteProbeTasks(ProbeStore.data.RouteProbeTasks)
	idx := -1
	for i := range items {
		if strings.TrimSpace(items[i].ID) == cleanID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return probeRouteProbeTaskRecord{}, nil, fmt.Errorf("route probe task not found")
	}
	currentSet := make(map[string]bool, len(items[idx].NodeIDs))
	for _, id := range items[idx].NodeIDs {
		currentSet[normalizeProbeNodeID(id)] = true
	}
	affected := make([]string, 0, len(targetNodes))
	for _, id := range targetNodes {
		if enabled {
			if !currentSet[id] {
				currentSet[id] = true
				affected = append(affected, id)
			}
		} else {
			if currentSet[id] {
				delete(currentSet, id)
				affected = append(affected, id)
			}
		}
	}
	nextNodeIDs := make([]string, 0, len(currentSet))
	for id := range currentSet {
		nextNodeIDs = append(nextNodeIDs, id)
	}
	nextNodeIDs = normalizeMngProbeNetworkMonitorNodeIDs(nextNodeIDs)
	if len(nextNodeIDs) > 200 {
		return probeRouteProbeTaskRecord{}, nil, fmt.Errorf("probe node count must be <= 200")
	}
	items[idx].NodeIDs = nextNodeIDs
	if enabled {
		if !items[idx].Enabled {
			affected = nextNodeIDs
		}
		items[idx].Enabled = true
	}
	items[idx].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	ProbeStore.data.RouteProbeTasks = normalizeProbeRouteProbeTasks(items)
	return items[idx], affected, nil
}

func deleteProbeRouteProbeTaskLocked(taskID string) error {
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" {
		return fmt.Errorf("task id is required")
	}
	items := normalizeProbeRouteProbeTasks(ProbeStore.data.RouteProbeTasks)
	out := make([]probeRouteProbeTaskRecord, 0, len(items))
	removed := false
	for _, item := range items {
		if strings.TrimSpace(item.ID) == cleanID {
			removed = true
			continue
		}
		out = append(out, item)
	}
	if !removed {
		return fmt.Errorf("route probe task not found")
	}
	ProbeStore.data.RouteProbeTasks = out
	return nil
}

func purgeProbeRouteProbeResultsByTaskID(taskID string) error {
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" {
		return nil
	}
	probeRouteProbeResultStore.mu.Lock()
	defer probeRouteProbeResultStore.mu.Unlock()

	nodeIDs, err := listProbeRouteProbeResultNodeIDsLocked()
	if err != nil {
		return err
	}
	var firstErr error
	for _, nodeID := range nodeIDs {
		items, loadErr := loadProbeRouteProbeResultsForNodeFromDiskLocked(nodeID)
		if loadErr != nil || len(items) == 0 {
			continue
		}
		kept := make([]probeRouteProbeResultRecord, 0, len(items))
		for _, rec := range items {
			if strings.TrimSpace(rec.TaskID) == cleanID {
				continue
			}
			kept = append(kept, rec)
		}
		if len(kept) == len(items) {
			continue
		}
		if len(kept) == 0 {
			if p, pErr := probeRouteProbeResultPathForNode(nodeID); pErr == nil {
				if rmErr := os.Remove(p); rmErr != nil && !os.IsNotExist(rmErr) && firstErr == nil {
					firstErr = rmErr
				}
			}
		} else if saveErr := saveProbeRouteProbeResultsForNodeToDiskLocked(nodeID, kept); saveErr != nil && firstErr == nil {
			firstErr = saveErr
		}
	}
	return firstErr
}

func findProbeRouteProbeTaskByIDLocked(taskID string) (probeRouteProbeTaskRecord, bool) {
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" {
		return probeRouteProbeTaskRecord{}, false
	}
	for _, item := range loadProbeRouteProbeTasksLocked() {
		if strings.TrimSpace(item.ID) == cleanID {
			return item, true
		}
	}
	return probeRouteProbeTaskRecord{}, false
}

func probeRouteProbeTaskNamesByIDLocked() map[string]string {
	tasks := loadProbeRouteProbeTasksLocked()
	names := make(map[string]string, len(tasks))
	for _, task := range tasks {
		id := strings.TrimSpace(task.ID)
		if id != "" {
			names[id] = firstNonEmptyNetworkMonitor(strings.TrimSpace(task.Name), strings.TrimSpace(task.Target))
		}
	}
	return names
}

// Controller-side ASN / carrier / location enrichment for route probe hops.
func enrichProbeRouteProbeResultHops(hops []probeRouteProbeHop) ([]probeRouteProbeHop, []probeRouteProbeASNPathItem) {
	if len(hops) == 0 {
		return nil, nil
	}
	out := make([]probeRouteProbeHop, len(hops))
	copy(out, hops)

	uniqueIPs := make([]string, 0, len(out))
	seen := make(map[string]struct{}, len(out))
	for i := range out {
		ip := strings.TrimSpace(out[i].IP)
		out[i].IP = ip
		if ip == "" || out[i].Timeout {
			continue
		}
		if _, ok := seen[ip]; ok {
			continue
		}
		seen[ip] = struct{}{}
		uniqueIPs = append(uniqueIPs, ip)
	}

	resolved := make(map[string]probeIPMeta, len(uniqueIPs))
	if len(uniqueIPs) > 0 {
		lookupFn := probeRouteIPMetaLookup
		if lookupFn == nil {
			lookupFn = lookupProbeIPMetaWithASN
		}
		var mu sync.Mutex
		var wg sync.WaitGroup
		sem := make(chan struct{}, 4)
		for _, ip := range uniqueIPs {
			ip := ip
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				meta := lookupFn(ip)
				mu.Lock()
				resolved[ip] = meta
				mu.Unlock()
			}()
		}
		wg.Wait()
	}

	for i := range out {
		ip := out[i].IP
		if ip == "" || out[i].Timeout {
			continue
		}
		meta, ok := resolved[ip]
		if !ok {
			continue
		}
		if meta.ASN > 0 {
			out[i].ASN = meta.ASN
		}
		if strings.TrimSpace(meta.ASNOrg) != "" {
			out[i].ASNOrg = strings.TrimSpace(meta.ASNOrg)
		}
		if strings.TrimSpace(meta.Carrier) != "" {
			out[i].Carrier = strings.TrimSpace(meta.Carrier)
		}
		if strings.TrimSpace(meta.Label) != "" {
			out[i].Location = strings.TrimSpace(meta.Label)
		}
	}

	return out, buildProbeRouteProbeASNPath(out)
}

func buildProbeRouteProbeASNPath(hops []probeRouteProbeHop) []probeRouteProbeASNPathItem {
	if len(hops) == 0 {
		return nil
	}
	path := make([]probeRouteProbeASNPathItem, 0, 8)
	lastASN := -1
	for _, hop := range hops {
		if hop.Timeout || hop.ASN <= 0 {
			continue
		}
		if hop.ASN == lastASN {
			continue
		}
		lastASN = hop.ASN
		label := fmt.Sprintf("AS%d", hop.ASN)
		if c := strings.TrimSpace(hop.Carrier); c != "" {
			label = fmt.Sprintf("AS%d %s", hop.ASN, c)
		}
		path = append(path, probeRouteProbeASNPathItem{
			ASN:     hop.ASN,
			Label:   label,
			Carrier: strings.TrimSpace(hop.Carrier),
			ASNOrg:  strings.TrimSpace(hop.ASNOrg),
		})
	}
	return path
}

func appendProbeRouteProbeResult(record probeRouteProbeResultRecord) (probeRouteProbeResultRecord, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	record.ID = firstNonEmptyNetworkMonitor(strings.TrimSpace(record.ID), newProbeRouteProbeResultID())
	record.TaskID = strings.TrimSpace(record.TaskID)
	record.NodeID = normalizeProbeNodeID(record.NodeID)
	record.NodeName = strings.TrimSpace(record.NodeName)
	record.Target = strings.TrimSpace(record.Target)
	record.ResolvedIP = strings.TrimSpace(record.ResolvedIP)
	record.Method = strings.TrimSpace(record.Method)
	record.Error = strings.TrimSpace(record.Error)
	record.Timestamp = firstNonEmptyNetworkMonitor(strings.TrimSpace(record.Timestamp), now)
	if record.NodeID == "" {
		return record, fmt.Errorf("node id is required")
	}

	if len(record.Hops) > 0 {
		record.Hops, record.ASNPath = enrichProbeRouteProbeResultHops(record.Hops)
		record.HopCount = len(record.Hops)
	}

	probeRouteProbeResultStore.mu.Lock()
	defer probeRouteProbeResultStore.mu.Unlock()

	items, err := loadProbeRouteProbeResultsForNodeFromDiskLocked(record.NodeID)
	if err != nil {
		return record, err
	}
	items = append(items, record)
	if len(items) > maxProbeRouteProbeResultsPerNode {
		items = items[len(items)-maxProbeRouteProbeResultsPerNode:]
	}
	if err := saveProbeRouteProbeResultsForNodeToDiskLocked(record.NodeID, items); err != nil {
		return record, err
	}
	return record, nil
}

func probeRouteProbeResultPathForNode(nodeID string) (string, error) {
	cleanID := normalizeProbeNodeID(nodeID)
	if cleanID == "" {
		return "", fmt.Errorf("node id is required")
	}
	return filepath.Join(probeRouteProbeResultStore.dir, "node_"+cleanID+".gob"), nil
}

func listProbeRouteProbeResultNodeIDsLocked() ([]string, error) {
	entries, err := os.ReadDir(probeRouteProbeResultStore.dir)
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "node_") || !strings.HasSuffix(name, ".gob") {
			continue
		}
		nodeID := normalizeProbeNodeID(strings.TrimSuffix(strings.TrimPrefix(name, "node_"), ".gob"))
		if nodeID == "" || seen[nodeID] {
			continue
		}
		seen[nodeID] = true
		out = append(out, nodeID)
	}
	sort.Strings(out)
	return out, nil
}

func loadProbeRouteProbeResultsForNodeFromDiskLocked(nodeID string) ([]probeRouteProbeResultRecord, error) {
	path, err := probeRouteProbeResultPathForNode(nodeID)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return []probeRouteProbeResultRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var items []probeRouteProbeResultRecord
	if err := decodeMaybeGzipGob(file, &items); err != nil {
		return nil, err
	}
	return items, nil
}

func saveProbeRouteProbeResultsForNodeToDiskLocked(nodeID string, items []probeRouteProbeResultRecord) error {
	if len(items) > maxProbeRouteProbeResultsPerNode {
		items = items[len(items)-maxProbeRouteProbeResultsPerNode:]
	}
	path, err := probeRouteProbeResultPathForNode(nodeID)
	if err != nil {
		return err
	}
	return writeGzipGobAtomically(path, items)
}

func probeRouteProbeResultTimestamp(item probeRouteProbeResultRecord) time.Time {
	for _, raw := range []string{item.Timestamp, item.FinishedAt, item.StartedAt} {
		text := strings.TrimSpace(raw)
		if text == "" {
			continue
		}
		if parsed, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return parsed
		}
		if parsed, err := time.Parse(time.RFC3339, text); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func loadProbeRouteProbeLatestResultsByNodeTask() []probeRouteProbeResultRecord {
	probeRouteProbeResultStore.mu.Lock()
	nodeIDs, err := listProbeRouteProbeResultNodeIDsLocked()
	if err != nil {
		probeRouteProbeResultStore.mu.Unlock()
		logControllerWarnf("failed to list route probe result nodes: %v", err)
		return []probeRouteProbeResultRecord{}
	}
	latest := make(map[string]probeRouteProbeResultRecord)
	for _, nodeID := range nodeIDs {
		items, loadErr := loadProbeRouteProbeResultsForNodeFromDiskLocked(nodeID)
		if loadErr != nil {
			logControllerWarnf("failed to load route probe results: node=%s err=%v", nodeID, loadErr)
			continue
		}
		for _, item := range items {
			taskID := strings.TrimSpace(item.TaskID)
			if taskID == "" {
				taskID = strings.TrimSpace(item.Target)
			}
			key := normalizeProbeNodeID(item.NodeID) + "|" + taskID
			if strings.TrimSpace(key) == "|" {
				continue
			}
			cur, ok := latest[key]
			if !ok || probeRouteProbeResultTimestamp(item).After(probeRouteProbeResultTimestamp(cur)) {
				latest[key] = item
			}
		}
	}
	probeRouteProbeResultStore.mu.Unlock()

	out := make([]probeRouteProbeResultRecord, 0, len(latest))
	for _, item := range latest {
		if len(item.ASNPath) == 0 && len(item.Hops) > 0 {
			item.ASNPath = buildProbeRouteProbeASNPath(item.Hops)
		}
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool {
		left := probeRouteProbeResultTimestamp(out[i])
		right := probeRouteProbeResultTimestamp(out[j])
		if !left.Equal(right) {
			return left.After(right)
		}
		if out[i].NodeNo != out[j].NodeNo {
			return out[i].NodeNo < out[j].NodeNo
		}
		return out[i].TaskID < out[j].TaskID
	})
	return out
}

func loadProbeRouteProbeResultsLocked(nodeFilter string, taskFilter string, limit int) []probeRouteProbeResultRecord {
	cleanNode := normalizeProbeNodeID(nodeFilter)
	cleanTask := strings.TrimSpace(taskFilter)
	if limit <= 0 {
		limit = 50
	}
	if limit > 300 {
		limit = 300
	}

	probeRouteProbeResultStore.mu.Lock()
	var nodeIDs []string
	var err error
	if cleanNode != "" {
		nodeIDs = []string{cleanNode}
	} else {
		nodeIDs, err = listProbeRouteProbeResultNodeIDsLocked()
	}
	if err != nil {
		probeRouteProbeResultStore.mu.Unlock()
		logControllerWarnf("failed to list route probe results: %v", err)
		return []probeRouteProbeResultRecord{}
	}
	all := make([]probeRouteProbeResultRecord, 0)
	for _, nodeID := range nodeIDs {
		items, loadErr := loadProbeRouteProbeResultsForNodeFromDiskLocked(nodeID)
		if loadErr != nil {
			continue
		}
		for _, item := range items {
			if cleanTask != "" && strings.TrimSpace(item.TaskID) != cleanTask {
				continue
			}
			if len(item.ASNPath) == 0 && len(item.Hops) > 0 {
				item.ASNPath = buildProbeRouteProbeASNPath(item.Hops)
			}
			all = append(all, item)
		}
	}
	probeRouteProbeResultStore.mu.Unlock()

	sort.SliceStable(all, func(i, j int) bool {
		return probeRouteProbeResultTimestamp(all[i]).After(probeRouteProbeResultTimestamp(all[j]))
	})
	if len(all) > limit {
		all = all[:limit]
	}
	return all
}

func dispatchProbeRouteProbeTaskUpdates(nodeIDs []string) {
	seen := make(map[string]bool)
	for _, rawID := range nodeIDs {
		cleanID := normalizeProbeNodeID(rawID)
		if cleanID == "" || seen[cleanID] {
			continue
		}
		seen[cleanID] = true
		go dispatchProbeRouteProbeTasksForNode(cleanID)
	}
}
