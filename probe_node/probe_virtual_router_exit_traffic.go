package main

import (
	"container/list"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

const probeExitTrafficSampleInterval = 3 * time.Second

var probeExitTraffic = newProbeExitTrafficStore(4096)
var startProbeExitTrafficSampler sync.Once

type probeExitTrafficKey struct {
	domain string
	ip     string
}

type probeExitTrafficEntry struct {
	key      probeExitTrafficKey
	up, down atomic.Uint64
	lastUp   uint64
	lastDown uint64
	upRate   float64
	downRate float64
	active   int
	idle     *list.Element
}

type probeExitTrafficRow struct {
	Domain          string  `json:"domain,omitempty"`
	IP              string  `json:"ip,omitempty"`
	Other           bool    `json:"other,omitempty"`
	UpBytes         uint64  `json:"up_bytes"`
	DownBytes       uint64  `json:"down_bytes"`
	UpBytesPerSec   float64 `json:"up_bytes_per_sec"`
	DownBytesPerSec float64 `json:"down_bytes_per_sec"`
}

type probeExitTrafficStore struct {
	mu      sync.Mutex
	limit   int
	entries map[probeExitTrafficKey]*probeExitTrafficEntry
	idle    list.List
	other   probeExitTrafficEntry
}

func newProbeExitTrafficStore(limit int) *probeExitTrafficStore {
	return &probeExitTrafficStore{limit: limit, entries: make(map[probeExitTrafficKey]*probeExitTrafficEntry)}
}

func probeExitTrafficDestination(target probeVirtualRouterExitTarget, remote net.Addr) probeExitTrafficKey {
	var key probeExitTrafficKey
	if target.IsDomain {
		key.domain = normalizeProbeVirtualRouterDomain(target.Host)
	} else if ip, err := netip.ParseAddr(target.Host); err == nil {
		key.ip = ip.Unmap().String()
	}
	if remote != nil {
		if addr, err := netip.ParseAddrPort(remote.String()); err == nil {
			ip := addr.Addr().Unmap()
			// A loopback SOCKS relay only exposes its own address to the probe.
			if !ip.IsLoopback() {
				key.ip = ip.String()
			}
		}
	}
	return key
}

func (s *probeExitTrafficStore) open(key probeExitTrafficKey) *probeExitTrafficEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == (probeExitTrafficKey{}) {
		return &s.other
	}
	if entry := s.entries[key]; entry != nil {
		if entry.idle != nil {
			s.idle.Remove(entry.idle)
			entry.idle = nil
		}
		entry.active++
		return entry
	}
	if len(s.entries) == s.limit {
		oldest := s.idle.Front()
		if oldest == nil {
			return &s.other
		}
		entry := s.idle.Remove(oldest).(*probeExitTrafficEntry)
		delete(s.entries, entry.key)
		s.other.up.Add(entry.up.Load())
		s.other.down.Add(entry.down.Load())
		s.other.lastUp += entry.lastUp
		s.other.lastDown += entry.lastDown
		s.other.upRate += entry.upRate
		s.other.downRate += entry.downRate
	}
	entry := &probeExitTrafficEntry{key: key, active: 1}
	s.entries[key] = entry
	return entry
}

func (s *probeExitTrafficStore) close(entry *probeExitTrafficEntry) {
	if entry == &s.other {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry.active--
	if entry.active == 0 {
		entry.idle = s.idle.PushBack(entry)
	}
}

func (s *probeExitTrafficStore) sample(elapsed time.Duration) {
	if elapsed <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seconds := elapsed.Seconds()
	for _, entry := range s.entries {
		entry.sample(seconds)
	}
	s.other.sample(seconds)
}

func (entry *probeExitTrafficEntry) sample(seconds float64) {
	up, down := entry.up.Load(), entry.down.Load()
	entry.upRate = float64(up-entry.lastUp) / seconds
	entry.downRate = float64(down-entry.lastDown) / seconds
	entry.lastUp, entry.lastDown = up, down
}

func (s *probeExitTrafficStore) snapshot() []probeExitTrafficRow {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := make([]probeExitTrafficRow, 0, len(s.entries)+1)
	for _, entry := range s.entries {
		items = append(items, entry.row())
	}
	if other := s.other.row(); other.UpBytes != 0 || other.DownBytes != 0 {
		other.Other = true
		items = append(items, other)
	}
	return items
}

func (entry *probeExitTrafficEntry) row() probeExitTrafficRow {
	return probeExitTrafficRow{
		Domain: entry.key.domain, IP: entry.key.ip,
		UpBytes: entry.up.Load(), DownBytes: entry.down.Load(),
		UpBytesPerSec: entry.upRate, DownBytesPerSec: entry.downRate,
	}
}

func trackProbeExitTraffic(target probeVirtualRouterExitTarget, remote net.Addr) *probeExitTrafficEntry {
	startProbeExitTrafficSampler.Do(func() {
		ticker := time.NewTicker(probeExitTrafficSampleInterval)
		start := time.Now()
		go func() {
			last := start
			for range ticker.C {
				now := time.Now()
				probeExitTraffic.sample(now.Sub(last))
				last = now
			}
		}()
	})
	return probeExitTraffic.open(probeExitTrafficDestination(target, remote))
}

type probeExitTrafficWriter struct {
	io.Writer
	counter *atomic.Uint64
	onBytes func(uint64)
}

func (w probeExitTrafficWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if n > 0 {
		if w.counter != nil {
			w.counter.Add(uint64(n))
		}
		if w.onBytes != nil {
			w.onBytes(uint64(n))
		}
	}
	return n, err
}
