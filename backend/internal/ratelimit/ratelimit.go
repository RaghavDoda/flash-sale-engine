// Package ratelimit provides global and per-key token-bucket limiters.
package ratelimit

import (
	"hash/maphash"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const shards = 64

type entry struct {
	lim      *rate.Limiter
	lastSeen int64
}

type shard struct {
	mu sync.Mutex
	m  map[string]*entry
}

// Keyed is a sharded map of token buckets, one per key, with idle eviction.
type Keyed struct {
	rps    rate.Limit
	burst  int
	idle   time.Duration
	seed   maphash.Seed
	shards [shards]shard
}

func NewKeyed(rps float64, burst int, idle time.Duration) *Keyed {
	k := &Keyed{rps: rate.Limit(rps), burst: burst, idle: idle, seed: maphash.MakeSeed()}
	for i := range k.shards {
		k.shards[i].m = make(map[string]*entry)
	}
	return k
}

// Allow reports whether the key may proceed and, if not, how long until a token is available.
func (k *Keyed) Allow(key string, now time.Time) (bool, time.Duration) {
	s := &k.shards[maphash.String(k.seed, key)%shards]
	s.mu.Lock()
	e, ok := s.m[key]
	if !ok {
		e = &entry{lim: rate.NewLimiter(k.rps, k.burst)}
		s.m[key] = e
	}
	e.lastSeen = now.UnixNano()
	r := e.lim.ReserveN(now, 1)
	delay := r.DelayFrom(now)
	if delay > 0 {
		r.CancelAt(now)
		s.mu.Unlock()
		return false, delay
	}
	s.mu.Unlock()
	return true, 0
}

// Sweep evicts limiters idle longer than the idle window; returns the number evicted.
func (k *Keyed) Sweep(now time.Time) int {
	cutoff := now.Add(-k.idle).UnixNano()
	n := 0
	for i := range k.shards {
		s := &k.shards[i]
		s.mu.Lock()
		for key, e := range s.m {
			if e.lastSeen < cutoff {
				delete(s.m, key)
				n++
			}
		}
		s.mu.Unlock()
	}
	return n
}

func (k *Keyed) Len() int {
	n := 0
	for i := range k.shards {
		s := &k.shards[i]
		s.mu.Lock()
		n += len(s.m)
		s.mu.Unlock()
	}
	return n
}

// Global is a single process-wide token bucket.
type Global struct {
	lim *rate.Limiter
}

func NewGlobal(rps float64, burst int) *Global {
	return &Global{lim: rate.NewLimiter(rate.Limit(rps), burst)}
}

func (g *Global) Allow(now time.Time) (bool, time.Duration) {
	r := g.lim.ReserveN(now, 1)
	if d := r.DelayFrom(now); d > 0 {
		r.CancelAt(now)
		return false, d
	}
	return true, 0
}
