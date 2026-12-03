package opsstats

import (
	"sync"
	"testing"
	"time"
)

func TestHistogramPercentiles(t *testing.T) {
	var h Histogram
	now := time.Now()
	for i := 1; i <= 1000; i++ {
		h.Observe(now, time.Duration(i)*time.Millisecond/10) // 0.1ms .. 100ms
	}
	p := h.Snapshot(now, 10)
	within := func(got, want float64) bool { return got >= want*0.85 && got <= want*1.16 }
	if !within(p.P50, 50) || !within(p.P95, 95) || !within(p.P99, 99) {
		t.Fatalf("percentiles off: %+v", p)
	}
	if p.Max != 100 {
		t.Fatalf("max = %v, want 100", p.Max)
	}
}

func TestHistogramWindowAndReset(t *testing.T) {
	var h Histogram
	t0 := time.Unix(1_000_000, 0)
	h.Observe(t0, 50*time.Millisecond)
	later := t0.Add(window * time.Second)
	h.Observe(later, time.Millisecond)
	p := h.Snapshot(later, 10)
	if p.Max != 1 {
		t.Fatalf("stale slot leaked into window: %+v", p)
	}
	if empty := h.Snapshot(later.Add(20*time.Second), 10); empty.P99 != 0 {
		t.Fatalf("expected empty window, got %+v", empty)
	}
}

func TestCounterRateConcurrent(t *testing.T) {
	var c Counter
	base := time.Unix(2_000_000, 0)
	var wg sync.WaitGroup
	for s := 0; s < 10; s++ {
		for g := 0; g < 10; g++ {
			wg.Add(1)
			go func(sec int) {
				defer wg.Done()
				for i := 0; i < 100; i++ {
					c.Inc(base.Add(time.Duration(sec) * time.Second))
				}
			}(s)
		}
		wg.Wait()
	}
	if r := c.Rate(base.Add(10*time.Second), 10); r != 1000 {
		t.Fatalf("rate = %v, want 1000", r)
	}
}

func BenchmarkHistogramObserve(b *testing.B) {
	var h Histogram
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			h.Observe(time.Now(), 3*time.Millisecond)
		}
	})
}
