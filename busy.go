package main

// Whether an agent works right now: its session's mod says so while the
// agent calls tools and again when its turn ends (veche busy). It lives in
// the daemon's memory for the page alone: nothing is signed or synced, so
// another device's agents show only on their own device.

import (
	"sync"
	"time"
)

type busyMap struct {
	mu    sync.Mutex
	until map[string]int64 // name → ms
}

// set marks name busy for d, or no longer busy when d is zero.
func (b *busyMap) set(name string, d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.until == nil {
		b.until = map[string]int64{}
	}
	if d <= 0 {
		delete(b.until, name)
		return
	}
	b.until[name] = time.Now().Add(d).UnixMilli()
}

// list: the names busy now, with until when.
func (b *busyMap) list() map[string]int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now().UnixMilli()
	out := map[string]int64{}
	for n, t := range b.until {
		if t > now {
			out[n] = t
		} else {
			delete(b.until, n)
		}
	}
	return out
}
