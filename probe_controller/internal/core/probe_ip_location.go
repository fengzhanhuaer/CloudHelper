package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const probeIPLocationCacheTTL = 24 * time.Hour

type probeIPMeta struct {
	Label   string
	Carrier string
	ASN     int
	ASNOrg  string
}

type probeIPLocationCacheItem struct {
	Label     string
	Carrier   string
	ASN       int
	ASNOrg    string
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
	meta, ok := getCachedProbeIPMetaFull(ip)
	if !ok {
		return "", "", false
	}
	return meta.Label, meta.Carrier, true
}

func getCachedProbeIPMetaFull(ip string) (probeIPMeta, bool) {
	key := strings.TrimSpace(ip)
	if key == "" {
		return probeIPMeta{}, false
	}
	now := time.Now()

	probeIPLocationCache.mu.RLock()
	item, ok := probeIPLocationCache.data[key]
	probeIPLocationCache.mu.RUnlock()
	if !ok {
		return probeIPMeta{}, false
	}
	if now.After(item.ExpiresAt) {
		probeIPLocationCache.mu.Lock()
		delete(probeIPLocationCache.data, key)
		probeIPLocationCache.mu.Unlock()
		return probeIPMeta{}, false
	}
	return probeIPMeta{
		Label:   strings.TrimSpace(item.Label),
		Carrier: strings.TrimSpace(item.Carrier),
		ASN:     item.ASN,
		ASNOrg:  strings.TrimSpace(item.ASNOrg),
	}, true
}

func setCachedProbeIPLocation(ip string, label string) {
	setCachedProbeIPMeta(ip, label, "")
}

func setCachedProbeIPMeta(ip string, label string, carrier string) {
	setCachedProbeIPMetaFull(ip, probeIPMeta{
		Label:   label,
		Carrier: carrier,
	})
}

func setCachedProbeIPMetaFull(ip string, meta probeIPMeta) {
	key := strings.TrimSpace(ip)
	value := strings.TrimSpace(meta.Label)
	carrierVal := strings.TrimSpace(meta.Carrier)
	orgVal := strings.TrimSpace(meta.ASNOrg)
	if key == "" || (value == "" && carrierVal == "" && meta.ASN <= 0 && orgVal == "") {
		return
	}
	probeIPLocationCache.mu.Lock()
	existing := probeIPLocationCache.data[key]
	if value == "" {
		value = existing.Label
	}
	if carrierVal == "" {
		carrierVal = existing.Carrier
	}
	asnVal := meta.ASN
	if asnVal <= 0 {
		asnVal = existing.ASN
	}
	if orgVal == "" {
		orgVal = existing.ASNOrg
	}
	probeIPLocationCache.data[key] = probeIPLocationCacheItem{
		Label:     value,
		Carrier:   carrierVal,
		ASN:       asnVal,
		ASNOrg:    orgVal,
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
	meta := queryProbeIPMetaFull(ip)
	if strings.TrimSpace(meta.Label) == "" {
		meta.Label = "未知"
	}
	return meta.Label, meta.Carrier
}

func lookupProbeIPMetaWithASN(ip string) probeIPMeta {
	targetIP := strings.TrimSpace(ip)
	if targetIP == "" {
		return probeIPMeta{}
	}
	if localLabel := detectLocalProbeIPLocation(targetIP); localLabel != "" {
		return probeIPMeta{
			Label:   localLabel,
			Carrier: localLabel,
		}
	}
	if cached, ok := getCachedProbeIPMetaFull(targetIP); ok && (cached.ASN > 0 || cached.Label != "" && cached.Label != "未知") {
		if cached.ASN > 0 {
			return cached
		}
		// If cached from older IP location query without ASN, try lightweight Cymru DNS ASN enrichment.
		if asn, org, cc := lookupCymruDNSASN(targetIP); asn > 0 {
			cached.ASN = asn
			if cached.ASNOrg == "" {
				cached.ASNOrg = org
			}
			if cached.Carrier == "" {
				cached.Carrier = formatProbeCarrierLabel(asn, "", org)
			}
			if (cached.Label == "" || cached.Label == "未知") && cc != "" {
				cached.Label = cc
			}
			setCachedProbeIPMetaFull(targetIP, cached)
		}
		return cached
	}

	meta := queryProbeIPMetaFull(targetIP)
	if meta.ASN <= 0 {
		if asn, org, cc := lookupCymruDNSASN(targetIP); asn > 0 {
			meta.ASN = asn
			if meta.ASNOrg == "" {
				meta.ASNOrg = org
			}
			if meta.Carrier == "" {
				meta.Carrier = formatProbeCarrierLabel(asn, "", org)
			}
			if (meta.Label == "" || meta.Label == "未知") && cc != "" {
				meta.Label = cc
			}
		}
	}
	if strings.TrimSpace(meta.Label) == "" {
		meta.Label = "未知"
	}
	setCachedProbeIPMetaFull(targetIP, meta)
	return meta
}

func queryProbeIPMetaFull(ip string) probeIPMeta {
	targetIP := strings.TrimSpace(ip)
	if targetIP == "" {
		return probeIPMeta{}
	}

	req, err := http.NewRequest(http.MethodGet, "https://ipwho.is/"+url.PathEscape(targetIP), nil)
	if err != nil {
		return probeIPMeta{Label: "未知"}
	}
	resp, err := probeIPLocationHTTPClient.Do(req)
	if err != nil {
		return probeIPMeta{Label: "未知"}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return probeIPMeta{Label: "未知"}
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
		return probeIPMeta{Label: "未知"}
	}
	if !parsed.Success {
		return probeIPMeta{Label: "未知"}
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
	asnOrg := strings.TrimSpace(parsed.Connection.Org)
	if asnOrg == "" {
		asnOrg = rawISP
	}
	carrier := formatProbeCarrierLabel(parsed.Connection.ASN, rawISP, parsed.Connection.Org)
	return probeIPMeta{
		Label:   location,
		Carrier: carrier,
		ASN:     parsed.Connection.ASN,
		ASNOrg:  asnOrg,
	}
}

func lookupCymruDNSASN(rawIP string) (int, string, string) {
	parsed := net.ParseIP(strings.TrimSpace(rawIP))
	if parsed == nil {
		return 0, "", ""
	}
	queryHost := ""
	if ip4 := parsed.To4(); ip4 != nil {
		queryHost = fmt.Sprintf("%d.%d.%d.%d.origin.asn.cymru.com", ip4[3], ip4[2], ip4[1], ip4[0])
	} else {
		ip16 := parsed.To16()
		if ip16 == nil {
			return 0, "", ""
		}
		nibbles := make([]string, 0, 32)
		for i := len(ip16) - 1; i >= 0; i-- {
			nibbles = append(nibbles, fmt.Sprintf("%x", ip16[i]&0x0f))
			nibbles = append(nibbles, fmt.Sprintf("%x", (ip16[i]>>4)&0x0f))
		}
		queryHost = strings.Join(nibbles, ".") + ".origin6.asn.cymru.com"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	txts, err := net.DefaultResolver.LookupTXT(ctx, queryHost)
	if err != nil || len(txts) == 0 {
		return 0, "", ""
	}
	asn, cc := parseCymruOriginTXT(txts[0])
	if asn <= 0 {
		return 0, "", cc
	}
	org := ""
	asCtx, asCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer asCancel()
	if asTxts, asErr := net.DefaultResolver.LookupTXT(asCtx, fmt.Sprintf("AS%d.asn.cymru.com", asn)); asErr == nil && len(asTxts) > 0 {
		org = parseCymruASNameTXT(asTxts[0])
	}
	return asn, org, cc
}

func parseCymruOriginTXT(txt string) (int, string) {
	// Format: "4134 | 202.97.0.0/16 | CN | apnic | 1996-05-01"
	parts := strings.Split(txt, "|")
	if len(parts) < 1 {
		return 0, ""
	}
	asnFields := strings.Fields(strings.TrimSpace(parts[0]))
	if len(asnFields) == 0 {
		return 0, ""
	}
	asn, err := strconv.Atoi(asnFields[0])
	if err != nil || asn <= 0 {
		return 0, ""
	}
	cc := ""
	if len(parts) >= 3 {
		cc = strings.TrimSpace(parts[2])
	}
	return asn, cc
}

func parseCymruASNameTXT(txt string) string {
	// Format: "4134 | CN | apnic | 1996-05-01 | CHINANET-BACKBONE No.31,Jin-rong Street, CN"
	parts := strings.Split(txt, "|")
	if len(parts) < 5 {
		return ""
	}
	return strings.TrimSpace(parts[4])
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
	case 174:
		return "Cogent"
	case 1299:
		return "Arelion"
	case 2914:
		return "NTT"
	case 3257:
		return "GTT"
	case 3356:
		return "Lumen"
	case 3491:
		return "PCCW"
	case 4637:
		return "Telstra"
	case 4760:
		return "HKT"
	case 6453:
		return "TATA"
	case 6762:
		return "Sparkle"
	case 6939:
		return "Hurricane Electric"
	case 7473:
		return "Singtel"
	case 8075:
		return "Microsoft"
	case 15169:
		return "Google"
	case 16509:
		return "AWS"
	case 2497:
		return "IIJ"
	case 3462:
		return "HiNet"
	case 4766:
		return "KT"
	case 9318:
		return "SKB"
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
