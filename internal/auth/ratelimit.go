package auth

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	loginAttemptsPerMinute = 5
	loginBurst             = 5
	limiterIdleTTL         = 10 * time.Minute
	maxLimiterEntries      = 10000
)

type ipLimiterEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// LoginLimiter enforces per-IP brute-force protection at 5 attempts per minute.
type LoginLimiter struct {
	mu      sync.Mutex
	entries map[string]*ipLimiterEntry
	now     func() time.Time
	lastGC  time.Time
}

func NewLoginLimiter() *LoginLimiter {
	return NewLoginLimiterWithClock(time.Now)
}

func NewLoginLimiterWithClock(now func() time.Time) *LoginLimiter {
	if now == nil {
		now = time.Now
	}
	return &LoginLimiter{
		entries: make(map[string]*ipLimiterEntry),
		now:     now,
		lastGC:  now(),
	}
}

func (l *LoginLimiter) Allow(ip string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	l.cleanupLocked(now)

	entry, ok := l.entries[ip]
	if !ok {
		if len(l.entries) >= maxLimiterEntries {
			l.evictOldestLocked()
		}
		entry = &ipLimiterEntry{
			limiter:  rate.NewLimiter(rate.Every(time.Minute/loginAttemptsPerMinute), loginBurst),
			lastSeen: now,
		}
		l.entries[ip] = entry
	} else {
		entry.lastSeen = now
	}

	res := entry.limiter.ReserveN(now, 1)
	if !res.OK() {
		return false, time.Minute
	}
	delay := res.DelayFrom(now)
	if delay > 0 {
		res.CancelAt(now)
		return false, delay
	}
	return true, 0
}

func (l *LoginLimiter) cleanupLocked(now time.Time) {
	if now.Sub(l.lastGC) < time.Minute && len(l.entries) < maxLimiterEntries {
		return
	}
	l.lastGC = now
	for ip, entry := range l.entries {
		if now.Sub(entry.lastSeen) > limiterIdleTTL {
			delete(l.entries, ip)
		}
	}
}

func (l *LoginLimiter) evictOldestLocked() {
	var oldestIP string
	var oldestTime time.Time
	first := true
	for ip, entry := range l.entries {
		if first || entry.lastSeen.Before(oldestTime) {
			oldestIP = ip
			oldestTime = entry.lastSeen
			first = false
		}
	}
	if !first {
		delete(l.entries, oldestIP)
	}
}
