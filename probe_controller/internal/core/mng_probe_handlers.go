package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type mngProbeShellSessionStartRequest struct {
	NodeID string `json:"node_id"`
}

type mngProbeShellSessionExecRequest struct {
	NodeID     string `json:"node_id"`
	SessionID  string `json:"session_id"`
	Command    string `json:"command"`
	TimeoutSec int    `json:"timeout_sec"`
}

type mngProbeShellSessionInputRequest struct {
	NodeID    string `json:"node_id"`
	SessionID string `json:"session_id"`
	Command   string `json:"command"`
}

type mngProbeShellSessionReadRequest struct {
	NodeID    string `json:"node_id"`
	SessionID string `json:"session_id"`
	Cursor    int64  `json:"cursor"`
}

type mngProbeShellSessionStopRequest struct {
	NodeID    string `json:"node_id"`
	SessionID string `json:"session_id"`
}

type mngProbeShellShortcutUpsertRequest struct {
	Name    string `json:"name"`
	Command string `json:"command"`
}

type mngProbeShellShortcutDeleteRequest struct {
	Name string `json:"name"`
}

type mngProbeNetworkMonitorTaskUpsertRequest struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Protocol  string   `json:"protocol"`
	Target    string   `json:"target"`
	NodeIDs   []string `json:"node_ids"`
	Targets   []string `json:"targets"`
	Count     int      `json:"count"`
	TimeoutMS int      `json:"timeout_ms"`
	CycleSec  int      `json:"cycle_sec"`
	Enabled   bool     `json:"enabled"`
}

type mngProbeNetworkMonitorTaskToggleNodesRequest struct {
	TaskID  string   `json:"task_id"`
	NodeID  string   `json:"node_id"`
	NodeIDs []string `json:"node_ids"`
	Enabled bool     `json:"enabled"`
}

type mngProbeNetworkMonitorTaskEnabledRequest struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
}

type mngProbeNetworkMonitorTaskDeleteRequest struct {
	ID string `json:"id"`
}

func mngProbePageHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/mng/probe" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeMngPageHTML(w, r, mngProbePageHTML)
}

func mngProbeNodesHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if ProbeStore == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"nodes":         []probeNodeRecord{},
			"deleted_nodes": []probeNodeRecord{},
		})
		return
	}

	ProbeStore.mu.RLock()
	nodes := loadProbeNodesLocked()
	deletedNodes := loadDeletedProbeNodesLocked()
	ProbeStore.mu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"nodes":         attachProbeRuntimeToNodes(nodes),
		"deleted_nodes": deletedNodes,
	})
}

func mngProbeNodeCreateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req probeNodeCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	ProbeStore.mu.Lock()
	node, err := createProbeNodeWithKindLocked(req.NodeName, req.NodeKind)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist probe node"})
		return
	}
	reconcileProbeVirtualRouterStoredProbeIPsBestEffort()

	writeJSON(w, http.StatusOK, map[string]interface{}{"node": node})
}

func mngProbeNodeInstallHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	nodeID := r.URL.Query().Get("node_id")
	node, ok := getProbeNodeByID(nodeID)
	if !ok {
		writeMngRouteResult(w, nil, fmt.Errorf("node %q not found", normalizeProbeNodeID(nodeID)))
		return
	}
	var result map[string]interface{}
	var err error
	switch normalizeProbeNodeKind(node.NodeKind) {
	case probeNodeKindAsus56UV2:
		config := map[string]interface{}{
			"schema_version": 1, "product": "cloudhelper-asus56uv2",
			"controller": controllerBaseURLFromRequest(r), "node_id": normalizeProbeNodeID(nodeID), "node_key": node.NodeSecret,
		}
		encoded, encodeErr := json.MarshalIndent(config, "", "  ")
		if encodeErr != nil {
			writeMngRouteResult(w, nil, encodeErr)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		result = map[string]interface{}{
			"node_kind": probeNodeKindAsus56UV2, "install_mode": "jffs_plugin", "config": config, "command": string(encoded),
		}
	case probeNodeKindLinuxRouter:
		result, err = buildMngProbeLinuxRouterInstallInfo(nodeID, controllerBaseURLFromRequest(r))
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("node %q does not use an installable managed node kind", normalizeProbeNodeID(nodeID))})
		return
	}
	writeMngRouteResult(w, result, err)
}

func mngProbeNodeUpdateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req probeNodeUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	ProbeStore.mu.Lock()
	previousKind := probeNodeKindNormal
	for _, item := range loadProbeNodesLocked() {
		if item.NodeNo == req.NodeNo {
			previousKind = normalizeProbeNodeKind(item.NodeKind)
			break
		}
	}
	node, err := updateProbeNodeLocked(req)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist probe node"})
		return
	}

	currentKind := normalizeProbeNodeKind(node.NodeKind)
	kindChanged := previousKind != currentKind
	response := map[string]interface{}{
		"node":               node,
		"node_kind_changed":  kindChanged,
		"previous_node_kind": previousKind,
		"reinstall_required": kindChanged,
	}
	if kindChanged {
		response["node_secret_rotated"] = true
		nodeID := normalizeProbeNodeID(fmt.Sprint(node.NodeNo))
		if session, ok := getProbeSession(nodeID); ok {
			unregisterProbeSession(nodeID, session)
			response["previous_session_closed"] = true
		}
		if cleanupErr := clearProbeNodeKindConfigs(nodeID); cleanupErr != nil {
			response["config_cleanup_error"] = cleanupErr.Error()
		} else {
			response["route_config_sync"] = dispatchProbeRouteConfigSyncToKnownNodes(controllerBaseURLFromRequest(r))
		}
	} else {
		if dispatched, dispatchErr := dispatchProbeLocalConsoleControl(node); dispatchErr != nil {
			response["local_console_dispatch_error"] = dispatchErr.Error()
		} else {
			response["local_console_dispatched"] = dispatched
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func clearProbeNodeKindConfigs(nodeID string) error {
	if ProbeRouteConfigStore == nil {
		return nil
	}
	nodeID = normalizeProbeNodeID(nodeID)
	ProbeRouteConfigStore.mu.RLock()
	hasConfig := false
	for _, item := range ProbeRouteConfigStore.data.SpecialExits {
		if normalizeProbeNodeID(item.NodeID) == nodeID {
			hasConfig = true
			break
		}
	}
	ProbeRouteConfigStore.mu.RUnlock()
	if !hasConfig {
		return nil
	}

	return ProbeRouteConfigStore.update(func(data *probeRouteConfigStoreData) error {
		specialExits := make([]probeSpecialExitConfig, 0, len(data.SpecialExits))
		for _, item := range data.SpecialExits {
			if normalizeProbeNodeID(item.NodeID) != nodeID {
				specialExits = append(specialExits, item)
			}
		}
		data.SpecialExits = specialExits
		data.VirtualRouterFakeIP, _ = reconcileProbeVirtualRouterFakeIPLibraryWithRouteRules(data.VirtualRouterFakeIP, data.VirtualRouter.RouteRules, time.Now().UTC())
		return nil
	})
}

func mngProbeNodeDeleteHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req probeNodeDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	ProbeStore.mu.Lock()
	node, nodes, deletedNodes, err := deleteProbeNodeLocked(req.NodeNo)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist deleted probe node"})
		return
	}
	reconcileProbeVirtualRouterStoredProbeIPsBestEffort()
	scheduleProbeRouteConfigSyncToKnownNodes()

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":            true,
		"node":          node,
		"nodes":         nodes,
		"deleted_nodes": deletedNodes,
	})
}

func mngProbeNodeRestoreHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req probeNodeRestoreRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	ProbeStore.mu.Lock()
	node, nodes, deletedNodes, err := restoreDeletedProbeNodeLocked(req.NodeNo)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist restored probe node"})
		return
	}
	reconcileProbeVirtualRouterStoredProbeIPsBestEffort()

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":            true,
		"node":          node,
		"nodes":         nodes,
		"deleted_nodes": deletedNodes,
	})
}

func mngProbeStatusHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	nodeID := normalizeProbeNodeID(r.URL.Query().Get("node_id"))
	if nodeID != "" {
		ProbeStore.mu.RLock()
		item, ok := loadProbeNodeStatusByIDLocked(nodeID)
		ProbeStore.mu.RUnlock()
		if !ok {
			writeJSON(w, http.StatusOK, map[string]interface{}{"items": []probeNodeStatusRecord{}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"items": []probeNodeStatusRecord{item}})
		return
	}

	ProbeStore.mu.RLock()
	items := loadProbeNodeStatusLocked()
	ProbeStore.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]interface{}{"items": items})
}

func mngProbeLogsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	nodeID := normalizeProbeNodeID(r.URL.Query().Get("node_id"))
	if nodeID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "node_id is required"})
		return
	}

	lines := normalizeAdminLogLines(r.URL.Query().Get("lines"))
	sinceMinutes := normalizeAdminSinceMinutes(r.URL.Query().Get("since_minutes"))
	minLevel := strings.TrimSpace(r.URL.Query().Get("min_level"))

	result, err := fetchProbeLogsFromNode(nodeID, lines, sinceMinutes, minLevel)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	nodeName := ""
	if node, ok := getProbeNodeByID(nodeID); ok {
		nodeName = strings.TrimSpace(node.NodeName)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"node_id":       nodeID,
		"node_name":     nodeName,
		"source":        strings.TrimSpace(result.Source),
		"file_path":     strings.TrimSpace(result.FilePath),
		"lines":         result.Lines,
		"since_minutes": result.SinceMinutes,
		"min_level":     strings.TrimSpace(result.MinLevel),
		"content":       result.Content,
		"entries":       result.Entries,
		"fetched":       time.Now().UTC().Format(time.RFC3339),
		"timestamp":     strings.TrimSpace(result.Timestamp),
	})
}

func mngProbeNetworkMonitorTasksHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ProbeStore.mu.RLock()
	tasks := loadProbeNetworkMonitorTasksLocked()
	ProbeStore.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]interface{}{"items": tasks})
}

func mngProbeNetworkMonitorResultsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ProbeStore.mu.RLock()
	var results []probeNetworkMonitorResultRecord
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("latest")), "1") || strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("latest")), "true") {
		results = loadProbeNetworkMonitorLatestResultsByNodeTask()
	} else {
		limit := normalizeAdminLogLines(r.URL.Query().Get("limit"))
		results = loadProbeNetworkMonitorResultsLocked(limit)
	}
	filtered := make([]probeNetworkMonitorResultRecord, 0, len(results))
	for _, item := range results {
		if isProbeMeshTaskID(item.TaskID) {
			continue
		}
		filtered = append(filtered, item)
	}
	taskNames := probeNetworkMonitorTaskNamesByIDLocked()
	ProbeStore.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]interface{}{"items": attachProbeNetworkMonitorResultTaskNames(filtered, taskNames)})
}

func mngProbeNetworkMonitorTaskUpsertHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req mngProbeNetworkMonitorTaskUpsertRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	ProbeStore.mu.Lock()
	allNodeIDs := networkMonitorAllTaskNodeIDsLocked()
	task, err := upsertProbeNetworkMonitorTaskLocked(req)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist network monitor task"})
		return
	}

	dispatchProbeNetworkMonitorTaskUpdates(append(allNodeIDs, task.NodeIDs...))
	writeJSON(w, http.StatusOK, map[string]interface{}{"task": task})
}

func mngProbeNetworkMonitorTaskEnabledHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req mngProbeNetworkMonitorTaskEnabledRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	ProbeStore.mu.Lock()
	task, err := setProbeNetworkMonitorTaskEnabledLocked(req.ID, req.Enabled)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist network monitor task"})
		return
	}

	dispatchProbeNetworkMonitorTaskUpdates(task.NodeIDs)
	writeJSON(w, http.StatusOK, map[string]interface{}{"task": task})
}

func mngProbeNetworkMonitorTaskDeleteHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req mngProbeNetworkMonitorTaskDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	ProbeStore.mu.Lock()
	allNodeIDs := networkMonitorAllTaskNodeIDsLocked()
	err := deleteProbeNetworkMonitorTaskLocked(req.ID)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist network monitor task"})
		return
	}
	if purgeErr := purgeProbeNetworkMonitorResultsByTaskID(req.ID); purgeErr != nil {
		logControllerWarnf("failed to purge network monitor results for deleted task %s: %v", strings.TrimSpace(req.ID), purgeErr)
	}

	dispatchProbeNetworkMonitorTaskUpdates(allNodeIDs)
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func mngProbeNetworkMonitorTaskToggleNodesHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req mngProbeNetworkMonitorTaskToggleNodesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	nodeIDs := append([]string{}, req.NodeIDs...)
	if strings.TrimSpace(req.NodeID) != "" {
		nodeIDs = append(nodeIDs, req.NodeID)
	}

	ProbeStore.mu.Lock()
	task, affectedNodes, err := toggleProbeNetworkMonitorTaskNodesLocked(req.TaskID, nodeIDs, req.Enabled)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist network monitor task"})
		return
	}

	if len(affectedNodes) > 0 {
		dispatchProbeNetworkMonitorTaskUpdates(affectedNodes)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"task": task})
}

func mngProbeRouteProbeTasksHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ProbeStore.mu.RLock()
	tasks := loadProbeRouteProbeTasksLocked()
	ProbeStore.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]interface{}{"items": tasks})
}

func mngProbeRouteProbeResultsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ProbeStore.mu.RLock()
	var results []probeRouteProbeResultRecord
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("latest")), "1") || strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("latest")), "true") {
		results = loadProbeRouteProbeLatestResultsByNodeTask()
	} else {
		limit := normalizeAdminLogLines(r.URL.Query().Get("limit"))
		nodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))
		taskID := strings.TrimSpace(r.URL.Query().Get("task_id"))
		results = loadProbeRouteProbeResultsLocked(nodeID, taskID, limit)
	}
	taskNames := probeRouteProbeTaskNamesByIDLocked()
	ProbeStore.mu.RUnlock()
	for i := range results {
		if name, ok := taskNames[strings.TrimSpace(results[i].TaskID)]; ok && name != "" {
			results[i].TaskName = name
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"items": results})
}

func mngProbeRouteProbeTaskUpsertHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req mngProbeRouteProbeTaskUpsertRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	ProbeStore.mu.Lock()
	allNodeIDs := routeProbeAllTaskNodeIDsLocked()
	task, err := upsertProbeRouteProbeTaskLocked(req)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist route probe task"})
		return
	}

	dispatchProbeRouteProbeTaskUpdates(append(allNodeIDs, task.NodeIDs...))
	writeJSON(w, http.StatusOK, map[string]interface{}{"task": task})
}

func mngProbeRouteProbeTaskToggleNodesHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req mngProbeRouteProbeTaskToggleNodesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	nodeIDs := append([]string{}, req.NodeIDs...)
	if strings.TrimSpace(req.NodeID) != "" {
		nodeIDs = append(nodeIDs, req.NodeID)
	}

	ProbeStore.mu.Lock()
	task, affectedNodes, err := toggleProbeRouteProbeTaskNodesLocked(req.TaskID, nodeIDs, req.Enabled)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist route probe task"})
		return
	}

	if len(affectedNodes) > 0 {
		dispatchProbeRouteProbeTaskUpdates(affectedNodes)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"task": task})
}

func mngProbeRouteProbeTaskDeleteHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req mngProbeRouteProbeTaskDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	ProbeStore.mu.Lock()
	allNodeIDs := routeProbeAllTaskNodeIDsLocked()
	err := deleteProbeRouteProbeTaskLocked(req.ID)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist route probe task"})
		return
	}
	if purgeErr := purgeProbeRouteProbeResultsByTaskID(req.ID); purgeErr != nil {
		logControllerWarnf("failed to purge route probe results for deleted task %s: %v", strings.TrimSpace(req.ID), purgeErr)
	}

	dispatchProbeRouteProbeTaskUpdates(allNodeIDs)
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func mngProbeRouteProbeRunHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req mngProbeRouteProbeRunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	nodeID := normalizeProbeNodeID(req.NodeID)
	taskID := strings.TrimSpace(req.TaskID)
	if nodeID == "" || taskID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "node_id and task_id are required"})
		return
	}

	ProbeStore.mu.RLock()
	task, ok := findProbeRouteProbeTaskByIDLocked(taskID)
	ProbeStore.mu.RUnlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "route probe task not found"})
		return
	}

	record, err := dispatchProbeRouteProbeTest(nodeID, task.ID, task.Target, task.MaxHops, task.TimeoutMS)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	record.TaskName = firstNonEmptyNetworkMonitor(task.Name, task.Target)
	writeJSON(w, http.StatusOK, map[string]interface{}{"result": record})
}

func mngProbeMeshConfigHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, buildMngProbeMeshOverview())
}

func mngProbeMeshUpdateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req mngProbeMeshUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	ProbeStore.mu.Lock()
	_, affectedSources, err := updateProbeNetworkMeshConfigLocked(req)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist network mesh config"})
		return
	}
	dispatchProbeNetworkMonitorTaskUpdates(affectedSources)
	writeJSON(w, http.StatusOK, buildMngProbeMeshOverview())
}

func mngProbeUpgradeHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req probeUpgradeDispatchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	nodeID := normalizeProbeNodeID(req.NodeID)
	if nodeID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "node_id is required"})
		return
	}

	node, ok := getProbeNodeByID(nodeID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "probe node not found"})
		return
	}

	result, err := dispatchUpgradeToProbe(node, controllerBaseURLFromRequest(r))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	setTGAssistantLastControllerBaseURL(controllerBaseURLFromRequest(r))
	writeJSON(w, http.StatusOK, result)
}

func mngProbeUpgradeAllHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ProbeStore.mu.RLock()
	nodes := loadProbeNodesLocked()
	ProbeStore.mu.RUnlock()

	success := 0
	items := make([]probeUpgradeDispatchResult, 0, len(nodes))
	failures := make([]string, 0)
	controllerBaseURL := controllerBaseURLFromRequest(r)
	setTGAssistantLastControllerBaseURL(controllerBaseURL)
	for _, node := range nodes {
		result, err := dispatchUpgradeToProbe(node, controllerBaseURL)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%d:%v", node.NodeNo, err))
			continue
		}
		items = append(items, result)
		success++
	}
	message := fmt.Sprintf("upgrade dispatch completed: success=%d total=%d failures=%d", success, len(nodes), len(failures))
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success":  success,
		"total":    len(nodes),
		"failures": failures,
		"items":    items,
		"message":  message,
	})
}

func mngProbeShellSessionStartHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req mngProbeShellSessionStartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	nodeID := normalizeProbeNodeID(req.NodeID)
	if nodeID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "node_id is required"})
		return
	}
	if _, ok := getProbeNodeByID(nodeID); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "probe node not found"})
		return
	}

	result, err := dispatchProbeShellSessionControl(nodeID, "start", "", "", 0, 0)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":         result.OK,
		"node_id":    nodeID,
		"action":     "start",
		"session_id": strings.TrimSpace(result.SessionID),
		"message":    strings.TrimSpace(result.Message),
		"timestamp":  strings.TrimSpace(result.Timestamp),
	})
}

func mngProbeShellSessionExecHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req mngProbeShellSessionExecRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	nodeID := normalizeProbeNodeID(req.NodeID)
	if nodeID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "node_id is required"})
		return
	}
	if _, ok := getProbeNodeByID(nodeID); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "probe node not found"})
		return
	}

	result, err := dispatchProbeShellSessionControl(nodeID, "exec", req.SessionID, req.Command, req.TimeoutSec, 0)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":          false,
			"node_id":     nodeID,
			"action":      "exec",
			"session_id":  strings.TrimSpace(req.SessionID),
			"command":     strings.TrimSpace(req.Command),
			"stdout":      result.Stdout,
			"stderr":      result.Stderr,
			"error":       err.Error(),
			"started_at":  strings.TrimSpace(result.StartedAt),
			"finished_at": strings.TrimSpace(result.FinishedAt),
			"duration_ms": result.DurationMS,
			"timestamp":   strings.TrimSpace(result.Timestamp),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":          true,
		"node_id":     nodeID,
		"action":      "exec",
		"session_id":  strings.TrimSpace(result.SessionID),
		"command":     strings.TrimSpace(req.Command),
		"stdout":      result.Stdout,
		"stderr":      result.Stderr,
		"error":       strings.TrimSpace(result.Error),
		"started_at":  strings.TrimSpace(result.StartedAt),
		"finished_at": strings.TrimSpace(result.FinishedAt),
		"duration_ms": result.DurationMS,
		"timestamp":   strings.TrimSpace(result.Timestamp),
	})
}

func mngProbeShellSessionInputHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req mngProbeShellSessionInputRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	nodeID := normalizeProbeNodeID(req.NodeID)
	if nodeID == "" || strings.TrimSpace(req.SessionID) == "" || strings.TrimSpace(req.Command) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "node_id, session_id and command are required"})
		return
	}
	if _, ok := getProbeNodeByID(nodeID); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "probe node not found"})
		return
	}
	result, err := dispatchProbeShellSessionControl(nodeID, "input", req.SessionID, req.Command, 0, 0)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok": true, "node_id": nodeID, "action": "input",
		"session_id": strings.TrimSpace(result.SessionID), "timestamp": strings.TrimSpace(result.Timestamp),
	})
}

func mngProbeShellSessionReadHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req mngProbeShellSessionReadRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	nodeID := normalizeProbeNodeID(req.NodeID)
	if nodeID == "" || strings.TrimSpace(req.SessionID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "node_id and session_id are required"})
		return
	}
	if _, ok := getProbeNodeByID(nodeID); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "probe node not found"})
		return
	}
	result, err := dispatchProbeShellSessionControl(nodeID, "read", req.SessionID, "", 0, req.Cursor)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok": true, "node_id": nodeID, "action": "read",
		"session_id": strings.TrimSpace(result.SessionID), "output": result.Output,
		"cursor": result.Cursor, "truncated": result.Truncated, "closed": result.Closed,
		"error": strings.TrimSpace(result.Error), "timestamp": strings.TrimSpace(result.Timestamp),
	})
}

func mngProbeShellSessionStopHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req mngProbeShellSessionStopRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	nodeID := normalizeProbeNodeID(req.NodeID)
	if nodeID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "node_id is required"})
		return
	}
	if _, ok := getProbeNodeByID(nodeID); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "probe node not found"})
		return
	}

	result, err := dispatchProbeShellSessionControl(nodeID, "stop", req.SessionID, "", 0, 0)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":         result.OK,
		"node_id":    nodeID,
		"action":     "stop",
		"session_id": strings.TrimSpace(req.SessionID),
		"message":    strings.TrimSpace(result.Message),
		"timestamp":  strings.TrimSpace(result.Timestamp),
	})
}

func mngProbeShellShortcutsGetHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ProbeStore.mu.RLock()
	items := loadProbeShellShortcutsLocked()
	ProbeStore.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]interface{}{"items": items})
}

func normalizeMngProbeNetworkMonitorNodeIDs(raw []string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		id := normalizeProbeNodeID(item)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func mngProbeShellShortcutsUpsertHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req mngProbeShellShortcutUpsertRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	ProbeStore.mu.Lock()
	items, err := upsertProbeShellShortcutLocked(req.Name, req.Command)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist shell shortcuts"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"items": items})
}

func mngProbeShellShortcutsDeleteHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req mngProbeShellShortcutDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	ProbeStore.mu.Lock()
	items, err := removeProbeShellShortcutLocked(req.Name)
	ProbeStore.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := ProbeStore.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist shell shortcuts"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"items": items})
}
