package core

import (
	"os"
	"testing"
	"time"
)

// chdirTemp switches the working directory to a per-test temp dir so relative
// artifacts (./temp/tg/...) written by history/state helpers stay contained.
func chdirTemp(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
}

func TestProbeRenewalCadenceAndExpiryChange(t *testing.T) {
	expire := time.Date(2026, 3, 31, 23, 59, 59, 0, time.UTC)
	const expiry = "2026-03-31"
	state := renewalNotifyState{
		Nodes: map[string]map[string]string{"1": {"expired": "2026-01-31"}},
		LastSent: map[string]renewalReminderSend{
			"1": {ExpireAt: expiry, SentAt: time.Date(2026, 3, 12, 9, 0, 0, 0, time.UTC)},
		},
	}
	if state.shouldRemind("2", expiry, expire.AddDate(0, 0, -32), expire) {
		t.Fatal("reminder outside the calendar-month window")
	}
	if !state.shouldRemind("2", expiry, expire.AddDate(0, 0, -31), expire) {
		t.Fatal("month-end boundary should clamp to February 28")
	}
	if state.shouldRemind("1", expiry, expire.AddDate(0, 0, -16), expire) {
		t.Fatal("weekly reminder fired again before seven days")
	}
	if !state.shouldRemind("1", expiry, expire.AddDate(0, 0, -14), expire) {
		t.Fatal("daily reminders did not start at fourteen days")
	}
	if !state.shouldRemind("1", "2026-03-30", expire.AddDate(0, 0, -16), expire.AddDate(0, 0, -1)) {
		t.Fatal("changed expiry reused the old reminder time")
	}
	if !state.shouldRemind("1", expiry, expire.Add(time.Second), expire) {
		t.Fatal("first expired reminder for the new expiry is missing")
	}
	state.Nodes["1"]["expired"] = expiry
	if state.shouldRemind("1", expiry, expire.AddDate(0, 0, 2), expire) {
		t.Fatal("previously delivered expired reminder repeated")
	}
}

func TestParseProbeExpireAt(t *testing.T) {
	if _, ok := parseProbeExpireAt(""); ok {
		t.Fatal("empty should not parse")
	}
	if _, ok := parseProbeExpireAt("not-a-date"); ok {
		t.Fatal("garbage should not parse")
	}
	day, ok := parseProbeExpireAt("2026-06-10")
	if !ok {
		t.Fatal("YYYY-MM-DD should parse")
	}
	if day.Hour() != 23 || day.Minute() != 59 {
		t.Fatalf("expected end-of-day, got %v", day)
	}
	if _, ok := parseProbeExpireAt("2026-06-10T12:00:00Z"); !ok {
		t.Fatal("RFC3339 should parse")
	}
}

func TestRenewalNotifyStateRoundTrip(t *testing.T) {
	chdirTemp(t)

	state := renewalNotifyState{Nodes: map[string]map[string]string{
		"1": {"7": "2026-06-10"},
	}}
	sentAt := time.Date(2026, 6, 3, 9, 0, 0, 0, time.UTC)
	state.LastSent = map[string]renewalReminderSend{"1": {ExpireAt: "2026-06-10", SentAt: sentAt}}
	saveRenewalNotifyState(state)

	loaded := loadRenewalNotifyState()
	if loaded.Nodes["1"]["7"] != "2026-06-10" {
		t.Fatalf("round trip mismatch: %+v", loaded.Nodes)
	}
	if sent := loaded.LastSent["1"]; sent.ExpireAt != "2026-06-10" || !sent.SentAt.Equal(sentAt) {
		t.Fatalf("last reminder did not round trip: %+v", sent)
	}
}

func TestNextDailyRunAt(t *testing.T) {
	from := time.Date(2026, 6, 3, 10, 0, 0, 0, time.Local)
	// Hour already passed today -> tomorrow.
	next := nextDailyRunAt(9, from)
	if next.Day() != 4 || next.Hour() != 9 {
		t.Fatalf("expected next day 09:00, got %v", next)
	}
	// Hour later today -> same day.
	next = nextDailyRunAt(15, from)
	if next.Day() != 3 || next.Hour() != 15 {
		t.Fatalf("expected same day 15:00, got %v", next)
	}
}
