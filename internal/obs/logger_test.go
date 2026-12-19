package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestRedactURL(t *testing.T) {
	if got := RedactURL("https://user:secret@catalog.example/search?q=secret&token=123#frag"); got != "https://catalog.example/search" {
		t.Fatalf("RedactURL = %q", got)
	}
	if got := RedactURL("https://catalog.example/path?"); got != "https://catalog.example/path" {
		t.Fatalf("RedactURL trailing ? = %q", got)
	}
	if got := RedactURL("not a url"); got != "<invalid-url>" {
		t.Fatalf("RedactURL invalid = %q", got)
	}
	if got := RedactURL("/relative/path?q=1"); got != "<invalid-url>" {
		t.Fatalf("RedactURL relative = %q", got)
	}
}

func TestRequestIDContext(t *testing.T) {
	if got := RequestIDFromContext(context.Background()); got != "" {
		t.Fatalf("expected empty request ID, got %q", got)
	}
	ctx := WithRequestID(context.Background(), "req-42")
	if got := RequestIDFromContext(ctx); got != "req-42" {
		t.Fatalf("RequestIDFromContext = %q, want req-42", got)
	}
}

func TestAlertAndWarnThrottledCooldownAndIsolation(t *testing.T) {
	var buf bytes.Buffer
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	l := NewLogger(&buf).WithClock(func() time.Time { return now })

	if !l.Alert("ssrf_blocked", "evil.example", "blocked host", DefaultCooldown, "stage", "redirect", "request_id", "req-1") {
		t.Fatalf("expected initial alert emission")
	}
	if l.Alert("ssrf_blocked", "evil.example", "blocked host", DefaultCooldown) {
		t.Fatalf("expected alert suppression during cooldown")
	}

	// Per-(event, subject) independence: user limiter cooldown does not suppress feed_global.
	if !l.WarnThrottled("upstream_rate_limited", "user", "rate limit", DefaultCooldown, "limiter", "user", "limit_kind", "token_bucket") {
		t.Fatalf("expected initial user rate limit warn")
	}
	if l.WarnThrottled("upstream_rate_limited", "user", "rate limit", DefaultCooldown, "limiter", "user") {
		t.Fatalf("expected user warn suppression during cooldown")
	}
	if !l.WarnThrottled("upstream_rate_limited", "feed_global", "rate limit", DefaultCooldown, "limiter", "feed_global", "limit_kind", "hourly_cap") {
		t.Fatalf("expected independent feed_global warn emission")
	}

	// After cooldown elapses, repeated emission succeeds.
	now = now.Add(DefaultCooldown + time.Second)
	if !l.Alert("ssrf_blocked", "evil.example", "blocked host", DefaultCooldown) {
		t.Fatalf("expected alert after cooldown")
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 log lines, got %d: %s", len(lines), buf.String())
	}

	var firstAlert map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &firstAlert); err != nil {
		t.Fatalf("unmarshal alert JSON: %v", err)
	}
	if firstAlert["level"] != "ERROR" || firstAlert["alert"] != true || firstAlert["alert_event"] != "ssrf_blocked" || firstAlert["request_id"] != "req-1" {
		t.Fatalf("unexpected alert JSON: %v", firstAlert)
	}

	var firstWarn map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &firstWarn); err != nil {
		t.Fatalf("unmarshal warn JSON: %v", err)
	}
	if firstWarn["level"] != "WARN" || firstWarn["event"] != "upstream_rate_limited" || firstWarn["limiter"] != "user" || firstWarn["limit_kind"] != "token_bucket" {
		t.Fatalf("unexpected warn JSON: %v", firstWarn)
	}
}

func TestLoggerCooldownMapCapEvictsOldestHalf(t *testing.T) {
	var buf bytes.Buffer
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	l := NewLogger(&buf).WithClock(func() time.Time { return now })

	for i := range maxCooldownEntries + 10 {
		now = now.Add(time.Millisecond)
		l.WarnThrottled("evt", fmt.Sprintf("sub-%04d", i), "msg", time.Hour)
	}

	l.mu.Lock()
	count := len(l.cooldowns)
	_, hasOldest := l.cooldowns[cooldownKey{kind: "warn", event: "evt", subject: "sub-0000"}]
	_, hasNewest := l.cooldowns[cooldownKey{kind: "warn", event: "evt", subject: "sub-1033"}]
	l.mu.Unlock()

	if count > maxCooldownEntries {
		t.Fatalf("cooldown map exceeded cap: %d", count)
	}
	if hasOldest {
		t.Fatalf("expected oldest cooldown entries evicted")
	}
	if !hasNewest {
		t.Fatalf("expected newest cooldown entry retained")
	}
}
