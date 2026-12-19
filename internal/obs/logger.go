// Package obs provides structured stdout JSON logging, URL redaction, and
// cooldown-throttled alert and warning helpers for LongMorse-EPUB.
package obs

import (
	"context"
	"io"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultCooldown is the default per-(event, subject) log throttling window.
	DefaultCooldown    = 5 * time.Minute
	maxCooldownEntries = 1024
)

type requestIDKey struct{}

// WithRequestID stores a correlation request ID inside ctx.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, requestID)
}

// RequestIDFromContext returns the stored request ID in ctx, or "".
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, ok := ctx.Value(requestIDKey{}).(string)
	if !ok {
		return ""
	}
	return id
}

type cooldownKey struct {
	kind    string
	event   string
	subject string
}

type cooldownRecord struct {
	key        cooldownKey
	recordedAt time.Time
	seq        uint64
}

// Logger wraps slog JSON logging with bounded cooldown throttling.
type Logger struct {
	slog      *slog.Logger
	now       func() time.Time
	mu        sync.Mutex
	cooldowns map[cooldownKey]cooldownRecord
	nextSeq   uint64
}

// NewLogger constructs a JSON Logger writing to w (defaulting to os.Stdout when nil).
func NewLogger(w io.Writer) *Logger {
	if w == nil {
		w = os.Stdout
	}
	handler := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})
	return &Logger{
		slog:      slog.New(handler),
		now:       time.Now,
		cooldowns: make(map[cooldownKey]cooldownRecord),
	}
}

// WithClock overrides the clock used for cooldown tracking (intended for tests).
func (l *Logger) WithClock(fn func() time.Time) *Logger {
	if fn != nil {
		l.now = fn
	}
	return l
}

// Info logs an informational structured event.
func (l *Logger) Info(msg string, args ...any) {
	l.slog.Info(msg, args...)
}

// Warn logs a warning structured event.
func (l *Logger) Warn(msg string, args ...any) {
	l.slog.Warn(msg, args...)
}

// Error logs an error structured event.
func (l *Logger) Error(msg string, args ...any) {
	l.slog.Error(msg, args...)
}

// Alert emits an ERROR event with "alert": true if the cooldown for (event, subject) has elapsed.
func (l *Logger) Alert(event, subject, msg string, cooldown time.Duration, args ...any) bool {
	if !l.allowCooldown("alert", event, subject, cooldown) {
		return false
	}
	attrs := make([]any, 0, len(args)+6)
	attrs = append(attrs,
		"alert", true,
		"alert_event", event,
		"alert_subject", subject,
	)
	attrs = append(attrs, args...)
	l.slog.Error(msg, attrs...)
	return true
}

// WarnThrottled emits a WARN event if the cooldown for (event, subject) has elapsed.
func (l *Logger) WarnThrottled(event, subject, msg string, cooldown time.Duration, args ...any) bool {
	if !l.allowCooldown("warn", event, subject, cooldown) {
		return false
	}
	attrs := make([]any, 0, len(args)+4)
	attrs = append(attrs,
		"event", event,
		"subject", subject,
	)
	attrs = append(attrs, args...)
	l.slog.Warn(msg, attrs...)
	return true
}

// ResetCooldown clears recorded cooldowns for (event, subject).
func (l *Logger) ResetCooldown(event, subject string) {
	l.mu.Lock()
	delete(l.cooldowns, cooldownKey{kind: "alert", event: event, subject: subject})
	delete(l.cooldowns, cooldownKey{kind: "warn", event: event, subject: subject})
	l.mu.Unlock()
}

func (l *Logger) allowCooldown(kind, event, subject string, cooldown time.Duration) bool {
	now := l.now().UTC()
	key := cooldownKey{kind: kind, event: event, subject: subject}

	l.mu.Lock()
	defer l.mu.Unlock()

	if prev, ok := l.cooldowns[key]; ok {
		if cooldown > 0 && now.Sub(prev.recordedAt) < cooldown {
			return false
		}
	} else if len(l.cooldowns) >= maxCooldownEntries {
		l.evictOldestHalfLocked()
	}

	l.nextSeq++
	l.cooldowns[key] = cooldownRecord{
		key:        key,
		recordedAt: now,
		seq:        l.nextSeq,
	}
	return true
}

func (l *Logger) evictOldestHalfLocked() {
	recs := make([]cooldownRecord, 0, len(l.cooldowns))
	for _, r := range l.cooldowns {
		recs = append(recs, r)
	}
	slices.SortFunc(recs, func(a, b cooldownRecord) int {
		if a.recordedAt.Before(b.recordedAt) {
			return -1
		}
		if a.recordedAt.After(b.recordedAt) {
			return 1
		}
		if a.seq < b.seq {
			return -1
		}
		if a.seq > b.seq {
			return 1
		}
		return 0
	})
	evictCount := len(recs) / 2
	for i := range evictCount {
		delete(l.cooldowns, recs[i].key)
	}
}

// RedactURL strips credentials, query strings, and fragments from raw URL strings.
func RedactURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "<invalid-url>"
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<invalid-url>"
	}
	cleaned := *u
	cleaned.User = nil
	cleaned.RawQuery = ""
	cleaned.ForceQuery = false
	cleaned.Fragment = ""
	cleaned.RawFragment = ""
	return cleaned.String()
}
