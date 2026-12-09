package main

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	probeVRTrafficStatsFileName      = "virtual_router_traffic_stats.json"
	probeVRTrafficStatsFlushInterval = 15 * time.Second
	probeVRTrafficStatsPruneInterval = 10 * time.Minute
	probeVRTrafficStatsRetention     = 90 * 24 * time.Hour
	probeVRTrafficStatsMaxDomains    = 81920
)

type probeVRTrafficCounters struct {
	TodayDate string `json:"today_date,omitempty"`
	MonthKey  string `json:"month_key,omitempty"`
	TodayUp   uint64 `json:"today_up"`
	TodayDown uint64 `json:"today_down"`
	MonthUp   uint64 `json:"month_up"`
	MonthDown uint64 `json:"month_down"`
	TotalUp   uint64 `json:"total_up"`
	TotalDown uint64 `json:"total_down"`
	UpdatedAt int64  `json:"updated_at,omitempty"`
}

func (c *probeVRTrafficCounters) rollover(todayDate, monthKey string) {
	if c == nil {
		return
	}
	if c.TodayDate != todayDate {
		c.TodayDate = todayDate
		c.TodayUp = 0
		c.TodayDown = 0
	}
	if c.MonthKey != monthKey {
		c.MonthKey = monthKey
		c.MonthUp = 0
		c.MonthDown = 0
	}
}

func (c *probeVRTrafficCounters) add(now time.Time, todayDate, monthKey string, upBytes, downBytes uint64) {
	if c == nil || (upBytes == 0 && downBytes == 0) {
		return
	}
	c.rollover(todayDate, monthKey)
	c.TodayUp += upBytes
	c.TodayDown += downBytes
	c.MonthUp += upBytes
	c.MonthDown += downBytes
	c.TotalUp += upBytes
	c.TotalDown += downBytes
	c.UpdatedAt = now.Unix()
}

type probeVRNodeTrafficRecord struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name,omitempty"`
	probeVRTrafficCounters
}

type probeVRDomainTrafficRecord struct {
	Domain string `json:"domain"`
	FakeIP string `json:"fake_ip,omitempty"`
	Other  bool   `json:"other,omitempty"`
	probeVRTrafficCounters
}

type probeVRTrafficSummary struct {
	TodayUp    uint64 `json:"today_up"`
	TodayDown  uint64 `json:"today_down"`
	TodayTotal uint64 `json:"today_total"`
	MonthUp    uint64 `json:"month_up"`
	MonthDown  uint64 `json:"month_down"`
	MonthTotal uint64 `json:"month_total"`
	TotalUp    uint64 `json:"total_up"`
	TotalDown  uint64 `json:"total_down"`
	TotalBytes uint64 `json:"total_bytes"`
}

func (s *probeVRTrafficSummary) addCounters(c probeVRTrafficCounters) {
	if s == nil {
		return
	}
	s.TodayUp += c.TodayUp
	s.TodayDown += c.TodayDown
	s.TodayTotal = s.TodayUp + s.TodayDown
	s.MonthUp += c.MonthUp
	s.MonthDown += c.MonthDown
	s.MonthTotal = s.MonthUp + s.MonthDown
	s.TotalUp += c.TotalUp
	s.TotalDown += c.TotalDown
	s.TotalBytes = s.TotalUp + s.TotalDown
}

type probeVRNodeTrafficRow struct {
	NodeID     string `json:"node_id"`
	NodeName   string `json:"node_name,omitempty"`
	TodayUp    uint64 `json:"today_up"`
	TodayDown  uint64 `json:"today_down"`
	TodayTotal uint64 `json:"today_total"`
	MonthUp    uint64 `json:"month_up"`
	MonthDown  uint64 `json:"month_down"`
	MonthTotal uint64 `json:"month_total"`
	TotalUp    uint64 `json:"total_up"`
	TotalDown  uint64 `json:"total_down"`
	TotalBytes uint64 `json:"total_bytes"`
	UpdatedAt  int64  `json:"updated_at,omitempty"`
}

type probeVRDomainTrafficRow struct {
	Domain     string `json:"domain"`
	FakeIP     string `json:"fake_ip,omitempty"`
	Other      bool   `json:"other,omitempty"`
	TodayUp    uint64 `json:"today_up"`
	TodayDown  uint64 `json:"today_down"`
	TodayTotal uint64 `json:"today_total"`
	MonthUp    uint64 `json:"month_up"`
	MonthDown  uint64 `json:"month_down"`
	MonthTotal uint64 `json:"month_total"`
	TotalUp    uint64 `json:"total_up"`
	TotalDown  uint64 `json:"total_down"`
	TotalBytes uint64 `json:"total_bytes"`
	UpdatedAt  int64  `json:"updated_at,omitempty"`
}

type probeVRNodeTrafficSnapshot struct {
	TodayDate string                  `json:"today_date"`
	MonthKey  string                  `json:"month_key"`
	Summary   probeVRTrafficSummary   `json:"summary"`
	Count     int                     `json:"count"`
	Items     []probeVRNodeTrafficRow `json:"items"`
}

type probeVRDomainTrafficSnapshot struct {
	TodayDate string                    `json:"today_date"`
	MonthKey  string                    `json:"month_key"`
	Summary   probeVRTrafficSummary     `json:"summary"`
	Count     int                       `json:"count"`
	Items     []probeVRDomainTrafficRow `json:"items"`
}

type probeVRTrafficStatsPersisted struct {
	Version     int                                    `json:"version"`
	Nodes       map[string]*probeVRNodeTrafficRecord   `json:"nodes,omitempty"`
	Domains     map[string]*probeVRDomainTrafficRecord `json:"domains,omitempty"`
	OtherDomain *probeVRDomainTrafficRecord            `json:"other_domain,omitempty"`
}

type probeVRTrafficStatsStore struct {
	mu          sync.Mutex
	maxDomains  int
	retention   time.Duration
	nowFn       func() time.Time
	pathFn      func() (string, error)
	loaded      bool
	dirty       bool
	lastPruneAt time.Time
	nodes       map[string]*probeVRNodeTrafficRecord
	domains     map[string]*probeVRDomainTrafficRecord
	otherDomain *probeVRDomainTrafficRecord
	flusherOnce sync.Once
}

var probeVRTrafficStats = newProbeVRTrafficStatsStore(probeVRTrafficStatsMaxDomains, nil, defaultProbeVRTrafficStatsPath)

func newProbeVRTrafficStatsStore(maxDomains int, nowFn func() time.Time, pathFn func() (string, error)) *probeVRTrafficStatsStore {
	if maxDomains <= 0 {
		maxDomains = probeVRTrafficStatsMaxDomains
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &probeVRTrafficStatsStore{
		maxDomains: maxDomains,
		retention:  probeVRTrafficStatsRetention,
		nowFn:      nowFn,
		pathFn:     pathFn,
		nodes:      make(map[string]*probeVRNodeTrafficRecord),
		domains:    make(map[string]*probeVRDomainTrafficRecord),
	}
}

func defaultProbeVRTrafficStatsPath() (string, error) {
	dataDir, err := resolveDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dataDir, probeVRTrafficStatsFileName), nil
}

func normalizeProbeVRTrafficDomain(raw string) string {
	cleaned := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
	if cleaned == "" {
		return ""
	}
	if ip := net.ParseIP(cleaned); ip != nil {
		return ""
	}
	return cleaned
}

func (s *probeVRTrafficStatsStore) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *probeVRTrafficStatsStore) ensureLoadedLocked() {
	if s == nil || s.loaded {
		return
	}
	s.loaded = true
	if s.pathFn == nil {
		return
	}
	path, err := s.pathFn()
	if err != nil || strings.TrimSpace(path) == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return
	}
	var payload probeVRTrafficStatsPersisted
	if err := json.Unmarshal(raw, &payload); err != nil {
		return
	}
	for id, rec := range payload.Nodes {
		if rec == nil {
			continue
		}
		normID := normalizeProbeRouteNodeID(firstNonEmpty(rec.NodeID, id))
		if normID == "" {
			continue
		}
		copyRec := *rec
		copyRec.NodeID = normID
		s.nodes[normID] = &copyRec
	}
	for domain, rec := range payload.Domains {
		if rec == nil {
			continue
		}
		normDomain := normalizeProbeVRTrafficDomain(firstNonEmpty(rec.Domain, domain))
		if normDomain == "" {
			continue
		}
		copyRec := *rec
		copyRec.Domain = normDomain
		copyRec.Other = false
		s.domains[normDomain] = &copyRec
	}
	if payload.OtherDomain != nil && (payload.OtherDomain.TotalUp > 0 || payload.OtherDomain.TotalDown > 0) {
		copyOther := *payload.OtherDomain
		copyOther.Other = true
		s.otherDomain = &copyOther
	}
	s.pruneLocked(s.now(), true)
}

func (s *probeVRTrafficStatsStore) isCountersExpired(c probeVRTrafficCounters, cutoffUnix int64) bool {
	if c.TotalUp == 0 && c.TotalDown == 0 {
		return true
	}
	if s.retention <= 0 || c.UpdatedAt <= 0 {
		return false
	}
	return c.UpdatedAt < cutoffUnix
}

func (s *probeVRTrafficStatsStore) pruneLocked(now time.Time, force bool) bool {
	if s == nil {
		return false
	}
	if !force && !s.lastPruneAt.IsZero() && now.Sub(s.lastPruneAt) < probeVRTrafficStatsPruneInterval {
		return false
	}
	s.lastPruneAt = now
	todayDate := now.Format("2006-01-02")
	monthKey := now.Format("2006-01")
	cutoffUnix := now.Add(-s.retention).Unix()
	changed := false

	for id, rec := range s.nodes {
		if rec == nil || s.isCountersExpired(rec.probeVRTrafficCounters, cutoffUnix) {
			delete(s.nodes, id)
			changed = true
			continue
		}
		if rec.TodayDate != todayDate || rec.MonthKey != monthKey {
			rec.rollover(todayDate, monthKey)
			changed = true
		}
	}
	for domain, rec := range s.domains {
		if rec == nil || s.isCountersExpired(rec.probeVRTrafficCounters, cutoffUnix) {
			delete(s.domains, domain)
			changed = true
			continue
		}
		if rec.TodayDate != todayDate || rec.MonthKey != monthKey {
			rec.rollover(todayDate, monthKey)
			changed = true
		}
	}
	if s.otherDomain != nil {
		if s.isCountersExpired(s.otherDomain.probeVRTrafficCounters, cutoffUnix) {
			s.otherDomain = nil
			changed = true
		} else if s.otherDomain.TodayDate != todayDate || s.otherDomain.MonthKey != monthKey {
			s.otherDomain.rollover(todayDate, monthKey)
			changed = true
		}
	}
	if changed {
		s.dirty = true
	}
	return changed
}

func (s *probeVRTrafficStatsStore) startFlusher() {
	if s == nil || s.pathFn == nil {
		return
	}
	s.flusherOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(probeVRTrafficStatsFlushInterval)
			defer ticker.Stop()
			for range ticker.C {
				s.mu.Lock()
				if s.loaded {
					s.pruneLocked(s.now(), false)
				}
				s.mu.Unlock()
				_ = s.flush()
			}
		}()
	})
}

func (s *probeVRTrafficStatsStore) flush() error {
	if s == nil || s.pathFn == nil {
		return nil
	}
	s.mu.Lock()
	if s.loaded {
		s.pruneLocked(s.now(), false)
	}
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	payload := probeVRTrafficStatsPersisted{
		Version: 1,
		Nodes:   make(map[string]*probeVRNodeTrafficRecord, len(s.nodes)),
		Domains: make(map[string]*probeVRDomainTrafficRecord, len(s.domains)),
	}
	for id, rec := range s.nodes {
		if rec == nil {
			continue
		}
		copyRec := *rec
		payload.Nodes[id] = &copyRec
	}
	for domain, rec := range s.domains {
		if rec == nil {
			continue
		}
		copyRec := *rec
		payload.Domains[domain] = &copyRec
	}
	if s.otherDomain != nil {
		copyOther := *s.otherDomain
		payload.OtherDomain = &copyOther
	}
	s.dirty = false
	s.mu.Unlock()

	path, err := s.pathFn()
	if err != nil || strings.TrimSpace(path) == "" {
		return err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		return err
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, raw, 0o600); err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		return err
	}
	return nil
}

func (s *probeVRTrafficStatsStore) recordPeer(peerNodeID, peerName string, upBytes, downBytes uint64) {
	if s == nil || (upBytes == 0 && downBytes == 0) {
		return
	}
	normID := normalizeProbeRouteNodeID(peerNodeID)
	if normID == "" {
		return
	}
	cleanName := strings.TrimSpace(peerName)
	now := s.now()
	todayDate := now.Format("2006-01-02")
	monthKey := now.Format("2006-01")

	s.mu.Lock()
	s.ensureLoadedLocked()
	rec := s.nodes[normID]
	if rec == nil {
		rec = &probeVRNodeTrafficRecord{NodeID: normID}
		s.nodes[normID] = rec
	}
	if cleanName != "" {
		rec.NodeName = cleanName
	}
	rec.add(now, todayDate, monthKey, upBytes, downBytes)
	s.dirty = true
	s.mu.Unlock()
	s.startFlusher()
}

func (s *probeVRTrafficStatsStore) recordDomain(domain, fakeIP string, upBytes, downBytes uint64) {
	if s == nil || (upBytes == 0 && downBytes == 0) {
		return
	}
	normDomain := normalizeProbeVRTrafficDomain(domain)
	if normDomain == "" {
		return
	}
	cleanIP := strings.TrimSpace(fakeIP)
	now := s.now()
	todayDate := now.Format("2006-01-02")
	monthKey := now.Format("2006-01")

	s.mu.Lock()
	s.ensureLoadedLocked()
	rec := s.domains[normDomain]
	if rec == nil {
		if len(s.domains) >= s.maxDomains {
			s.pruneLocked(now, true)
		}
		if len(s.domains) >= s.maxDomains {
			if s.otherDomain == nil {
				s.otherDomain = &probeVRDomainTrafficRecord{Other: true}
			}
			s.otherDomain.add(now, todayDate, monthKey, upBytes, downBytes)
			s.dirty = true
			s.mu.Unlock()
			s.startFlusher()
			return
		}
		rec = &probeVRDomainTrafficRecord{Domain: normDomain}
		s.domains[normDomain] = rec
	}
	if cleanIP != "" {
		rec.FakeIP = cleanIP
	}
	rec.add(now, todayDate, monthKey, upBytes, downBytes)
	s.dirty = true
	s.mu.Unlock()
	s.startFlusher()
}

func (s *probeVRTrafficStatsStore) snapshotNodes(nameLookup func(nodeID string) string) probeVRNodeTrafficSnapshot {
	now := s.now()
	todayDate := now.Format("2006-01-02")
	monthKey := now.Format("2006-01")

	s.mu.Lock()
	s.ensureLoadedLocked()
	s.pruneLocked(now, false)
	items := make([]probeVRNodeTrafficRow, 0, len(s.nodes))
	var summary probeVRTrafficSummary
	for _, rec := range s.nodes {
		if rec == nil {
			continue
		}
		counters := rec.probeVRTrafficCounters
		counters.rollover(todayDate, monthKey)
		name := strings.TrimSpace(rec.NodeName)
		if nameLookup != nil {
			if liveName := strings.TrimSpace(nameLookup(rec.NodeID)); liveName != "" {
				name = liveName
			}
		}
		row := probeVRNodeTrafficRow{
			NodeID:     rec.NodeID,
			NodeName:   name,
			TodayUp:    counters.TodayUp,
			TodayDown:  counters.TodayDown,
			TodayTotal: counters.TodayUp + counters.TodayDown,
			MonthUp:    counters.MonthUp,
			MonthDown:  counters.MonthDown,
			MonthTotal: counters.MonthUp + counters.MonthDown,
			TotalUp:    counters.TotalUp,
			TotalDown:  counters.TotalDown,
			TotalBytes: counters.TotalUp + counters.TotalDown,
			UpdatedAt:  counters.UpdatedAt,
		}
		summary.addCounters(counters)
		items = append(items, row)
	}
	s.mu.Unlock()

	sort.Slice(items, func(i, j int) bool {
		if items[i].TodayTotal != items[j].TodayTotal {
			return items[i].TodayTotal > items[j].TodayTotal
		}
		if items[i].MonthTotal != items[j].MonthTotal {
			return items[i].MonthTotal > items[j].MonthTotal
		}
		if items[i].TotalBytes != items[j].TotalBytes {
			return items[i].TotalBytes > items[j].TotalBytes
		}
		return items[i].NodeID < items[j].NodeID
	})
	return probeVRNodeTrafficSnapshot{
		TodayDate: todayDate,
		MonthKey:  monthKey,
		Summary:   summary,
		Count:     len(items),
		Items:     items,
	}
}

func (s *probeVRTrafficStatsStore) snapshotDomains() probeVRDomainTrafficSnapshot {
	now := s.now()
	todayDate := now.Format("2006-01-02")
	monthKey := now.Format("2006-01")

	s.mu.Lock()
	s.ensureLoadedLocked()
	s.pruneLocked(now, false)
	items := make([]probeVRDomainTrafficRow, 0, len(s.domains)+1)
	var summary probeVRTrafficSummary
	for _, rec := range s.domains {
		if rec == nil {
			continue
		}
		counters := rec.probeVRTrafficCounters
		counters.rollover(todayDate, monthKey)
		row := probeVRDomainTrafficRow{
			Domain:     rec.Domain,
			FakeIP:     rec.FakeIP,
			TodayUp:    counters.TodayUp,
			TodayDown:  counters.TodayDown,
			TodayTotal: counters.TodayUp + counters.TodayDown,
			MonthUp:    counters.MonthUp,
			MonthDown:  counters.MonthDown,
			MonthTotal: counters.MonthUp + counters.MonthDown,
			TotalUp:    counters.TotalUp,
			TotalDown:  counters.TotalDown,
			TotalBytes: counters.TotalUp + counters.TotalDown,
			UpdatedAt:  counters.UpdatedAt,
		}
		summary.addCounters(counters)
		items = append(items, row)
	}
	if s.otherDomain != nil {
		counters := s.otherDomain.probeVRTrafficCounters
		counters.rollover(todayDate, monthKey)
		if counters.TotalUp > 0 || counters.TotalDown > 0 {
			summary.addCounters(counters)
			items = append(items, probeVRDomainTrafficRow{
				Other:      true,
				TodayUp:    counters.TodayUp,
				TodayDown:  counters.TodayDown,
				TodayTotal: counters.TodayUp + counters.TodayDown,
				MonthUp:    counters.MonthUp,
				MonthDown:  counters.MonthDown,
				MonthTotal: counters.MonthUp + counters.MonthDown,
				TotalUp:    counters.TotalUp,
				TotalDown:  counters.TotalDown,
				TotalBytes: counters.TotalUp + counters.TotalDown,
				UpdatedAt:  counters.UpdatedAt,
			})
		}
	}
	s.mu.Unlock()

	sort.Slice(items, func(i, j int) bool {
		if items[i].TodayTotal != items[j].TodayTotal {
			return items[i].TodayTotal > items[j].TodayTotal
		}
		if items[i].MonthTotal != items[j].MonthTotal {
			return items[i].MonthTotal > items[j].MonthTotal
		}
		if items[i].TotalBytes != items[j].TotalBytes {
			return items[i].TotalBytes > items[j].TotalBytes
		}
		return items[i].Domain < items[j].Domain
	})
	return probeVRDomainTrafficSnapshot{
		TodayDate: todayDate,
		MonthKey:  monthKey,
		Summary:   summary,
		Count:     len(items),
		Items:     items,
	}
}

func (s *probeVRTrafficStatsStore) resetNodes() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.ensureLoadedLocked()
	s.nodes = make(map[string]*probeVRNodeTrafficRecord)
	s.dirty = true
	s.mu.Unlock()
	_ = s.flush()
}

func (s *probeVRTrafficStatsStore) resetDomains() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.ensureLoadedLocked()
	s.domains = make(map[string]*probeVRDomainTrafficRecord)
	s.otherDomain = nil
	s.dirty = true
	s.mu.Unlock()
	_ = s.flush()
}

func recordProbeVirtualRouterPeerRuntimeTraffic(rt *probeVirtualRouterRuntime, upBytes, downBytes uint64) {
	if rt == nil || (upBytes == 0 && downBytes == 0) {
		return
	}
	probeVRTrafficStats.recordPeer(rt.cfg.peerNodeID, rt.cfg.peerName, upBytes, downBytes)
}

func recordProbeVirtualRouterFakeIPDomainTraffic(domain, fakeIP string, upBytes, downBytes uint64) {
	if upBytes == 0 && downBytes == 0 {
		return
	}
	probeVRTrafficStats.recordDomain(domain, fakeIP, upBytes, downBytes)
}

func recordProbeVirtualRouterFakeIPPacketTraffic(packet []byte, outbound bool) {
	if len(packet) == 0 {
		return
	}
	var ip string
	if outbound {
		ip = probeVirtualRouterIPv4Destination(packet)
	} else {
		ip = probeVirtualRouterIPv4Source(packet)
	}
	if ip == "" || !probeVirtualRouterIPInCurrentFakeCIDR(ip) {
		return
	}
	entry, ok := currentProbeVirtualRouterFakeIPEntryByIP(ip)
	if !ok || strings.TrimSpace(entry.Domain) == "" {
		return
	}
	if outbound {
		probeVRTrafficStats.recordDomain(entry.Domain, ip, uint64(len(packet)), 0)
	} else {
		probeVRTrafficStats.recordDomain(entry.Domain, ip, 0, uint64(len(packet)))
	}
}

func recordProbeVirtualRouterRelayFakeIPPacketTraffic(packet []byte) {
	if len(packet) == 0 {
		return
	}
	if dstIP := probeVirtualRouterIPv4Destination(packet); dstIP != "" && probeVirtualRouterIPInCurrentFakeCIDR(dstIP) {
		if entry, ok := currentProbeVirtualRouterFakeIPEntryByIP(dstIP); ok && strings.TrimSpace(entry.Domain) != "" {
			probeVRTrafficStats.recordDomain(entry.Domain, dstIP, uint64(len(packet)), 0)
			return
		}
	}
	if srcIP := probeVirtualRouterIPv4Source(packet); srcIP != "" && probeVirtualRouterIPInCurrentFakeCIDR(srcIP) {
		if entry, ok := currentProbeVirtualRouterFakeIPEntryByIP(srcIP); ok && strings.TrimSpace(entry.Domain) != "" {
			probeVRTrafficStats.recordDomain(entry.Domain, srcIP, 0, uint64(len(packet)))
		}
	}
}

func lookupProbeVirtualRouterLivePeerName(nodeID string) string {
	target := normalizeProbeRouteNodeID(nodeID)
	if target == "" {
		return ""
	}
	probeVirtualRouterRuntimeState.mu.RLock()
	defer probeVirtualRouterRuntimeState.mu.RUnlock()
	for _, rt := range probeVirtualRouterRuntimeState.runtimes {
		if rt == nil {
			continue
		}
		if normalizeProbeRouteNodeID(rt.cfg.peerNodeID) == target {
			if name := strings.TrimSpace(rt.cfg.peerName); name != "" {
				return name
			}
		}
	}
	return ""
}
