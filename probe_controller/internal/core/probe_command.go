package core

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type probeSession struct {
	nodeID string
	stream net.Conn
	enc    *json.Encoder
	mu     sync.Mutex
}

type probeUpgradeDispatchRequest struct {
	NodeID string `json:"node_id"`
}

type probeUpgradeDispatchResult struct {
	OK            bool   `json:"ok"`
	NodeID        string `json:"node_id"`
	NodeNo        int    `json:"node_no"`
	NodeName      string `json:"node_name"`
	TargetSystem  string `json:"target_system"`
	DirectConnect bool   `json:"direct_connect"`
	Mode          string `json:"mode"`
	Repo          string `json:"repo"`
	Message       string `json:"message"`
	Timestamp     string `json:"timestamp"`
}

type probeUpgradeCommand struct {
	BuildKind         string `json:"build_kind,omitempty"`
	Type              string `json:"type"`
	Mode              string `json:"mode"`
	ReleaseRepo       string `json:"release_repo"`
	ControllerBaseURL string `json:"controller_base_url"`
	Timestamp         string `json:"timestamp"`
}

type probeLocalConsoleControlCommand struct {
	Type         string `json:"type"`
	LocalConsole bool   `json:"local_console"`
	Timestamp    string `json:"timestamp"`
}

type probeRouteConfigSyncCommand struct {
	Type              string `json:"type"`
	ControllerBaseURL string `json:"controller_base_url"`
	Timestamp         string `json:"timestamp"`
}

type probeCertificateSyncCommand struct {
	Type               string `json:"type"`
	ControllerBaseURL  string `json:"controller_base_url,omitempty"`
	CertificateVersion string `json:"certificate_version,omitempty"`
	Timestamp          string `json:"timestamp"`
}

type probeReportOnceCommand struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
}

type probeVirtualRouterBuffersResetCommand struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
}

type probeVirtualRouterLatencyProbeCommand struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
}

type probeVirtualRouterSpeedTestCommand struct {
	Type         string `json:"type"`
	SourceNodeID string `json:"source_node_id"`
	TargetNodeID string `json:"target_node_id"`
	MaxBytes     int64  `json:"max_bytes"`
	MaxSeconds   int    `json:"max_seconds"`
	Timestamp    string `json:"timestamp"`
}

type probeRouteConfigSyncDispatchResult struct {
	Total      int      `json:"total"`
	Dispatched int      `json:"dispatched"`
	Offline    int      `json:"offline"`
	Failed     int      `json:"failed"`
	Failures   []string `json:"failures,omitempty"`
}

type probeRouteConfigSyncScheduler struct {
	mu      sync.Mutex
	running bool
	pending bool
	run     func()
}

func newProbeRouteConfigSyncScheduler(run func()) *probeRouteConfigSyncScheduler {
	return &probeRouteConfigSyncScheduler{run: run}
}

func (s *probeRouteConfigSyncScheduler) Schedule() {
	if s == nil || s.run == nil {
		return
	}
	s.mu.Lock()
	if s.running {
		s.pending = true
		s.mu.Unlock()
		return
	}
	s.running = true
	s.mu.Unlock()
	go s.runLoop()
}

func (s *probeRouteConfigSyncScheduler) runLoop() {
	for {
		s.run()
		s.mu.Lock()
		if !s.pending {
			s.running = false
			s.mu.Unlock()
			return
		}
		s.pending = false
		s.mu.Unlock()
	}
}

func runAutomaticProbeRouteConfigSync() {
	dispatchProbeRouteConfigSyncToKnownNodes("")
}

var automaticProbeRouteConfigSyncScheduler *probeRouteConfigSyncScheduler

func init() {
	automaticProbeRouteConfigSyncScheduler = newProbeRouteConfigSyncScheduler(runAutomaticProbeRouteConfigSync)
}

func scheduleProbeRouteConfigSyncToKnownNodes() {
	automaticProbeRouteConfigSyncScheduler.Schedule()
}

type probeLogEntry struct {
	Time    string `json:"time"`
	Level   string `json:"level"`
	Message string `json:"message"`
	Line    string `json:"line"`
}

type probeLogsCommand struct {
	Type         string `json:"type"`
	RequestID    string `json:"request_id"`
	Lines        int    `json:"lines"`
	SinceMinutes int    `json:"since_minutes"`
	MinLevel     string `json:"min_level,omitempty"`
	Timestamp    string `json:"timestamp"`
}

type probeNetworkMonitorCommand struct {
	Type      string                          `json:"type"`
	RequestID string                          `json:"request_id,omitempty"`
	Protocol  string                          `json:"protocol,omitempty"`
	Tasks     []probeNetworkMonitorTaskRecord `json:"tasks,omitempty"`
	Targets   []string                        `json:"targets,omitempty"`
	Count     int                             `json:"count,omitempty"`
	TimeoutMS int                             `json:"timeout_ms,omitempty"`
	Timestamp string                          `json:"timestamp"`
}

type probeShellExecCommand struct {
	Type       string `json:"type"`
	RequestID  string `json:"request_id"`
	Command    string `json:"command"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
	Timestamp  string `json:"timestamp"`
}

type probeShellSessionControlCommand struct {
	Type       string `json:"type"`
	RequestID  string `json:"request_id"`
	Action     string `json:"action"`
	SessionID  string `json:"session_id,omitempty"`
	Command    string `json:"command,omitempty"`
	Cursor     int64  `json:"cursor,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
	Timestamp  string `json:"timestamp"`
}

type probeLogsResultMessage struct {
	Type         string          `json:"type"`
	RequestID    string          `json:"request_id"`
	NodeID       string          `json:"node_id"`
	OK           bool            `json:"ok"`
	Source       string          `json:"source,omitempty"`
	FilePath     string          `json:"file_path,omitempty"`
	Lines        int             `json:"lines,omitempty"`
	SinceMinutes int             `json:"since_minutes,omitempty"`
	MinLevel     string          `json:"min_level,omitempty"`
	Content      string          `json:"content,omitempty"`
	Entries      []probeLogEntry `json:"entries,omitempty"`
	Error        string          `json:"error,omitempty"`
	Timestamp    string          `json:"timestamp,omitempty"`
}

type probeNetworkMonitorTargetResult struct {
	Target       string  `json:"target"`
	Protocol     string  `json:"protocol,omitempty"`
	IPFamily     string  `json:"ip_family"`
	Sent         int     `json:"sent"`
	Received     int     `json:"received"`
	LossPercent  float64 `json:"loss_percent"`
	LatencyMinMS float64 `json:"latency_min_ms,omitempty"`
	LatencyAvgMS float64 `json:"latency_avg_ms,omitempty"`
	LatencyMaxMS float64 `json:"latency_max_ms,omitempty"`
	Error        string  `json:"error,omitempty"`
}

type probeNetworkMonitorResultMessage struct {
	Type       string                            `json:"type"`
	RequestID  string                            `json:"request_id"`
	TaskID     string                            `json:"task_id,omitempty"`
	NodeID     string                            `json:"node_id"`
	OK         bool                              `json:"ok"`
	Count      int                               `json:"count,omitempty"`
	TimeoutMS  int                               `json:"timeout_ms,omitempty"`
	CycleSec   int                               `json:"cycle_sec,omitempty"`
	Results    []probeNetworkMonitorTargetResult `json:"results,omitempty"`
	Error      string                            `json:"error,omitempty"`
	StartedAt  string                            `json:"started_at,omitempty"`
	FinishedAt string                            `json:"finished_at,omitempty"`
	Timestamp  string                            `json:"timestamp,omitempty"`
}

type probeShellExecResultMessage struct {
	Type       string `json:"type"`
	RequestID  string `json:"request_id"`
	NodeID     string `json:"node_id"`
	OK         bool   `json:"ok"`
	Command    string `json:"command,omitempty"`
	ExitCode   int    `json:"exit_code,omitempty"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	Error      string `json:"error,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Timestamp  string `json:"timestamp,omitempty"`
}

type probeShellSessionResultMessage struct {
	Type       string `json:"type"`
	RequestID  string `json:"request_id"`
	NodeID     string `json:"node_id"`
	SessionID  string `json:"session_id,omitempty"`
	Action     string `json:"action,omitempty"`
	OK         bool   `json:"ok"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	Output     string `json:"output,omitempty"`
	Cursor     int64  `json:"cursor,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	Closed     bool   `json:"closed,omitempty"`
	Error      string `json:"error,omitempty"`
	Message    string `json:"message,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Timestamp  string `json:"timestamp,omitempty"`
}

var probeSessions = struct {
	mu   sync.RWMutex
	data map[string]*probeSession
}{data: make(map[string]*probeSession)}

var probeLogRequestSeq atomic.Uint64

var probeLogWaiters = struct {
	mu   sync.Mutex
	data map[string]chan probeLogsResultMessage
}{data: make(map[string]chan probeLogsResultMessage)}

var probeNetworkMonitorRequestSeq atomic.Uint64

var probeNetworkMonitorWaiters = struct {
	mu   sync.Mutex
	data map[string]chan probeNetworkMonitorResultMessage
}{data: make(map[string]chan probeNetworkMonitorResultMessage)}

type probeRouteProbeCommand struct {
	Type            string                      `json:"type"`
	RequestID       string                      `json:"request_id,omitempty"`
	TaskID          string                      `json:"task_id,omitempty"`
	Target          string                      `json:"target,omitempty"`
	MaxHops         int                         `json:"max_hops,omitempty"`
	TimeoutMS       int                         `json:"timeout_ms,omitempty"`
	RouteProbeTasks []probeRouteProbeTaskRecord `json:"route_probe_tasks,omitempty"`
	Timestamp       string                      `json:"timestamp"`
}

type probeRouteProbeResultMessage struct {
	Type           string               `json:"type"`
	RequestID      string               `json:"request_id,omitempty"`
	TaskID         string               `json:"task_id,omitempty"`
	NodeID         string               `json:"node_id"`
	Target         string               `json:"target"`
	ResolvedIP     string               `json:"resolved_ip,omitempty"`
	IPFamily       string               `json:"ip_family,omitempty"`
	Method         string               `json:"method,omitempty"`
	Reached        bool                 `json:"reached"`
	HopCount       int                  `json:"hop_count"`
	TotalLatencyMS float64              `json:"total_latency_ms"`
	Hops           []probeRouteProbeHop `json:"hops,omitempty"`
	OK             bool                 `json:"ok"`
	Error          string               `json:"error,omitempty"`
	MaxHops        int                  `json:"max_hops,omitempty"`
	TimeoutMS      int                  `json:"timeout_ms,omitempty"`
	CycleSec       int                  `json:"cycle_sec,omitempty"`
	StartedAt      string               `json:"started_at,omitempty"`
	FinishedAt     string               `json:"finished_at,omitempty"`
	Timestamp      string               `json:"timestamp,omitempty"`
}

var probeRouteProbeRequestSeq atomic.Uint64

var probeRouteProbeWaiters = struct {
	mu   sync.Mutex
	data map[string]chan probeRouteProbeResultRecord
}{data: make(map[string]chan probeRouteProbeResultRecord)}

var probeShellExecRequestSeq atomic.Uint64

var probeShellExecWaiters = struct {
	mu   sync.Mutex
	data map[string]chan probeShellExecResultMessage
}{data: make(map[string]chan probeShellExecResultMessage)}

var probeShellSessionRequestSeq atomic.Uint64

var probeShellSessionWaiters = struct {
	mu   sync.Mutex
	data map[string]chan probeShellSessionResultMessage
}{data: make(map[string]chan probeShellSessionResultMessage)}

func registerProbeSession(nodeID string, stream net.Conn) *probeSession {
	s := &probeSession{nodeID: nodeID, stream: stream, enc: json.NewEncoder(stream)}
	probeSessions.mu.Lock()
	probeSessions.data[nodeID] = s
	probeSessions.mu.Unlock()
	if setProbeRuntimeOnline(nodeID, true) {
		scheduleProbeRouteConfigSyncToKnownNodes()
	}
	go func() {
		_ = s.writeJSON(map[string]interface{}{
			"type":         "report_interval",
			"interval_sec": currentProbeReportIntervalSec(),
			"server_utc":   time.Now().UTC().Format(time.RFC3339),
		})
		dispatchCurrentProbeInfoBoxRevision(s)
		dispatchProbeNetworkMonitorTasksForNode(nodeID)
		dispatchProbeRouteProbeTasksForNode(nodeID)
		// A node may have missed authorization changes while disconnected.
		// Refresh this session without waiting for any other node to be online.
		dispatchProbeRouteConfigSyncToNodes([]string{nodeID}, "")
	}()
	return s
}

func unregisterProbeSession(nodeID string, session *probeSession) {
	probeSessions.mu.Lock()
	current, ok := probeSessions.data[nodeID]
	if !ok || current != session {
		probeSessions.mu.Unlock()
		return
	}
	delete(probeSessions.data, nodeID)
	if current.stream != nil {
		_ = current.stream.Close()
	}
	probeSessions.mu.Unlock()
	if setProbeRuntimeOnline(nodeID, false) {
		scheduleProbeRouteConfigSyncToKnownNodes()
	}
}

func getProbeSession(nodeID string) (*probeSession, bool) {
	probeSessions.mu.RLock()
	defer probeSessions.mu.RUnlock()
	s, ok := probeSessions.data[nodeID]
	return s, ok
}

func (s *probeSession) writeJSON(v interface{}) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream == nil {
		return errors.New("probe stream is closed")
	}
	_ = s.stream.SetWriteDeadline(time.Now().Add(10 * time.Second))
	err := s.enc.Encode(v)
	_ = s.stream.SetWriteDeadline(time.Time{})
	return err
}

func dispatchProbeRouteConfigSyncToKnownNodes(controllerBaseURL string) probeRouteConfigSyncDispatchResult {
	return dispatchProbeRouteConfigSyncToNodes(listProbeVirtualRouterKnownNodeIDs(), controllerBaseURL)
}

func dispatchProbeCertificateSyncToNode(nodeID string, controllerBaseURL string, certificateVersion string) error {
	nodeID = normalizeProbeNodeID(nodeID)
	if nodeID == "" {
		return errors.New("node_id is required")
	}
	session, ok := getProbeSession(nodeID)
	if !ok {
		return errors.New("probe is offline")
	}
	command := probeCertificateSyncCommand{
		Type:               "certificate_sync",
		ControllerBaseURL:  strings.TrimSpace(controllerBaseURL),
		CertificateVersion: strings.TrimSpace(certificateVersion),
		Timestamp:          time.Now().UTC().Format(time.RFC3339),
	}
	if err := session.writeJSON(command); err != nil {
		unregisterProbeSession(nodeID, session)
		return err
	}
	return nil
}

func dispatchProbeReportOnceToKnownNodes() probeRouteConfigSyncDispatchResult {
	return dispatchProbeReportOnceToNodes(listProbeVirtualRouterKnownNodeIDs())
}

func dispatchProbeVirtualRouterBuffersResetToNodes(nodeIDs []string) probeRouteConfigSyncDispatchResult {
	result := probeRouteConfigSyncDispatchResult{Total: len(nodeIDs)}
	for _, nodeID := range nodeIDs {
		nodeID = normalizeProbeNodeID(nodeID)
		session, ok := getProbeSession(nodeID)
		if !ok {
			result.Offline++
			continue
		}
		command := probeVirtualRouterBuffersResetCommand{
			Type:      "virtual_router_buffers_reset",
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		}
		if err := session.writeJSON(command); err != nil {
			unregisterProbeSession(nodeID, session)
			result.Failed++
			result.Failures = append(result.Failures, fmt.Sprintf("%s: %v", nodeID, err))
			continue
		}
		result.Dispatched++
	}
	return result
}

func dispatchProbeVirtualRouterLatencyProbeToKnownNodes() probeRouteConfigSyncDispatchResult {
	return dispatchProbeVirtualRouterLatencyProbeToNodes(listProbeVirtualRouterKnownNodeIDs())
}

func dispatchProbeVirtualRouterSpeedTestToNode(sourceNodeID string, targetNodeID string) probeRouteConfigSyncDispatchResult {
	sourceNodeID = normalizeProbeNodeID(sourceNodeID)
	targetNodeID = normalizeProbeNodeID(targetNodeID)
	result := probeRouteConfigSyncDispatchResult{Total: 1}
	if sourceNodeID == "" || targetNodeID == "" {
		result.Failed = 1
		result.Failures = append(result.Failures, "source_node_id and target_node_id are required")
		return result
	}
	if sourceNodeID == targetNodeID {
		result.Failed = 1
		result.Failures = append(result.Failures, "source_node_id and target_node_id must be different")
		return result
	}
	session, ok := getProbeSession(sourceNodeID)
	if !ok {
		result.Offline = 1
		return result
	}
	command := probeVirtualRouterSpeedTestCommand{
		Type:         "virtual_router_speed_test",
		SourceNodeID: sourceNodeID,
		TargetNodeID: targetNodeID,
		MaxBytes:     128 * 1024 * 1024,
		MaxSeconds:   10,
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
	}
	if err := session.writeJSON(command); err != nil {
		unregisterProbeSession(sourceNodeID, session)
		result.Failed = 1
		result.Failures = append(result.Failures, fmt.Sprintf("%s: %v", sourceNodeID, err))
		return result
	}
	result.Dispatched = 1
	return result
}

func dispatchProbeVirtualRouterLatencyProbeToNodes(nodeIDs []string) probeRouteConfigSyncDispatchResult {
	result := probeRouteConfigSyncDispatchResult{
		Total: len(nodeIDs),
	}
	if len(nodeIDs) == 0 {
		return result
	}
	command := probeVirtualRouterLatencyProbeCommand{
		Type:      "virtual_router_latency_probe",
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	seen := map[string]struct{}{}
	for _, rawNodeID := range nodeIDs {
		nodeID := normalizeProbeNodeID(rawNodeID)
		if nodeID == "" {
			continue
		}
		if _, exists := seen[nodeID]; exists {
			continue
		}
		seen[nodeID] = struct{}{}
		session, ok := getProbeSession(nodeID)
		if !ok {
			result.Offline++
			continue
		}
		if err := session.writeJSON(command); err != nil {
			unregisterProbeSession(nodeID, session)
			result.Failed++
			result.Failures = append(result.Failures, fmt.Sprintf("%s: %v", nodeID, err))
			continue
		}
		result.Dispatched++
	}
	result.Total = len(seen)
	return result
}

func dispatchProbeRouteConfigSyncToNodes(nodeIDs []string, controllerBaseURL string) probeRouteConfigSyncDispatchResult {
	result := probeRouteConfigSyncDispatchResult{
		Total: len(nodeIDs),
	}
	for _, nodeID := range nodeIDs {
		session, ok := getProbeSession(nodeID)
		if !ok {
			result.Offline++
			continue
		}
		command := probeRouteConfigSyncCommand{
			Type:              "route_config_sync",
			ControllerBaseURL: strings.TrimSpace(controllerBaseURL),
			Timestamp:         time.Now().UTC().Format(time.RFC3339),
		}
		if err := session.writeJSON(command); err != nil {
			unregisterProbeSession(nodeID, session)
			result.Failed++
			result.Failures = append(result.Failures, fmt.Sprintf("%s: %v", nodeID, err))
			continue
		}
		result.Dispatched++
	}
	return result
}

func dispatchProbeReportOnceToNodes(nodeIDs []string) probeRouteConfigSyncDispatchResult {
	result := probeRouteConfigSyncDispatchResult{
		Total: len(nodeIDs),
	}
	for _, nodeID := range nodeIDs {
		session, ok := getProbeSession(nodeID)
		if !ok {
			result.Offline++
			continue
		}
		command := probeReportOnceCommand{
			Type:      "report_once",
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		}
		if err := session.writeJSON(command); err != nil {
			unregisterProbeSession(nodeID, session)
			result.Failed++
			result.Failures = append(result.Failures, fmt.Sprintf("%s: %v", nodeID, err))
			continue
		}
		result.Dispatched++
	}
	return result
}

func AdminUpgradeProbeNodeHandler(w http.ResponseWriter, r *http.Request) {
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

	writeJSON(w, http.StatusOK, result)
}

func AdminUpgradeAllProbeNodesHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ProbeStore.mu.RLock()
	nodes := loadProbeNodesLocked()
	ProbeStore.mu.RUnlock()

	controllerBaseURL := controllerBaseURLFromRequest(r)
	success := 0
	results := make([]probeUpgradeDispatchResult, 0, len(nodes))
	failures := make([]string, 0)
	for _, node := range nodes {
		result, err := dispatchUpgradeToProbe(node, controllerBaseURL)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%d:%v", node.NodeNo, err))
			continue
		}
		results = append(results, result)
		success++
	}

	message := fmt.Sprintf("upgrade dispatch completed: success=%d total=%d failures=%d", success, len(nodes), len(failures))

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":       len(failures) == 0,
		"success":  success,
		"total":    len(nodes),
		"failures": failures,
		"items":    results,
		"message":  message,
	})
}

func ProbeProxyGitHubLatestHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	_, err := authenticateProbeProxyRequest(r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}

	repo, err := normalizeGitHubRepo(r.URL.Query().Get("repo"), r.URL.Query().Get("project"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	release, err := fetchLatestRelease(ctx, repo)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("failed to fetch github latest release: %v", err)})
		return
	}

	assets := make([]proxyAsset, 0, len(release.Assets))
	for _, a := range release.Assets {
		assets = append(assets, proxyAsset{Name: a.Name, Size: a.Size, DownloadURL: a.BrowserDownloadURL, Digest: a.Digest})
	}
	writeJSON(w, http.StatusOK, proxyLatestResponse{
		Repo:        repo,
		TagName:     strings.TrimSpace(release.TagName),
		ReleaseName: strings.TrimSpace(release.Name),
		HTMLURL:     strings.TrimSpace(release.HTMLURL),
		PublishedAt: strings.TrimSpace(release.PublishedAt),
		Assets:      assets,
	})
}

func ProbeProxyDownloadHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, err := authenticateProbeProxyRequest(r); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}

	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if rawURL == "" {
		rawURL = strings.TrimSpace(r.Header.Get("X-CloudHelper-Download-URL"))
	}
	if rawURL == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url query parameter is required"})
		return
	}
	targetURL, err := parseProbeProxyDownloadURL(rawURL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid download url"})
		return
	}
	if r.Header.Get("X-CloudHelper-Download-Cache") == "1" {
		probeAssetCache.serve(w, r, targetURL.String())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	proxyReq, err := newProbeProxyDownloadRequest(ctx, targetURL.String())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	proxyReq.Header.Set("User-Agent", "cloudhelper-probe-proxy-download")
	proxyReq.Header.Set("Accept", "application/octet-stream")
	proxyReq.Header.Set("Accept-Encoding", "identity")
	if value := r.Header.Get("If-Range"); value != "" {
		proxyReq.Header.Set("If-Range", value)
	}
	if rangeHeader := strings.TrimSpace(r.Header.Get("Range")); rangeHeader != "" {
		proxyReq.Header.Set("Range", rangeHeader)
	}
	resp, err := doProbeProxyDownloadWithRetry(proxyReq)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("proxy download failed: %v", err)})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		w.Header().Set("Content-Range", resp.Header.Get("Content-Range"))
		w.WriteHeader(resp.StatusCode)
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		status := resp.StatusCode
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		if value := resp.Header.Get("Retry-After"); value != "" {
			w.Header().Set("Retry-After", value)
		}
		writeJSON(w, status, map[string]string{"error": fmt.Sprintf("upstream status=%d body=%s", resp.StatusCode, strings.TrimSpace(string(body)))})
		return
	}

	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	fileName := sanitizeFilename(path.Base(strings.TrimSpace(targetURL.Path)))
	if fileName != "" {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, fileName))
	}
	w.Header().Set("Content-Type", contentType)
	if cl := strings.TrimSpace(resp.Header.Get("Content-Length")); cl != "" {
		w.Header().Set("Content-Length", cl)
	}
	if cr := strings.TrimSpace(resp.Header.Get("Content-Range")); cr != "" {
		w.Header().Set("Content-Range", cr)
	}
	if ar := strings.TrimSpace(resp.Header.Get("Accept-Ranges")); ar != "" {
		w.Header().Set("Accept-Ranges", ar)
	}
	if etag := strings.TrimSpace(resp.Header.Get("ETag")); etag != "" {
		w.Header().Set("ETag", etag)
	}
	if value := resp.Header.Get("Last-Modified"); value != "" {
		w.Header().Set("Last-Modified", value)
	}
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)
	if err := streamProbeProxyDownload(w, proxyReq, resp); err != nil {
		// Abort instead of writing a successful chunk terminator for an incomplete asset.
		panic(http.ErrAbortHandler)
	}
}

func ProbeProxyInstallScriptHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	nodeID := normalizeProbeNodeID(r.URL.Query().Get("node_id"))
	secret := strings.TrimSpace(r.URL.Query().Get("secret"))
	if nodeID == "" || secret == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "node_id and secret query parameters are required"})
		return
	}
	storedSecret, ok := resolveProbeSecret(nodeID)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "probe secret is not configured for node"})
		return
	}
	if !hmac.Equal([]byte(storedSecret), []byte(secret)) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid probe secret"})
		return
	}

	if node, found := getProbeNodeByID(nodeID); found && normalizeProbeNodeKind(node.NodeKind) == probeNodeKindAsus56UV2 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "路由器插件类型使用原厂系统JFFS插件，不能安装普通Probe程序"})
		return
	}
	target := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("target")))
	script := probeNodeInstallScriptLinux
	contentType := "text/x-shellscript; charset=utf-8"
	if target == "windows" {
		script = probeNodeInstallScriptWindows
		contentType = "text/plain; charset=utf-8"
	}
	if strings.TrimSpace(script) == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "probe install script is not embedded"})
		return
	}

	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, script)
}

func ProbeProxyRouterInstallScriptHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	nodeID := normalizeProbeNodeID(r.URL.Query().Get("node_id"))
	secret := strings.TrimSpace(r.URL.Query().Get("secret"))
	if nodeID == "" || secret == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "node_id and secret query parameters are required"})
		return
	}
	storedSecret, ok := resolveProbeSecret(nodeID)
	if !ok || !hmac.Equal([]byte(storedSecret), []byte(secret)) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid probe secret"})
		return
	}
	node, ok := getProbeNodeByID(nodeID)
	if !ok || normalizeProbeNodeKind(node.NodeKind) != probeNodeKindLinuxRouter {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "node must use node_kind linux_router"})
		return
	}
	if strings.TrimSpace(probeRouterInstallScriptLinux) == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "router probe install script is not embedded"})
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, probeRouterInstallScriptLinux)
}

func dispatchUpgradeToProbe(node probeNodeRecord, controllerBaseURL string) (probeUpgradeDispatchResult, error) {
	nodeID := normalizeProbeNodeID(strconv.Itoa(node.NodeNo))
	asus := normalizeProbeNodeKind(node.NodeKind) == probeNodeKindAsus56UV2
	if asus {
		probeRuntimeStore.mu.RLock()
		supported := probeRuntimeStore.data[nodeID].RouterPluginUpgrade
		probeRuntimeStore.mu.RUnlock()
		if !supported {
			return probeUpgradeDispatchResult{}, fmt.Errorf("当前JFFS插件不支持在线升级，请先安装支持在线升级的新版插件包")
		}
	}
	session, ok := getProbeSession(nodeID)
	if !ok {
		return probeUpgradeDispatchResult{}, fmt.Errorf("probe is offline")
	}

	mode := "proxy"
	if node.DirectConnect {
		mode = "direct"
	}
	repo := releaseRepo()
	timestamp := time.Now().UTC().Format(time.RFC3339)
	cmd := probeUpgradeCommand{
		Type:              "upgrade",
		Mode:              mode,
		ReleaseRepo:       repo,
		ControllerBaseURL: controllerBaseURL,
		Timestamp:         timestamp,
	}
	if asus {
		cmd.BuildKind = "asus_jffs"
	}
	if err := session.writeJSON(cmd); err != nil {
		unregisterProbeSession(nodeID, session)
		return probeUpgradeDispatchResult{}, err
	}

	modeLabel := "主控代理"
	if mode == "direct" {
		modeLabel = "直连"
	}
	return probeUpgradeDispatchResult{
		OK:            true,
		NodeID:        nodeID,
		NodeNo:        node.NodeNo,
		NodeName:      strings.TrimSpace(node.NodeName),
		TargetSystem:  normalizeProbeTargetSystem(node.TargetSystem),
		DirectConnect: node.DirectConnect,
		Mode:          mode,
		Repo:          repo,
		Message:       fmt.Sprintf("upgrade command dispatched (%s)", modeLabel),
		Timestamp:     timestamp,
	}, nil
}

func dispatchProbeLocalConsoleControl(node probeNodeRecord) (bool, error) {
	if normalizeProbeNodeKind(node.NodeKind) == probeNodeKindAsus56UV2 {
		return false, nil // Managed by the native ASUS authenticated UI.
	}
	nodeID := normalizeProbeNodeID(strconv.Itoa(node.NodeNo))
	if nodeID == "" {
		return false, fmt.Errorf("node_id is required")
	}
	session, ok := getProbeSession(nodeID)
	if !ok {
		return false, nil
	}
	cmd := probeLocalConsoleControlCommand{
		Type:         "local_console_control",
		LocalConsole: node.LocalConsoleEnabled,
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
	}
	if err := session.writeJSON(cmd); err != nil {
		unregisterProbeSession(nodeID, session)
		return true, err
	}
	return true, nil
}

func fetchProbeLogsFromNode(nodeID string, lines int, sinceMinutes int, minLevel string) (probeLogsResultMessage, error) {
	normalizedID := normalizeProbeNodeID(nodeID)
	if normalizedID == "" {
		return probeLogsResultMessage{}, fmt.Errorf("node_id is required")
	}

	session, ok := getProbeSession(normalizedID)
	if !ok {
		return probeLogsResultMessage{}, fmt.Errorf("probe is offline")
	}

	safeLines := normalizeAdminLogLines(strconv.Itoa(lines))
	safeSinceMinutes := normalizeAdminSinceMinutes(strconv.Itoa(sinceMinutes))
	normalizedMinLevel := strings.TrimSpace(minLevel)
	requestID := newProbeLogRequestID(normalizedID)
	waiter := make(chan probeLogsResultMessage, 1)

	probeLogWaiters.mu.Lock()
	probeLogWaiters.data[requestID] = waiter
	probeLogWaiters.mu.Unlock()
	defer func() {
		probeLogWaiters.mu.Lock()
		delete(probeLogWaiters.data, requestID)
		probeLogWaiters.mu.Unlock()
	}()

	cmd := probeLogsCommand{
		Type:         "logs_get",
		RequestID:    requestID,
		Lines:        safeLines,
		SinceMinutes: safeSinceMinutes,
		MinLevel:     normalizedMinLevel,
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
	}
	if err := session.writeJSON(cmd); err != nil {
		unregisterProbeSession(normalizedID, session)
		return probeLogsResultMessage{}, err
	}

	timer := time.NewTimer(25 * time.Second)
	defer timer.Stop()

	select {
	case result := <-waiter:
		if strings.TrimSpace(result.NodeID) == "" {
			result.NodeID = normalizedID
		}
		if strings.TrimSpace(result.MinLevel) == "" {
			result.MinLevel = normalizedMinLevel
		}
		if !result.OK {
			errMsg := strings.TrimSpace(result.Error)
			if errMsg == "" {
				errMsg = "probe log fetch failed"
			}
			return result, errors.New(errMsg)
		}
		return result, nil
	case <-timer.C:
		return probeLogsResultMessage{}, fmt.Errorf("probe log fetch timeout")
	}
}

func consumeProbeLogsResult(result probeLogsResultMessage) {
	requestID := strings.TrimSpace(result.RequestID)
	if requestID == "" {
		return
	}
	probeLogWaiters.mu.Lock()
	waiter, ok := probeLogWaiters.data[requestID]
	if ok {
		delete(probeLogWaiters.data, requestID)
	}
	probeLogWaiters.mu.Unlock()
	if !ok {
		return
	}
	select {
	case waiter <- result:
	default:
	}
}

func dispatchProbeNetworkMonitor(nodeID string, targets []string, count int, timeoutMS int) (probeNetworkMonitorResultMessage, error) {
	normalizedID := normalizeProbeNodeID(nodeID)
	if normalizedID == "" {
		return probeNetworkMonitorResultMessage{}, fmt.Errorf("node_id is required")
	}
	normalizedTargets, err := normalizeProbeNetworkMonitorTargets(targets)
	if err != nil {
		return probeNetworkMonitorResultMessage{}, err
	}
	safeCount := normalizeProbeNetworkMonitorCount(count)
	safeTimeoutMS := normalizeProbeNetworkMonitorTimeoutMS(timeoutMS)

	session, ok := getProbeSession(normalizedID)
	if !ok {
		return probeNetworkMonitorResultMessage{}, fmt.Errorf("probe is offline")
	}

	requestID := newProbeNetworkMonitorRequestID(normalizedID)
	waiter := make(chan probeNetworkMonitorResultMessage, 1)

	probeNetworkMonitorWaiters.mu.Lock()
	probeNetworkMonitorWaiters.data[requestID] = waiter
	probeNetworkMonitorWaiters.mu.Unlock()
	defer func() {
		probeNetworkMonitorWaiters.mu.Lock()
		delete(probeNetworkMonitorWaiters.data, requestID)
		probeNetworkMonitorWaiters.mu.Unlock()
	}()

	cmd := probeNetworkMonitorCommand{
		Type:      "network_monitor_test",
		RequestID: requestID,
		Targets:   normalizedTargets,
		Count:     safeCount,
		TimeoutMS: safeTimeoutMS,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	if err := session.writeJSON(cmd); err != nil {
		unregisterProbeSession(normalizedID, session)
		return probeNetworkMonitorResultMessage{}, err
	}

	waitTimeout := time.Duration((safeTimeoutMS*safeCount*len(normalizedTargets))/1000+12) * time.Second
	if waitTimeout < 20*time.Second {
		waitTimeout = 20 * time.Second
	}
	if waitTimeout > 2*time.Minute {
		waitTimeout = 2 * time.Minute
	}
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()

	select {
	case result := <-waiter:
		if strings.TrimSpace(result.NodeID) == "" {
			result.NodeID = normalizedID
		}
		if !result.OK {
			errMsg := strings.TrimSpace(result.Error)
			if errMsg == "" {
				errMsg = "probe network monitor failed"
			}
			return result, errors.New(errMsg)
		}
		return result, nil
	case <-timer.C:
		return probeNetworkMonitorResultMessage{}, fmt.Errorf("probe network monitor timeout")
	}
}

func consumeProbeNetworkMonitorResult(result probeNetworkMonitorResultMessage) {
	requestID := strings.TrimSpace(result.RequestID)
	normalizedNodeID := normalizeProbeNodeID(result.NodeID)
	if normalizedNodeID != "" && ProbeStore != nil {
		ProbeStore.mu.RLock()
		nodeNo, nodeName := nodeNameByNodeIDLocked(normalizedNodeID)
		taskID := strings.TrimSpace(result.TaskID)
		ProbeStore.mu.RUnlock()

		if _, err := appendProbeNetworkMonitorResult(probeNetworkMonitorResultRecord{
			TaskID:     taskID,
			NodeID:     normalizedNodeID,
			NodeNo:     nodeNo,
			NodeName:   nodeName,
			OK:         result.OK,
			Count:      result.Count,
			TimeoutMS:  result.TimeoutMS,
			CycleSec:   result.CycleSec,
			Results:    result.Results,
			Error:      strings.TrimSpace(result.Error),
			StartedAt:  strings.TrimSpace(result.StartedAt),
			FinishedAt: strings.TrimSpace(result.FinishedAt),
			Timestamp:  strings.TrimSpace(result.Timestamp),
		}); err != nil {
			logControllerWarnf("failed to persist network monitor result: %v", err)
		}
	}
	if requestID != "" {
		probeNetworkMonitorWaiters.mu.Lock()
		waiter, ok := probeNetworkMonitorWaiters.data[requestID]
		if ok {
			delete(probeNetworkMonitorWaiters.data, requestID)
		}
		probeNetworkMonitorWaiters.mu.Unlock()
		if !ok {
			return
		}
		select {
		case waiter <- result:
		default:
		}
	}
}

func dispatchProbeNetworkMonitorTasks(nodeID string, tasks []probeNetworkMonitorTaskRecord) error {
	normalizedID := normalizeProbeNodeID(nodeID)
	if normalizedID == "" {
		return fmt.Errorf("node_id is required")
	}
	session, ok := getProbeSession(normalizedID)
	if !ok {
		return fmt.Errorf("probe is offline")
	}
	cmd := probeNetworkMonitorCommand{
		Type:      "network_monitor_tasks",
		Tasks:     tasks,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	if err := session.writeJSON(cmd); err != nil {
		unregisterProbeSession(normalizedID, session)
		return err
	}
	return nil
}

func dispatchProbeNetworkMonitorTasksForNode(nodeID string) {
	if ProbeStore == nil {
		return
	}
	normalizedID := normalizeProbeNodeID(nodeID)
	if normalizedID == "" {
		return
	}
	ProbeStore.mu.RLock()
	tasks := probeNetworkMonitorTasksForNodeLocked(normalizedID)
	ProbeStore.mu.RUnlock()
	if err := dispatchProbeNetworkMonitorTasks(normalizedID, tasks); err != nil {
		logControllerWarnf("failed to dispatch network monitor tasks: node=%s err=%v", normalizedID, err)
	}
}

func newProbeRouteProbeRequestID(nodeID string) string {
	seq := probeRouteProbeRequestSeq.Add(1)
	return fmt.Sprintf("rp-%s-%d-%d", normalizeProbeNodeID(nodeID), time.Now().UTC().UnixNano(), seq)
}

func dispatchProbeRouteProbeTasks(nodeID string, tasks []probeRouteProbeTaskRecord) error {
	normalizedID := normalizeProbeNodeID(nodeID)
	if normalizedID == "" {
		return fmt.Errorf("node_id is required")
	}
	session, ok := getProbeSession(normalizedID)
	if !ok {
		return fmt.Errorf("probe is offline")
	}
	cmd := probeRouteProbeCommand{
		Type:            "route_probe_tasks",
		RouteProbeTasks: tasks,
		Timestamp:       time.Now().UTC().Format(time.RFC3339),
	}
	if err := session.writeJSON(cmd); err != nil {
		unregisterProbeSession(normalizedID, session)
		return err
	}
	return nil
}

func dispatchProbeRouteProbeTasksForNode(nodeID string) {
	if ProbeStore == nil {
		return
	}
	normalizedID := normalizeProbeNodeID(nodeID)
	if normalizedID == "" {
		return
	}
	ProbeStore.mu.RLock()
	tasks := probeRouteProbeTasksForNodeLocked(normalizedID)
	ProbeStore.mu.RUnlock()
	if err := dispatchProbeRouteProbeTasks(normalizedID, tasks); err != nil {
		logControllerWarnf("failed to dispatch route probe tasks: node=%s err=%v", normalizedID, err)
	}
}

func dispatchProbeRouteProbeTest(nodeID string, taskID string, target string, maxHops int, timeoutMS int) (probeRouteProbeResultRecord, error) {
	normalizedID := normalizeProbeNodeID(nodeID)
	if normalizedID == "" {
		return probeRouteProbeResultRecord{}, fmt.Errorf("node_id is required")
	}
	cleanTarget, err := normalizeProbeRouteProbeTarget(target)
	if err != nil {
		return probeRouteProbeResultRecord{}, err
	}
	safeMaxHops := normalizeProbeRouteProbeMaxHops(maxHops)
	safeTimeoutMS := normalizeProbeRouteProbeTimeoutMS(timeoutMS)

	session, ok := getProbeSession(normalizedID)
	if !ok {
		return probeRouteProbeResultRecord{}, fmt.Errorf("probe is offline")
	}

	requestID := newProbeRouteProbeRequestID(normalizedID)
	waiter := make(chan probeRouteProbeResultRecord, 1)
	probeRouteProbeWaiters.mu.Lock()
	probeRouteProbeWaiters.data[requestID] = waiter
	probeRouteProbeWaiters.mu.Unlock()
	defer func() {
		probeRouteProbeWaiters.mu.Lock()
		delete(probeRouteProbeWaiters.data, requestID)
		probeRouteProbeWaiters.mu.Unlock()
	}()

	cmd := probeRouteProbeCommand{
		Type:      "route_probe_test",
		RequestID: requestID,
		TaskID:    strings.TrimSpace(taskID),
		Target:    cleanTarget,
		MaxHops:   safeMaxHops,
		TimeoutMS: safeTimeoutMS,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	if err := session.writeJSON(cmd); err != nil {
		unregisterProbeSession(normalizedID, session)
		return probeRouteProbeResultRecord{}, err
	}

	waitTimeout := time.Duration(safeMaxHops*safeTimeoutMS*2)*time.Millisecond + 18*time.Second
	if waitTimeout < 25*time.Second {
		waitTimeout = 25 * time.Second
	}
	if waitTimeout > 90*time.Second {
		waitTimeout = 90 * time.Second
	}
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()

	select {
	case record := <-waiter:
		return record, nil
	case <-timer.C:
		return probeRouteProbeResultRecord{}, fmt.Errorf("probe route probe timeout")
	}
}

func consumeProbeRouteProbeResult(result probeRouteProbeResultMessage) {
	requestID := strings.TrimSpace(result.RequestID)
	normalizedNodeID := normalizeProbeNodeID(result.NodeID)
	var saved probeRouteProbeResultRecord
	if normalizedNodeID != "" && ProbeStore != nil {
		ProbeStore.mu.RLock()
		nodeNo, nodeName := nodeNameByNodeIDLocked(normalizedNodeID)
		ProbeStore.mu.RUnlock()

		rec, err := appendProbeRouteProbeResult(probeRouteProbeResultRecord{
			TaskID:         strings.TrimSpace(result.TaskID),
			NodeID:         normalizedNodeID,
			NodeNo:         nodeNo,
			NodeName:       nodeName,
			Target:         strings.TrimSpace(result.Target),
			ResolvedIP:     strings.TrimSpace(result.ResolvedIP),
			IPFamily:       strings.TrimSpace(result.IPFamily),
			Method:         strings.TrimSpace(result.Method),
			Reached:        result.Reached,
			HopCount:       result.HopCount,
			TotalLatencyMS: result.TotalLatencyMS,
			Hops:           result.Hops,
			OK:             result.OK,
			Error:          strings.TrimSpace(result.Error),
			MaxHops:        result.MaxHops,
			TimeoutMS:      result.TimeoutMS,
			CycleSec:       result.CycleSec,
			StartedAt:      strings.TrimSpace(result.StartedAt),
			FinishedAt:     strings.TrimSpace(result.FinishedAt),
			Timestamp:      strings.TrimSpace(result.Timestamp),
		})
		if err != nil {
			logControllerWarnf("failed to persist route probe result: %v", err)
		}
		saved = rec
	}
	if requestID != "" {
		probeRouteProbeWaiters.mu.Lock()
		waiter, ok := probeRouteProbeWaiters.data[requestID]
		if ok {
			delete(probeRouteProbeWaiters.data, requestID)
		}
		probeRouteProbeWaiters.mu.Unlock()
		if !ok {
			return
		}
		select {
		case waiter <- saved:
		default:
		}
	}
}

func dispatchProbeShellExec(nodeID string, command string, timeoutSec int) (probeShellExecResultMessage, error) {
	normalizedID := normalizeProbeNodeID(nodeID)
	if normalizedID == "" {
		return probeShellExecResultMessage{}, fmt.Errorf("node_id is required")
	}
	commandText := strings.TrimSpace(command)
	if commandText == "" {
		return probeShellExecResultMessage{}, fmt.Errorf("command is required")
	}

	safeTimeoutSec := normalizeProbeShellExecTimeoutSec(timeoutSec)
	session, ok := getProbeSession(normalizedID)
	if !ok {
		return probeShellExecResultMessage{}, fmt.Errorf("probe is offline")
	}

	requestID := newProbeShellExecRequestID(normalizedID)
	waiter := make(chan probeShellExecResultMessage, 1)

	probeShellExecWaiters.mu.Lock()
	probeShellExecWaiters.data[requestID] = waiter
	probeShellExecWaiters.mu.Unlock()
	defer func() {
		probeShellExecWaiters.mu.Lock()
		delete(probeShellExecWaiters.data, requestID)
		probeShellExecWaiters.mu.Unlock()
	}()

	cmd := probeShellExecCommand{
		Type:       "shell_exec",
		RequestID:  requestID,
		Command:    commandText,
		TimeoutSec: safeTimeoutSec,
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
	}
	if err := session.writeJSON(cmd); err != nil {
		unregisterProbeSession(normalizedID, session)
		return probeShellExecResultMessage{}, err
	}

	timer := time.NewTimer(time.Duration(safeTimeoutSec+8) * time.Second)
	defer timer.Stop()

	select {
	case result := <-waiter:
		if strings.TrimSpace(result.NodeID) == "" {
			result.NodeID = normalizedID
		}
		if !result.OK {
			errMsg := strings.TrimSpace(result.Error)
			if errMsg == "" {
				errMsg = "probe shell command failed"
			}
			return result, errors.New(errMsg)
		}
		return result, nil
	case <-timer.C:
		return probeShellExecResultMessage{}, fmt.Errorf("probe shell exec timeout")
	}
}

func consumeProbeShellExecResult(result probeShellExecResultMessage) {
	requestID := strings.TrimSpace(result.RequestID)
	if requestID == "" {
		return
	}
	probeShellExecWaiters.mu.Lock()
	waiter, ok := probeShellExecWaiters.data[requestID]
	if ok {
		delete(probeShellExecWaiters.data, requestID)
	}
	probeShellExecWaiters.mu.Unlock()
	if !ok {
		return
	}
	select {
	case waiter <- result:
	default:
	}
}

func dispatchProbeShellSessionControl(nodeID string, action string, sessionID string, command string, timeoutSec int, cursor int64) (probeShellSessionResultMessage, error) {
	normalizedID := normalizeProbeNodeID(nodeID)
	if normalizedID == "" {
		return probeShellSessionResultMessage{}, fmt.Errorf("node_id is required")
	}
	normalizedAction := normalizeProbeShellSessionAction(action)
	if normalizedAction == "" {
		return probeShellSessionResultMessage{}, fmt.Errorf("invalid action")
	}

	normalizedSessionID := strings.TrimSpace(sessionID)
	commandText := command
	if normalizedAction == "exec" || normalizedAction == "input" {
		if strings.TrimSpace(commandText) == "" {
			return probeShellSessionResultMessage{}, fmt.Errorf("command is required")
		}
		if normalizedSessionID == "" {
			return probeShellSessionResultMessage{}, fmt.Errorf("session_id is required")
		}
	}
	if (normalizedAction == "stop" || normalizedAction == "read") && normalizedSessionID == "" {
		return probeShellSessionResultMessage{}, fmt.Errorf("session_id is required")
	}

	safeTimeoutSec := normalizeProbeShellExecTimeoutSec(timeoutSec)
	if normalizedAction != "exec" {
		safeTimeoutSec = 0
	}

	session, ok := getProbeSession(normalizedID)
	if !ok {
		return probeShellSessionResultMessage{}, fmt.Errorf("probe is offline")
	}

	requestID := newProbeShellSessionRequestID(normalizedID)
	waiter := make(chan probeShellSessionResultMessage, 1)

	probeShellSessionWaiters.mu.Lock()
	probeShellSessionWaiters.data[requestID] = waiter
	probeShellSessionWaiters.mu.Unlock()
	defer func() {
		probeShellSessionWaiters.mu.Lock()
		delete(probeShellSessionWaiters.data, requestID)
		probeShellSessionWaiters.mu.Unlock()
	}()

	cmd := probeShellSessionControlCommand{
		Type:       "shell_session_control",
		RequestID:  requestID,
		Action:     normalizedAction,
		SessionID:  normalizedSessionID,
		Command:    commandText,
		Cursor:     cursor,
		TimeoutSec: safeTimeoutSec,
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
	}
	if normalizedAction != "exec" && normalizedAction != "input" {
		cmd.Command = ""
	}

	if err := session.writeJSON(cmd); err != nil {
		unregisterProbeSession(normalizedID, session)
		return probeShellSessionResultMessage{}, err
	}

	waitTimeout := 20 * time.Second
	if normalizedAction == "start" {
		waitTimeout = 25 * time.Second
	}
	if normalizedAction == "exec" {
		waitTimeout = time.Duration(safeTimeoutSec+8) * time.Second
	}
	if normalizedAction == "stop" {
		waitTimeout = 10 * time.Second
	}
	if normalizedAction == "input" || normalizedAction == "read" {
		waitTimeout = 8 * time.Second
	}
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()

	select {
	case result := <-waiter:
		if strings.TrimSpace(result.NodeID) == "" {
			result.NodeID = normalizedID
		}
		if !result.OK {
			errMsg := strings.TrimSpace(result.Error)
			if errMsg == "" {
				errMsg = "probe shell session control failed"
			}
			return result, errors.New(errMsg)
		}
		return result, nil
	case <-timer.C:
		if normalizedAction == "stop" {
			return probeShellSessionResultMessage{
				Type:      "shell_session_result",
				RequestID: requestID,
				NodeID:    normalizedID,
				SessionID: normalizedSessionID,
				Action:    "stop",
				OK:        true,
				Message:   "stop command dispatched, but probe ack timed out",
				Timestamp: time.Now().UTC().Format(time.RFC3339),
			}, nil
		}
		return probeShellSessionResultMessage{}, fmt.Errorf("probe shell session timeout (action=%s)", normalizedAction)
	}
}

func consumeProbeShellSessionResult(result probeShellSessionResultMessage) {
	requestID := strings.TrimSpace(result.RequestID)
	if requestID == "" {
		return
	}
	probeShellSessionWaiters.mu.Lock()
	waiter, ok := probeShellSessionWaiters.data[requestID]
	if ok {
		delete(probeShellSessionWaiters.data, requestID)
	}
	probeShellSessionWaiters.mu.Unlock()
	if !ok {
		return
	}
	select {
	case waiter <- result:
	default:
	}
}

func newProbeLogRequestID(nodeID string) string {
	seq := probeLogRequestSeq.Add(1)
	return fmt.Sprintf("probe-log-%s-%d-%d", normalizeProbeNodeID(nodeID), time.Now().UnixNano(), seq)
}

func newProbeNetworkMonitorRequestID(nodeID string) string {
	seq := probeNetworkMonitorRequestSeq.Add(1)
	return fmt.Sprintf("probe-network-monitor-%s-%d-%d", normalizeProbeNodeID(nodeID), time.Now().UnixNano(), seq)
}

func newProbeShellExecRequestID(nodeID string) string {
	seq := probeShellExecRequestSeq.Add(1)
	return fmt.Sprintf("probe-shell-%s-%d-%d", normalizeProbeNodeID(nodeID), time.Now().UnixNano(), seq)
}

func newProbeShellSessionRequestID(nodeID string) string {
	seq := probeShellSessionRequestSeq.Add(1)
	return fmt.Sprintf("probe-shell-session-%s-%d-%d", normalizeProbeNodeID(nodeID), time.Now().UnixNano(), seq)
}

func normalizeProbeShellExecTimeoutSec(raw int) int {
	if raw <= 0 {
		return 30
	}
	if raw > 300 {
		return 300
	}
	return raw
}

func normalizeProbeShellSessionAction(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "start":
		return "start"
	case "exec":
		return "exec"
	case "input":
		return "input"
	case "read":
		return "read"
	case "stop":
		return "stop"
	default:
		return ""
	}
}

func getProbeNodeByID(nodeID string) (probeNodeRecord, bool) {
	ProbeStore.mu.RLock()
	defer ProbeStore.mu.RUnlock()
	for _, node := range loadProbeNodesLocked() {
		if normalizeProbeNodeID(strconv.Itoa(node.NodeNo)) == nodeID {
			return node, true
		}
	}
	return probeNodeRecord{}, false
}

func controllerBaseURLFromRequest(r *http.Request) string {
	scheme := "http"
	if isHTTPSRequest(r) {
		scheme = "https"
	}
	host := strings.TrimSpace(r.Host)
	if host == "" {
		host = "127.0.0.1:15030"
	}
	return scheme + "://" + host
}

func authenticateProbeRequest(r *http.Request) (string, error) {
	if id, ok := r.Context().Value(authenticatedDirectProbeKey{}).(string); ok && id != "" {
		return id, nil
	}
	nodeID := normalizeProbeNodeID(r.Header.Get("X-Probe-Node-Id"))
	challenge := strings.TrimSpace(r.Header.Get("X-Probe-Rand"))
	signature := strings.TrimSpace(r.Header.Get("X-Probe-Signature"))

	if nodeID == "" || challenge == "" || signature == "" {
		return "", fmt.Errorf("missing probe auth headers")
	}
	secret, ok := resolveProbeSecret(nodeID)
	if !ok {
		return "", fmt.Errorf("probe secret is not configured for node")
	}
	requestTarget := r.URL.EscapedPath()
	if strings.TrimSpace(r.URL.RawQuery) != "" {
		requestTarget += "?" + r.URL.RawQuery
	}
	if !verifyProbeConnectHMAC(secret, nodeID, challenge, r.Method, requestTarget, signature) {
		return "", fmt.Errorf("invalid probe signature")
	}
	if err := verifyAndConsumeProbeAuthChallenge(nodeID, challenge, time.Now()); err != nil {
		return "", err
	}
	return nodeID, nil
}

func authenticateProbeProxyRequest(r *http.Request) (string, error) {
	if id, ok := r.Context().Value(authenticatedDirectProbeKey{}).(string); ok && id != "" {
		return id, nil
	}
	queryNodeID := normalizeProbeNodeID(r.URL.Query().Get("node_id"))
	querySecret := strings.TrimSpace(r.URL.Query().Get("secret"))
	if queryNodeID != "" || querySecret != "" {
		if !probeLegacyQueryAuthAllowed() {
			return "", fmt.Errorf("query parameter probe authentication is disabled")
		}
		if queryNodeID == "" || querySecret == "" {
			return "", fmt.Errorf("node_id and secret query parameters are required")
		}
		storedSecret, ok := resolveProbeSecret(queryNodeID)
		if !ok {
			return "", fmt.Errorf("probe secret is not configured for node")
		}
		if !hmac.Equal([]byte(storedSecret), []byte(querySecret)) {
			return "", fmt.Errorf("invalid probe secret")
		}
		return queryNodeID, nil
	}
	return authenticateProbeRequest(r)
}

func probeLegacyQueryAuthAllowed() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("PROBE_ALLOW_LEGACY_QUERY_AUTH"))) {
	case "0", "false", "no", "off", "disable", "disabled":
		return false
	default:
		return true
	}
}

func resolveProbeSecret(nodeID string) (string, bool) {
	if ProbeStore == nil {
		return "", false
	}

	normalized := normalizeProbeNodeID(nodeID)
	ProbeStore.mu.RLock()
	secrets := loadProbeSecretsLocked()
	v, ok := secrets[normalized]
	ProbeStore.mu.RUnlock()
	if !ok || strings.TrimSpace(v) == "" {
		return "", false
	}
	return strings.TrimSpace(v), true
}

func verifyProbeConnectHMAC(secret, nodeID, challenge, method, requestPath, signatureHex string) bool {
	mac := hmac.New(sha256.New, []byte(secret))
	canonical := strings.Join([]string{
		strings.TrimSpace(nodeID),
		strings.TrimSpace(challenge),
		strings.ToUpper(strings.TrimSpace(method)),
		strings.TrimSpace(requestPath),
	}, "\n")
	_, _ = mac.Write([]byte(canonical))
	expected := mac.Sum(nil)
	provided, err := hex.DecodeString(strings.TrimSpace(signatureHex))
	if err != nil {
		return false
	}
	return hmac.Equal(expected, provided)
}
