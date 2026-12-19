package limiter

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestUserLimiterBurstRefillAndEviction(t *testing.T) {
	now := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	ul := NewUserLimiter(3, 2, clock)

	for i := range 2 {
		ok, retry := ul.Allow("alice")
		if !ok || retry != 0 {
			t.Fatalf("alice call %d = (%v, %d), want (true, 0)", i, ok, retry)
		}
	}
	if ok, retry := ul.Allow("alice"); ok || retry < 1 {
		t.Fatalf("expected alice burst exhaustion, got (%v, %d)", ok, retry)
	}
	if ok, _ := ul.Allow("bob"); !ok {
		t.Fatalf("expected bob isolated bucket to allow")
	}

	now = now.Add(21 * time.Second)
	if ok, _ := ul.Allow("alice"); !ok {
		t.Fatalf("expected alice refill after 21s")
	}

	// Evict stale users when map hits maxUsers.
	ulSmall := NewUserLimiter(10, 2, clock)
	for i := range defaultMaxUsers {
		ulSmall.Allow(fmt.Sprintf("user-%d", i))
	}
	now = now.Add(2 * time.Hour)
	ulSmall.Allow("fresh")
	ulSmall.mu.Lock()
	mapLen := len(ulSmall.users)
	ulSmall.mu.Unlock()
	if mapLen != 1 {
		t.Fatalf("expected stale user entries evicted, got len=%d", mapLen)
	}
}

func TestGlobalLimiterAtomicHourlyAndBucket(t *testing.T) {
	now := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	// Bucket allows burst 3 at 60/min, while hourly cap allows only 2.
	gl := NewGlobalLimiter(60, 3, 2, clock)
	if ok, _ := gl.Allow(); !ok {
		t.Fatalf("expected miss 1 allowed")
	}
	if ok, _ := gl.Allow(); !ok {
		t.Fatalf("expected miss 2 allowed")
	}
	if ok, retry, reason := gl.PeekWithReason(); ok || retry <= 0 || reason != "hourly_cap" {
		t.Fatalf("expected PeekWithReason hourly_cap rejection, got (%v, %d, %q)", ok, retry, reason)
	}
	if ok, retry, reason := gl.AllowWithReason(); ok || retry <= 0 || reason != "hourly_cap" {
		t.Fatalf("expected AllowWithReason hourly_cap rejection, got (%v, %d, %q)", ok, retry, reason)
	}

	// Verify rejected call did not consume token-bucket burst token: after 61m, 3rd call succeeds immediately.
	now = now.Add(61 * time.Minute)
	if ok, _, reason := gl.AllowWithReason(); !ok || reason != "" {
		t.Fatalf("expected miss 3 allowed after hourly window expires, got (%v, %q)", ok, reason)
	}

	// Verify token_bucket reason when burst=1 and hourly cap=10 is exhausted.
	glBucket := NewGlobalLimiter(6, 1, 10, clock)
	if ok, _, _ := glBucket.AllowWithReason(); !ok {
		t.Fatalf("expected bucket 1 allowed")
	}
	if ok, retry, reason := glBucket.PeekWithReason(); ok || retry <= 0 || reason != "token_bucket" {
		t.Fatalf("expected token_bucket reason, got (%v, %d, %q)", ok, retry, reason)
	}
}

func TestSemaphoreCapacityAndCancellation(t *testing.T) {
	if _, err := NewSemaphore(0); err == nil {
		t.Fatalf("expected error for zero capacity")
	}
	sem, err := NewSemaphore(1)
	if err != nil {
		t.Fatalf("NewSemaphore: %v", err)
	}
	if err := sem.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	if err := sem.Acquire(ctx); err == nil {
		t.Fatalf("expected Acquire timeout while held")
	}

	sem.Release()
	if err := sem.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	sem.Release()
}
