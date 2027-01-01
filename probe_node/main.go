package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cloudhelper/probe_node/internal/controllerlink"
	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

var BuildVersion = "dev"

const defaultReportIntervalSec = 60

var reportIntervalSec atomic.Int64

var probeImmediateReportState = struct {
	mu   sync.Mutex
	send func() error
}{}

func setProbeImmediateReporter(send func() error) {
	probeImmediateReportState.mu.Lock()
	probeImmediateReportState.send = send
	probeImmediateReportState.mu.Unlock()
}

func triggerProbeImmediateReport() (bool, error) {
	probeImmediateReportState.mu.Lock()
	send := probeImmediateReportState.send
	probeImmediateReportState.mu.Unlock()
	if send == nil {
		return false, nil
	}
	return true, send()
}

type nodeStatus struct {
	Status    string `json:"status"`
	NodeID    string `json:"node_id,omitempty"`
	Version   string `json:"version,omitempty"`
	BuildKind string `json:"build_kind,omitempty"`
	Timestamp string `json:"timestamp"`
}

type nodeIdentity struct {
	NodeID    string `json:"node_id"`
	Secret    string `json:"secret"`
	UpdatedAt string `json:"updated_at"`
}

type probeReportPayload struct {
	GatewayProxy         *probeGatewayProxyConfig       `json:"gateway_proxy,omitempty"`
	Type                 string                         `json:"type"`
	NodeID               string                         `json:"node_id"`
	Platform             string                         `json:"platform,omitempty"`
	OS                   string                         `json:"os,omitempty"`
	Arch                 string                         `json:"arch,omitempty"`
	IPv4                 []string                       `json:"ipv4,omitempty"`
	IPv6                 []string                       `json:"ipv6,omitempty"`
	System               systemStatus                   `json:"system"`
	MachineUptimeSeconds int64                          `json:"machine_uptime_seconds,omitempty"`
	Version              string                         `json:"version,omitempty"`
	BuildKind            string                         `json:"build_kind,omitempty"`
	SpecialExit          probeSpecialExitRuntimeReport  `json:"special_exit,omitempty"`
	LinuxRouter          probeLinuxRouterRuntimeReport  `json:"linux_router,omitempty"`
	RelayStatus          []probeRouteRelayReportItem    `json:"relay_status,omitempty"`
	VirtualRouterBuffers probeVirtualRouterBufferReport `json:"virtual_router_buffers,omitempty"`
	Timestamp            string                         `json:"timestamp"`
}

type probeSpecialExitRuntimeReport struct {
	AppliedRevision int64                                `json:"applied_revision,omitempty"`
	AppliedSHA256   string                               `json:"applied_sha256,omitempty"`
	ExitReady       bool                                 `json:"exit_ready"`
	Healthy         bool                                 `json:"healthy"`
	MihomoVersion   string                               `json:"mihomo_version,omitempty"`
	ActiveSessions  int64                                `json:"active_sessions,omitempty"`
	BytesUp         int64                                `json:"bytes_up,omitempty"`
	BytesDown       int64                                `json:"bytes_down,omitempty"`
	Connectivity    []probeSpecialExitConnectivityReport `json:"connectivity,omitempty"`
	LastApplyError  string                               `json:"last_apply_error,omitempty"`
	UpdatedAt       string                               `json:"updated_at,omitempty"`
}

type probeSpecialExitConnectivityReport struct {
	Target    string `json:"target"`
	Reachable bool   `json:"reachable"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	Error     string `json:"error,omitempty"`
	CheckedAt string `json:"checked_at,omitempty"`
}

type probeLinuxRouterRuntimeReport struct {
	AppliedRevision     int64    `json:"applied_revision,omitempty"`
	AppliedSHA256       string   `json:"applied_sha256,omitempty"`
	GatewayProxyEnabled bool     `json:"gateway_proxy_enabled"`
	LocalIPProxyEnabled bool     `json:"local_ip_proxy_enabled"`
	OneArmRouterEnabled bool     `json:"one_arm_router_enabled"`
	Healthy             bool     `json:"healthy"`
	FailOpen            bool     `json:"fail_open"`
	Interface           string   `json:"interface,omitempty"`
	GatewayAddress      string   `json:"gateway_address,omitempty"`
	UpstreamGateway     string   `json:"upstream_gateway,omitempty"`
	OneArmSubnetCIDR    string   `json:"one_arm_subnet_cidr,omitempty"`
	OneArmGateway       string   `json:"one_arm_gateway,omitempty"`
	PublishedCIDRs      []string `json:"published_cidrs,omitempty"`
	AllowedNodeIDs      []string `json:"allowed_node_ids,omitempty"`
	TUNRXPackets        uint64   `json:"tun_rx_packets,omitempty"`
	TUNRXBytes          uint64   `json:"tun_rx_bytes,omitempty"`
	TUNTXPackets        uint64   `json:"tun_tx_packets,omitempty"`
	TUNTXBytes          uint64   `json:"tun_tx_bytes,omitempty"`
	LatencyMS           int64    `json:"latency_ms,omitempty"`
	LastApplyError      string   `json:"last_apply_error,omitempty"`
	UpdatedAt           string   `json:"updated_at,omitempty"`
}

type systemStatus struct {
	CPUPercent           float64 `json:"cpu_percent"`
	MemoryTotalBytes     uint64  `json:"memory_total_bytes"`
	MemoryUsedBytes      uint64  `json:"memory_used_bytes"`
	MemoryUsedPercent    float64 `json:"memory_used_percent"`
	SwapTotalBytes       uint64  `json:"swap_total_bytes"`
	SwapUsedBytes        uint64  `json:"swap_used_bytes"`
	SwapUsedPercent      float64 `json:"swap_used_percent"`
	DiskTotalBytes       uint64  `json:"disk_total_bytes"`
	DiskUsedBytes        uint64  `json:"disk_used_bytes"`
	DiskUsedPercent      float64 `json:"disk_used_percent"`
	NetworkRXBytes       uint64  `json:"network_rx_bytes"`
	NetworkTXBytes       uint64  `json:"network_tx_bytes"`
	NetworkAvailable     bool    `json:"network_traffic_available"`
	NetworkRXBytesPerSec uint64  `json:"network_rx_bytes_per_sec"`
	NetworkTXBytesPerSec uint64  `json:"network_tx_bytes_per_sec"`
	NetworkRateAvailable bool    `json:"network_rate_available"`
	TCPConnections       *int    `json:"tcp_connections,omitempty"`
	UDPConnections       *int    `json:"udp_connections,omitempty"`
	ProcessCount         *int    `json:"process_count,omitempty"`
}

type cpuSnapshot struct {
	total uint64
	idle  uint64
}

type cpuSampler struct {
	hasPrev bool
	prev    cpuSnapshot
}

type probeControlMessage struct {
	Type                string                           `json:"type"`
	Mode                string                           `json:"mode"`
	Action              string                           `json:"action"`
	Protocol            string                           `json:"protocol"`
	RouteID             string                           `json:"route_id"`
	RouteType           string                           `json:"route_type"`
	ClientEntryID       string                           `json:"client_entry_id,omitempty"`
	ClientEntryType     string                           `json:"client_entry_type,omitempty"`
	Name                string                           `json:"name"`
	UserID              string                           `json:"user_id"`
	UserPublicKey       string                           `json:"user_public_key"`
	RouteSecret         string                           `json:"route_secret"`
	AuthTicket          string                           `json:"auth_ticket"`
	Role                string                           `json:"role"`
	ListenHost          string                           `json:"listen_host"`
	ListenPort          int                              `json:"listen_port"`
	RouteLayer          string                           `json:"route_layer"`
	NextRouteLayer      string                           `json:"next_route_layer"`
	NextDialMode        string                           `json:"next_dial_mode"`
	InternalPort        int                              `json:"internal_port"`
	NextHost            string                           `json:"next_host"`
	NextPort            int                              `json:"next_port"`
	PrevHost            string                           `json:"prev_host"`
	PrevPort            int                              `json:"prev_port"`
	PrevRouteLayer      string                           `json:"prev_route_layer"`
	PrevDialMode        string                           `json:"prev_dial_mode"`
	RequireUserAuth     bool                             `json:"require_user_auth"`
	NextAuthMode        string                           `json:"next_auth_mode"`
	SessionID           string                           `json:"session_id"`
	Command             string                           `json:"command"`
	Cursor              int64                            `json:"cursor"`
	TimeoutSec          int                              `json:"timeout_sec"`
	ReleaseRepo         string                           `json:"release_repo"`
	ControllerBaseURL   string                           `json:"controller_base_url"`
	CertificateVersion  string                           `json:"certificate_version,omitempty"`
	IntervalSec         int                              `json:"interval_sec"`
	RequestID           string                           `json:"request_id"`
	URL                 string                           `json:"url,omitempty"`
	Lines               int                              `json:"lines"`
	SinceMinutes        int                              `json:"since_minutes"`
	MinLevel            string                           `json:"min_level"`
	Scope               string                           `json:"scope,omitempty"`
	Targets             []string                         `json:"targets,omitempty"`
	Target              string                           `json:"target,omitempty"`
	TaskID              string                           `json:"task_id,omitempty"`
	MaxHops             int                              `json:"max_hops,omitempty"`
	Count               int                              `json:"count,omitempty"`
	TimeoutMS           int                              `json:"timeout_ms,omitempty"`
	SourceNodeID        string                           `json:"source_node_id,omitempty"`
	TargetNodeID        string                           `json:"target_node_id,omitempty"`
	MaxBytes            int64                            `json:"max_bytes,omitempty"`
	MaxSeconds          int                              `json:"max_seconds,omitempty"`
	NetworkMonitorTasks []probeNetworkMonitorTaskPayload `json:"tasks,omitempty"`
	RouteProbeTasks     []probeRouteProbeTaskPayload     `json:"route_probe_tasks,omitempty"`
	ConsoleMethod       string                           `json:"console_method,omitempty"`
	ConsolePath         string                           `json:"console_path,omitempty"`
	ConsoleHeaders      map[string][]string              `json:"console_headers,omitempty"`
	ConsoleBody         string                           `json:"console_body,omitempty"`
	LocalConsole        bool                             `json:"local_console,omitempty"`
	UpdatedAt           string                           `json:"updated_at,omitempty"`
	Timestamp           string                           `json:"timestamp"`
}

type probeLaunchOptions struct {
	ListenAddr               string
	LocalListenAddr          string
	NodeID                   string
	NodeSecret               string
	ControllerURL            string
	ControllerWS             string
	ServiceName              string
	LocalConsoleEnabled      bool
	UpgradeVerify            bool
	UpgradeVerifyDurationSec int
	UpgradeVerifyBuildKind   string
	LocalTUNInstall          bool
}

func main() {
	reportIntervalSec.Store(defaultReportIntervalSec)
	options := parseProbeLaunchOptions()
	if options.LocalTUNInstall {
		if !activeProbeProductProfile.AllowLocalTUNInstall {
			log.Fatalf("local tun install mode is unavailable for build kind %s", currentProbeBuildKind())
		}
		initProbeLoggerWithStderrMirror()
		if exePath, err := os.Executable(); err == nil && strings.TrimSpace(exePath) != "" {
			debugLogPath := filepath.Join(filepath.Dir(exePath), "temp", "probe_local_tun_install_debug.log")
			if mkErr := os.MkdirAll(filepath.Dir(debugLogPath), 0o755); mkErr == nil {
				if f, openErr := os.OpenFile(debugLogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); openErr == nil {
					defer f.Close()
					initProbeLoggerWithExtraMirrors(f)
					logProbeInfof("probe local tun install debug log path: %s", debugLogPath)
				} else {
					logProbeWarnf("probe local tun install debug log open failed: %v", openErr)
				}
			} else {
				logProbeWarnf("probe local tun install debug log mkdir failed: %v", mkErr)
			}
		}
		if err := installProbeLocalTUNDriver(); err != nil {
			logProbeErrorf("probe local tun install mode failed: %v", err)
			var installErr *probeLocalTUNInstallError
			if errors.As(err, &installErr) && installErr != nil {
				if len(installErr.Diagnostic.Steps) > 0 {
					logProbeWarnf("probe local tun install diagnostic steps: %s", strings.Join(installErr.Diagnostic.Steps, " | "))
				}
				logProbeErrorf(
					"probe local tun install/check failed: code=%s stage=%s hint=%s details=%s",
					strings.TrimSpace(installErr.Diagnostic.Code),
					strings.TrimSpace(installErr.Diagnostic.Stage),
					strings.TrimSpace(installErr.Diagnostic.Hint),
					strings.TrimSpace(installErr.Diagnostic.Details),
				)
			}
			log.Fatalf("probe local tun install mode failed: %v", err)
		}
		logProbeInfof("probe local tun install mode finished")
		return
	}
	closeLogFile := initProbeNodeRuntimeLogger()
	defer closeLogFile()

	if options.UpgradeVerify {
		if err := runProbeUpgradeVerifyMode(options); err != nil {
			logProbeErrorf("probe upgrade verification failed: %v", err)
			log.Fatalf("probe upgrade verification failed: %v", err)
		}
		return
	}
	releaseStartupGate, err := enterProbeNodeStartupGate()
	if err != nil {
		logProbeErrorf("probe node startup gate failed: %v", err)
		log.Fatalf("probe node startup gate failed: %v", err)
	}
	defer releaseStartupGate()

	if err := runProbeNodeEntry(options); err != nil {
		logProbeErrorf("probe node exited unexpectedly: %v", err)
		log.Fatalf("probe node exited unexpectedly: %v", err)
	}
}

func initProbeNodeRuntimeLogger() func() {
	if currentProbeBuildKind() != probeBuildKindNormal {
		logDir, err := resolveProbeProductWorkingPath(activeProbeProductProfile.RuntimeLogDir)
		if err != nil {
			initProbeLoggerWithStderrMirror()
			return func() {}
		}
		return initProbeNodeRuntimeLoggerAt(logDir, activeProbeProductProfile.RuntimeLogFile)
	}
	exePath, err := os.Executable()
	if err != nil || strings.TrimSpace(exePath) == "" {
		initProbeLoggerWithStderrMirror()
		return func() {}
	}
	logDir := filepath.Join(filepath.Dir(exePath), activeProbeProductProfile.RuntimeLogDir)
	return initProbeNodeRuntimeLoggerAt(logDir, activeProbeProductProfile.RuntimeLogFile)
}

func initProbeNodeRuntimeLoggerAt(logDir string, logFile string) func() {
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		initProbeLoggerWithStderrMirror()
		logProbeWarnf("probe runtime log directory create failed: %v", err)
		return func() {}
	}
	logPath := filepath.Join(logDir, strings.TrimSpace(logFile))
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		initProbeLoggerWithStderrMirror()
		logProbeWarnf("probe runtime log open failed: path=%s err=%v", logPath, err)
		return func() {}
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		_ = f.Close()
		initProbeLoggerWithStderrMirror()
		logProbeWarnf("probe runtime log seek failed: path=%s err=%v", logPath, err)
		return func() {}
	}
	runtimeLogWriter := newProbeRotatingLogFileWriter(logPath, f, probeLogMaxBytes)
	initProbeLoggerWithExtraMirrors(runtimeLogWriter)
	logProbeInfof("probe runtime log path: %s", logPath)
	logProbeInfof("probe runtime logger initialized: version=%s pid=%d", BuildVersion, os.Getpid())
	return func() {
		_ = runtimeLogWriter.Close()
	}
}

func parseProbeLaunchOptions() probeLaunchOptions {
	options := probeLaunchOptions{}
	flag.StringVar(&options.ListenAddr, "listen", "", "probe listen address (fallback: PROBE_NODE_LISTEN or :16030)")
	flag.StringVar(&options.LocalListenAddr, "local-listen", "", "probe local console listen address (fallback: PROBE_LOCAL_LISTEN or 127.0.0.1:16032)")
	flag.StringVar(&options.NodeID, "node-id", "", "probe node id (fallback: PROBE_NODE_ID)")
	flag.StringVar(&options.NodeSecret, "node-secret", "", "probe node secret (fallback: PROBE_NODE_SECRET)")
	flag.StringVar(&options.ControllerURL, "controller-url", "", "controller base url, e.g. https://127.0.0.1:15030 (fallback: PROBE_CONTROLLER_URL)")
	flag.StringVar(&options.ControllerWS, "controller-ws", "", "controller websocket url, e.g. wss://127.0.0.1:15030/api/probe (fallback: PROBE_CONTROLLER_WS)")
	flag.StringVar(&options.ServiceName, "service-name", "", "windows service name")
	flag.BoolVar(&options.LocalConsoleEnabled, "local-console", parseProbeBoolEnv("PROBE_LOCAL_CONSOLE_ENABLED", false), "enable probe local console listener (fallback: PROBE_LOCAL_CONSOLE_ENABLED; default: false)")
	flag.BoolVar(&options.UpgradeVerify, "upgrade-verify", false, "internal: run upgrade verification mode")
	flag.IntVar(&options.UpgradeVerifyDurationSec, "upgrade-verify-duration", defaultUpgradeVerifyDurationSec, "internal: upgrade verification duration in seconds")
	flag.StringVar(&options.UpgradeVerifyBuildKind, "upgrade-verify-build-kind", "", "internal: expected candidate build kind")
	if activeProbeProductProfile.AllowLocalTUNInstall {
		flag.BoolVar(&options.LocalTUNInstall, "local-tun-install", false, "internal: run local tun install mode")
	}
	flag.Parse()
	return options
}

func parseProbeBoolEnv(name string, fallback bool) bool {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	switch strings.ToLower(value) {
	case "1", "true", "yes", "y", "on", "enable", "enabled":
		return true
	case "0", "false", "no", "n", "off", "disable", "disabled":
		return false
	default:
		return fallback
	}
}

func runProbeNode(options probeLaunchOptions) error {
	if err := probeProductPlatformError(); err != nil {
		return err
	}
	identity, err := resolveNodeIdentity(strings.TrimSpace(options.NodeID), strings.TrimSpace(options.NodeSecret))
	if err != nil {
		return fmt.Errorf("failed to load node identity: %w", err)
	}
	if err := loadProbeGatewayConfig(); err != nil {
		logProbeWarnf("gateway config unavailable: %v", err)
	}
	if err := startProbeProductRuntime(identity.NodeID); err != nil {
		logProbeWarnf("probe product runtime startup pending: %v", err)
	}
	if activeProbeProductProfile.EnableLocalConsole || activeProbeProductProfile.EnableLocalProxy {
		if _, err := ensureProbeLocalAuthManager(); err != nil {
			return fmt.Errorf("failed to initialize local console auth: %w", err)
		}
		if err := ensureprobeLocalRouteDefaultsInitialized(); err != nil {
			return fmt.Errorf("failed to initialize local proxy default files: %w", err)
		}
		if err := loadProbeRouteAuthBlacklistFromDisk(); err != nil {
			logProbeWarnf("probe route auth blacklist restore failed: %v", err)
		}
	}
	if activeProbeProductProfile.EnableVRoutePlatformInterface {
		applyProbeLocalTUNEgressPersistentState(currentProbeLocalTUNEgressPersistentStateBestEffort())
		startProbeLocalTUNEgressGuardian()
		defer stopProbeLocalTUNEgressGuardian()
	}
	if activeProbeProductProfile.EnableSystemDNS {
		ensureProbeVirtualRouterDNSRuntime()
	}
	controllerBaseURL := resolveProbeControllerBaseURL(strings.TrimSpace(options.ControllerURL), strings.TrimSpace(options.ControllerWS))
	setprobeLocalRouteRuntimeContext(identity, controllerBaseURL)
	if activeProbeProductProfile.EnableLocalProxy {
		if err := reconcileProbeVRouteProxyRuntime(loadProbeVirtualRouterLocalSettings()); err != nil {
			logProbeWarnf("probe vroute proxy startup failed: %v", err)
		}
		startProbeVRouteProxyRecoveryLoop()
	}

	if activeProbeProductProfile.EnableLocalConsole {
		ensureProbeLocalListenConfigDefaults()
	}
	if activeProbeProductProfile.EnableLocalConsole && (options.LocalConsoleEnabled || activeProbeProductProfile.EnableLocalConsoleByDefault) {
		if err := applyProbeLocalConsoleListenerEnabled(true, strings.TrimSpace(options.LocalListenAddr), "startup"); err != nil {
			return fmt.Errorf("failed to start local console: %w", err)
		}
	} else {
		logProbeInfof("probe local console listener disabled by default; controller proxy remains available")
	}

	if wsURL := resolveProbeEndpoints(strings.TrimSpace(options.ControllerWS), strings.TrimSpace(options.ControllerURL)); wsURL != "" {
		go startProbeReporter(wsURL, identity)
	} else {
		logProbeWarnf("probe reporter disabled: set PROBE_CONTROLLER_URL or PROBE_CONTROLLER_WS")
	}
	startProbeRouteConfigSyncLoop(identity, controllerBaseURL)
	if activeProbeProductProfile.EnableSyncScheduler {
		startProbeSyncScheduler(identity)
	}
	if activeProbeProductProfile.EnableDDNSScheduler {
		startProbeDDNSScheduler()
	}

	logProbeInfof("probe node started: node_id=%s version=%s build_kind=%s", identity.NodeID, BuildVersion, currentProbeBuildKind())
	if activeProbeProductProfile.EnableLocalTUNStartupRecovery {
		startProbeLocalTUNStartupRecoveryAsync()
	}
	stopSignal := make(chan os.Signal, 1)
	signal.Notify(stopSignal, os.Interrupt, syscall.SIGTERM)
	<-stopSignal
	signal.Stop(stopSignal)
	stopProbeProductRuntime()
	if activeProbeProductProfile.EnableLocalProxy {
		stopProbeVRouteProxyRuntime()
	}
	if activeProbeProductProfile.EnableSystemDNS {
		stopProbeVirtualRouterDNSService()
		if err := restoreProbeVirtualRouterSystemDNS(); err != nil {
			logProbeWarnf("probe virtual router system dns shutdown restore failed: %v", err)
		}
	}
	return nil
}

func buildProbeNodeHTTPMux(identity nodeIdentity) *http.ServeMux {
	mux := http.NewServeMux()
	registerProbeOpenAIStyleCamouflageRoutes(mux)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, nodeStatus{
			Status:    "ok",
			NodeID:    identity.NodeID,
			Version:   BuildVersion,
			BuildKind: currentProbeBuildKind(),
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/api/node/info", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, nodeStatus{
			Status:    "ok",
			NodeID:    identity.NodeID,
			Version:   BuildVersion,
			BuildKind: currentProbeBuildKind(),
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		})
	})
	return mux
}

func buildProbeOpenAIStyleModelsListPayload() map[string]any {
	return map[string]any{
		"object": "list",
		"data": []any{
			map[string]any{
				"id":       "gpt-4o-mini",
				"object":   "model",
				"created":  1686935002,
				"owned_by": "openai",
			},
		},
	}
}

func writeProbeOpenAIStyleUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeJSON(w, http.StatusUnauthorized, map[string]any{
		"error": map[string]any{
			"message": "Incorrect API key provided.",
			"type":    "invalid_request_error",
			"param":   nil,
			"code":    "invalid_api_key",
		},
	})
}

func writeProbeOpenAIStyleMethodNotAllowed(w http.ResponseWriter, method string) {
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{
		"error": map[string]any{
			"message": fmt.Sprintf("Method %s is not allowed for this endpoint.", strings.TrimSpace(method)),
			"type":    "invalid_request_error",
			"param":   nil,
			"code":    "method_not_allowed",
		},
	})
}

func probeOpenAIStyleJitterDuration() time.Duration {
	const minMs = int64(300)
	const spanMs = int64(701)
	offset := time.Now().UnixNano() % spanMs
	if offset < 0 {
		offset = -offset
	}
	return time.Duration(minMs+offset) * time.Millisecond
}

func sleepProbeOpenAIStyleJitter() {
	time.Sleep(probeOpenAIStyleJitterDuration())
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func detectHostName() string {
	hostname, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(hostname)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func resolveNodeIdentity(explicitNodeID string, explicitSecret string) (nodeIdentity, error) {
	dataDir, err := resolveDataDir()
	if err != nil {
		return nodeIdentity{}, err
	}

	identityPath := filepath.Join(dataDir, "node_identity.json")
	existing := nodeIdentity{}
	raw, err := os.ReadFile(identityPath)
	if err == nil {
		_ = json.Unmarshal(raw, &existing)
	} else if !os.IsNotExist(err) {
		return nodeIdentity{}, fmt.Errorf("read node identity: %w", err)
	}

	nodeID := firstNonEmpty(
		strings.TrimSpace(explicitNodeID),
		strings.TrimSpace(os.Getenv("PROBE_NODE_ID")),
		strings.TrimSpace(existing.NodeID),
		detectHostName(),
		"probe-node",
	)
	secret := firstNonEmpty(
		strings.TrimSpace(explicitSecret),
		strings.TrimSpace(os.Getenv("PROBE_NODE_SECRET")),
		strings.TrimSpace(existing.Secret),
		randomSecret(32),
	)

	identity := nodeIdentity{
		NodeID:    nodeID,
		Secret:    secret,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}

	payload, err := json.MarshalIndent(identity, "", "  ")
	if err != nil {
		return nodeIdentity{}, fmt.Errorf("marshal node identity: %w", err)
	}
	payload = append(payload, '\n')
	if err := os.WriteFile(identityPath, payload, 0o600); err != nil {
		return nodeIdentity{}, fmt.Errorf("write node identity: %w", err)
	}

	return identity, nil
}

func resolveDataDir() (string, error) {
	if currentProbeBuildKind() != probeBuildKindNormal {
		if envDir := strings.TrimSpace(os.Getenv("PROBE_NODE_DATA_DIR")); envDir != "" {
			dataDir, err := filepath.Abs(envDir)
			if err != nil {
				return "", err
			}
			if err := os.MkdirAll(dataDir, 0o755); err != nil {
				return "", err
			}
			return dataDir, nil
		}
		dataDir, err := resolveProbeProductWorkingPath(activeProbeProductProfile.DataDir)
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			return "", err
		}
		return dataDir, nil
	}
	candidates := make([]string, 0, 4)
	if envDir := strings.TrimSpace(os.Getenv("PROBE_NODE_DATA_DIR")); envDir != "" {
		candidates = append(candidates, envDir)
	}
	candidates = append(candidates, filepath.Join(".", "data"))
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exePath)
		candidates = append(candidates,
			filepath.Join(exeDir, "data"),
			filepath.Join(exeDir, "..", "data"),
		)
	}

	seen := map[string]struct{}{}
	for _, candidate := range candidates {
		absPath, err := filepath.Abs(candidate)
		if err != nil {
			continue
		}
		if _, ok := seen[absPath]; ok {
			continue
		}
		seen[absPath] = struct{}{}

		if err := os.MkdirAll(absPath, 0o755); err == nil {
			return absPath, nil
		}
	}

	return "", fmt.Errorf("failed to resolve data directory")
}

func randomSecret(length int) string {
	if length <= 0 {
		return ""
	}
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
	b := make([]byte, length)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("node-secret-%d", time.Now().UnixNano())
	}
	out := make([]byte, length)
	for i := range b {
		out[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(out)
}

func resolveProbeEndpoints(explicitWSURL string, explicitControllerURL string) string {
	rawWS := firstNonEmpty(strings.TrimSpace(explicitWSURL), strings.TrimSpace(os.Getenv("PROBE_CONTROLLER_WS")))
	if rawWS != "" {
		u, err := url.Parse(rawWS)
		if err == nil && (strings.EqualFold(u.Scheme, "ws") || strings.EqualFold(u.Scheme, "wss")) {
			if strings.TrimSpace(u.Path) == "" || strings.TrimSpace(u.Path) == "/" {
				u.Path = "/api/probe"
			}
			u.RawQuery = ""
			u.Fragment = ""
			return u.String()
		}
		log.Printf("warning: invalid PROBE_CONTROLLER_WS=%q", rawWS)
	}

	rawController := firstNonEmpty(strings.TrimSpace(explicitControllerURL), strings.TrimSpace(os.Getenv("PROBE_CONTROLLER_URL")))
	if rawController == "" {
		return ""
	}

	u, err := url.Parse(rawController)
	if err != nil {
		log.Printf("warning: invalid PROBE_CONTROLLER_URL=%q: %v", rawController, err)
		return ""
	}

	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme == "https" {
		u.Scheme = "wss"
	} else if scheme == "http" {
		u.Scheme = "ws"
	} else {
		log.Printf("warning: unsupported PROBE_CONTROLLER_URL scheme=%q", u.Scheme)
		return ""
	}

	u.Path = "/api/probe"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func startProbeReporter(wsURL string, identity nodeIdentity) {
	sampler := &cpuSampler{}
	defaultNetworkRateSampler.prime()
	for {
		if err := runProbeReporterSession(wsURL, identity, sampler); err != nil {
			log.Printf("probe reporter disconnected: %v", err)
		}
		time.Sleep(5 * time.Second)
	}
}

func runProbeReporterSession(wsURL string, identity nodeIdentity, sampler *cpuSampler) error {
	// DNS resolution is deferred so a cached origin IP still works during DNS failure.
	dialer := &websocket.Dialer{HandshakeTimeout: 10 * time.Second, NetDialTLSContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		target, e := resolveProbeLocalURLDialTarget(wsURL)
		if e != nil {
			return nil, e
		}
		return newProbeResolvedConnectionDialContext(target, 5*time.Second, &tls.Config{MinVersion: tls.VersionTLS12, ServerName: target.ServerName})(ctx, network, address)
	}}
	authHeaders, err := buildProbeAuthHeaders(identity, wsURL, http.MethodGet)
	if err != nil {
		return err
	}
	headers := http.Header{}
	for key, value := range authHeaders {
		headers.Set(key, value)
	}
	wsConn, _, direct, err := controllerlink.Default.DialWebSocket(context.Background(), wsURL, headers, dialer, probeControllerDirectDial)
	if err != nil {
		return err
	}
	defer wsConn.Close()
	started := time.Now()
	defer func() { controllerlink.Default.SessionEnded(wsURL, direct, time.Since(started)) }()

	session, err := yamux.Client(newWebSocketNetConn(wsConn), yamux.DefaultConfig())
	if err != nil {
		return err
	}
	defer session.Close()

	stream, err := session.Open()
	if err != nil {
		return err
	}
	defer stream.Close()
	encoder := json.NewEncoder(stream)
	decoder := json.NewDecoder(stream)

	writeMu := &sync.Mutex{}
	attachProbeReporterRPCChannel(stream, encoder, writeMu)
	defer detachProbeReporterRPCChannel()
	setProbeImmediateReporter(func() error {
		return sendProbeReport(stream, encoder, identity, sampler, writeMu)
	})
	defer setProbeImmediateReporter(nil)

	log.Printf("probe reporter connected: %s", wsURL)

	if err := sendProbeReport(stream, encoder, identity, sampler, writeMu); err != nil {
		return err
	}

	readErrCh := make(chan error, 1)
	go func() {
		for {
			var raw json.RawMessage
			if readErr := decoder.Decode(&raw); readErr != nil {
				readErrCh <- readErr
				return
			}
			if handleProbeReporterRPCResponseRaw(raw) {
				continue
			}
			var msg probeControlMessage
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			processProbeControlMessage(msg, identity, stream, encoder, writeMu)
		}
	}()

	for {
		wait := currentReportIntervalDuration()
		select {
		case err := <-readErrCh:
			return err
		case <-time.After(wait):
			if err := sendProbeReport(stream, encoder, identity, sampler, writeMu); err != nil {
				return err
			}
		}
	}
}

func sendProbeReport(stream net.Conn, encoder *json.Encoder, identity nodeIdentity, sampler *cpuSampler, writeMu *sync.Mutex) error {
	ipv4, ipv6 := collectIPs()
	system := collectSystemStatus(sampler)
	payload := probeReportPayload{
		Type:                 "report",
		NodeID:               identity.NodeID,
		Platform:             probeRuntimePlatform(),
		OS:                   runtime.GOOS,
		Arch:                 runtime.GOARCH,
		IPv4:                 ipv4,
		IPv6:                 ipv6,
		System:               system,
		MachineUptimeSeconds: readMachineUptimeSeconds(),
		Version:              BuildVersion,
		BuildKind:            currentProbeBuildKind(),
		SpecialExit:          probeProductSpecialExitReport(),
		LinuxRouter:          probeProductLinuxRouterReport(),
		GatewayProxy:         currentProbeGatewayConfig(),
		RelayStatus:          snapshotProbeRouteRelayReports(),
		VirtualRouterBuffers: snapshotProbeVirtualRouterBuffers(),
		Timestamp:            time.Now().UTC().Format(time.RFC3339),
	}

	writeMu.Lock()
	defer writeMu.Unlock()
	_ = stream.SetWriteDeadline(time.Now().Add(10 * time.Second))
	err := encoder.Encode(payload)
	_ = stream.SetWriteDeadline(time.Time{})
	return err
}

func probeRuntimePlatform() string {
	if runtime.GOOS == "android" {
		return "android"
	}
	return "desktop"
}

func processProbeControlMessage(msg probeControlMessage, identity nodeIdentity, stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex) {
	typeName := strings.TrimSpace(strings.ToLower(msg.Type))
	if typeName == "info_box_changed" {
		publishProbeInfoBoxChanged(msg.UpdatedAt)
		return
	}
	if typeName == "report_interval" {
		if sec := normalizeReportInterval(msg.IntervalSec); sec > 0 {
			reportIntervalSec.Store(int64(sec))
			log.Printf("probe reporter interval updated: %ds", sec)
		}
		return
	}
	if typeName == "logs_get" {
		go runProbeLogFetch(msg, identity, stream, encoder, writeMu)
		return
	}
	if typeName == "tcp_debug_get" {
		go runProbeTCPDebugFetch(msg, identity, stream, encoder, writeMu)
		return
	}
	if typeName == "speed_debug_get" {
		go runProbeSpeedDebugFetch(msg, identity, stream, encoder, writeMu)
		return
	}
	if typeName == "network_monitor_test" {
		go runProbeNetworkMonitorTest(msg, identity, stream, encoder, writeMu)
		return
	}
	if typeName == "network_monitor_tasks" {
		go applyProbeNetworkMonitorTasks(msg, identity, stream, encoder, writeMu)
		return
	}
	if typeName == "route_probe_test" {
		go runProbeRouteProbeTest(msg, identity, stream, encoder, writeMu)
		return
	}
	if typeName == "route_probe_tasks" {
		go applyProbeRouteProbeTasks(msg, identity, stream, encoder, writeMu)
		return
	}
	if typeName == "shell_exec" {
		go runProbeShellExec(msg, identity, stream, encoder, writeMu)
		return
	}
	if typeName == "shell_session_control" {
		go runProbeShellSessionControl(msg, identity, stream, encoder, writeMu)
		return
	}
	if typeName == "subscription_fetch" {
		go runProbeSubscriptionFetch(msg, identity, stream, encoder, writeMu)
		return
	}
	if typeName == "route_config_sync" {
		scheduleProbeRouteConfigSyncControl(msg, identity)
		return
	}
	if typeName == "certificate_sync" {
		go runProbeCertificateSyncControl(msg, identity)
		return
	}
	if typeName == "report_once" {
		go runProbeReportOnceControl(identity, stream, encoder, writeMu)
		return
	}
	if typeName == "virtual_router_buffers_reset" {
		go runProbeVirtualRouterBuffersResetControl(identity, stream, encoder, writeMu)
		return
	}
	if typeName == "virtual_router_latency_probe" {
		go runProbeVirtualRouterLatencyProbeControl(identity, stream, encoder, writeMu)
		return
	}
	if typeName == "virtual_router_speed_test" {
		go runProbeVirtualRouterSpeedTestControl(msg, identity, stream, encoder, writeMu)
		return
	}
	if typeName == "local_console_bridge" {
		go runProbeLocalConsoleBridge(msg, identity, stream, encoder, writeMu)
		return
	}
	if typeName == "local_console_control" {
		go runProbeLocalConsoleControl(msg)
		return
	}
	if typeName != "upgrade" {
		return
	}
	go runProbeUpgrade(msg, identity)
}

func writeProbeStreamJSON(stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex, payload any) error {
	if writeMu != nil {
		writeMu.Lock()
		defer writeMu.Unlock()
	}
	_ = stream.SetWriteDeadline(time.Now().Add(10 * time.Second))
	err := encoder.Encode(payload)
	_ = stream.SetWriteDeadline(time.Time{})
	return err
}

func signProbeConnect(secret, nodeID, challenge, method, requestPath string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	canonical := strings.Join([]string{
		strings.TrimSpace(nodeID),
		strings.TrimSpace(challenge),
		strings.ToUpper(strings.TrimSpace(method)),
		strings.TrimSpace(requestPath),
	}, "\n")
	_, _ = mac.Write([]byte(canonical))
	return hex.EncodeToString(mac.Sum(nil))
}

func buildProbeAuthHeaders(identity nodeIdentity, targetURL string, method string) (map[string]string, error) {
	controllerlink.Default.Remember(targetURL, identity.NodeID, identity.Secret)
	challenge, requestPath, err := fetchProbeAuthChallenge(targetURL, identity.NodeID)
	if err != nil {
		return nil, err
	}
	signature := signProbeConnect(identity.Secret, identity.NodeID, challenge, method, requestPath)
	return map[string]string{
		"X-Probe-Node-Id":   strings.TrimSpace(identity.NodeID),
		"X-Probe-Rand":      challenge,
		"X-Probe-Signature": signature,
	}, nil
}

func applyProbeAuthHeaders(req *http.Request, identity nodeIdentity) error {
	if req == nil || req.URL == nil {
		return errors.New("probe auth request url is required")
	}
	headers, err := buildProbeAuthHeaders(identity, req.URL.String(), req.Method)
	if err != nil {
		return err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	return nil
}

func fetchProbeAuthChallenge(targetURL string, nodeID string) (string, string, error) {
	target, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil {
		return "", "", err
	}
	switch strings.ToLower(strings.TrimSpace(target.Scheme)) {
	case "ws":
		target.Scheme = "http"
	case "wss":
		target.Scheme = "https"
	case "http", "https":
	default:
		return "", "", fmt.Errorf("unsupported probe auth target scheme: %s", target.Scheme)
	}
	requestPath := target.EscapedPath()
	upgradePriority := controllerlink.IsUpgradePath(target.Path)
	if requestPath == "" {
		requestPath = "/"
	}
	if strings.TrimSpace(target.RawQuery) != "" {
		requestPath += "?" + target.RawQuery
	}
	target.Path = "/api/probe/auth/challenge"
	target.RawPath = ""
	query := url.Values{}
	query.Set("node_id", strings.TrimSpace(nodeID))
	target.RawQuery = query.Encode()
	target.Fragment = ""

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Accept", "application/json")
	if upgradePriority {
		req = req.WithContext(controllerlink.WithUpgradePriority(req.Context()))
	}
	client, closeClient, err := newProbeResolvedHTTPClientForURL(target.String(), 10*time.Second)
	if err != nil {
		return "", "", err
	}
	defer closeClient()
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", "", fmt.Errorf("probe auth challenge failed: status=%d body=%s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload struct {
		Challenge string `json:"challenge"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&payload); err != nil {
		return "", "", err
	}
	challenge := strings.TrimSpace(payload.Challenge)
	if challenge == "" {
		return "", "", errors.New("probe auth challenge is empty")
	}
	return challenge, requestPath, nil
}

func randomHexToken(size int) string {
	if size <= 0 {
		size = 8
	}
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func runProbeLocalConsoleControl(msg probeControlMessage) {
	if !activeProbeProductProfile.EnableLocalConsole {
		logProbeWarnf("probe local console control rejected for build_kind=%s", currentProbeBuildKind())
		return
	}
	if err := applyProbeLocalConsoleListenerEnabled(msg.LocalConsole, "", "controller control"); err != nil {
		logProbeWarnf("probe local console control failed: enabled=%t err=%v", msg.LocalConsole, err)
		return
	}
	logProbeInfof("probe local console control applied: enabled=%t", msg.LocalConsole)
}

func runProbeRouteConfigSyncControl(msg probeControlMessage, identity nodeIdentity) {
	controllerBaseURL := resolveProbeControllerBaseURL(strings.TrimSpace(msg.ControllerBaseURL), "")
	if strings.TrimSpace(controllerBaseURL) == "" {
		runtimeContext := currentprobeLocalRouteRuntimeContext()
		controllerBaseURL = strings.TrimSpace(runtimeContext.ControllerBaseURL)
	}
	if strings.TrimSpace(controllerBaseURL) == "" {
		logProbeWarnf("probe route config sync skipped: controller base url is empty")
		return
	}
	logProbeInfof("probe route config sync requested by controller")
	syncErr := syncProbeRouteConfig(identity, controllerBaseURL)
	if sent, reportErr := triggerProbeImmediateReport(); reportErr != nil {
		logProbeWarnf("probe route config sync immediate report failed: err=%v", reportErr)
	} else if sent {
		logProbeInfof("probe route config sync state reported")
	}
	if syncErr != nil {
		logProbeWarnf("probe route config sync failed: err=%v", syncErr)
	}
}

func runProbeCertificateSyncControl(msg probeControlMessage, identity nodeIdentity) {
	controllerBaseURL := resolveProbeControllerBaseURL(strings.TrimSpace(msg.ControllerBaseURL), "")
	if strings.TrimSpace(controllerBaseURL) == "" {
		controllerBaseURL = strings.TrimSpace(currentprobeLocalRouteRuntimeContext().ControllerBaseURL)
	}
	if strings.TrimSpace(controllerBaseURL) == "" {
		logProbeWarnf("probe certificate sync skipped: controller base url is empty")
		return
	}
	dataDir, err := resolveDataDir()
	if err != nil {
		logProbeWarnf("probe certificate sync failed: resolve data dir: %v", err)
		return
	}
	certPath := filepath.Join(dataDir, probeTLSCertFile)
	previous, _ := os.ReadFile(certPath)
	if _, err := refreshProbeServerCertificate(identity, controllerBaseURL); err != nil {
		logProbeWarnf("probe certificate sync failed: version=%s err=%v", strings.TrimSpace(msg.CertificateVersion), err)
		return
	}
	current, err := os.ReadFile(certPath)
	if err != nil {
		logProbeWarnf("probe certificate sync failed: read applied certificate: %v", err)
		return
	}
	if bytes.Equal(previous, current) {
		logProbeInfof("probe certificate sync already current: version=%s", strings.TrimSpace(msg.CertificateVersion))
		return
	}
	config := currentProbeVirtualRouterConfig()
	stopProbeVirtualRouterRuntimesExcept(map[string]struct{}{}, "probe tls certificate updated")
	applyProbeVirtualRouterConfigForNode(config, identity.NodeID)
	logProbeInfof("probe certificate sync applied: version=%s", strings.TrimSpace(msg.CertificateVersion))
}

func runProbeReportOnceControl(identity nodeIdentity, stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex) {
	logProbeInfof("probe report once requested by controller")
	if err := sendProbeReport(stream, encoder, identity, &cpuSampler{}, writeMu); err != nil {
		logProbeWarnf("probe report once failed: err=%v", err)
	}
}

func runProbeVirtualRouterBuffersResetControl(identity nodeIdentity, stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex) {
	resetProbeVirtualRouterBufferStats()
	logProbeInfof("probe virtual router buffer statistics reset by controller")
	if err := sendProbeReport(stream, encoder, identity, &cpuSampler{}, writeMu); err != nil {
		logProbeWarnf("probe virtual router buffer reset report failed: err=%v", err)
	}
}

func runProbeVirtualRouterLatencyProbeControl(identity nodeIdentity, stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex) {
	count := probeVirtualRouterPingPongAllRuntimes()
	logProbeInfof("probe virtual router latency probe completed: runtimes=%d", count)
	if stream == nil || encoder == nil {
		return
	}
	if err := sendProbeReport(stream, encoder, identity, &cpuSampler{}, writeMu); err != nil {
		logProbeWarnf("probe virtual router latency report failed: err=%v", err)
	}
}

func runProbeVirtualRouterSpeedTestControl(msg probeControlMessage, identity nodeIdentity, stream net.Conn, encoder *json.Encoder, writeMu *sync.Mutex) {
	sourceNodeID := strings.TrimSpace(msg.SourceNodeID)
	if sourceNodeID == "" {
		sourceNodeID = strings.TrimSpace(identity.NodeID)
	}
	targetNodeID := strings.TrimSpace(msg.TargetNodeID)
	maxBytes := msg.MaxBytes
	if maxBytes <= 0 || maxBytes > probeVirtualRouterSpeedTestMaxBytes {
		maxBytes = probeVirtualRouterSpeedTestMaxBytes
	}
	maxDuration := time.Duration(msg.MaxSeconds) * time.Second
	if maxDuration <= 0 || maxDuration > probeVirtualRouterSpeedTestMaxDuration {
		maxDuration = probeVirtualRouterSpeedTestMaxDuration
	}
	up, down, pathText, err := runProbeVirtualRouterSpeedTest(sourceNodeID, targetNodeID, maxBytes, maxDuration)
	if err != nil {
		logProbeWarnf("probe virtual router speed test completed with error: source=%s target=%s path=%s up=%.2fMbps down=%.2fMbps err=%v", sourceNodeID, targetNodeID, pathText, up.Mbps, down.Mbps, err)
	} else {
		logProbeInfof("probe virtual router speed test completed: source=%s target=%s path=%s up=%.2fMbps/%dB down=%.2fMbps/%dB", sourceNodeID, targetNodeID, pathText, up.Mbps, up.Bytes, down.Mbps, down.Bytes)
	}
	if stream == nil || encoder == nil {
		return
	}
	if reportErr := sendProbeReport(stream, encoder, identity, &cpuSampler{}, writeMu); reportErr != nil {
		logProbeWarnf("probe virtual router speed test report failed: err=%v", reportErr)
	}
}

func currentReportIntervalDuration() time.Duration {
	sec := normalizeReportInterval(int(reportIntervalSec.Load()))
	return time.Duration(sec) * time.Second
}

func normalizeReportInterval(sec int) int {
	if sec <= 0 {
		return defaultReportIntervalSec
	}
	if sec < 5 {
		return 5
	}
	if sec > 3600 {
		return 3600
	}
	return sec
}

type webSocketNetConn struct {
	ws *websocket.Conn

	readMu sync.Mutex
	reader io.Reader

	writeCh        chan *webSocketWriteRequest
	writeDoneCh    chan struct{}
	writeCloseCh   chan struct{}
	writeCloseOnce sync.Once
}

type webSocketWriteRequest struct {
	payload []byte
	done    chan webSocketWriteResult
}

type webSocketWriteResult struct {
	n   int
	err error
}

func newWebSocketNetConn(ws *websocket.Conn) net.Conn {
	configureProbeRouteWebSocketConn(ws)
	return startWebSocketNetConn(ws)
}

// Carrier sockets have already negotiated their window during the TCP handshake.
func startWebSocketNetConn(ws *websocket.Conn) net.Conn {
	ws.EnableWriteCompression(false)
	conn := &webSocketNetConn{
		ws:           ws,
		writeCh:      make(chan *webSocketWriteRequest, probeRouteRelayWebSocketWriteQueueDepth),
		writeDoneCh:  make(chan struct{}),
		writeCloseCh: make(chan struct{}),
	}
	go conn.runWriteLoop()
	return conn
}

func configureProbeRouteWebSocketConn(ws *websocket.Conn) {
	if ws == nil {
		return
	}
	ws.EnableWriteCompression(false)
	tuneProbeRouteNetConn(ws.UnderlyingConn())
}

func tuneProbeRouteNetConn(conn net.Conn) {
	base := conn
	for depth := 0; depth < 4 && base != nil; depth++ {
		if unwrap, ok := base.(interface{ NetConn() net.Conn }); ok {
			next := unwrap.NetConn()
			if next == nil || next == base {
				break
			}
			base = next
			continue
		}
		if unwrap, ok := base.(interface{ UnderlyingConn() net.Conn }); ok {
			next := unwrap.UnderlyingConn()
			if next == nil || next == base {
				break
			}
			base = next
			continue
		}
		break
	}
	tcpConn, ok := base.(*net.TCPConn)
	if !ok {
		return
	}
	_ = tcpConn.SetNoDelay(true)
	applyProbeRouteTCPConnTuningWithContext(tcpConn, "client_dial")
}

func tuneProbeRouteUDPConn(conn *net.UDPConn) {
	if conn == nil {
		return
	}
	_ = conn.SetReadBuffer(probeRouteRelayUDPSocketBufferBytes)
	_ = conn.SetWriteBuffer(probeRouteRelayUDPSocketBufferBytes)
	_, _, _ = probeRouteUDPConnForceSocketBuffer(conn, probeRouteRelayUDPSocketBufferBytes, probeRouteRelayUDPSocketBufferBytes)
}

func (c *webSocketNetConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()

	for {
		if c.reader == nil {
			mt, reader, err := c.ws.NextReader()
			if err != nil {
				return 0, err
			}
			if mt != websocket.BinaryMessage && mt != websocket.TextMessage {
				continue
			}
			c.reader = reader
		}

		n, err := c.reader.Read(p)
		if errors.Is(err, io.EOF) {
			c.reader = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (c *webSocketNetConn) Write(p []byte) (int, error) {
	if c == nil || c.ws == nil {
		return 0, net.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	req := &webSocketWriteRequest{
		payload: p,
		done:    make(chan webSocketWriteResult, 1),
	}
	select {
	case c.writeCh <- req:
	case <-c.writeCloseCh:
		return 0, net.ErrClosed
	case <-c.writeDoneCh:
		return 0, net.ErrClosed
	}
	select {
	case result := <-req.done:
		return result.n, result.err
	case <-c.writeDoneCh:
		return 0, net.ErrClosed
	}
}

func (c *webSocketNetConn) runWriteLoop() {
	defer close(c.writeDoneCh)
	for {
		select {
		case req := <-c.writeCh:
			if req == nil {
				continue
			}
			if err := c.writeBatch(req); err != nil {
				c.failPendingWrites(err)
				return
			}
		case <-c.writeCloseCh:
			c.failPendingWrites(net.ErrClosed)
			return
		}
	}
}

func (c *webSocketNetConn) writeBatch(first *webSocketWriteRequest) error {
	startedAt := time.Now()
	queueDepthAtStart := 0
	if c != nil && c.writeCh != nil {
		queueDepthAtStart = len(c.writeCh)
	}
	batch := []*webSocketWriteRequest{first}
	total := len(first.payload)
	if total < probeRouteRelayWebSocketWriteBatchBytes {
	collect:
		for total < probeRouteRelayWebSocketWriteBatchBytes {
			select {
			case req := <-c.writeCh:
				if req == nil {
					continue
				}
				batch = append(batch, req)
				total += len(req.payload)
			case <-c.writeCloseCh:
				for _, req := range batch {
					req.done <- webSocketWriteResult{err: net.ErrClosed}
				}
				return net.ErrClosed
			default:
				break collect
			}
		}
	}
	queueDepthAfterCollect := 0
	if c != nil && c.writeCh != nil {
		queueDepthAfterCollect = len(c.writeCh)
	}

	nextWriterStartedAt := time.Now()
	writer, err := c.ws.NextWriter(websocket.BinaryMessage)
	nextWriterDuration := time.Since(nextWriterStartedAt)
	if err != nil {
		for _, req := range batch {
			req.done <- webSocketWriteResult{err: err}
		}
		c.logWriteBatchTrace(batch, total, 0, -1, queueDepthAtStart, queueDepthAfterCollect, nextWriterDuration, 0, 0, time.Since(startedAt), err)
		return err
	}
	results := make([]webSocketWriteResult, len(batch))
	var writeErr error
	bodyWriteStartedAt := time.Now()
	bodyWritten := 0
	firstWriteErrIndex := -1
	for i, req := range batch {
		n, err := writer.Write(req.payload)
		bodyWritten += n
		results[i] = webSocketWriteResult{n: n, err: err}
		if err != nil {
			writeErr = err
			firstWriteErrIndex = i
			for j := i + 1; j < len(batch); j++ {
				results[j] = webSocketWriteResult{err: err}
			}
			break
		}
	}
	bodyWriteDuration := time.Since(bodyWriteStartedAt)
	closeStartedAt := time.Now()
	closeErr := writer.Close()
	closeDuration := time.Since(closeStartedAt)
	resultErr := writeErr
	if resultErr == nil {
		resultErr = closeErr
	}
	for i, req := range batch {
		result := results[i]
		if result.err == nil && resultErr != nil {
			result.err = resultErr
		}
		req.done <- result
	}
	c.logWriteBatchTrace(batch, total, bodyWritten, firstWriteErrIndex, queueDepthAtStart, queueDepthAfterCollect, nextWriterDuration, bodyWriteDuration, closeDuration, time.Since(startedAt), resultErr)
	return resultErr
}

func (c *webSocketNetConn) logWriteBatchTrace(batch []*webSocketWriteRequest, total int, bodyWritten int, firstWriteErrIndex int, queueDepthAtStart int, queueDepthAfterCollect int, nextWriterDuration time.Duration, bodyWriteDuration time.Duration, closeDuration time.Duration, totalDuration time.Duration, err error) {
	if err == nil && totalDuration < probeRouteRelayWebSocketSlowWriteTrace {
		return
	}
	localAddr := ""
	remoteAddr := ""
	if c != nil && c.ws != nil && c.ws.UnderlyingConn() != nil {
		localAddr = c.ws.UnderlyingConn().LocalAddr().String()
		remoteAddr = c.ws.UnderlyingConn().RemoteAddr().String()
	}
	log.Printf(
		"probe route websocket write batch trace: local=%s remote=%s frames=%d bytes=%d body_written=%d first_write_error_index=%d queue_start=%d queue_after_collect=%d next_writer_ms=%d body_write_ms=%d close_flush_ms=%d total_ms=%d err=%v",
		localAddr,
		remoteAddr,
		len(batch),
		total,
		bodyWritten,
		firstWriteErrIndex,
		queueDepthAtStart,
		queueDepthAfterCollect,
		probeDurationMilliseconds(nextWriterDuration),
		probeDurationMilliseconds(bodyWriteDuration),
		probeDurationMilliseconds(closeDuration),
		probeDurationMilliseconds(totalDuration),
		err,
	)
}

func (c *webSocketNetConn) failPendingWrites(err error) {
	if err == nil {
		err = net.ErrClosed
	}
	for {
		select {
		case req := <-c.writeCh:
			if req != nil {
				req.done <- webSocketWriteResult{err: err}
			}
		default:
			return
		}
	}
}

func (c *webSocketNetConn) Close() error {
	var err error
	c.writeCloseOnce.Do(func() {
		close(c.writeCloseCh)
		err = c.ws.Close()
	})
	return err
}

func (c *webSocketNetConn) LocalAddr() net.Addr {
	return c.ws.UnderlyingConn().LocalAddr()
}

func (c *webSocketNetConn) RemoteAddr() net.Addr {
	return c.ws.UnderlyingConn().RemoteAddr()
}

func (c *webSocketNetConn) SetDeadline(t time.Time) error {
	if err := c.ws.SetReadDeadline(t); err != nil {
		return err
	}
	return c.ws.SetWriteDeadline(t)
}

func (c *webSocketNetConn) SetReadDeadline(t time.Time) error {
	return c.ws.SetReadDeadline(t)
}

func (c *webSocketNetConn) SetWriteDeadline(t time.Time) error {
	return c.ws.SetWriteDeadline(t)
}

func collectIPs() ([]string, []string) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, nil
	}
	settings := loadProbeIPReportSettingsBestEffort()

	seen4 := map[string]struct{}{}
	seen6 := map[string]struct{}{}
	ipv4 := make([]string, 0)
	ipv6 := make([]string, 0)

	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		interfaceIdentity := resolveProbeIPReportInterfaceIdentity(iface)
		interfaceIDs := probeIPReportInterfaceIdentityIDs(interfaceIdentity)
		for _, addr := range addrs {
			ip := probeReportIPFromAddr(addr)
			if !shouldIncludeProbeReportInterfaceIPByIDs(ip, interfaceIDs, settings) {
				continue
			}

			if ip4 := ip.To4(); ip4 != nil {
				value := ip4.String()
				if _, ok := seen4[value]; !ok {
					seen4[value] = struct{}{}
					ipv4 = append(ipv4, value)
				}
				continue
			}

			if ip.To16() != nil {
				value := ip.String()
				if _, ok := seen6[value]; !ok {
					seen6[value] = struct{}{}
					ipv6 = append(ipv6, value)
				}
			}
		}
	}

	publicIPv4, publicIPv6 := collectPublicIPs()
	for _, value := range publicIPv4 {
		if _, ok := seen4[value]; ok {
			continue
		}
		seen4[value] = struct{}{}
		ipv4 = append(ipv4, value)
	}
	for _, value := range publicIPv6 {
		if _, ok := seen6[value]; ok {
			continue
		}
		seen6[value] = struct{}{}
		ipv6 = append(ipv6, value)
	}

	return ipv4, ipv6
}

func collectSystemStatus(sampler *cpuSampler) systemStatus {
	memoryTotal, memoryUsed, swapTotal, swapUsed := readLinuxMemInfo()
	diskTotal, diskUsed := readDiskUsageRoot()
	networkRX, networkTX, networkAvailable := readNetworkTrafficCounters()
	rxRate, txRate, rateAvailable := defaultNetworkRateSampler.sample(networkRX, networkTX, networkAvailable, time.Now())
	tcpCount, tcpOK, udpCount, udpOK := readConnectionCounts()
	processCount, processOK := readProcessCount()

	memoryPercent := percentFromUsed(memoryUsed, memoryTotal)
	swapPercent := percentFromUsed(swapUsed, swapTotal)
	diskPercent := percentFromUsed(diskUsed, diskTotal)
	cpuPercent := 0.0
	if sampler != nil {
		cpuPercent = sampler.usagePercent()
	}

	status := systemStatus{
		CPUPercent:           cpuPercent,
		MemoryTotalBytes:     memoryTotal,
		MemoryUsedBytes:      memoryUsed,
		MemoryUsedPercent:    memoryPercent,
		SwapTotalBytes:       swapTotal,
		SwapUsedBytes:        swapUsed,
		SwapUsedPercent:      swapPercent,
		DiskTotalBytes:       diskTotal,
		DiskUsedBytes:        diskUsed,
		DiskUsedPercent:      diskPercent,
		NetworkRXBytes:       networkRX,
		NetworkTXBytes:       networkTX,
		NetworkAvailable:     networkAvailable,
		NetworkRXBytesPerSec: rxRate,
		NetworkTXBytesPerSec: txRate,
		NetworkRateAvailable: rateAvailable,
	}
	if tcpOK {
		status.TCPConnections = intPtr(tcpCount)
	}
	if udpOK {
		status.UDPConnections = intPtr(udpCount)
	}
	if processOK {
		status.ProcessCount = intPtr(processCount)
	}
	return status
}

func (s *cpuSampler) usagePercent() float64 {
	snapshot, ok := readCPUSnapshot()
	if !ok {
		return 0
	}
	if !s.hasPrev {
		s.prev = snapshot
		s.hasPrev = true
		return 0
	}

	deltaTotal := snapshot.total - s.prev.total
	deltaIdle := snapshot.idle - s.prev.idle
	s.prev = snapshot
	if deltaTotal == 0 || deltaIdle > deltaTotal {
		return 0
	}
	used := deltaTotal - deltaIdle
	return (float64(used) / float64(deltaTotal)) * 100
}

func readCPUSnapshot() (cpuSnapshot, bool) {
	if runtime.GOOS == "windows" {
		return readWindowsCPUSnapshot()
	}
	f, err := os.Open("/proc/stat")
	if err != nil {
		return cpuSnapshot{}, false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	if !scanner.Scan() {
		return cpuSnapshot{}, false
	}
	line := strings.TrimSpace(scanner.Text())
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return cpuSnapshot{}, false
	}

	values := make([]uint64, 0, len(fields)-1)
	for _, field := range fields[1:] {
		v, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			return cpuSnapshot{}, false
		}
		values = append(values, v)
	}

	total := uint64(0)
	for _, v := range values {
		total += v
	}

	idle := values[3]
	if len(values) > 4 {
		idle += values[4]
	}

	return cpuSnapshot{total: total, idle: idle}, true
}

func readLinuxMemInfo() (memoryTotal uint64, memoryUsed uint64, swapTotal uint64, swapUsed uint64) {
	if runtime.GOOS == "windows" {
		return readWindowsMemoryInfo()
	}
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0, 0, 0
	}
	defer f.Close()

	values := map[string]uint64{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		right := strings.Fields(strings.TrimSpace(parts[1]))
		if len(right) == 0 {
			continue
		}
		v, err := strconv.ParseUint(right[0], 10, 64)
		if err != nil {
			continue
		}
		values[key] = v * 1024
	}

	memoryTotal = values["MemTotal"]
	memAvailable := values["MemAvailable"]
	if memoryTotal >= memAvailable {
		memoryUsed = memoryTotal - memAvailable
	}

	swapTotal = values["SwapTotal"]
	swapFree := values["SwapFree"]
	if swapTotal >= swapFree {
		swapUsed = swapTotal - swapFree
	}

	return memoryTotal, memoryUsed, swapTotal, swapUsed
}

func percentFromUsed(used uint64, total uint64) float64 {
	if total == 0 {
		return 0
	}
	return (float64(used) / float64(total)) * 100
}
