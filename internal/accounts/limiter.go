package accounts

import (
	"sync"
	"time"
)

// limiter counts failures per key (an IP or an email). The max-th failure within window locks
// the key for lock. State is in memory: one gateway instance, and a restart forgetting locks is fine.
type limiter struct {
	mu      sync.Mutex
	max     int
	window  time.Duration
	lock    time.Duration
	now     func() time.Time
	entries map[string]*limitEntry
}

type limitEntry struct {
	fails       []time.Time
	lockedUntil time.Time
}

func newLimiter(max int, window, lock time.Duration, now func() time.Time) *limiter {
	return &limiter{max: max, window: window, lock: lock, now: now, entries: map[string]*limitEntry{}}
}

// check reports whether key may try now and, when locked, how long until it may.
func (l *limiter) check(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[key]
	if e == nil {
		return true, 0
	}
	if now := l.now(); now.Before(e.lockedUntil) {
		return false, e.lockedUntil.Sub(now)
	}
	return true, 0
}

// take checks and counts key in one step: when key is locked it answers false and the time left and counts nothing;
// otherwise it counts one attempt (which may start the lock) and answers true. Use it to count an attempt before the
// work it guards, so parallel requests cannot all pass the check before any of them is counted.
func (l *limiter) take(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.entries[key]; e != nil {
		if now := l.now(); now.Before(e.lockedUntil) {
			return false, e.lockedUntil.Sub(now)
		}
	}
	l.record(key)
	return true, 0
}

// refund takes back the newest attempt take counted for key, when the attempt turned out not to be a failure (a lock
// it started stays).
func (l *limiter) refund(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.entries[key]; e != nil && len(e.fails) > 0 {
		e.fails = e.fails[:len(e.fails)-1]
	}
}

// fail records a failure for key.
func (l *limiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.record(key)
}

// record counts one failure for key (l.mu held).
func (l *limiter) record(key string) {
	now := l.now()
	e := l.entries[key]
	if e != nil && now.Before(e.lockedUntil) {
		return // already locked: failures during the lock must not extend it
	}
	if e == nil {
		if len(l.entries) >= 10000 {
			l.prune(now)
		}
		e = &limitEntry{}
		l.entries[key] = e
	}
	kept := e.fails[:0]
	for _, t := range e.fails {
		if now.Sub(t) < l.window {
			kept = append(kept, t)
		}
	}
	e.fails = append(kept, now)
	if len(e.fails) >= l.max {
		e.lockedUntil = now.Add(l.lock)
		e.fails = nil
	}
}

// reset forgets key's failures (after a successful login).
func (l *limiter) reset(key string) {
	l.mu.Lock()
	delete(l.entries, key)
	l.mu.Unlock()
}

// prune drops entries that are neither locked nor holding a failure inside the window.
func (l *limiter) prune(now time.Time) {
	for k, e := range l.entries {
		recent := len(e.fails) > 0 && now.Sub(e.fails[len(e.fails)-1]) < l.window
		if !recent && !now.Before(e.lockedUntil) {
			delete(l.entries, k)
		}
	}
}
