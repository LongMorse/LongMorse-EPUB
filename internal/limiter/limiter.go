// Package limiter enforces cache-miss-only per-user, anonymous, and global
// upstream rate limits along with bounded outbound concurrency semaphores.
package limiter

import (
	"context"
	"fmt"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	defaultMaxUsers    = 4096
	defaultUserIdleTTL = time.Hour
)

type userBucket struct {
	lim      *rate.Limiter
	lastSeen time.Time
}

// UserLimiter enforces per-user token-bucket rate limits outside singleflight.
type UserLimiter struct {
	mu       sync.Mutex
	limit    rate.Limit
	burst    int
	maxUsers int
	idleTTL  time.Duration
	now      func() time.Time
	users    map[string]*userBucket
}

// NewUserLimiter creates a bounded per-user token-bucket limiter.
func NewUserLimiter(perMin float64, burst int, now func() time.Time) *UserLimiter {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &UserLimiter{
		limit:    rate.Limit(perMin / 60.0),
		burst:    burst,
		maxUsers: defaultMaxUsers,
		idleTTL:  defaultUserIdleTTL,
		now:      now,
		users:    make(map[string]*userBucket),
	}
}

// Allow checks and consumes 1 token for userID, returning Retry-After seconds if rejected.
func (u *UserLimiter) Allow(userID string) (bool, int) {
	now := u.now().UTC()
	u.mu.Lock()
	defer u.mu.Unlock()

	b, ok := u.users[userID]
	if !ok {
		if len(u.users) >= u.maxUsers {
			u.evictIdleOrOldestLocked(now)
		}
		b = &userBucket{
			lim: rate.NewLimiter(u.limit, u.burst),
		}
		u.users[userID] = b
	}
	b.lastSeen = now

	res := b.lim.ReserveN(now, 1)
	if !res.OK() {
		return false, 1
	}
	if delay := res.DelayFrom(now); delay > 0 {
		res.CancelAt(now)
		return false, retryAfterSeconds(delay)
	}
	return true, 0
}

func (u *UserLimiter) evictIdleOrOldestLocked(now time.Time) {
	var oldestKey string
	var oldestTime time.Time
	evicted := false
	for k, v := range u.users {
		if now.Sub(v.lastSeen) >= u.idleTTL {
			delete(u.users, k)
			evicted = true
			continue
		}
		if oldestKey == "" || v.lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = v.lastSeen
		}
	}
	if !evicted && oldestKey != "" {
		delete(u.users, oldestKey)
	}
}

// GlobalLimiter atomically coordinates a per-minute token bucket and a
// rolling UTC 1-hour cap under a single mutex.
type GlobalLimiter struct {
	mu         sync.Mutex
	bucket     *rate.Limiter
	maxPerHour int
	misses     []time.Time
	now        func() time.Time
}

// NewGlobalLimiter creates a coordinated global token-bucket and rolling hourly limiter.
func NewGlobalLimiter(perMin float64, burst, maxPerHour int, now func() time.Time) *GlobalLimiter {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &GlobalLimiter{
		bucket:     rate.NewLimiter(rate.Limit(perMin/60.0), burst),
		maxPerHour: maxPerHour,
		misses:     make([]time.Time, 0, maxPerHour),
		now:        now,
	}
}

// Peek performs a non-mutating check against both the token bucket and rolling hourly cap
// before waiting on the upstream concurrency semaphore.
func (g *GlobalLimiter) Peek() (bool, int) {
	ok, retry, _ := g.PeekWithReason()
	return ok, retry
}

// PeekWithReason performs a non-mutating check returning ok, Retry-After seconds, and
// limit reason ("hourly_cap" or "token_bucket") when rejected.
func (g *GlobalLimiter) PeekWithReason() (bool, int, string) {
	now := g.now().UTC()
	g.mu.Lock()
	defer g.mu.Unlock()

	ok, retry, reason := g.checkLocked(now, false)
	return ok, retry, reason
}

// Allow atomically checks and consumes both the token bucket and rolling hourly miss cap.
// If either fails, zero quota is consumed.
func (g *GlobalLimiter) Allow() (bool, int) {
	ok, retry, _ := g.AllowWithReason()
	return ok, retry
}

// AllowWithReason atomically checks and consumes both quotas returning ok, Retry-After
// seconds, and limit reason ("hourly_cap" or "token_bucket") when rejected.
func (g *GlobalLimiter) AllowWithReason() (bool, int, string) {
	now := g.now().UTC()
	g.mu.Lock()
	defer g.mu.Unlock()

	ok, retry, reason := g.checkLocked(now, true)
	return ok, retry, reason
}

func (g *GlobalLimiter) checkLocked(now time.Time, commit bool) (bool, int, string) {
	g.pruneMissesLocked(now)

	var hourlyWait time.Duration
	if len(g.misses) >= g.maxPerHour {
		oldest := g.misses[0]
		if w := oldest.Add(time.Hour).Sub(now); w > 0 {
			hourlyWait = w
		} else {
			hourlyWait = time.Second
		}
	}

	res := g.bucket.ReserveN(now, 1)
	if !res.OK() {
		wait := max(time.Second, hourlyWait)
		reason := "token_bucket"
		if hourlyWait > 0 {
			reason = "hourly_cap"
		}
		return false, retryAfterSeconds(wait), reason
	}
	bucketWait := res.DelayFrom(now)

	if hourlyWait > 0 || bucketWait > 0 {
		res.CancelAt(now)
		wait := max(bucketWait, hourlyWait)
		reason := "token_bucket"
		if hourlyWait > 0 {
			reason = "hourly_cap"
		}
		return false, retryAfterSeconds(wait), reason
	}

	if !commit {
		res.CancelAt(now)
		return true, 0, ""
	}

	g.misses = append(g.misses, now)
	return true, 0, ""
}

func (g *GlobalLimiter) pruneMissesLocked(now time.Time) {
	cutoff := now.Add(-time.Hour)
	idx := 0
	for idx < len(g.misses) && !g.misses[idx].After(cutoff) {
		idx++
	}
	if idx > 0 {
		copy(g.misses, g.misses[idx:])
		g.misses = g.misses[:len(g.misses)-idx]
	}
}

// Semaphore bounds simultaneous outbound HTTPS fetches to upstream.
type Semaphore struct {
	ch chan struct{}
}

// NewSemaphore allocates a concurrency semaphore of positive capacity.
func NewSemaphore(capacity int) (*Semaphore, error) {
	if capacity <= 0 {
		return nil, fmt.Errorf("semaphore capacity must be > 0, got %d", capacity)
	}
	return &Semaphore{ch: make(chan struct{}, capacity)}, nil
}

// Acquire blocks until a slot is free or ctx is canceled.
func (s *Semaphore) Acquire(ctx context.Context) error {
	select {
	case s.ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Release frees one slot previously returned by Acquire.
func (s *Semaphore) Release() {
	<-s.ch
}

func retryAfterSeconds(delay time.Duration) int {
	if delay <= 0 {
		return 1
	}
	sec := int((delay + time.Second - 1) / time.Second)
	if sec < 1 {
		return 1
	}
	return sec
}
