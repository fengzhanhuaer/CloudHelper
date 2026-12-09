package main

import (
	"path/filepath"
	"testing"
	"time"
)

func TestProbeVRTrafficStatsPeerAccumulationRolloverAndPersistence(t *testing.T) {
	tempDir := t.TempDir()
	statsPath := filepath.Join(tempDir, "vr_traffic.json")
	now := time.Date(2026, 4, 15, 10, 0, 0, 0, time.Local)
	pathFn := func() (string, error) { return statsPath, nil }

	store := newProbeVRTrafficStatsStore(16, func() time.Time { return now }, pathFn)
	store.recordPeer("19", "Tokyo-Exit", 1000, 2500)
	store.recordPeer("19", "", 500, 500)
	store.recordPeer("7", "HK-Relay", 200, 300)

	snap := store.snapshotNodes(nil)
	if snap.Count != 2 || snap.TodayDate != "2026-04-15" || snap.MonthKey != "2026-04" {
		t.Fatalf("unexpected snapshot meta: %+v", snap)
	}
	if snap.Summary.TodayUp != 1700 || snap.Summary.TodayDown != 3300 || snap.Summary.TodayTotal != 5000 {
		t.Fatalf("unexpected today summary: %+v", snap.Summary)
	}
	if snap.Items[0].NodeID != "19" || snap.Items[0].NodeName != "Tokyo-Exit" || snap.Items[0].TodayTotal != 4500 {
		t.Fatalf("unexpected top peer row: %+v", snap.Items[0])
	}

	if err := store.flush(); err != nil {
		t.Fatalf("flush failed: %v", err)
	}

	// Next day in the same month: today resets, month & total remain.
	now = time.Date(2026, 4, 16, 9, 0, 0, 0, time.Local)
	reloaded := newProbeVRTrafficStatsStore(16, func() time.Time { return now }, pathFn)
	snapDay2 := reloaded.snapshotNodes(nil)
	if snapDay2.Summary.TodayTotal != 0 || snapDay2.Summary.MonthTotal != 5000 || snapDay2.Summary.TotalBytes != 5000 {
		t.Fatalf("unexpected day rollover summary: %+v", snapDay2.Summary)
	}

	reloaded.recordPeer("19", "", 100, 200)
	if err := reloaded.flush(); err != nil {
		t.Fatalf("flush day2 failed: %v", err)
	}

	// Next month: today & month reset, total remains.
	now = time.Date(2026, 5, 1, 0, 5, 0, 0, time.Local)
	reloadedMonth2 := newProbeVRTrafficStatsStore(16, func() time.Time { return now }, pathFn)
	snapMonth2 := reloadedMonth2.snapshotNodes(nil)
	if snapMonth2.Summary.TodayTotal != 0 || snapMonth2.Summary.MonthTotal != 0 || snapMonth2.Summary.TotalBytes != 5300 {
		t.Fatalf("unexpected month rollover summary: %+v", snapMonth2.Summary)
	}
}

func TestProbeVRTrafficStatsDomainNormalizationAndOverflow(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.Local)
	store := newProbeVRTrafficStatsStore(2, func() time.Time { return now }, nil)

	store.recordDomain("Example.COM.", "198.18.0.10", 400, 600)
	store.recordDomain("example.com", "198.18.0.10", 100, 200)
	store.recordDomain("api.example.com", "198.18.0.11", 50, 150)
	// Raw IP should be ignored for domain stats.
	store.recordDomain("1.1.1.1", "1.1.1.1", 999, 999)
	// Overflow beyond maxDomains=2 goes to otherDomain.
	store.recordDomain("overflow.example.com", "198.18.0.12", 70, 30)

	snap := store.snapshotDomains()
	if snap.Count != 3 {
		t.Fatalf("expected 3 rows (2 domains + other), got %d: %+v", snap.Count, snap.Items)
	}
	if snap.Summary.TotalUp != 620 || snap.Summary.TotalDown != 980 || snap.Summary.TotalBytes != 1600 {
		t.Fatalf("unexpected domain summary: %+v", snap.Summary)
	}
	if snap.Items[0].Domain != "example.com" || snap.Items[0].TotalBytes != 1300 {
		t.Fatalf("unexpected top domain row: %+v", snap.Items[0])
	}
	foundOther := false
	for _, item := range snap.Items {
		if item.Other && item.TotalBytes == 100 {
			foundOther = true
		}
	}
	if !foundOther {
		t.Fatalf("expected overflow bucket with 100 bytes, got %+v", snap.Items)
	}

	store.resetDomains()
	afterReset := store.snapshotDomains()
	if afterReset.Count != 0 || afterReset.Summary.TotalBytes != 0 {
		t.Fatalf("expected empty snapshot after reset, got %+v", afterReset)
	}
}

func TestProbeVRTrafficStatsAutoPrunesExpiredRecords(t *testing.T) {
	tempDir := t.TempDir()
	statsPath := filepath.Join(tempDir, "vr_traffic_prune.json")
	now := time.Date(2026, 1, 1, 10, 0, 0, 0, time.Local)
	pathFn := func() (string, error) { return statsPath, nil }

	store := newProbeVRTrafficStatsStore(2, func() time.Time { return now }, pathFn)
	store.recordPeer("10", "Old-Peer", 500, 500)
	store.recordDomain("stale.example.com", "198.18.0.20", 300, 700)
	store.recordDomain("active.example.com", "198.18.0.21", 100, 200)
	if err := store.flush(); err != nil {
		t.Fatalf("flush failed: %v", err)
	}

	// 60 days later: touch active peer & domain so they stay fresh.
	now = now.Add(60 * 24 * time.Hour)
	store.recordPeer("20", "Active-Peer", 400, 600)
	store.recordDomain("active.example.com", "198.18.0.21", 50, 50)
	if err := store.flush(); err != nil {
		t.Fatalf("flush day60 failed: %v", err)
	}

	// 91 days after Jan 1: Old-Peer and stale.example.com are expired (>90d), Active-Peer and active.example.com remain.
	now = time.Date(2026, 1, 1, 10, 0, 0, 0, time.Local).Add(91 * 24 * time.Hour)
	reloaded := newProbeVRTrafficStatsStore(2, func() time.Time { return now }, pathFn)

	nodeSnap := reloaded.snapshotNodes(nil)
	if nodeSnap.Count != 1 || nodeSnap.Items[0].NodeID != "20" {
		t.Fatalf("expected only active peer 20 after prune, got %+v", nodeSnap.Items)
	}
	domainSnap := reloaded.snapshotDomains()
	if domainSnap.Count != 1 || domainSnap.Items[0].Domain != "active.example.com" {
		t.Fatalf("expected only active.example.com after prune, got %+v", domainSnap.Items)
	}

	// Freed slot allows adding a new domain without overflowing into otherDomain.
	reloaded.recordDomain("fresh.example.com", "198.18.0.22", 200, 300)
	afterAdd := reloaded.snapshotDomains()
	if afterAdd.Count != 2 {
		t.Fatalf("expected 2 domains without overflow, got %+v", afterAdd.Items)
	}
	for _, item := range afterAdd.Items {
		if item.Other {
			t.Fatalf("unexpected overflow bucket after expired slot was pruned: %+v", afterAdd.Items)
		}
	}
}
