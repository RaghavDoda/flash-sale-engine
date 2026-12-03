package service

import (
	"context"
	"errors"
	"time"

	"github.com/raghavdoda/flash-sale-engine/backend/internal/opsstats"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/pg"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/redisstore"
)

type Verify struct {
	ProductID           string    `json:"product_id"`
	SKU                 string    `json:"sku"`
	InitialStock        int64     `json:"initial_stock"`
	PGStockCount        int64     `json:"pg_stock_count"`
	CompletedOrders     int64     `json:"completed_orders"`
	PendingOrders       int64     `json:"pending_orders"`
	ExpiredOrders       int64     `json:"expired_orders"`
	FailedOrders        int64     `json:"failed_orders"`
	SucceededPayments   int64     `json:"succeeded_payments"`
	DoubleChargedOrders int64     `json:"double_charged_orders"`
	RedisAvailable      int64     `json:"redis_available"`
	ActiveHolds         int64     `json:"active_holds"`
	Paying              int64     `json:"paying"`
	Drift               int64     `json:"drift"`
	Oversold            bool      `json:"oversold"`
	InvariantOK         bool      `json:"invariant_ok"`
	CheckedAt           time.Time `json:"checked_at"`
}

func (e *Engine) Verify(ctx context.Context, productID string) (Verify, error) {
	c, err := e.PG.Counts(ctx, productID)
	if errors.Is(err, pg.ErrNotFound) {
		return Verify{}, appErr(404, "PRODUCT_NOT_FOUND", "product not found")
	}
	if err != nil {
		return Verify{}, errUnavailable
	}
	snap, err := e.Redis.Snapshot(ctx, productID)
	if err != nil {
		return Verify{}, errUnavailable
	}
	v := Verify{
		ProductID: productID, InitialStock: c.InitialStock, PGStockCount: c.StockCount,
		CompletedOrders: c.Completed, PendingOrders: c.Pending, ExpiredOrders: c.Expired, FailedOrders: c.Failed,
		SucceededPayments: c.SucceededPayments, DoubleChargedOrders: c.DoubleCharged,
		RedisAvailable: snap.Available, ActiveHolds: snap.Holds, Paying: snap.Paying, CheckedAt: time.Now().UTC(),
	}
	if p, ok := e.products.Load().byID[productID]; ok {
		v.SKU = p.SKU
	}
	v.Drift = v.RedisAvailable + v.ActiveHolds + v.Paying - v.PGStockCount
	v.Oversold = v.CompletedOrders > v.InitialStock || v.PGStockCount < 0 || v.RedisAvailable < 0 ||
		v.InitialStock-v.PGStockCount != v.CompletedOrders
	v.InvariantOK = !v.Oversold && v.Drift == 0 && v.DoubleChargedOrders == 0 && snap.StockExists
	return v, nil
}

type ResetRequest struct {
	SKU        string `json:"sku"`
	Stock      int64  `json:"stock"`
	Name       string `json:"name"`
	PriceMinor int64  `json:"price_minor"`
}

type ResetResult struct {
	ProductID string `json:"product_id"`
	SKU       string `json:"sku"`
	Stock     int64  `json:"stock"`
}

func (e *Engine) ResetSale(ctx context.Context, r ResetRequest) (ResetResult, error) {
	if r.SKU == "" || len(r.SKU) > 64 || r.Stock < 0 || r.Stock > 10_000_000 {
		return ResetResult{}, appErr(400, "INVALID_REQUEST", "sku (1-64 chars) and stock (0..10,000,000) are required")
	}
	if r.Name == "" {
		r.Name = r.SKU
	}
	if r.PriceMinor <= 0 {
		r.PriceMinor = 99900
	}
	id, err := e.PG.UpsertSale(ctx, pg.SeedProduct{SKU: r.SKU, Name: r.Name, PriceMinor: r.PriceMinor, Stock: r.Stock})
	if err != nil {
		e.Log.Error("reset: postgres", "err", err)
		return ResetResult{}, errUnavailable
	}
	if err := e.Redis.ResetProduct(ctx, id, r.Stock); err != nil {
		e.Log.Error("reset: redis", "err", err)
		return ResetResult{}, errUnavailable
	}
	e.driftStreak.Delete(id)
	e.soldOutUntil.Delete(id)
	if err := e.RefreshProducts(ctx); err != nil {
		return ResetResult{}, errUnavailable
	}
	return ResetResult{ProductID: id, SKU: r.SKU, Stock: r.Stock}, nil
}

// rebuildIfMissing restores Redis from Postgres when the stock key is gone (e.g. Redis data loss).
func (e *Engine) rebuildIfMissing(ctx context.Context, productID string) error {
	ok, err := e.Redis.StockExists(ctx, productID)
	if err != nil || ok {
		return err
	}
	inv, err := e.PG.GetProduct(ctx, productID)
	if err != nil {
		return err
	}
	pending, err := e.PG.PendingOrders(ctx, productID)
	if err != nil {
		return err
	}
	now := time.Now()
	var holds []redisstore.RebuildHold
	reserved := int64(0)
	for _, o := range pending {
		live, err := e.PG.HasLivePayment(ctx, o.OrderID)
		if err != nil {
			return err
		}
		if !live && o.ExpiresAt.Before(now) {
			if _, err := e.PG.ExpireOrder(ctx, o.OrderID); err != nil {
				return err
			}
			continue
		}
		reserved++
		exp := o.ExpiresAt
		if live {
			exp = now.Add(e.Cfg.PaymentLease)
		}
		holds = append(holds, redisstore.RebuildHold{UserID: o.UserID, OrderID: o.OrderID, ExpiresAt: exp})
	}
	available := inv.StockCount - reserved
	if available < 0 {
		available = 0
	}
	e.Log.Warn("rebuilding redis state from postgres", "product_id", productID, "available", available, "holds", len(holds))
	return e.Redis.Rebuild(ctx, productID, available, holds)
}

// OpsStats is the live dashboard payload for this instance.
type OpsStats struct {
	InstanceID           string                `json:"instance_id"`
	UptimeS              int64                 `json:"uptime_s"`
	RPS1s                float64               `json:"rps_1s"`
	RPS10s               float64               `json:"rps_10s"`
	ReservationLatencyMS opsstats.Percentiles  `json:"reservation_latency_ms"`
	CheckoutLatencyMS    opsstats.Percentiles  `json:"checkout_latency_ms"`
	Outcomes             opsstats.OutcomesView `json:"outcomes"`
	PGPool               PGPoolStats           `json:"pg_pool"`
	RedisPool            RedisPoolStats        `json:"redis_pool"`
	Products             []ProductOps          `json:"products"`
}

type PGPoolStats struct {
	TotalConns        int32   `json:"total_conns"`
	AcquiredConns     int32   `json:"acquired_conns"`
	IdleConns         int32   `json:"idle_conns"`
	MaxConns          int32   `json:"max_conns"`
	AcquireCount      int64   `json:"acquire_count"`
	EmptyAcquireCount int64   `json:"empty_acquire_count"`
	AcquireDurationMS float64 `json:"acquire_duration_ms"`
}

type RedisPoolStats struct {
	Hits       uint32 `json:"hits"`
	Misses     uint32 `json:"misses"`
	Timeouts   uint32 `json:"timeouts"`
	TotalConns uint32 `json:"total_conns"`
	IdleConns  uint32 `json:"idle_conns"`
	StaleConns uint32 `json:"stale_conns"`
}

type ProductOps struct {
	ProductID    string `json:"product_id"`
	SKU          string `json:"sku"`
	Name         string `json:"name"`
	InitialStock int64  `json:"initial_stock"`
	Available    int64  `json:"available"`
	ActiveHolds  int64  `json:"active_holds"`
	Paying       int64  `json:"paying"`
	Sold         int64  `json:"sold"`
	Drift        int64  `json:"drift"`
}

func (e *Engine) OpsStats(ctx context.Context) OpsStats {
	now := time.Now()
	ps := e.PG.Pool.Stat()
	rs := e.Redis.Client().PoolStats()
	out := OpsStats{
		InstanceID: e.Cfg.InstanceID, UptimeS: int64(now.Sub(e.Stats.Started).Seconds()),
		RPS1s: e.Stats.Requests.Rate(now, 1), RPS10s: e.Stats.Requests.Rate(now, 10),
		ReservationLatencyMS: e.Stats.Reservation.Snapshot(now, 10),
		CheckoutLatencyMS:    e.Stats.Checkout.Snapshot(now, 10),
		Outcomes:             e.Stats.Outcomes.View(),
		PGPool: PGPoolStats{TotalConns: ps.TotalConns(), AcquiredConns: ps.AcquiredConns(), IdleConns: ps.IdleConns(),
			MaxConns: ps.MaxConns(), AcquireCount: ps.AcquireCount(), EmptyAcquireCount: ps.EmptyAcquireCount(),
			AcquireDurationMS: float64(ps.AcquireDuration().Microseconds()) / 1e3},
		RedisPool: RedisPoolStats{Hits: rs.Hits, Misses: rs.Misses, Timeouts: rs.Timeouts, TotalConns: rs.TotalConns,
			IdleConns: rs.IdleConns, StaleConns: rs.StaleConns},
		Products: []ProductOps{},
	}
	for _, p := range e.cachedProducts() {
		po := ProductOps{ProductID: p.ProductID, SKU: p.SKU, Name: p.Name, InitialStock: p.InitialStock, Sold: p.InitialStock - p.StockCount}
		if snap, err := e.Redis.Snapshot(ctx, p.ProductID); err == nil {
			po.Available, po.ActiveHolds, po.Paying = snap.Available, snap.Holds, snap.Paying
			po.Drift = snap.Available + snap.Holds + snap.Paying - p.StockCount
		}
		out.Products = append(out.Products, po)
	}
	return out
}
