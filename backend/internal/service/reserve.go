package service

import (
	"context"
	"errors"
	"time"

	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/pg"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/redisstore"
)

type Reservation struct {
	OrderID     string    `json:"order_id"`
	ProductID   string    `json:"product_id"`
	UserID      string    `json:"user_id"`
	Status      string    `json:"status"`
	AmountMinor int64     `json:"amount_minor"`
	Currency    string    `json:"currency"`
	ExpiresAt   time.Time `json:"expires_at"`
	Replayed    bool      `json:"replayed"`
}

func reservationFrom(o pg.Order, replayed bool) Reservation {
	return Reservation{OrderID: o.OrderID, ProductID: o.ProductID, UserID: o.UserID, Status: o.Status,
		AmountMinor: o.AmountMinor, Currency: o.Currency, ExpiresAt: o.ExpiresAt.UTC(), Replayed: replayed}
}

func (e *Engine) soldOutCached(productID string) bool {
	if e.Cfg.SoldOutCache <= 0 {
		return false
	}
	v, ok := e.soldOutUntil.Load(productID)
	return ok && time.Now().UnixNano() < v.(int64)
}

func (e *Engine) markSoldOut(productID string) {
	if e.Cfg.SoldOutCache > 0 {
		e.soldOutUntil.Store(productID, time.Now().Add(e.Cfg.SoldOutCache).UnixNano())
	}
}

// Reserve holds one unit for the user. Sold-out requests never touch Postgres.
// Returns HTTP 201 for a new hold and 200 for an idempotent replay.
func (e *Engine) Reserve(ctx context.Context, userID, productID, idemKey string) (Reservation, int, error) {
	p, ok := e.product(ctx, productID)
	if !ok {
		return Reservation{}, 0, appErr(404, "PRODUCT_NOT_FOUND", "product not found")
	}
	// Fast path: after a recent SOLD_OUT, skip the Lua script and only check for the caller's own hold
	// (so holders still get their idempotent replay). This path can only deny, never grant a unit.
	if e.soldOutCached(productID) {
		_, held, err := e.Redis.HoldOrder(ctx, productID, userID)
		if err != nil {
			return Reservation{}, 0, errUnavailable
		}
		if !held {
			return Reservation{}, 0, appErr(409, "SOLD_OUT", "sold out")
		}
	}
	orderID := pg.NewID()
	res, err := e.Redis.Reserve(ctx, productID, userID, orderID, e.Cfg.HoldTTL)
	if err != nil {
		e.Log.Error("reserve: redis", "err", err)
		return Reservation{}, 0, errUnavailable
	}
	switch res.Outcome {
	case redisstore.SaleNotActive:
		return Reservation{}, 0, appErr(503, "SALE_NOT_ACTIVE", "sale is not active for this product")
	case redisstore.SoldOut:
		e.markSoldOut(productID)
		return Reservation{}, 0, appErr(409, "SOLD_OUT", "sold out")
	case redisstore.Existing:
		o, err := e.PG.GetOrder(ctx, res.OrderID)
		if err == nil {
			return reservationFrom(o, true), 200, nil
		}
		// A concurrent request from the same user holds the unit and is still writing the order.
		return Reservation{OrderID: res.OrderID, ProductID: productID, UserID: userID, Status: pg.OrderPending,
			AmountMinor: p.PriceMinor, Currency: p.Currency, ExpiresAt: res.ExpiresAt.UTC(), Replayed: true}, 200, nil
	}

	key := idemKey
	if key == "" {
		key = orderID
	}
	if res.Remaining == 0 {
		e.markSoldOut(productID)
	}
	o := pg.Order{OrderID: orderID, ProductID: productID, UserID: userID, Status: pg.OrderPending,
		AmountMinor: p.PriceMinor, Currency: p.Currency, ExpiresAt: res.ExpiresAt, IdemKey: userID + ":" + key}
	err = e.PG.CreatePendingOrder(ctx, o)
	if err == nil {
		return reservationFrom(o, false), 201, nil
	}

	// Compensate: give the unit back before reporting the failure.
	cctx, cancel := detached(ctx, 3*time.Second)
	defer cancel()
	if _, rerr := e.Redis.Release(cctx, productID, userID, orderID); rerr != nil {
		e.Log.Error("reserve: compensation release failed", "order_id", orderID, "err", rerr)
	}
	switch {
	case errors.Is(err, pg.ErrAlreadyPurchased):
		return Reservation{}, 0, appErr(409, "ALREADY_PURCHASED", "you already have an active or completed order for this product")
	case errors.Is(err, pg.ErrDuplicateOrderKey):
		if prev, gerr := e.PG.GetOrderByKey(ctx, o.IdemKey); gerr == nil {
			return reservationFrom(prev, true), 200, nil
		}
	}
	e.Log.Error("reserve: postgres", "err", err)
	return Reservation{}, 0, errUnavailable
}
