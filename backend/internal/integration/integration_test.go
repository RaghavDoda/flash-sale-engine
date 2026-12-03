//go:build integration

// Package integration runs concurrency and exactly-once tests against real Postgres and Redis.
// Run: go test -tags integration -count=1 ./internal/integration/...
package integration

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/raghavdoda/flash-sale-engine/backend/internal/config"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/metrics"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/psp"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/service"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/pg"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/redisstore"
)

var (
	shared struct {
		once sync.Once
		pg   *pg.Store
		rdb  *redis.Client
		err  error
	}
	skuSeq atomic.Int64
)

func setup(t testing.TB, mutate func(*config.Config)) *service.Engine {
	t.Helper()
	ctx := context.Background()
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	shared.once.Do(func() {
		shared.pg, shared.err = pg.Connect(ctx, cfg.DatabaseURL, 60)
		if shared.err != nil {
			return
		}
		if shared.err = shared.pg.Migrate(ctx); shared.err != nil {
			return
		}
		opts, err := redis.ParseURL(cfg.RedisURL)
		if err != nil {
			shared.err = err
			return
		}
		opts.PoolSize = 200
		shared.rdb = redis.NewClient(opts)
		shared.err = shared.rdb.Ping(ctx).Err()
	})
	if shared.err != nil {
		t.Skipf("postgres/redis not reachable (start infra with `task up`): %v", shared.err)
	}
	cfg.PSPLatency, cfg.PSPJitter = 5*time.Millisecond, 5*time.Millisecond
	cfg.PSPTimeout = 2 * time.Second
	if mutate != nil {
		mutate(&cfg)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if os.Getenv("IT_VERBOSE") != "" {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return service.New(cfg, shared.pg, redisstore.New(shared.rdb), metrics.New(nil, nil), log)
}

func newSale(t testing.TB, e *service.Engine, stock int64) string {
	t.Helper()
	ctx := context.Background()
	sku := fmt.Sprintf("IT-%d-%d", time.Now().UnixNano(), skuSeq.Add(1))
	res, err := e.ResetSale(ctx, service.ResetRequest{SKU: sku, Stock: stock, Name: "integration " + sku, PriceMinor: 1000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = shared.pg.Pool.Exec(ctx, `DELETE FROM orders WHERE product_id = $1`, res.ProductID)
		_, _ = shared.pg.Pool.Exec(ctx, `DELETE FROM products WHERE product_id = $1`, res.ProductID)
		k := redisstore.KeysFor(res.ProductID)
		_ = e.Redis.ResetProduct(ctx, res.ProductID, 0)
		shared.rdb.Del(ctx, k.Stock)
	})
	return res.ProductID
}

func mustVerify(t testing.TB, e *service.Engine, pid string) service.Verify {
	t.Helper()
	v, err := e.Verify(context.Background(), pid)
	if err != nil {
		t.Fatal(err)
	}
	if !v.InvariantOK {
		t.Fatalf("invariant violated: %+v", v)
	}
	return v
}

func TestReserveNoOversellUnder5000Goroutines(t *testing.T) {
	e := setup(t, nil)
	const stock, users = 100, 5000
	pid := newSale(t, e, stock)

	var created, soldOut, other atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < users; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, status, err := e.Reserve(context.Background(), fmt.Sprintf("u-%d", i), pid, "")
			switch {
			case err == nil && status == 201:
				created.Add(1)
			case err != nil && err.(*service.AppError).Code == "SOLD_OUT":
				soldOut.Add(1)
			default:
				other.Add(1)
				t.Errorf("unexpected: status=%d err=%v", status, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if created.Load() != stock || soldOut.Load() != users-stock || other.Load() != 0 {
		t.Fatalf("created=%d soldOut=%d other=%d", created.Load(), soldOut.Load(), other.Load())
	}
	v := mustVerify(t, e, pid)
	if v.RedisAvailable != 0 || v.ActiveHolds != stock || v.PendingOrders != stock {
		t.Fatalf("unexpected state: %+v", v)
	}
}

func TestReserveIsIdempotentPerUser(t *testing.T) {
	e := setup(t, nil)
	pid := newSale(t, e, 10)
	ctx := context.Background()
	var wg sync.WaitGroup
	results := make([]service.Reservation, 50)
	codes := make([]int, 50)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, code, err := e.Reserve(ctx, "same-user", pid, "")
			if err != nil {
				t.Error(err)
			}
			results[i], codes[i] = r, code
		}(i)
	}
	wg.Wait()
	n201 := 0
	for i, r := range results {
		if codes[i] == 201 {
			n201++
		}
		if r.OrderID != results[0].OrderID {
			t.Fatalf("different order ids for the same user: %s vs %s", r.OrderID, results[0].OrderID)
		}
	}
	if n201 != 1 {
		t.Fatalf("expected exactly one 201, got %d", n201)
	}
	if v := mustVerify(t, e, pid); v.RedisAvailable != 9 || v.PendingOrders != 1 {
		t.Fatalf("unexpected state: %+v", v)
	}
}

// Claim (checkout) and expire (sweeper) race on the same hold at its expiry boundary.
func TestClaimExpireReleaseRace(t *testing.T) {
	e := setup(t, nil)
	ctx := context.Background()
	pid := "00000000-0000-7000-8000-" + fmt.Sprintf("%012d", time.Now().UnixNano()%1e12)
	k := redisstore.KeysFor(pid)
	defer shared.rdb.Del(ctx, k.Stock, k.Holds, k.Paying)

	for i := 0; i < 1000; i++ {
		if err := e.Redis.ResetProduct(ctx, pid, 1); err != nil {
			t.Fatal(err)
		}
		uid, oid := fmt.Sprintf("u%d", i), fmt.Sprintf("o%d", i)
		res, err := e.Redis.Reserve(ctx, pid, uid, oid, 3*time.Millisecond)
		if err != nil || res.Outcome != redisstore.Reserved {
			t.Fatalf("reserve: %v %v", res, err)
		}
		time.Sleep(time.Duration(i%5) * time.Millisecond)

		var wg sync.WaitGroup
		var claimed bool
		var released bool
		wg.Add(3)
		go func() { defer wg.Done(); claimed, _ = e.Redis.Claim(ctx, pid, uid, oid, time.Minute) }()
		go func() { defer wg.Done(); _, _ = e.Redis.ExpireDue(ctx, pid, 10) }()
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				released, _ = e.Redis.Release(ctx, pid, uid, oid)
			}
		}()
		wg.Wait()

		snap, err := e.Redis.Snapshot(ctx, pid)
		if err != nil {
			t.Fatal(err)
		}
		if total := snap.Available + snap.Holds + snap.Paying; total != 1 {
			t.Fatalf("iteration %d: unit duplicated or lost: %+v (claimed=%v released=%v)", i, snap, claimed, released)
		}
		if claimed && !released && snap.Paying != 1 {
			t.Fatalf("iteration %d: claimed but not in paying: %+v", i, snap)
		}
	}
}

func checkoutN(t *testing.T, e *service.Engine, n int, uid, oid, key string) (succeeded, replayed, conflicts int) {
	t.Helper()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := e.Checkout(context.Background(), uid, oid, key)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil && err.(*service.AppError).Status == 409:
				conflicts++
			case err != nil:
				t.Errorf("checkout error: %v", err)
			case res.Status == 200 && res.Replayed:
				replayed++
			case res.Status == 200:
				succeeded++
			default:
				t.Errorf("unexpected checkout status %d: %s", res.Status, res.Body)
			}
		}()
	}
	wg.Wait()
	return
}

func TestCheckoutDoubleSubmitExactlyOnce(t *testing.T) {
	e := setup(t, nil)
	pid := newSale(t, e, 5)
	ctx := context.Background()
	r, _, err := e.Reserve(ctx, "buyer", pid, "")
	if err != nil {
		t.Fatal(err)
	}
	ok, replayed, conflicts := checkoutN(t, e, 20, "buyer", r.OrderID, "double-click-key-1")
	if ok != 1 || replayed+conflicts != 19 {
		t.Fatalf("succeeded=%d replayed=%d conflicts=%d", ok, replayed, conflicts)
	}
	res, err := e.Checkout(ctx, "buyer", r.OrderID, "double-click-key-1")
	if err != nil || res.Status != 200 || !res.Replayed {
		t.Fatalf("sequential retry should replay 200: %+v %v", res, err)
	}
	if _, err := e.Checkout(ctx, "buyer", r.OrderID, "a-different-key-2"); err == nil {
		t.Fatal("second key on a paid order must be rejected")
	}
	other, _, _ := e.Reserve(ctx, "buyer-2", pid, "")
	if _, err := e.Checkout(ctx, "buyer", other.OrderID, "double-click-key-1"); err == nil || err.(*service.AppError).Status != 422 && err.(*service.AppError).Status != 404 {
		t.Fatalf("key reuse with different body must be rejected, got %v", err)
	}
	v := mustVerify(t, e, pid)
	if v.CompletedOrders != 1 || v.SucceededPayments != 1 || v.PGStockCount != 4 {
		t.Fatalf("unexpected state: %+v", v)
	}
}

func TestTimeoutAfterSuccessIsRecoveredWithoutDoubleCharge(t *testing.T) {
	e := setup(t, nil)
	pid := newSale(t, e, 3)
	ctx := context.Background()
	if err := e.PSP.SetConfig(psp.Config{LatencyMS: 5, TimeoutAfterSuccessRate: 1}); err != nil {
		t.Fatal(err)
	}
	r, _, err := e.Reserve(ctx, "timeout-user", pid, "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.Checkout(ctx, "timeout-user", r.OrderID, "timeout-key-123")
	if err != nil || res.Status != 202 {
		t.Fatalf("expected 202 UNKNOWN, got %+v %v", res, err)
	}
	if res2, err := e.Checkout(ctx, "timeout-user", r.OrderID, "timeout-key-123"); err != nil || res2.Status != 202 || !res2.Replayed {
		t.Fatalf("retry while unknown should replay 202: %+v %v", res2, err)
	}
	_ = e.PSP.SetConfig(psp.Config{LatencyMS: 5})
	// Recovery runs periodically in production; poll it the same way instead of relying on one tick.
	var o pg.Order
	deadline := time.Now().Add(20 * time.Second)
	for {
		e.RecoverOnce(ctx)
		if o, err = e.PG.GetOrder(ctx, r.OrderID); err != nil {
			t.Fatal(err)
		}
		if o.Status != pg.OrderPending || time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if o.Status != pg.OrderCompleted || o.Payment == nil || o.Payment.Status != pg.PaymentSucceeded {
		t.Fatalf("order not settled: %+v payment=%+v", o, o.Payment)
	}
	res3, err := e.Checkout(ctx, "timeout-user", r.OrderID, "timeout-key-123")
	if err != nil || res3.Status != 200 || !res3.Replayed {
		t.Fatalf("post-recovery retry should replay 200: %+v %v", res3, err)
	}
	v := mustVerify(t, e, pid)
	if v.CompletedOrders != 1 || v.SucceededPayments != 1 || v.Paying != 0 {
		t.Fatalf("unexpected state: %+v", v)
	}
}

func TestDeclineExpiryAndInvariant(t *testing.T) {
	e := setup(t, func(c *config.Config) { c.HoldTTL = time.Second })
	pid := newSale(t, e, 4)
	ctx := context.Background()

	_ = e.PSP.SetConfig(psp.Config{LatencyMS: 1, FailRate: 1})
	r1, _, _ := e.Reserve(ctx, "declined", pid, "")
	res, err := e.Checkout(ctx, "declined", r1.OrderID, "decline-key-1")
	if err != nil || res.Status != 402 {
		t.Fatalf("expected 402, got %+v %v", res, err)
	}
	_ = e.PSP.SetConfig(psp.Config{LatencyMS: 1})

	r2, _, _ := e.Reserve(ctx, "payer", pid, "")
	paid, err := e.Checkout(ctx, "payer", r2.OrderID, "payer-key-001")
	if err != nil || paid.Status != 200 {
		t.Fatalf("expected 200, got %+v %v", paid, err)
	}
	replay, err := e.Checkout(ctx, "payer", r2.OrderID, "payer-key-001")
	if err != nil || !replay.Replayed || string(replay.Body) != string(paid.Body) {
		t.Fatalf("replay must be byte-identical:\n%s\n%s (%v)", paid.Body, replay.Body, err)
	}
	r3, _, _ := e.Reserve(ctx, "expirer", pid, "")
	time.Sleep(1200 * time.Millisecond)
	e.SweepOnce(ctx)
	if res, err := e.Checkout(ctx, "expirer", r3.OrderID, "expire-key-001"); err == nil || err.(*service.AppError).Code != "ORDER_NOT_PAYABLE" {
		t.Fatalf("expired order must not be payable: %+v %v", res, err)
	}
	if _, _, err := e.Reserve(ctx, "payer", pid, ""); err == nil || err.(*service.AppError).Code != "ALREADY_PURCHASED" {
		t.Fatalf("expected ALREADY_PURCHASED, got %v", err)
	}
	v := mustVerify(t, e, pid)
	if v.CompletedOrders != 1 || v.FailedOrders != 1 || v.ExpiredOrders != 1 || v.RedisAvailable != 3 || v.PGStockCount != 3 {
		t.Fatalf("unexpected state: %+v", v)
	}
}

func TestRedisRebuildFromPostgres(t *testing.T) {
	e := setup(t, nil)
	pid := newSale(t, e, 10)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, _, err := e.Reserve(ctx, fmt.Sprintf("rb-%d", i), pid, ""); err != nil {
			t.Fatal(err)
		}
	}
	k := redisstore.KeysFor(pid)
	shared.rdb.Del(ctx, k.Stock, k.Holds, k.Paying)
	e.ReconcileOnce(ctx)
	v := mustVerify(t, e, pid)
	if v.RedisAvailable != 7 || v.ActiveHolds != 3 {
		t.Fatalf("rebuild mismatch: %+v", v)
	}
}

func TestSoldOutFastPathPreservesHolderReplay(t *testing.T) {
	e := setup(t, nil)
	pid := newSale(t, e, 1)
	ctx := context.Background()
	held, code, err := e.Reserve(ctx, "holder", pid, "")
	if err != nil || code != 201 {
		t.Fatalf("reserve: %d %v", code, err)
	}
	if _, _, err := e.Reserve(ctx, "late", pid, ""); err == nil || err.(*service.AppError).Code != "SOLD_OUT" {
		t.Fatalf("expected SOLD_OUT, got %v", err)
	}
	again, code, err := e.Reserve(ctx, "holder", pid, "")
	if err != nil || code != 200 || again.OrderID != held.OrderID {
		t.Fatalf("holder must get replay during sold-out fast path: %d %v %+v", code, err, again)
	}
	if _, err := e.Redis.Release(ctx, pid, "holder", held.OrderID); err != nil {
		t.Fatal(err)
	}
	_, _ = e.PG.ExpireOrder(ctx, held.OrderID)
	time.Sleep(e.Cfg.SoldOutCache + 50*time.Millisecond)
	if _, code, err := e.Reserve(ctx, "late", pid, ""); err != nil || code != 201 {
		t.Fatalf("returned unit must be reservable once the cache lapses: %d %v", code, err)
	}
	mustVerify(t, e, pid)
}

func BenchmarkReserveScript(b *testing.B) {
	benchReserve(b, setup(b, nil).Redis)
}

func BenchmarkReserveScriptUnbatched(b *testing.B) {
	setup(b, nil)
	benchReserve(b, redisstore.NewWithOptions(shared.rdb, redisstore.Options{}))
}

func benchReserve(b *testing.B, rs *redisstore.Store) {
	ctx := context.Background()
	pid := "00000000-0000-7000-9000-" + fmt.Sprintf("%012d", time.Now().UnixNano()%1e12)
	k := redisstore.KeysFor(pid)
	defer shared.rdb.Del(ctx, k.Stock, k.Holds, k.Paying)
	_ = rs.ResetProduct(ctx, pid, int64(b.N)+1)
	var n atomic.Int64
	b.SetParallelism(16)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			i := n.Add(1)
			if _, err := rs.Reserve(ctx, pid, fmt.Sprintf("bu%d", i), fmt.Sprintf("bo%d", i), time.Minute); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.StopTimer()
	_ = rs.ResetProduct(ctx, pid, 0)
}
