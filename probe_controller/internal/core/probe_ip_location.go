package core

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const probeIPLocationCacheTTL = 24 * time.Hour

type probeIPLocationCacheItem struct {
	Label     string
	Carrier   string
	ExpiresAt time.Time
}

var probeIPLocationCache = struct {
	mu   sync.RWMutex
	data map[string]probeIPLocationCacheItem
}{
	data: map[string]probeIPLocationCacheItem{},
}

var probeIPLocationHTTPClient = &http.Client{Timeout: 6 * time.Second}

func resolveAndApplyProbeIPLocations(nodeID string, ips []string) {
	normalizedNodeID := normalizeProbeNodeID(nodeID)
	if normalizedNodeID == "" || len(ips) == 0 {
		return
	}
	uniqueIPs := make([]string, 0, len(ips))
	seen := map[string]struct{}{}
	for _, raw := range ips {
		ip := strings.TrimSpace(raw)
		if ip == "" {
			continue
		}
		if _, ok := seen[ip]; ok {
			continue
		}
		seen[ip] = struct{}{}
		uniqueIPs = append(uniqueIPs, ip)
	}
	if len(uniqueIPs) == 0 {
		return
	}

	go func() {
		resolvedLocs := map[string]string{}
		resolvedCarriers := map[string]string{}
		for _, ip := range uniqueIPs {
			if localLabel := detectLocalProbeIPLocation(ip); localLabel != "" {
				resolvedLocs[ip] = localLabel
				continue
			}
			if cachedLoc, cachedCarrier, ok := getCachedProbeIPMeta(ip); ok {
				if cachedLoc != "" {
					resolvedLocs[ip] = cachedLoc
				}
				if cachedCarrier != "" {
					resolvedCarriers[ip] = cachedCarrier
				}
				continue
			}

			label, carrier := queryProbeIPMeta(ip)
			if strings.TrimSpace(label) == "" {
				label = "未知"
			}
			setCachedProbeIPMeta(ip, label, carrier)
			resolvedLocs[ip] = label
			if strings.TrimSpace(carrier) != "" {
				resolvedCarriers[ip] = strings.TrimSpace(carrier)
			}
		}
		applyProbeRuntimeIPMeta(normalizedNodeID, resolvedLocs, resolvedCarriers)
	}()
}

func applyProbeRuntimeIPLocations(nodeID string, locations map[string]string) {
	applyProbeRuntimeIPMeta(nodeID, locations, nil)
}

func applyProbeRuntimeIPMeta(nodeID string, locations map[string]string, carriers map[string]string) {
	if len(locations) == 0 && len(carriers) == 0 {
		return
	}

	probeRuntimeStore.mu.Lock()
	current, ok := probeRuntimeStore.data[nodeID]
	if !ok {
		probeRuntimeStore.mu.Unlock()
		return
	}

	validIPs := map[string]struct{}{}
	for _, ip := range current.IPv4 {
		validIPs[strings.TrimSpace(ip)] = struct{}{}
	}
	for _, ip := range current.IPv6 {
		validIPs[strings.TrimSpace(ip)] = struct{}{}
	}
	if wan := strings.TrimSpace(current.WANIP); wan != "" {
		validIPs[wan] = struct{}{}
	}
	if current.IPLocations == nil {
		current.IPLocations = map[string]string{}
	}
	if current.IPCarriers == nil {
		current.IPCarriers = map[string]string{}
	}

	changed := false
	for rawIP, rawLabel := range locations {
		ip := strings.TrimSpace(rawIP)
		label := strings.TrimSpace(rawLabel)
		if ip == "" || label == "" {
			continue
		}
		if _, ok := validIPs[ip]; !ok {
			continue
		}
		if current.IPLocations[ip] == label {
			continue
		}
		current.IPLocations[ip] = label
		changed = true
	}
	for rawIP, rawCarrier := range carriers {
		ip := strings.TrimSpace(rawIP)
		carrier := strings.TrimSpace(rawCarrier)
		if ip == "" || carrier == "" {
			continue
		}
		if _, ok := validIPs[ip]; !ok {
			continue
		}
		if current.IPCarriers[ip] == carrier {
			continue
		}
		current.IPCarriers[ip] = carrier
		changed = true
	}
	if changed {
		probeRuntimeStore.data[nodeID] = current
	}
	probeRuntimeStore.mu.Unlock()
}

func getCachedProbeIPLocation(ip string) string {
	label, _, _ := getCachedProbeIPMeta(ip)
	return label
}

func getCachedProbeIPMeta(ip string) (string, string, bool) {
	key := strings.TrimSpace(ip)
	if key == "" {
		return "", "", false
	}
	now := time.Now()

	probeIPLocationCache.mu.RLock()
	item, ok := probeIPLocationCache.data[key]
	probeIPLocationCache.mu.RUnlock()
	if !ok {
		return "", "", false
	}
	if now.After(item.ExpiresAt) {
		probeIPLocationCache.mu.Lock()
		delete(probeIPLocationCache.data, key)
		probeIPLocationCache.mu.Unlock()
		return "", "", false
	}
	return strings.TrimSpace(item.Label), strings.TrimSpace(item.Carrier), true
}

func setCachedProbeIPLocation(ip string, label string) {
	setCachedProbeIPMeta(ip, label, "")
}

func setCachedProbeIPMeta(ip string, label string, carrier string) {
	key := strings.TrimSpace(ip)
	value := strings.TrimSpace(label)
	carrierVal := strings.TrimSpace(carrier)
	if key == "" || (value == "" && carrierVal == "") {
		return
	}
	probeIPLocationCache.mu.Lock()
	probeIPLocationCache.data[key] = probeIPLocationCacheItem{
		Label:     value,
		Carrier:   carrierVal,
		ExpiresAt: time.Now().Add(probeIPLocationCacheTTL),
	}
	probeIPLocationCache.mu.Unlock()
}

func SeedProbeIPMetaCacheForTest(ip string, location string, carrier string) func() {
	key := strings.TrimSpace(ip)
	setCachedProbeIPMeta(key, location, carrier)
	return func() {
		probeIPLocationCache.mu.Lock()
		delete(probeIPLocationCache.data, key)
		probeIPLocationCache.mu.Unlock()
	}
}

func detectLocalProbeIPLocation(rawIP string) string {
	ip := strings.TrimSpace(rawIP)
	if ip == "" {
		return ""
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return ""
	}
	if parsed.IsUnspecified() {
		return "未指定地址"
	}

	if ip4 := parsed.To4(); ip4 != nil {
		if ip4[0] == 127 {
			return "本机回环"
		}
		if ip4[0] == 169 && ip4[1] == 254 {
			return "链路本地"
		}
		if ip4[0] == 10 {
			return "内网"
		}
		if ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31 {
			return "内网"
		}
		if ip4[0] == 192 && ip4[1] == 168 {
			return "内网"
		}
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return "内网"
		}
		return ""
	}

	if parsed.IsLoopback() {
		return "本机回环"
	}
	if parsed.IsLinkLocalUnicast() || parsed.IsLinkLocalMulticast() {
		return "链路本地"
	}
	if isUniqueLocalIPv6(parsed) {
		return "内网IPv6"
	}
	return ""
}

func queryProbeIPLocation(ip string) string {
	loc, _ := queryProbeIPMeta(ip)
	return loc
}

func queryProbeIPMeta(ip string) (string, string) {
	targetIP := strings.TrimSpace(ip)
	if targetIP == "" {
		return "", ""
	}

	req, err := http.NewRequest(http.MethodGet, "https://ipwho.is/"+url.PathEscape(targetIP), nil)
	if err != nil {
		return "未知", ""
	}
	resp, err := probeIPLocationHTTPClient.Do(req)
	if err != nil {
		return "未知", ""
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "未知", ""
	}

	var parsed struct {
		Success    bool   `json:"success"`
		Country    string `json:"country"`
		Region     string `json:"region"`
		City       string `json:"city"`
		ISP        string `json:"isp"`
		Connection struct {
			ASN int    `json:"asn"`
			Org string `json:"org"`
			ISP string `json:"isp"`
		} `json:"connection"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "未知", ""
	}
	if !parsed.Success {
		return "未知", ""
	}

	parts := make([]string, 0, 3)
	appendUnique := func(raw string) {
		v := strings.TrimSpace(raw)
		if v == "" {
			return
		}
		for _, existing := range parts {
			if strings.EqualFold(existing, v) {
				return
			}
		}
		parts = append(parts, v)
	}
	appendUnique(parsed.Country)
	appendUnique(parsed.Region)
	appendUnique(parsed.City)

	location := strings.Join(parts, " ")
	if location == "" {
		location = "未知"
	}
	rawISP := strings.TrimSpace(parsed.Connection.ISP)
	if rawISP == "" {
		rawISP = strings.TrimSpace(parsed.ISP)
	}
	carrier := formatProbeCarrierLabel(parsed.Connection.ASN, rawISP, parsed.Connection.Org)
	return location, carrier
}

func formatProbeCarrierLabel(asn int, isp string, org string) string {
	switch asn {
	case 4134, 4812, 4813, 4816, 4847, 134774, 140636:
		return "中国电信"
	case 4809:
		return "电信 CN2"
	case 23764:
		return "电信 CTG"
	case 4837, 17621, 17622, 17623, 17816:
		return "中国联通"
	case 9929:
		return "联通 9929"
	case 10099:
		return "联通 CUG"
	case 9808, 56040, 56041, 56042, 56044, 56046, 56047, 56048, 24400:
		return "中国移动"
	case 58453:
		return "移动 CMI"
	case 58807:
		return "移动 CMIN2"
	case 4538:
		return "教育网"
	case 7497:
		return "科技网"
	case 37963, 45102:
		return "阿里云"
	case 45090, 132203:
		return "腾讯云"
	case 55990, 136907:
		return "华为云"
	case 13335:
		return "Cloudflare"
	}

	combined := strings.ToLower(strings.TrimSpace(isp) + " " + strings.TrimSpace(org))
	switch {
	case strings.Contains(combined, "china telecom"), strings.Contains(combined, "chinanet"):
		return "中国电信"
	case strings.Contains(combined, "china unicom"), strings.Contains(combined, "china169"):
		return "中国联通"
	case strings.Contains(combined, "china mobile"), strings.Contains(combined, "cmnet"):
		return "中国移动"
	case strings.Contains(combined, "cernet"):
		return "教育网"
	}

	label := strings.TrimSpace(isp)
	if label == "" {
		label = strings.TrimSpace(org)
	}
	if label == "" {
		return ""
	}
	runes := []rune(label)
	if len(runes) > 24 {
		return strings.TrimSpace(string(runes[:24]))
	}
	return label
}

func isLocalOrUnknownProbeLocationLabel(label string) bool {
	switch strings.TrimSpace(label) {
	case "", "未知", "内网", "内网IPv6", "链路本地", "本机回环", "未指定地址":
		return true
	default:
		return false
	}
}

func isPublicIPString(raw string) bool {
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		return isPublicIPv4(ip4)
	}
	return isPublicIPv6(ip)
}
