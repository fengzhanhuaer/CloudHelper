package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultProbeRouteProbeMaxHops   = 30
	defaultProbeRouteProbeTimeoutMS = 1500
	defaultProbeRouteProbeCycleSec  = 1800
	probeRouteProbeProbesPerHop     = 2
)

type probeRouteProbeHop struct {
	Hop         int       `json:"hop"`
	IP          string    `json:"ip,omitempty"`
	Timeout     bool      `json:"timeout"`
	LatencyMS   float64   `json:"latency_ms"`
	LatenciesMS []float64 `json:"latencies_ms,omitempty"`
	LossPercent float64   `json:"loss_percent"`
}

type probeRouteProbeTaskPayload struct {
	ID        string   `json:"id"`
	Name      string   `json:"name,omitempty"`
	Target    string   `json:"target"`
	NodeIDs   []string `json:"node_ids,omitempty"`
	MaxHops   int      `json:"max_hops"`
	TimeoutMS int      `json:"timeout_ms"`
	CycleSec  int      `json:"cycle_sec"`
	Enabled   bool     `json:"enabled"`
	CreatedAt string   `json:"created_at,omitempty"`
	UpdatedAt string   `json:"updated_at,omitempty"`
}

type probeRouteProbeResultPayload struct {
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
	Timestamp      string               `json:"timestamp"`
}

type probeRouteProbeRunnerEntry struct {
	cancel context.CancelFunc
	sig    string
	stream net.Conn
}

var probeRouteProbeTaskState = struct {
	mu      sync.Mutex
	runners map[string]probeRouteProbeRunnerEntry
}{runners: make(map[string]probeRouteProbeRunnerEntry)}

var probeRouteProbeConcurrencySem = make(chan struct{}, 2)

var (
	routeProbeHopLineRe       = regexp.MustCompile(`^\s*(\d{1,2})\s+(.*)$`)
	routeProbeTracepathLineRe = regexp.MustCompile(`^\s*(\d{1,2})\??:\s+(.*)$`)
	routeProbeMTRLineRe       = regexp.MustCompile(`^\s*(\d{1,2})\.\|--\s+(\S+)\s+([0-9]+(?:\.[0-9]+)?)%?\s+\d+\s+\S+\s+([0-9]+(?:\.[0-9]+)?)`)
	routeProbeRTTValRe        = regexp.MustCompile(`(?i)(?:<\s*1|([0-9]+(?:[.,][0-9]+)?))\s*ms`)
	routeProbePingFromRe      = regexp.MustCompile(`(?i)(?:from|来自)\s+([0-9a-fA-F:.]+)`)
)

func probeRouteProbeTaskSignature(task probeRouteProbeTaskPayload) string {
	return fmt.Sprintf("%s|%d|%d|%d|%t", task.Target, task.MaxHops, task.TimeoutMS, task.CycleSec, task.Enabled)
}

func probeRouteProbeInitialStagger(taskID string) time.Duration {
	trimmed := strings.TrimSpace(taskID)
	if trimmed == "" {
		return 0
	}
	var hash uint32 = 2166136261
	for i := 0; i < len(trimmed); i++ {
		hash ^= uint32(trimmed[i])
		hash *= 16777619
	}
	return time.Duration(hash%3000) * time.Millisecond
}

func applyProbeRouteProbeTasks(cmd probeControlMessage, identity nodeIdentity, stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex) {
	active := make(map[string]bool)
	for _, task := range normalizeProbeRouteProbeTasks(cmd.RouteProbeTasks) {
		active[task.ID] = true
		startProbeRouteProbeTask(task, identity, stream, encoder, writeMu)
	}

	probeRouteProbeTaskState.mu.Lock()
	for id, entry := range probeRouteProbeTaskState.runners {
		if active[id] {
			continue
		}
		entry.cancel()
		delete(probeRouteProbeTaskState.runners, id)
	}
	probeRouteProbeTaskState.mu.Unlock()
}

func startProbeRouteProbeTask(task probeRouteProbeTaskPayload, identity nodeIdentity, stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex) {
	if strings.TrimSpace(task.ID) == "" || !task.Enabled {
		return
	}
	sig := probeRouteProbeTaskSignature(task)
	probeRouteProbeTaskState.mu.Lock()
	if existing, ok := probeRouteProbeTaskState.runners[task.ID]; ok {
		if existing.sig == sig && existing.stream == stream {
			probeRouteProbeTaskState.mu.Unlock()
			return
		}
		existing.cancel()
		delete(probeRouteProbeTaskState.runners, task.ID)
	}
	ctx, cancel := context.WithCancel(context.Background())
	probeRouteProbeTaskState.runners[task.ID] = probeRouteProbeRunnerEntry{
		cancel: cancel,
		sig:    sig,
		stream: stream,
	}
	probeRouteProbeTaskState.mu.Unlock()

	go func() {
		if stagger := probeRouteProbeInitialStagger(task.ID); stagger > 0 {
			timer := time.NewTimer(stagger)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if !runProbeRouteProbeTaskOnce(ctx, task, identity, stream, encoder, writeMu) {
			return
		}
		ticker := time.NewTicker(time.Duration(task.CycleSec) * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !runProbeRouteProbeTaskOnce(ctx, task, identity, stream, encoder, writeMu) {
					return
				}
			}
		}
	}()
}

func runProbeRouteProbeTaskOnce(ctx context.Context, task probeRouteProbeTaskPayload, identity nodeIdentity, stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex) bool {
	select {
	case <-ctx.Done():
		return false
	case probeRouteProbeConcurrencySem <- struct{}{}:
		defer func() { <-probeRouteProbeConcurrencySem }()
	}
	select {
	case <-ctx.Done():
		return false
	default:
	}

	startedAt := time.Now().UTC()
	payload := executeProbeRouteProbe(ctx, task.Target, task.MaxHops, task.TimeoutMS, identity)
	payload.TaskID = strings.TrimSpace(task.ID)
	payload.CycleSec = task.CycleSec
	payload.StartedAt = startedAt.Format(time.RFC3339)
	payload.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	payload.Timestamp = payload.FinishedAt
	return sendProbeRouteProbeResult(stream, encoder, writeMu, payload)
}

func runProbeRouteProbeTest(cmd probeControlMessage, identity nodeIdentity, stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex) {
	requestID := strings.TrimSpace(cmd.RequestID)
	targetRaw := strings.TrimSpace(cmd.Target)
	if targetRaw == "" && len(cmd.Targets) > 0 {
		targetRaw = strings.TrimSpace(cmd.Targets[0])
	}
	target, err := normalizeProbeRouteProbeTarget(targetRaw)
	maxHops := normalizeProbeRouteProbeMaxHops(cmd.MaxHops)
	timeoutMS := normalizeProbeRouteProbeTimeoutMS(cmd.TimeoutMS)

	if err != nil {
		payload := probeRouteProbeResultPayload{
			Type:           "route_probe_result",
			RequestID:      requestID,
			TaskID:         strings.TrimSpace(cmd.TaskID),
			NodeID:         strings.TrimSpace(identity.NodeID),
			Target:         targetRaw,
			TotalLatencyMS: -1,
			OK:             false,
			Error:          err.Error(),
			MaxHops:        maxHops,
			TimeoutMS:      timeoutMS,
			Timestamp:      time.Now().UTC().Format(time.RFC3339),
		}
		sendProbeRouteProbeResult(stream, encoder, writeMu, payload)
		return
	}

	probeRouteProbeConcurrencySem <- struct{}{}
	defer func() { <-probeRouteProbeConcurrencySem }()

	startedAt := time.Now().UTC()
	payload := executeProbeRouteProbe(context.Background(), target, maxHops, timeoutMS, identity)
	payload.RequestID = requestID
	payload.TaskID = strings.TrimSpace(cmd.TaskID)
	payload.StartedAt = startedAt.Format(time.RFC3339)
	payload.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	payload.Timestamp = payload.FinishedAt
	sendProbeRouteProbeResult(stream, encoder, writeMu, payload)
}

func sendProbeRouteProbeResult(stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex, payload probeRouteProbeResultPayload) bool {
	if writeErr := writeProbeStreamJSON(stream, encoder, writeMu, payload); writeErr != nil {
		log.Printf("probe route probe response send failed: task_id=%s request_id=%s err=%v", strings.TrimSpace(payload.TaskID), strings.TrimSpace(payload.RequestID), writeErr)
		return false
	}
	return true
}

func executeProbeRouteProbe(parentCtx context.Context, target string, maxHops int, timeoutMS int, identity nodeIdentity) probeRouteProbeResultPayload {
	cleanTarget, err := normalizeProbeRouteProbeTarget(target)
	safeMaxHops := normalizeProbeRouteProbeMaxHops(maxHops)
	safeTimeoutMS := normalizeProbeRouteProbeTimeoutMS(timeoutMS)
	payload := probeRouteProbeResultPayload{
		Type:           "route_probe_result",
		NodeID:         strings.TrimSpace(identity.NodeID),
		Target:         cleanTarget,
		TotalLatencyMS: -1,
		MaxHops:        safeMaxHops,
		TimeoutMS:      safeTimeoutMS,
		Timestamp:      time.Now().UTC().Format(time.RFC3339),
	}
	if err != nil {
		payload.Error = err.Error()
		return payload
	}

	resolvedIP := net.ParseIP(cleanTarget)
	if resolvedIP == nil {
		dnsCtx, dnsCancel := context.WithTimeout(parentCtx, 5*time.Second)
		addrs, dnsErr := net.DefaultResolver.LookupIPAddr(dnsCtx, cleanTarget)
		dnsCancel()
		if dnsErr != nil || len(addrs) == 0 {
			if dnsErr != nil {
				payload.Error = compactProbeNetworkMonitorError(dnsErr.Error())
			} else {
				payload.Error = "dns resolution returned no ip"
			}
			return payload
		}
		// Prefer IPv4 if available, otherwise take first IPv6.
		resolvedIP = addrs[0].IP
		for _, a := range addrs {
			if a.IP != nil && a.IP.To4() != nil {
				resolvedIP = a.IP
				break
			}
		}
	}
	payload.ResolvedIP = resolvedIP.String()
	payload.IPFamily = probeNetworkMonitorIPFamily(resolvedIP)

	overallTimeout := time.Duration(safeMaxHops*safeTimeoutMS*probeRouteProbeProbesPerHop)*time.Millisecond + 10*time.Second
	if overallTimeout < 20*time.Second {
		overallTimeout = 20 * time.Second
	}
	if overallTimeout > 75*time.Second {
		overallTimeout = 75 * time.Second
	}
	runCtx, cancel := context.WithTimeout(parentCtx, overallTimeout)
	defer cancel()

	hops, method, runErr := runPlatformRouteTrace(runCtx, payload.ResolvedIP, payload.IPFamily, safeMaxHops, safeTimeoutMS)
	payload.Method = method
	if runErr != nil && len(hops) == 0 {
		payload.Error = compactProbeNetworkMonitorError(runErr.Error())
		return payload
	}

	finalHops, reached, totalLat := finalizeProbeRouteProbeHops(hops, payload.ResolvedIP)
	payload.Hops = finalHops
	payload.HopCount = len(finalHops)
	payload.Reached = reached
	payload.TotalLatencyMS = totalLat
	payload.OK = len(finalHops) > 0
	if runErr != nil && !reached {
		payload.Error = compactProbeNetworkMonitorError(runErr.Error())
	}
	return payload
}

func runPlatformRouteTrace(ctx context.Context, ipStr string, ipFamily string, maxHops int, timeoutMS int) ([]probeRouteProbeHop, string, error) {
	if runtime.GOOS == "windows" {
		return runWindowsTracert(ctx, ipStr, maxHops, timeoutMS)
	}
	isV6 := strings.EqualFold(ipFamily, "ipv6")
	timeoutSec := int(math.Ceil(float64(timeoutMS) / 1000.0))
	if timeoutSec < 1 {
		timeoutSec = 1
	}

	// 1. Prefer traceroute (try ICMP -I first, fallback to UDP if unprivileged/unsupported).
	trBin := ""
	if isV6 {
		if path, err := exec.LookPath("traceroute6"); err == nil && path != "" {
			trBin = path
		}
	}
	if trBin == "" {
		if path, err := exec.LookPath("traceroute"); err == nil && path != "" {
			trBin = path
		}
	}
	if trBin != "" {
		baseArgs := []string{"-n", "-m", strconv.Itoa(maxHops), "-q", strconv.Itoa(probeRouteProbeProbesPerHop), "-w", strconv.Itoa(timeoutSec)}
		if isV6 && !strings.HasSuffix(trBin, "6") {
			baseArgs = append([]string{"-6"}, baseArgs...)
		}
		// Try ICMP first on Unix (works when running as root/CAP_NET_RAW and passes most firewalls).
		icmpArgs := append(append([]string{}, baseArgs...), "-I", ipStr)
		if hops, err := execAndParseUnixTraceroute(ctx, trBin, icmpArgs); len(hops) > 0 {
			return hops, "traceroute-icmp", err
		}
		udpArgs := append(append([]string{}, baseArgs...), ipStr)
		if hops, err := execAndParseUnixTraceroute(ctx, trBin, udpArgs); len(hops) > 0 || err == nil {
			return hops, "traceroute", err
		}
	}

	// 2. Fallback to tracepath (built into iputils on most Linux distros, works unprivileged).
	tpBin := ""
	if isV6 {
		if path, err := exec.LookPath("tracepath6"); err == nil && path != "" {
			tpBin = path
		}
	}
	if tpBin == "" {
		if path, err := exec.LookPath("tracepath"); err == nil && path != "" {
			tpBin = path
		}
	}
	if tpBin != "" {
		args := []string{"-n", "-m", strconv.Itoa(maxHops), ipStr}
		if isV6 && !strings.HasSuffix(tpBin, "6") {
			args = append([]string{"-6"}, args...)
		}
		cmd := exec.CommandContext(ctx, tpBin, args...)
		out, err := cmd.CombinedOutput()
		hops := parseLinuxTracepathOutput(string(out))
		if len(hops) > 0 {
			return hops, "tracepath", nil
		}
		if err != nil && ctx.Err() != nil {
			return nil, "tracepath", fmt.Errorf("tracepath timeout")
		}
	}

	// 3. Fallback to mtr.
	if mtrBin, err := exec.LookPath("mtr"); err == nil && mtrBin != "" {
		args := []string{"-n", "-r", "-c", strconv.Itoa(probeRouteProbeProbesPerHop), "-m", strconv.Itoa(maxHops)}
		if isV6 {
			args = append(args, "-6")
		} else {
			args = append(args, "-4")
		}
		args = append(args, ipStr)
		cmd := exec.CommandContext(ctx, mtrBin, args...)
		out, runErr := cmd.CombinedOutput()
		hops := parseMTROutput(string(out))
		if len(hops) > 0 {
			return hops, "mtr", nil
		}
		if runErr != nil && ctx.Err() != nil {
			return nil, "mtr", fmt.Errorf("mtr timeout")
		}
	}

	// 4. Pure fallback using ping with incrementing TTL.
	return runPingTTLTrace(ctx, ipStr, isV6, maxHops, timeoutMS)
}

func execAndParseUnixTraceroute(ctx context.Context, bin string, args []string) ([]probeRouteProbeHop, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	out, err := cmd.CombinedOutput()
	text := string(out)
	hops := parseUnixTracerouteOutput(text)
	if len(hops) > 0 {
		return hops, nil
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("traceroute timeout")
	}
	if err != nil {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			trimmed = err.Error()
		}
		return nil, fmt.Errorf("%s", compactProbeNetworkMonitorError(trimmed))
	}
	return nil, fmt.Errorf("no hops parsed")
}

func runWindowsTracert(ctx context.Context, ipStr string, maxHops int, timeoutMS int) ([]probeRouteProbeHop, string, error) {
	args := []string{"-d", "-h", strconv.Itoa(maxHops), "-w", strconv.Itoa(timeoutMS), ipStr}
	cmd := exec.CommandContext(ctx, "tracert", args...)
	out, err := cmd.CombinedOutput()
	hops := parseWindowsTracertOutput(string(out))
	if len(hops) > 0 {
		return hops, "tracert", nil
	}
	if ctx.Err() != nil {
		return nil, "tracert", fmt.Errorf("tracert timeout")
	}
	if err != nil {
		trimmed := strings.TrimSpace(string(out))
		if trimmed == "" {
			trimmed = err.Error()
		}
		return nil, "tracert", fmt.Errorf("%s", compactProbeNetworkMonitorError(trimmed))
	}
	return nil, "tracert", fmt.Errorf("no hops parsed from tracert")
}

func runPingTTLTrace(ctx context.Context, ipStr string, isV6 bool, maxHops int, timeoutMS int) ([]probeRouteProbeHop, string, error) {
	timeoutSec := int(math.Ceil(float64(timeoutMS) / 1000.0))
	if timeoutSec < 1 {
		timeoutSec = 1
	}
	targetIP := net.ParseIP(ipStr)
	hops := make([]probeRouteProbeHop, 0, maxHops)
	consecutiveTimeouts := 0

	for ttl := 1; ttl <= maxHops; ttl++ {
		if ctx.Err() != nil {
			break
		}
		hopCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond+2*time.Second)
		bin := "ping"
		var args []string
		if runtime.GOOS == "darwin" || runtime.GOOS == "freebsd" || runtime.GOOS == "openbsd" || runtime.GOOS == "netbsd" {
			if isV6 {
				bin = "ping6"
				args = []string{"-c", "1", "-h", strconv.Itoa(ttl), ipStr}
			} else {
				args = []string{"-c", "1", "-m", strconv.Itoa(ttl), "-W", strconv.Itoa(timeoutMS), ipStr}
			}
		} else {
			if isV6 {
				args = []string{"-6", "-c", "1", "-t", strconv.Itoa(ttl), "-W", strconv.Itoa(timeoutSec), ipStr}
			} else {
				args = []string{"-4", "-c", "1", "-t", strconv.Itoa(ttl), "-W", strconv.Itoa(timeoutSec), ipStr}
			}
		}
		start := time.Now()
		out, _ := exec.CommandContext(hopCtx, bin, args...).CombinedOutput()
		elapsedMS := roundFloat(float64(time.Since(start).Microseconds())/1000.0, 2)
		cancel()

		text := string(out)
		hopIP := extractFirstPingHopIP(text)
		lat, hasLat := parseProbeNetworkMonitorLatency(text)
		if hopIP != "" {
			consecutiveTimeouts = 0
			if !hasLat {
				lat = elapsedMS
			}
			hops = append(hops, probeRouteProbeHop{
				Hop:         ttl,
				IP:          hopIP,
				Timeout:     false,
				LatencyMS:   roundFloat(lat, 2),
				LatenciesMS: []float64{roundFloat(lat, 2)},
				LossPercent: 0,
			})
			if parsed := net.ParseIP(hopIP); parsed != nil && targetIP != nil && parsed.Equal(targetIP) {
				break
			}
		} else {
			consecutiveTimeouts++
			hops = append(hops, probeRouteProbeHop{
				Hop:         ttl,
				Timeout:     true,
				LatencyMS:   -1,
				LossPercent: 100,
			})
			if consecutiveTimeouts >= 5 {
				break
			}
		}
	}
	if len(hops) == 0 {
		return nil, "ping-ttl", fmt.Errorf("route probe produced no hops")
	}
	return hops, "ping-ttl", nil
}

func extractFirstPingHopIP(output string) string {
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(strings.ToUpper(trimmed), "PING ") {
			continue
		}
		if match := routeProbePingFromRe.FindStringSubmatch(trimmed); len(match) >= 2 {
			candidate := strings.Trim(match[1], "():,")
			if ip := net.ParseIP(candidate); ip != nil {
				return ip.String()
			}
		}
	}
	return ""
}

func parseUnixTracerouteOutput(output string) []probeRouteProbeHop {
	byHop := make(map[int]*probeRouteProbeHop)
	probeCounts := make(map[int]int)
	currentHop := 0

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "traceroute ") || strings.HasPrefix(lower, "tracing route") {
			continue
		}

		rest := trimmed
		if match := routeProbeHopLineRe.FindStringSubmatch(line); len(match) >= 3 {
			hopNum, err := strconv.Atoi(match[1])
			if err != nil || hopNum <= 0 || hopNum > 64 {
				continue
			}
			currentHop = hopNum
			rest = strings.TrimSpace(match[2])
		} else if currentHop == 0 {
			continue
		}

		entry, exists := byHop[currentHop]
		if !exists {
			entry = &probeRouteProbeHop{
				Hop:       currentHop,
				Timeout:   true,
				LatencyMS: -1,
			}
			byHop[currentHop] = entry
		}

		tokens := strings.Fields(rest)
		for i := 0; i < len(tokens); i++ {
			tok := tokens[i]
			if tok == "*" {
				probeCounts[currentHop]++
				continue
			}
			cleanTok := strings.Trim(tok, "()[],")
			if ip := net.ParseIP(cleanTok); ip != nil {
				if entry.IP == "" {
					entry.IP = ip.String()
					entry.Timeout = false
				}
				continue
			}
			// Check for "<num> ms" or "<num>ms"
			if val, ok := parseRouteProbeRTTToken(tokens, &i); ok {
				entry.LatenciesMS = append(entry.LatenciesMS, val)
				probeCounts[currentHop]++
				entry.Timeout = false
			}
		}
	}

	return collectParsedRouteHops(byHop, probeCounts)
}

func parseWindowsTracertOutput(output string) []probeRouteProbeHop {
	byHop := make(map[int]*probeRouteProbeHop)
	probeCounts := make(map[int]int)

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		match := routeProbeHopLineRe.FindStringSubmatch(line)
		if len(match) < 3 {
			continue
		}
		hopNum, err := strconv.Atoi(match[1])
		if err != nil || hopNum <= 0 || hopNum > 64 {
			continue
		}
		rest := strings.TrimSpace(match[2])
		entry := &probeRouteProbeHop{
			Hop:       hopNum,
			Timeout:   true,
			LatencyMS: -1,
		}
		byHop[hopNum] = entry

		tokens := strings.Fields(rest)
		for i := 0; i < len(tokens); i++ {
			tok := tokens[i]
			if tok == "*" {
				probeCounts[hopNum]++
				continue
			}
			cleanTok := strings.Trim(tok, "()[],")
			if ip := net.ParseIP(cleanTok); ip != nil {
				if entry.IP == "" {
					entry.IP = ip.String()
					entry.Timeout = false
				}
				continue
			}
			if val, ok := parseRouteProbeRTTToken(tokens, &i); ok {
				entry.LatenciesMS = append(entry.LatenciesMS, val)
				probeCounts[hopNum]++
				entry.Timeout = false
			}
		}
	}

	return collectParsedRouteHops(byHop, probeCounts)
}

func parseLinuxTracepathOutput(output string) []probeRouteProbeHop {
	byHop := make(map[int]*probeRouteProbeHop)
	probeCounts := make(map[int]int)

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		match := routeProbeTracepathLineRe.FindStringSubmatch(line)
		if len(match) < 3 {
			continue
		}
		hopNum, err := strconv.Atoi(match[1])
		if err != nil || hopNum <= 0 || hopNum > 64 {
			continue
		}
		rest := strings.TrimSpace(match[2])
		lower := strings.ToLower(rest)
		if strings.Contains(lower, "[localhost]") || strings.Contains(lower, "pmtu ") && !strings.Contains(lower, "ms") {
			continue
		}
		entry, exists := byHop[hopNum]
		if !exists {
			entry = &probeRouteProbeHop{
				Hop:       hopNum,
				Timeout:   true,
				LatencyMS: -1,
			}
			byHop[hopNum] = entry
		}
		if strings.Contains(lower, "no reply") {
			probeCounts[hopNum]++
			continue
		}
		tokens := strings.Fields(rest)
		for i := 0; i < len(tokens); i++ {
			cleanTok := strings.Trim(tokens[i], "()[],")
			if ip := net.ParseIP(cleanTok); ip != nil {
				if entry.IP == "" {
					entry.IP = ip.String()
					entry.Timeout = false
				}
				continue
			}
			if val, ok := parseRouteProbeRTTToken(tokens, &i); ok {
				entry.LatenciesMS = append(entry.LatenciesMS, val)
				probeCounts[hopNum]++
				entry.Timeout = false
			}
		}
	}

	return collectParsedRouteHops(byHop, probeCounts)
}

func parseMTROutput(output string) []probeRouteProbeHop {
	hops := make([]probeRouteProbeHop, 0)
	for _, rawLine := range strings.Split(output, "\n") {
		match := routeProbeMTRLineRe.FindStringSubmatch(rawLine)
		if len(match) < 5 {
			continue
		}
		hopNum, err := strconv.Atoi(match[1])
		if err != nil || hopNum <= 0 || hopNum > 64 {
			continue
		}
		host := strings.TrimSpace(match[2])
		loss, _ := strconv.ParseFloat(strings.TrimSpace(match[3]), 64)
		avgMS, _ := strconv.ParseFloat(strings.TrimSpace(match[4]), 64)
		ip := net.ParseIP(host)
		if ip == nil || host == "???" {
			hops = append(hops, probeRouteProbeHop{
				Hop:         hopNum,
				Timeout:     true,
				LatencyMS:   -1,
				LossPercent: 100,
			})
			continue
		}
		hops = append(hops, probeRouteProbeHop{
			Hop:         hopNum,
			IP:          ip.String(),
			Timeout:     false,
			LatencyMS:   roundFloat(avgMS, 2),
			LatenciesMS: []float64{roundFloat(avgMS, 2)},
			LossPercent: roundFloat(loss, 1),
		})
	}
	return hops
}

func parseRouteProbeRTTToken(tokens []string, idx *int) (float64, bool) {
	i := *idx
	tok := strings.TrimSpace(tokens[i])
	if tok == "" {
		return 0, false
	}
	lower := strings.ToLower(tok)
	// Case 1: "<1" followed by "ms"
	if lower == "<1" && i+1 < len(tokens) && strings.EqualFold(tokens[i+1], "ms") {
		*idx = i + 1
		return 0.5, true
	}
	// Case 2: "<1ms"
	if lower == "<1ms" {
		return 0.5, true
	}
	// Case 3: "12.34ms"
	if strings.HasSuffix(lower, "ms") && len(lower) > 2 {
		numStr := strings.ReplaceAll(strings.TrimSuffix(lower, "ms"), ",", ".")
		if strings.HasPrefix(numStr, "<") {
			numStr = strings.TrimPrefix(numStr, "<")
		}
		if val, err := strconv.ParseFloat(numStr, 64); err == nil && val >= 0 {
			return roundFloat(val, 2), true
		}
	}
	// Case 4: "12.34" followed by "ms"
	if i+1 < len(tokens) && strings.EqualFold(strings.Trim(tokens[i+1], ",;"), "ms") {
		numStr := strings.ReplaceAll(strings.TrimPrefix(tok, "<"), ",", ".")
		if val, err := strconv.ParseFloat(numStr, 64); err == nil && val >= 0 {
			*idx = i + 1
			return roundFloat(val, 2), true
		}
	}
	// Case 5: regex fallback for e.g. "12.3ms"
	if match := routeProbeRTTValRe.FindStringSubmatch(tok); len(match) >= 1 && strings.Contains(lower, "ms") {
		if strings.HasPrefix(lower, "<") {
			return 0.5, true
		}
		if len(match) >= 2 && match[1] != "" {
			if val, err := strconv.ParseFloat(strings.ReplaceAll(match[1], ",", "."), 64); err == nil && val >= 0 {
				return roundFloat(val, 2), true
			}
		}
	}
	return 0, false
}

func collectParsedRouteHops(byHop map[int]*probeRouteProbeHop, probeCounts map[int]int) []probeRouteProbeHop {
	if len(byHop) == 0 {
		return nil
	}
	keys := make([]int, 0, len(byHop))
	for k := range byHop {
		keys = append(keys, k)
	}
	sort.Ints(keys)

	out := make([]probeRouteProbeHop, 0, len(keys))
	for _, k := range keys {
		entry := *byHop[k]
		totalProbes := probeCounts[k]
		if len(entry.LatenciesMS) > 0 {
			sum := 0.0
			for _, v := range entry.LatenciesMS {
				sum += v
			}
			entry.LatencyMS = roundFloat(sum/float64(len(entry.LatenciesMS)), 2)
			if totalProbes < len(entry.LatenciesMS) {
				totalProbes = len(entry.LatenciesMS)
			}
			entry.LossPercent = roundFloat(float64(totalProbes-len(entry.LatenciesMS))*100.0/float64(totalProbes), 1)
		} else {
			entry.LatencyMS = -1
			if entry.IP == "" {
				entry.Timeout = true
				entry.LossPercent = 100
			}
		}
		out = append(out, entry)
	}
	return out
}

func finalizeProbeRouteProbeHops(hops []probeRouteProbeHop, resolvedIPStr string) ([]probeRouteProbeHop, bool, float64) {
	if len(hops) == 0 {
		return nil, false, -1
	}
	sort.Slice(hops, func(i, j int) bool {
		return hops[i].Hop < hops[j].Hop
	})
	targetIP := net.ParseIP(strings.TrimSpace(resolvedIPStr))
	reachedIdx := -1
	for i := range hops {
		if hops[i].IP != "" && targetIP != nil {
			if parsed := net.ParseIP(hops[i].IP); parsed != nil && parsed.Equal(targetIP) {
				reachedIdx = i
				break
			}
		}
	}

	if reachedIdx >= 0 {
		hops = hops[:reachedIdx+1]
	} else {
		// Trim long runs of trailing timeout hops so display stays readable.
		lastResponding := -1
		for i := len(hops) - 1; i >= 0; i-- {
			if !hops[i].Timeout && hops[i].IP != "" {
				lastResponding = i
				break
			}
		}
		if lastResponding >= 0 {
			maxEnd := lastResponding + 4 // keep up to 3 trailing timeout hops
			if maxEnd < len(hops) {
				hops = hops[:maxEnd]
			}
		} else if len(hops) > 5 {
			hops = hops[:5]
		}
	}

	totalLat := -1.0
	if reachedIdx >= 0 && reachedIdx < len(hops) && hops[reachedIdx].LatencyMS >= 0 {
		totalLat = hops[reachedIdx].LatencyMS
	} else {
		for i := len(hops) - 1; i >= 0; i-- {
			if !hops[i].Timeout && hops[i].LatencyMS >= 0 {
				totalLat = hops[i].LatencyMS
				break
			}
		}
	}
	return hops, reachedIdx >= 0, totalLat
}

func normalizeProbeRouteProbeTarget(raw string) (string, error) {
	target := strings.TrimSpace(raw)
	if target == "" {
		return "", fmt.Errorf("route probe target is required")
	}
	// Strip accidental brackets around IPv6 literal.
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

func normalizeProbeRouteProbeTasks(raw []probeRouteProbeTaskPayload) []probeRouteProbeTaskPayload {
	seen := make(map[string]bool)
	out := make([]probeRouteProbeTaskPayload, 0, len(raw))
	for _, item := range raw {
		id := strings.TrimSpace(item.ID)
		if id == "" || seen[id] || !item.Enabled {
			continue
		}
		target, err := normalizeProbeRouteProbeTarget(item.Target)
		if err != nil {
			continue
		}
		item.ID = id
		item.Name = strings.Join(strings.Fields(strings.TrimSpace(item.Name)), " ")
		item.Target = target
		item.MaxHops = normalizeProbeRouteProbeMaxHops(item.MaxHops)
		item.TimeoutMS = normalizeProbeRouteProbeTimeoutMS(item.TimeoutMS)
		item.CycleSec = normalizeProbeRouteProbeCycleSec(item.CycleSec)
		seen[id] = true
		out = append(out, item)
	}
	return out
}
