package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	probeNetworkMonitorProtocolICMP = "icmp"
	probeNetworkMonitorProtocolTCP  = "tcp"
	probeNetworkMonitorProtocolUDP  = "udp"
	probeNetworkMonitorProtocolHTTP = "http"
)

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

type probeNetworkMonitorTaskPayload struct {
	ID        string   `json:"id"`
	Name      string   `json:"name,omitempty"`
	Protocol  string   `json:"protocol,omitempty"`
	NodeIDs   []string `json:"node_ids,omitempty"`
	Targets   []string `json:"targets"`
	Count     int      `json:"count"`
	TimeoutMS int      `json:"timeout_ms"`
	CycleSec  int      `json:"cycle_sec"`
	Enabled   bool     `json:"enabled"`
	CreatedAt string   `json:"created_at,omitempty"`
	UpdatedAt string   `json:"updated_at,omitempty"`
}

type probeNetworkMonitorResultPayload struct {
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
	Timestamp  string                            `json:"timestamp"`
}

// A comparison/assignment is required: "time 0ms" in Linux packet-loss
// statistics is the command duration, not an echo reply's round-trip time.
var probeNetworkMonitorRTTPattern = regexp.MustCompile(`(?i)(?:time|时间|平均|avg)\s*[=<>：:]\s*([0-9]+(?:[.,][0-9]+)?)\s*ms`)

type probeNetworkMonitorRunnerEntry struct {
	cancel context.CancelFunc
	sig    string
	stream net.Conn
}

var probeNetworkMonitorTaskState = struct {
	mu      sync.Mutex
	runners map[string]probeNetworkMonitorRunnerEntry
}{runners: make(map[string]probeNetworkMonitorRunnerEntry)}

func probeNetworkMonitorTaskSignature(task probeNetworkMonitorTaskPayload) string {
	return fmt.Sprintf("%s|%s|%d|%d|%d|%t", normalizeProbeNetworkMonitorProtocol(task.Protocol), strings.Join(task.Targets, ","), task.Count, task.TimeoutMS, task.CycleSec, task.Enabled)
}

func probeNetworkMonitorInitialStagger(taskID string) time.Duration {
	if !strings.HasPrefix(strings.TrimSpace(taskID), "mesh:") {
		return 0
	}
	var hash uint32 = 2166136261
	for i := 0; i < len(taskID); i++ {
		hash ^= uint32(taskID[i])
		hash *= 16777619
	}
	return time.Duration(hash%4000) * time.Millisecond
}

func applyProbeNetworkMonitorTasks(cmd probeControlMessage, identity nodeIdentity, stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex) {
	active := make(map[string]bool)
	for _, task := range normalizeProbeNetworkMonitorTasks(cmd.NetworkMonitorTasks) {
		active[task.ID] = true
		startProbeNetworkMonitorTask(task, identity, stream, encoder, writeMu)
	}

	probeNetworkMonitorTaskState.mu.Lock()
	for id, entry := range probeNetworkMonitorTaskState.runners {
		if active[id] {
			continue
		}
		entry.cancel()
		delete(probeNetworkMonitorTaskState.runners, id)
	}
	probeNetworkMonitorTaskState.mu.Unlock()
}

func startProbeNetworkMonitorTask(task probeNetworkMonitorTaskPayload, identity nodeIdentity, stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex) {
	if strings.TrimSpace(task.ID) == "" || !task.Enabled {
		return
	}
	sig := probeNetworkMonitorTaskSignature(task)
	probeNetworkMonitorTaskState.mu.Lock()
	if existing, ok := probeNetworkMonitorTaskState.runners[task.ID]; ok {
		if existing.sig == sig && existing.stream == stream {
			probeNetworkMonitorTaskState.mu.Unlock()
			return
		}
		existing.cancel()
		delete(probeNetworkMonitorTaskState.runners, task.ID)
	}
	ctx, cancel := context.WithCancel(context.Background())
	probeNetworkMonitorTaskState.runners[task.ID] = probeNetworkMonitorRunnerEntry{
		cancel: cancel,
		sig:    sig,
		stream: stream,
	}
	probeNetworkMonitorTaskState.mu.Unlock()

	go func() {
		if stagger := probeNetworkMonitorInitialStagger(task.ID); stagger > 0 {
			timer := time.NewTimer(stagger)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if !runProbeNetworkMonitorTaskOnce(ctx, task, identity, stream, encoder, writeMu) {
			return
		}
		ticker := time.NewTicker(time.Duration(task.CycleSec) * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !runProbeNetworkMonitorTaskOnce(ctx, task, identity, stream, encoder, writeMu) {
					return
				}
			}
		}
	}()
}

func runProbeNetworkMonitorTaskOnce(ctx context.Context, task probeNetworkMonitorTaskPayload, identity nodeIdentity, stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex) bool {
	select {
	case <-ctx.Done():
		return false
	default:
	}
	startedAt := time.Now().UTC()
	payload := runProbeNetworkMonitorTargetsWithProtocol(task.Protocol, task.Targets, task.Count, task.TimeoutMS, identity)
	payload.TaskID = strings.TrimSpace(task.ID)
	payload.CycleSec = task.CycleSec
	payload.StartedAt = startedAt.Format(time.RFC3339)
	payload.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	payload.Timestamp = payload.FinishedAt
	return sendProbeNetworkMonitorResult(stream, encoder, writeMu, payload)
}

func runProbeNetworkMonitorTest(cmd probeControlMessage, identity nodeIdentity, stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex) {
	requestID := strings.TrimSpace(cmd.RequestID)
	if requestID == "" {
		return
	}

	targets, normalizeErr := normalizeProbeNetworkMonitorTargetsForProtocol(cmd.Protocol, cmd.Targets)
	count := normalizeProbeNetworkMonitorCount(cmd.Count)
	timeoutMS := normalizeProbeNetworkMonitorTimeoutMS(cmd.TimeoutMS)
	payload := probeNetworkMonitorResultPayload{
		Type:      "network_monitor_result",
		RequestID: requestID,
		NodeID:    strings.TrimSpace(identity.NodeID),
		OK:        normalizeErr == nil,
		Count:     count,
		TimeoutMS: timeoutMS,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	if normalizeErr != nil {
		payload.Error = normalizeErr.Error()
		sendProbeNetworkMonitorResult(stream, encoder, writeMu, payload)
		return
	}

	payload = runProbeNetworkMonitorTargetsWithProtocol(cmd.Protocol, targets, count, timeoutMS, identity)
	payload.RequestID = requestID
	sendProbeNetworkMonitorResult(stream, encoder, writeMu, payload)
}

func runProbeNetworkMonitorTargets(targets []string, count int, timeoutMS int, identity nodeIdentity) probeNetworkMonitorResultPayload {
	return runProbeNetworkMonitorTargetsWithProtocol(probeNetworkMonitorProtocolICMP, targets, count, timeoutMS, identity)
}

func runProbeNetworkMonitorTargetsWithProtocol(protocol string, targets []string, count int, timeoutMS int, identity nodeIdentity) probeNetworkMonitorResultPayload {
	proto := normalizeProbeNetworkMonitorProtocol(protocol)
	results := make([]probeNetworkMonitorTargetResult, 0, len(targets))
	for _, target := range targets {
		results = append(results, probeNetworkMonitorTargetWithProtocol(proto, target, count, timeoutMS))
	}
	return probeNetworkMonitorResultPayload{
		Type:      "network_monitor_result",
		NodeID:    strings.TrimSpace(identity.NodeID),
		OK:        true,
		Count:     count,
		TimeoutMS: timeoutMS,
		Results:   results,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
}

func sendProbeNetworkMonitorResult(stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex, payload probeNetworkMonitorResultPayload) bool {
	if writeErr := writeProbeStreamJSON(stream, encoder, writeMu, payload); writeErr != nil {
		log.Printf("probe network monitor response send failed: request_id=%s err=%v", strings.TrimSpace(payload.RequestID), writeErr)
		return false
	}
	return true
}

func probeNetworkMonitorTarget(target string, count int, timeoutMS int) probeNetworkMonitorTargetResult {
	return probeNetworkMonitorTargetWithProtocol(probeNetworkMonitorProtocolICMP, target, count, timeoutMS)
}

func probeNetworkMonitorTargetWithProtocol(protocol string, target string, count int, timeoutMS int) probeNetworkMonitorTargetResult {
	proto := normalizeProbeNetworkMonitorProtocol(protocol)
	cleanTarget := strings.TrimSpace(target)
	switch proto {
	case probeNetworkMonitorProtocolTCP:
		return runProbeNetworkMonitorTCPTarget(cleanTarget, count, timeoutMS)
	case probeNetworkMonitorProtocolUDP:
		return runProbeNetworkMonitorUDPTarget(cleanTarget, count, timeoutMS)
	case probeNetworkMonitorProtocolHTTP:
		return runProbeNetworkMonitorHTTPTarget(cleanTarget, count, timeoutMS)
	default:
		return runProbeNetworkMonitorICMPTarget(cleanTarget, count, timeoutMS)
	}
}

func runProbeNetworkMonitorICMPTarget(target string, count int, timeoutMS int) probeNetworkMonitorTargetResult {
	result := probeNetworkMonitorTargetResult{
		Target:      target,
		Protocol:    probeNetworkMonitorProtocolICMP,
		Sent:        count,
		LossPercent: 100,
	}
	pingTarget := target
	ip := net.ParseIP(target)
	if ip == nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMS)*time.Millisecond)
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, target)
		cancel()
		if err != nil || len(addrs) == 0 {
			if err != nil {
				result.Error = compactProbeNetworkMonitorError(err.Error())
			} else {
				result.Error = "dns resolution returned no ip"
			}
			return result
		}
		ip = addrs[0].IP
		pingTarget = ip.String()
	}
	result.IPFamily = probeNetworkMonitorIPFamily(ip)

	latencies := make([]float64, 0, count)
	var errorsOut []string
	for i := 0; i < count; i++ {
		latencyMS, err := runProbeNetworkMonitorPing(pingTarget, timeoutMS)
		if err != nil {
			if len(errorsOut) < 2 {
				errorsOut = append(errorsOut, err.Error())
			}
			if isProbeNetworkMonitorPingPermissionError(err.Error()) {
				break
			}
			continue
		}
		latencies = append(latencies, latencyMS)
	}
	return finalizeProbeNetworkMonitorTargetResult(result, latencies, errorsOut)
}

func runProbeNetworkMonitorTCPTarget(target string, count int, timeoutMS int) probeNetworkMonitorTargetResult {
	result := probeNetworkMonitorTargetResult{
		Target:      target,
		Protocol:    probeNetworkMonitorProtocolTCP,
		IPFamily:    probeNetworkMonitorHostPortFamily(target),
		Sent:        count,
		LossPercent: 100,
	}
	timeout := time.Duration(timeoutMS) * time.Millisecond
	latencies := make([]float64, 0, count)
	var errorsOut []string
	for i := 0; i < count; i++ {
		start := time.Now()
		conn, err := net.DialTimeout("tcp", target, timeout)
		elapsedMS := float64(time.Since(start).Microseconds()) / 1000.0
		if err != nil {
			if len(errorsOut) < 2 {
				errorsOut = append(errorsOut, compactProbeNetworkMonitorError(err.Error()))
			}
			continue
		}
		if result.IPFamily == "" {
			result.IPFamily = probeNetworkMonitorAddrFamily(conn.RemoteAddr())
		}
		_ = conn.Close()
		latencies = append(latencies, elapsedMS)
	}
	return finalizeProbeNetworkMonitorTargetResult(result, latencies, errorsOut)
}

func runProbeNetworkMonitorUDPTarget(target string, count int, timeoutMS int) probeNetworkMonitorTargetResult {
	result := probeNetworkMonitorTargetResult{
		Target:      target,
		Protocol:    probeNetworkMonitorProtocolUDP,
		IPFamily:    probeNetworkMonitorHostPortFamily(target),
		Sent:        count,
		LossPercent: 100,
	}
	_, portStr, err := net.SplitHostPort(target)
	if err != nil {
		result.Error = "invalid udp host:port"
		return result
	}
	port, _ := strconv.Atoi(portStr)
	timeout := time.Duration(timeoutMS) * time.Millisecond
	latencies := make([]float64, 0, count)
	var errorsOut []string
	buf := make([]byte, 1024)
	for i := 0; i < count; i++ {
		start := time.Now()
		conn, dialErr := net.DialTimeout("udp", target, timeout)
		if dialErr != nil {
			if len(errorsOut) < 2 {
				errorsOut = append(errorsOut, compactProbeNetworkMonitorError(dialErr.Error()))
			}
			continue
		}
		if result.IPFamily == "" {
			result.IPFamily = probeNetworkMonitorAddrFamily(conn.RemoteAddr())
		}
		_ = conn.SetDeadline(start.Add(timeout))
		payload := buildProbeNetworkMonitorUDPPayload(port, i)
		if _, writeErr := conn.Write(payload); writeErr != nil {
			_ = conn.Close()
			if len(errorsOut) < 2 {
				errorsOut = append(errorsOut, compactProbeNetworkMonitorError(writeErr.Error()))
			}
			continue
		}
		_, readErr := conn.Read(buf)
		elapsedMS := float64(time.Since(start).Microseconds()) / 1000.0
		_ = conn.Close()
		if readErr == nil || isProbeNetworkMonitorUDPConnRefused(readErr) {
			latencies = append(latencies, elapsedMS)
			continue
		}
		if len(errorsOut) < 2 {
			errorsOut = append(errorsOut, compactProbeNetworkMonitorError(readErr.Error()))
		}
	}
	return finalizeProbeNetworkMonitorTargetResult(result, latencies, errorsOut)
}

func buildProbeNetworkMonitorUDPPayload(port int, seq int) []byte {
	switch port {
	case 53:
		// Minimal DNS root NS query with unique transaction ID.
		id := uint16(0x4348 + seq)
		return []byte{
			byte(id >> 8), byte(id),
			0x01, 0x00, // standard query, recursion desired
			0x00, 0x01, // QDCOUNT=1
			0x00, 0x00, // ANCOUNT=0
			0x00, 0x00, // NSCOUNT=0
			0x00, 0x00, // ARCOUNT=0
			0x00,       // root "."
			0x00, 0x02, // QTYPE=NS
			0x00, 0x01, // QCLASS=IN
		}
	case 123:
		// Minimal 48-byte NTP v3 client request.
		pkt := make([]byte, 48)
		pkt[0] = 0x1b
		return pkt
	default:
		return []byte(fmt.Sprintf("CH_UDP_PING_%04d", seq))
	}
}

func isProbeNetworkMonitorUDPConnRefused(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "connection refused") || strings.Contains(lower, "forcibly closed")
}

func runProbeNetworkMonitorHTTPTarget(target string, count int, timeoutMS int) probeNetworkMonitorTargetResult {
	result := probeNetworkMonitorTargetResult{
		Target:      target,
		Protocol:    probeNetworkMonitorProtocolHTTP,
		IPFamily:    probeNetworkMonitorURLFamily(target),
		Sent:        count,
		LossPercent: 100,
	}
	timeout := time.Duration(timeoutMS) * time.Millisecond
	dialer := &net.Dialer{Timeout: timeout}
	var resolvedFamily string
	transport := &http.Transport{
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: timeout,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err == nil && resolvedFamily == "" {
				resolvedFamily = probeNetworkMonitorAddrFamily(conn.RemoteAddr())
			}
			return conn, err
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	latencies := make([]float64, 0, count)
	var errorsOut []string
	method := http.MethodHead
	for i := 0; i < count; i++ {
		latencyMS, statusCode, err := runProbeNetworkMonitorHTTPOnce(client, method, target, timeout)
		if err == nil && (statusCode == http.StatusMethodNotAllowed || statusCode == http.StatusNotImplemented) && method == http.MethodHead {
			method = http.MethodGet
			latencyMS, statusCode, err = runProbeNetworkMonitorHTTPOnce(client, method, target, timeout)
		}
		if err != nil {
			if len(errorsOut) < 2 {
				errorsOut = append(errorsOut, compactProbeNetworkMonitorError(err.Error()))
			}
			continue
		}
		if statusCode >= 500 {
			if len(errorsOut) < 2 {
				errorsOut = append(errorsOut, fmt.Sprintf("HTTP %d", statusCode))
			}
			continue
		}
		latencies = append(latencies, latencyMS)
	}
	if result.IPFamily == "" && resolvedFamily != "" {
		result.IPFamily = resolvedFamily
	}
	return finalizeProbeNetworkMonitorTargetResult(result, latencies, errorsOut)
}

func runProbeNetworkMonitorHTTPOnce(client *http.Client, method, target string, timeout time.Duration) (float64, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("User-Agent", "CloudHelper-Probe/1.0")
	start := time.Now()
	resp, err := client.Do(req)
	elapsedMS := float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		return 0, 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	return elapsedMS, resp.StatusCode, nil
}

func finalizeProbeNetworkMonitorTargetResult(result probeNetworkMonitorTargetResult, latencies []float64, errorsOut []string) probeNetworkMonitorTargetResult {
	result.Received = len(latencies)
	if result.Sent > 0 {
		result.LossPercent = roundFloat(float64(result.Sent-result.Received)*100/float64(result.Sent), 2)
	}
	if len(latencies) > 0 {
		minValue := latencies[0]
		maxValue := latencies[0]
		sum := 0.0
		for _, value := range latencies {
			if value < minValue {
				minValue = value
			}
			if value > maxValue {
				maxValue = value
			}
			sum += value
		}
		result.LatencyMinMS = roundFloat(minValue, 2)
		result.LatencyAvgMS = roundFloat(sum/float64(len(latencies)), 2)
		result.LatencyMaxMS = roundFloat(maxValue, 2)
	}
	if result.Received == 0 && len(errorsOut) > 0 {
		result.Error = strings.Join(errorsOut, "; ")
	}
	return result
}

func probeNetworkMonitorHostPortFamily(hostPort string) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(hostPort))
	if err != nil {
		return ""
	}
	return probeNetworkMonitorIPFamily(net.ParseIP(host))
}

func probeNetworkMonitorURLFamily(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return probeNetworkMonitorIPFamily(net.ParseIP(u.Hostname()))
}

func probeNetworkMonitorAddrFamily(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return probeNetworkMonitorIPFamily(net.ParseIP(addr.String()))
	}
	return probeNetworkMonitorIPFamily(net.ParseIP(host))
}

func runProbeNetworkMonitorPing(target string, timeoutMS int) (float64, error) {
	timeout := time.Duration(timeoutMS) * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), timeout+2*time.Second)
	defer cancel()

	commandName, args := probeNetworkMonitorPingCommand(target, timeoutMS)
	command := exec.CommandContext(ctx, commandName, args...)
	output, err := command.CombinedOutput()
	text := string(output)
	if ctx.Err() != nil {
		return 0, fmt.Errorf("ping timeout")
	}
	if err != nil {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			trimmed = err.Error()
		}
		if isProbeNetworkMonitorPingPermissionError(trimmed) {
			return 0, fmt.Errorf("ping permission denied: grant cap_net_raw to ping/probe process or run probe with NET_RAW/root permission")
		}
		return 0, fmt.Errorf("%s", compactProbeNetworkMonitorError(trimmed))
	}
	if latency, ok := parseProbeNetworkMonitorLatency(text); ok {
		return latency, nil
	}
	return 0, fmt.Errorf("ping latency not found")
}

func isProbeNetworkMonitorPingPermissionError(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	return strings.Contains(lower, "operation not permitted") ||
		strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "cap_net_raw") ||
		strings.Contains(lower, "are you root")
}

func compactProbeNetworkMonitorError(text string) string {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return ""
	}
	if len(fields) > 40 {
		fields = fields[:40]
	}
	return strings.Join(fields, " ")
}

func probeNetworkMonitorPingCommand(target string, timeoutMS int) (string, []string) {
	timeoutSec := int(math.Ceil(float64(timeoutMS) / 1000))
	if timeoutSec < 1 {
		timeoutSec = 1
	}
	ip := net.ParseIP(strings.TrimSpace(target))
	if runtime.GOOS == "windows" {
		return "ping", []string{"-n", "1", "-w", strconv.Itoa(timeoutMS), target}
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "freebsd" || runtime.GOOS == "openbsd" || runtime.GOOS == "netbsd" {
		if ip != nil && ip.To4() == nil {
			return "ping6", []string{"-c", "1", target}
		}
		return "ping", []string{"-c", "1", "-W", strconv.Itoa(timeoutMS), target}
	}
	return "ping", []string{"-c", "1", "-W", strconv.Itoa(timeoutSec), target}
}

func parseProbeNetworkMonitorLatency(output string) (float64, bool) {
	matches := probeNetworkMonitorRTTPattern.FindAllStringSubmatch(output, -1)
	for _, match := range matches {
		if len(match) < 2 {
			continue
		}
		text := strings.ReplaceAll(strings.TrimSpace(match[1]), ",", ".")
		value, err := strconv.ParseFloat(text, 64)
		if err == nil && value >= 0 {
			return value, true
		}
	}
	return 0, false
}

func normalizeProbeNetworkMonitorProtocol(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "icmp", "ping", "icmpping", "icmp_ping":
		return probeNetworkMonitorProtocolICMP
	case "tcp", "tcpping", "tcp_ping":
		return probeNetworkMonitorProtocolTCP
	case "udp", "udpping", "udp_ping":
		return probeNetworkMonitorProtocolUDP
	case "http", "https", "httpping", "http_ping":
		return probeNetworkMonitorProtocolHTTP
	default:
		return probeNetworkMonitorProtocolICMP
	}
}

func isValidProbeNetworkMonitorHost(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" || len(h) > 253 {
		return false
	}
	if net.ParseIP(h) != nil {
		return true
	}
	if strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") || strings.HasPrefix(h, "-") || strings.HasSuffix(h, "-") {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func normalizeProbeNetworkMonitorTargets(raw []string) ([]string, error) {
	return normalizeProbeNetworkMonitorTargetsForProtocol(probeNetworkMonitorProtocolICMP, raw)
}

func normalizeProbeNetworkMonitorTargetsForProtocol(protocol string, raw []string) ([]string, error) {
	proto := normalizeProbeNetworkMonitorProtocol(protocol)
	seen := make(map[string]bool)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		target := strings.TrimSpace(item)
		if target == "" {
			continue
		}
		var normalized string
		switch proto {
		case probeNetworkMonitorProtocolTCP, probeNetworkMonitorProtocolUDP:
			cleaned := strings.TrimPrefix(strings.TrimPrefix(target, proto+"://"), strings.ToUpper(proto)+"://")
			host, portStr, err := net.SplitHostPort(cleaned)
			if err != nil {
				if proto == probeNetworkMonitorProtocolTCP {
					bare := strings.TrimSpace(cleaned)
					if strings.HasPrefix(bare, "[") && strings.HasSuffix(bare, "]") {
						bare = strings.TrimSuffix(strings.TrimPrefix(bare, "["), "]")
					}
					if isValidProbeNetworkMonitorHost(bare) {
						host = bare
						portStr = "443"
						err = nil
					}
				}
				if err != nil {
					return nil, fmt.Errorf("invalid %s target (host:port required): %s", proto, target)
				}
			}
			port, err := strconv.Atoi(portStr)
			if err != nil || port < 1 || port > 65535 {
				return nil, fmt.Errorf("invalid %s target port: %s", proto, target)
			}
			if !isValidProbeNetworkMonitorHost(host) {
				return nil, fmt.Errorf("invalid %s target host: %s", proto, target)
			}
			if ip := net.ParseIP(host); ip != nil {
				host = ip.String()
			} else {
				host = strings.ToLower(host)
			}
			normalized = net.JoinHostPort(host, strconv.Itoa(port))
		case probeNetworkMonitorProtocolHTTP:
			rawURL := target
			if !strings.Contains(rawURL, "://") {
				rawURL = "https://" + rawURL
			}
			u, err := url.Parse(rawURL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !isValidProbeNetworkMonitorHost(u.Hostname()) {
				return nil, fmt.Errorf("invalid http target url: %s", target)
			}
			if p := u.Port(); p != "" {
				port, perr := strconv.Atoi(p)
				if perr != nil || port < 1 || port > 65535 {
					return nil, fmt.Errorf("invalid http target port: %s", target)
				}
			}
			normalized = u.String()
		default:
			if ip := net.ParseIP(target); ip != nil {
				normalized = ip.String()
			} else if isValidProbeNetworkMonitorHost(target) {
				normalized = strings.ToLower(target)
			} else {
				return nil, fmt.Errorf("invalid icmp target: %s", target)
			}
		}
		if seen[normalized] {
			continue
		}
		seen[normalized] = true
		out = append(out, normalized)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one target is required")
	}
	if len(out) > 20 {
		return nil, fmt.Errorf("target count must be <= 20")
	}
	return out, nil
}

func normalizeProbeNetworkMonitorCount(raw int) int {
	if raw <= 0 {
		return 4
	}
	if raw > 10 {
		return 10
	}
	return raw
}

func normalizeProbeNetworkMonitorTimeoutMS(raw int) int {
	if raw <= 0 {
		return 1000
	}
	if raw < 300 {
		return 300
	}
	if raw > 5000 {
		return 5000
	}
	return raw
}

func normalizeProbeNetworkMonitorTasks(raw []probeNetworkMonitorTaskPayload) []probeNetworkMonitorTaskPayload {
	seen := make(map[string]bool)
	out := make([]probeNetworkMonitorTaskPayload, 0, len(raw))
	for _, item := range raw {
		id := strings.TrimSpace(item.ID)
		if id == "" || seen[id] || !item.Enabled {
			continue
		}
		proto := normalizeProbeNetworkMonitorProtocol(item.Protocol)
		targets, err := normalizeProbeNetworkMonitorTargetsForProtocol(proto, item.Targets)
		if err != nil {
			continue
		}
		item.ID = id
		item.Name = strings.Join(strings.Fields(strings.TrimSpace(item.Name)), " ")
		item.Protocol = proto
		item.Targets = targets
		item.Count = normalizeProbeNetworkMonitorCount(item.Count)
		item.TimeoutMS = normalizeProbeNetworkMonitorTimeoutMS(item.TimeoutMS)
		item.CycleSec = normalizeProbeNetworkMonitorCycleSec(item.CycleSec)
		seen[id] = true
		out = append(out, item)
	}
	return out
}

func normalizeProbeNetworkMonitorCycleSec(raw int) int {
	if raw <= 0 {
		return 60
	}
	if raw < 5 {
		return 5
	}
	if raw > 86400 {
		return 86400
	}
	return raw
}

func probeNetworkMonitorIPFamily(ip net.IP) string {
	if ip == nil {
		return ""
	}
	if ip.To4() != nil {
		return "ipv4"
	}
	return "ipv6"
}

func roundFloat(value float64, precision int) float64 {
	scale := math.Pow10(precision)
	return math.Round(value*scale) / scale
}
