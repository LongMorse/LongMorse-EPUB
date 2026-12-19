package server

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultCooldownDuration = 30 * time.Second
	minCooldownDuration     = 5 * time.Second
	maxCooldownDuration     = 300 * time.Second
	probeWaitRetryAfterSec  = 5
)

type cooldownState int

const (
	cooldownClear cooldownState = iota
	cooldownActive
	cooldownProbe
	cooldownProbeWait
)

type cooldownEntry struct {
	until         time.Time
	triggerStatus int
	probeInFlight bool
}

type hostCooldown struct {
	mu      sync.Mutex
	entries map[string]cooldownEntry
	now     func() time.Time
}

func newHostCooldown(now func() time.Time) *hostCooldown {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &hostCooldown{
		entries: make(map[string]cooldownEntry),
		now:     now,
	}
}

// ParseRetryAfter parses an integer-seconds or HTTP-date Retry-After header,
// defaulting to 30s when absent/invalid/non-positive and clamping to [5s, 300s].
func ParseRetryAfter(raw string, now time.Time) time.Duration {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultCooldownDuration
	}
	if secs, err := strconv.Atoi(trimmed); err == nil {
		if secs <= 0 {
			return defaultCooldownDuration
		}
		return clampCooldown(time.Duration(secs) * time.Second)
	}
	target, err := http.ParseTime(trimmed)
	if err != nil {
		return defaultCooldownDuration
	}
	dur := target.Sub(now)
	if dur <= 0 {
		return defaultCooldownDuration
	}
	return clampCooldown(dur)
}

func clampCooldown(d time.Duration) time.Duration {
	if d < minCooldownDuration {
		return minCooldownDuration
	}
	if d > maxCooldownDuration {
		return maxCooldownDuration
	}
	return d
}

func (c *hostCooldown) Record(hosts []string, statusCode int, retryAfterHeader string) time.Duration {
	now := c.now().UTC()
	dur := ParseRetryAfter(retryAfterHeader, now)
	until := now.Add(dur)

	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rawHost := range hosts {
		h := strings.ToLower(strings.TrimSpace(rawHost))
		if h == "" {
			continue
		}
		c.entries[h] = cooldownEntry{
			until:         until,
			triggerStatus: statusCode,
			probeInFlight: false,
		}
	}
	return dur
}

// Peek checks cooldown state without claiming a half-open probe slot.
func (c *hostCooldown) Peek(rawHost string) (cooldownState, int, int) {
	h := strings.ToLower(strings.TrimSpace(rawHost))
	if h == "" {
		return cooldownClear, 0, 0
	}
	now := c.now().UTC()
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[h]
	if !ok {
		return cooldownClear, 0, 0
	}
	if now.Before(entry.until) {
		rem := int((entry.until.Sub(now) + time.Second - 1) / time.Second)
		if rem < 1 {
			rem = 1
		}
		return cooldownActive, rem, entry.triggerStatus
	}
	if entry.probeInFlight {
		return cooldownProbeWait, probeWaitRetryAfterSec, http.StatusServiceUnavailable
	}
	return cooldownProbe, 0, entry.triggerStatus
}

func (c *hostCooldown) Check(rawHost string) (cooldownState, int, int, func(recovered bool)) {
	h := strings.ToLower(strings.TrimSpace(rawHost))
	if h == "" {
		return cooldownClear, 0, 0, nil
	}

	now := c.now().UTC()
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[h]
	if !ok {
		return cooldownClear, 0, 0, nil
	}
	if now.Before(entry.until) {
		rem := int((entry.until.Sub(now) + time.Second - 1) / time.Second)
		if rem < 1 {
			rem = 1
		}
		return cooldownActive, rem, entry.triggerStatus, nil
	}
	if entry.probeInFlight {
		return cooldownProbeWait, probeWaitRetryAfterSec, http.StatusServiceUnavailable, nil
	}

	entry.probeInFlight = true
	c.entries[h] = entry
	finish := func(recovered bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		cur, exists := c.entries[h]
		if !exists {
			return
		}
		if recovered {
			delete(c.entries, h)
			return
		}
		cur.probeInFlight = false
		c.entries[h] = cur
	}
	return cooldownProbe, 0, entry.triggerStatus, finish
}

func hostFromURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(u.Hostname()))
}

func cooldownFailure(statusCode, retryAfterSec int) *httpFailure {
	if statusCode == http.StatusTooManyRequests {
		return &httpFailure{
			status:     http.StatusTooManyRequests,
			code:       "rate_limited",
			message:    "Upstream feed host rate limit active. Retry later.",
			retryAfter: retryAfterSec,
		}
	}
	return &httpFailure{
		status:     http.StatusServiceUnavailable,
		code:       "upstream_unavailable",
		message:    "Upstream host is temporarily unavailable. Retry later.",
		retryAfter: retryAfterSec,
	}
}
