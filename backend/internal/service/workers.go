package service

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/raghavdoda/flash-sale-engine/backend/internal/psp"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/pg"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/redisstore"
)

const (
	sweepBatch       = 500
	recoveryInterval = 5 * time.Second
	unknownGrace     = 5 * time.Second
	catalogRefresh   = 2 * time.Second
)

// RunWorkers starts background loops and blocks until ctx is cancelled.
func (e *Engine) RunWorkers(ctx context.Context) {
	var wg sync.WaitGroup
	loop := func(name string, every time.Duration, fn func(context.Context)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					func() {
						defer func() {
							if r := recover(); r != nil {
								e.Log.Error("worker panic", "worker", name, "panic", r)
							}
						}()
						fn(ctx)
					}()
				}
			}
		}()
	}
	loop("catalog", catalogRefresh, func(ctx context.Context) { _ = e.RefreshProducts(ctx) })
	loop("sweeper", e.Cfg.SweepInterval, e.SweepOnce)
	loop("reconciler", e.Cfg.ReconcileInterval, e.leader("reconciler", e.Cfg.ReconcileInterval*2, e.ReconcileOnce))
	loop("recovery", recoveryInterval, e.leader("recovery", recoveryInterval*3, e.RecoverOnce))
	wg.Wait()
}

func (e *Engine) leader(name string, ttl time.Duration, fn func(context.Context)) func(context.Context) {
	return func(ctx context.Context) {
		ok, err := e.Redis.TryLock(ctx, name, e.Cfg.InstanceID, ttl)
		if err != nil || !ok {
			return
		}
		fn(ctx)
	}
}

// SweepOnce reclaims expired holds. Safe on every replica: the ZREM inside the script picks one winner.
func (e *Engine) SweepOnce(ctx context.Context) {
	for _, pid := range e.ProductIDs() {
		for {
			members, err := e.Redis.ExpireDue(ctx, pid, sweepBatch)
			if err != nil {
				e.Log.Warn("sweeper: redis", "err", err)
				return
			}
			for _, m := range members {
				_, oid, ok := redisstore.SplitMember(m)
				if !ok {
					continue
				}
				if _, err := e.PG.ExpireOrder(ctx, oid); err != nil {
					e.Log.Warn("sweeper: expire order (reconciler will retry)", "order_id", oid, "err", err)
				}
			}
			if len(members) > 0 {
				e.Metrics.SweptHolds.Add(float64(len(members)))
			}
			if len(members) < sweepBatch {
				break
			}
		}
	}
}

// ReconcileOnce checks the inventory invariant, rebuilds lost Redis state and expires orphaned orders.
func (e *Engine) ReconcileOnce(ctx context.Context) {
	for _, pid := range e.ProductIDs() {
		if err := e.rebuildIfMissing(ctx, pid); err != nil {
			e.Log.Warn("reconciler: rebuild", "product_id", pid, "err", err)
			continue
		}
		e.expireOrphans(ctx, pid)
		v, err := e.Verify(ctx, pid)
		if err != nil {
			continue
		}
		sku := v.SKU
		e.Metrics.Available.WithLabelValues(sku).Set(float64(v.RedisAvailable))
		e.Metrics.Holds.WithLabelValues(sku).Set(float64(v.ActiveHolds))
		e.Metrics.Paying.WithLabelValues(sku).Set(float64(v.Paying))
		e.Metrics.Drift.WithLabelValues(sku).Set(float64(v.Drift))
		streak := 0
		if v.Drift != 0 || v.Oversold {
			if s, ok := e.driftStreak.Load(pid); ok {
				streak = s.(int)
			}
			streak++
		}
		e.driftStreak.Store(pid, streak)
		// Single observations can catch an in-flight commit between its PG and Redis steps.
		if streak >= 2 {
			e.Log.Error("reconciler: persistent inventory drift", "product_id", pid, "sku", sku, "drift", v.Drift, "oversold", v.Oversold)
		}
	}
}

// expireOrphans expires PENDING orders whose Redis hold no longer exists (e.g. sweeper PG write failed).
func (e *Engine) expireOrphans(ctx context.Context, pid string) {
	pending, err := e.PG.PendingOrders(ctx, pid)
	if err != nil {
		return
	}
	k := redisstore.KeysFor(pid)
	cutoff := time.Now().Add(-30 * time.Second)
	rdb := e.Redis.Client()
	for _, o := range pending {
		if o.ExpiresAt.After(cutoff) {
			continue
		}
		m := redisstore.Member(o.UserID, o.OrderID)
		inHolds := rdb.ZScore(ctx, k.Holds, m).Err() == nil
		inPaying := rdb.ZScore(ctx, k.Paying, m).Err() == nil
		if inHolds || inPaying {
			continue
		}
		if live, err := e.PG.HasLivePayment(ctx, o.OrderID); err != nil || live {
			continue
		}
		if ok, _ := e.PG.ExpireOrder(ctx, o.OrderID); ok {
			e.Log.Info("reconciler: expired orphaned order", "order_id", o.OrderID)
		}
	}
}

// RecoverOnce settles payments left PROCESSING/UNKNOWN by timeouts or crashes, asking the PSP for the truth.
func (e *Engine) RecoverOnce(ctx context.Context) {
	now := time.Now()
	list, err := e.PG.UnsettledPayments(ctx, now.Add(-unknownGrace), now.Add(-e.Cfg.PaymentLease), 200)
	if err != nil {
		e.Log.Warn("recovery: list", "err", err)
		return
	}
	e.Log.Debug("recovery: scan", "unsettled", len(list), "unknown_before", now.Add(-unknownGrace))
	for _, u := range list {
		e.recoverOne(ctx, u)
	}
}

func (e *Engine) recoverOne(ctx context.Context, u pg.UnsettledPayment) {
	// Fence: if the PSP never recorded the charge, record a decline so a late in-flight charge cannot succeed.
	ch, err := e.PSP.Fence(ctx, u.IdemKey)
	if err != nil {
		e.Log.Warn("recovery: psp lookup", "payment_id", u.PaymentID, "err", err)
		return
	}
	pay := u.Payment
	ref := ch.Reference
	pay.PSPReference = &ref
	if ch.Status == psp.StatusSucceeded {
		order := pg.Order{OrderID: u.OrderID, ProductID: u.ProductID, UserID: u.UserID}
		res := e.finalizeSuccess(ctx, pay, order, u.UserID)
		if res.Status == 200 {
			e.Metrics.Recovered.WithLabelValues("succeeded").Inc()
			e.Log.Info("recovery: payment settled as succeeded", "payment_id", u.PaymentID)
			return
		}
		// Charged but the order can no longer be fulfilled: refund and release.
		o, oerr := e.PG.GetOrder(ctx, u.OrderID)
		if oerr != nil || o.Status == pg.OrderPending {
			return
		}
		if err := e.PSP.Refund(ctx, u.IdemKey); err != nil {
			return
		}
		pay.Status = pg.PaymentFailed
		body := errJSON("ORDER_NOT_PAYABLE", "order could not be fulfilled; payment refunded", &pay)
		if err := e.PG.FailPayment(ctx, u.PaymentID, u.OrderID, &ref, 409, body, false); err != nil && !errors.Is(err, pg.ErrStateConflict) {
			return
		}
		_, _ = e.Redis.Release(ctx, u.ProductID, u.UserID, u.OrderID)
		e.Metrics.Recovered.WithLabelValues("refunded").Inc()
		return
	}
	pay.Status = pg.PaymentFailed
	body := errJSON("PAYMENT_DECLINED", "the payment was declined", &pay)
	if err := e.PG.FailPayment(ctx, u.PaymentID, u.OrderID, &ref, 402, body, true); err != nil {
		if !errors.Is(err, pg.ErrStateConflict) {
			e.Log.Warn("recovery: fail payment", "err", err)
		}
		return
	}
	if _, err := e.Redis.Release(ctx, u.ProductID, u.UserID, u.OrderID); err != nil {
		e.Log.Warn("recovery: release", "err", err)
	}
	e.Metrics.Recovered.WithLabelValues("failed").Inc()
	e.Log.Info("recovery: payment settled as failed", "payment_id", u.PaymentID)
}
