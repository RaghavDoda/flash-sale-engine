package ratelimit

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestKeyedBurstThenDeny(t *testing.T) {
	k := NewKeyed(1, 3, time.Minute)
	now := time.Now()
	for i := 0; i < 3; i++ {
		if ok, _ := k.Allow("u1", now); !ok {
			t.Fatalf("request %d denied within burst", i)
		}
	}
	ok, retry := k.Allow("u1", now)
	if ok || retry <= 0 {
		t.Fatalf("expected deny with retry, got ok=%v retry=%v", ok, retry)
	}
	if ok, _ := k.Allow("u2", now); !ok {
		t.Fatal("independent key should be allowed")
	}
	if ok, _ := k.Allow("u1", now.Add(1100*time.Millisecond)); !ok {
		t.Fatal("token should refill after 1s")
	}
}

func TestKeyedSweep(t *testing.T) {
	k := NewKeyed(1, 1, time.Second)
	now := time.Now()
	k.Allow("a", now)
	k.Allow("b", now.Add(2*time.Second))
	if n := k.Sweep(now.Add(2500 * time.Millisecond)); n != 1 || k.Len() != 1 {
		t.Fatalf("sweep evicted %d, len %d", n, k.Len())
	}
}

func TestGlobalConcurrentNeverExceedsBurst(t *testing.T) {
	g := NewGlobal(0.0001, 100)
	var allowed atomic.Int64
	var wg sync.WaitGroup
	now := time.Now()
	for i := 0; i < 1000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := g.Allow(now); ok {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 100 {
		t.Fatalf("allowed %d, want exactly 100", allowed.Load())
	}
}

func BenchmarkGlobalLimiter(b *testing.B) {
	g := NewGlobal(1e9, 1e9)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			g.Allow(time.Now())
		}
	})
}

func BenchmarkKeyedLimiter(b *testing.B) {
	k := NewKeyed(1e9, 1e9, time.Minute)
	keys := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			k.Allow(keys[i%len(keys)], time.Now())
			i++
		}
	})
}
