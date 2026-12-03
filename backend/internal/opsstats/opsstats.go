// Package opsstats keeps lock-free rolling request rates and latency histograms for the ops dashboard.
package opsstats

import (
	"math"
	"sync/atomic"
	"time"
)

const (
	window     = 64 // seconds of history (power of two)
	numBuckets = 120
	minMicros  = 10.0
	growth     = 1.15
)

var bounds [numBuckets]float64 // upper bound (µs) of each bucket

func init() {
	b := minMicros
	for i := range bounds {
		bounds[i] = b
		b *= growth
	}
	bounds[numBuckets-1] = math.Inf(1)
}

func bucketFor(us float64) int {
	if us <= minMicros {
		return 0
	}
	i := int(math.Ceil(math.Log(us/minMicros) / math.Log(growth)))
	if i >= numBuckets {
		return numBuckets - 1
	}
	if i > 0 && us <= bounds[i-1] {
		i--
	}
	return i
}

type second struct {
	epoch atomic.Int64
	count atomic.Int64
	maxUs atomic.Int64
	hist  [numBuckets]atomic.Int64
}

// Histogram is a per-second ring of latency histograms.
type Histogram struct {
	ring [window]second
}

func (h *Histogram) slot(now time.Time) *second {
	sec := now.Unix()
	s := &h.ring[sec&(window-1)]
	if e := s.epoch.Load(); e != sec {
		if s.epoch.CompareAndSwap(e, sec) {
			s.count.Store(0)
			s.maxUs.Store(0)
			for i := range s.hist {
				s.hist[i].Store(0)
			}
		}
	}
	return s
}

func (h *Histogram) Observe(now time.Time, d time.Duration) {
	us := float64(d.Nanoseconds()) / 1e3
	s := h.slot(now)
	s.count.Add(1)
	s.hist[bucketFor(us)].Add(1)
	v := int64(us)
	for {
		cur := s.maxUs.Load()
		if v <= cur || s.maxUs.CompareAndSwap(cur, v) {
			break
		}
	}
}

type Percentiles struct {
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
	Max float64 `json:"max"`
}

// Snapshot returns percentiles in milliseconds over the last `secs` full+current seconds.
func (h *Histogram) Snapshot(now time.Time, secs int) Percentiles {
	var merged [numBuckets]int64
	var total, maxUs int64
	cur := now.Unix()
	for i := 0; i < secs && i < window; i++ {
		sec := cur - int64(i)
		s := &h.ring[sec&(window-1)]
		if s.epoch.Load() != sec {
			continue
		}
		for b := range merged {
			merged[b] += s.hist[b].Load()
		}
		total += s.count.Load()
		if m := s.maxUs.Load(); m > maxUs {
			maxUs = m
		}
	}
	if total == 0 {
		return Percentiles{}
	}
	q := func(p float64) float64 {
		target := int64(math.Ceil(p * float64(total)))
		var acc int64
		for b, n := range merged {
			acc += n
			if acc >= target {
				ub := bounds[b]
				if math.IsInf(ub, 1) || ub > float64(maxUs) {
					ub = float64(maxUs)
				}
				return round(ub / 1e3)
			}
		}
		return round(float64(maxUs) / 1e3)
	}
	return Percentiles{P50: q(0.50), P95: q(0.95), P99: q(0.99), Max: round(float64(maxUs) / 1e3)}
}

func round(v float64) float64 { return math.Round(v*1000) / 1000 }

// Counter is a per-second ring counter for rate calculation.
type Counter struct {
	ring [window]struct {
		epoch atomic.Int64
		n     atomic.Int64
	}
}

func (c *Counter) Inc(now time.Time) {
	sec := now.Unix()
	s := &c.ring[sec&(window-1)]
	if e := s.epoch.Load(); e != sec && s.epoch.CompareAndSwap(e, sec) {
		s.n.Store(0)
	}
	s.n.Add(1)
}

// Rate returns the average events/sec over the last `secs` complete seconds.
func (c *Counter) Rate(now time.Time, secs int) float64 {
	var total int64
	cur := now.Unix()
	for i := 1; i <= secs && i < window; i++ {
		sec := cur - int64(i)
		s := &c.ring[sec&(window-1)]
		if s.epoch.Load() == sec {
			total += s.n.Load()
		}
	}
	return math.Round(float64(total)/float64(secs)*10) / 10
}

// Outcomes are cumulative counters since process start.
type Outcomes struct {
	Reserved, Replayed, SoldOut, RateLimited, Errors                      atomic.Int64
	CheckoutSucceeded, CheckoutFailed, CheckoutReplayed, CheckoutConflict atomic.Int64
}

type OutcomesView struct {
	Reserved          int64 `json:"reserved"`
	Replayed          int64 `json:"replayed"`
	SoldOut           int64 `json:"sold_out"`
	RateLimited       int64 `json:"rate_limited"`
	Errors            int64 `json:"errors"`
	CheckoutSucceeded int64 `json:"checkout_succeeded"`
	CheckoutFailed    int64 `json:"checkout_failed"`
	CheckoutReplayed  int64 `json:"checkout_replayed"`
	CheckoutConflict  int64 `json:"checkout_conflict"`
}

func (o *Outcomes) View() OutcomesView {
	return OutcomesView{
		Reserved: o.Reserved.Load(), Replayed: o.Replayed.Load(), SoldOut: o.SoldOut.Load(),
		RateLimited: o.RateLimited.Load(), Errors: o.Errors.Load(),
		CheckoutSucceeded: o.CheckoutSucceeded.Load(), CheckoutFailed: o.CheckoutFailed.Load(),
		CheckoutReplayed: o.CheckoutReplayed.Load(), CheckoutConflict: o.CheckoutConflict.Load(),
	}
}

// Stats bundles everything the ops endpoint reports for this instance.
type Stats struct {
	Started     time.Time
	Requests    Counter
	Reservation Histogram
	Checkout    Histogram
	Outcomes    Outcomes
}

func New() *Stats { return &Stats{Started: time.Now()} }
