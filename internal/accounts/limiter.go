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
	ok, wait, _ := l.takeRefundable(key)
	return ok, wait
}

// takeRefundable is take that also returns a function taking this very attempt back (for an attempt that turned out
// not to be a failure): the attempt leaves the failures, and a lock this attempt started is lifted with the failures
// it had cleared restored. Another attempt's lock is never touched. The function may be called once; nil when refused.
func (l *limiter) takeRefundable(key string) (bool, time.Duration, func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.entries[key]; e != nil {
		if now := l.now(); now.Before(e.lockedUntil) {
			return false, e.lockedUntil.Sub(now), nil
		}
	}
	prev, locked := l.record(key)
	var at time.Time
	if locked.IsZero() {
		at = l.entries[key].fails[len(l.entries[key].fails)-1]
	}
	refund := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		e := l.entries[key]
		if e == nil {
			return
		}
		if !locked.IsZero() {
			if e.lockedUntil.Equal(locked) {
				e.lockedUntil = time.Time{}
				e.fails = prev
			}
			return
		}
		for i := len(e.fails) - 1; i >= 0; i-- {
			if e.fails[i].Equal(at) {
				e.fails = append(e.fails[:i:i], e.fails[i+1:]...)
				return
			}
		}
	}
	return true, 0, refund
}

// fail records a failure for key.
func (l *limiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.record(key)
}

// record counts one failure for key (l.mu held). When it starts the lock it answers the lock's end and the failures
// the lock cleared (for takeRefundable); otherwise a zero time.
func (l *limiter) record(key string) (prev []time.Time, lockedUntil time.Time) {
	now := l.now()
	e := l.entries[key]
	if e != nil && now.Before(e.lockedUntil) {
		return nil, time.Time{} // already locked: failures during the lock must not extend it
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
		prev = append([]time.Time(nil), e.fails[:len(e.fails)-1]...)
		e.lockedUntil = now.Add(l.lock)
		e.fails = nil
		return prev, e.lockedUntil
	}
	return nil, time.Time{}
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
