package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/raghavdoda/flash-sale-engine/backend/internal/psp"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/pg"
)

// CheckoutResult is an HTTP-ready response: status + JSON body (+ replay flag).
type CheckoutResult struct {
	Status   int
	Body     json.RawMessage
	Replayed bool
	Outcome  string
}

const idemLockTTL = 30 * time.Second

type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Payment *pg.Payment `json:"payment,omitempty"`
}

func errJSON(code, msg string, p *pg.Payment) []byte {
	var b errorBody
	b.Error.Code, b.Error.Message, b.Payment = code, msg, p
	out, _ := json.Marshal(b)
	return out
}

func paymentJSON(p pg.Payment) []byte {
	out, _ := json.Marshal(p)
	return out
}

func RequestHash(userID, orderID string) []byte {
	h := sha256.Sum256([]byte(userID + "|" + orderID))
	return h[:]
}

// Checkout charges a reserved order exactly once per idempotency key (and at most once per order).
func (e *Engine) Checkout(ctx context.Context, userID, orderID, idemKey string) (CheckoutResult, error) {
	if l := len(idemKey); l < 8 || l > 128 {
		return CheckoutResult{}, appErr(400, "IDEMPOTENCY_KEY_REQUIRED", "Idempotency-Key header (8-128 chars) is required")
	}
	scoped := userID + ":" + idemKey
	hash := RequestHash(userID, orderID)
	hashHex := hex.EncodeToString(hash)
	lockKey := "idem:" + scoped
	rdb := e.Redis.Client()

	got, err := rdb.SetNX(ctx, lockKey, hashHex, idemLockTTL).Result()
	if err != nil {
		return CheckoutResult{}, errUnavailable
	}
	if !got {
		if cur, err := rdb.Get(ctx, lockKey).Result(); err == nil && cur != hashHex {
			return CheckoutResult{}, appErr(422, "IDEMPOTENCY_KEY_REUSED", "idempotency key was used with a different request")
		}
		if p, err := e.PG.GetPaymentByKey(ctx, scoped); err == nil {
			return e.replay(p, hash)
		}
		ae := appErr(409, "REQUEST_IN_PROGRESS", "an identical request is in progress")
		ae.RetryAfter = 1
		return CheckoutResult{}, ae
	}
	defer func() {
		cctx, cancel := detached(ctx, 2*time.Second)
		defer cancel()
		rdb.Del(cctx, lockKey)
	}()

	if p, err := e.PG.GetPaymentByKey(ctx, scoped); err == nil {
		return e.replay(p, hash)
	} else if !errors.Is(err, pg.ErrNotFound) {
		return CheckoutResult{}, errUnavailable
	}

	order, err := e.PG.GetOrder(ctx, orderID)
	if errors.Is(err, pg.ErrNotFound) || (err == nil && order.UserID != userID) {
		return CheckoutResult{}, appErr(404, "ORDER_NOT_FOUND", "order not found")
	}
	if err != nil {
		return CheckoutResult{}, errUnavailable
	}
	if order.Status != pg.OrderPending {
		return CheckoutResult{}, appErr(409, "ORDER_NOT_PAYABLE", "order is "+order.Status)
	}

	pay := pg.Payment{PaymentID: pg.NewID(), OrderID: orderID, Status: pg.PaymentProcessing, AmountMinor: order.AmountMinor,
		Currency: order.Currency, IdemKey: scoped, RequestHash: hash, CreatedAt: time.Now().UTC()}
	inserted, err := e.PG.InsertPayment(ctx, pay)
	if errors.Is(err, pg.ErrPaymentExists) {
		return CheckoutResult{}, appErr(409, "PAYMENT_ALREADY_EXISTS", "this order already has a payment in progress or completed")
	}
	if err != nil {
		return CheckoutResult{}, errUnavailable
	}
	if !inserted {
		p, err := e.PG.GetPaymentByKey(ctx, scoped)
		if err != nil {
			return CheckoutResult{}, errUnavailable
		}
		return e.replay(p, hash)
	}

	// From here on every exit must settle the payment row; use a context that survives client disconnects.
	wctx, cancel := detached(ctx, e.Cfg.PSPTimeout+10*time.Second)
	defer cancel()

	claimed, err := e.Redis.Claim(wctx, order.ProductID, userID, orderID, e.Cfg.PaymentLease)
	if err != nil {
		e.Log.Error("checkout: claim", "err", err)
		if derr := e.PG.DeleteProcessingPayment(wctx, pay.PaymentID); derr != nil {
			e.Log.Error("checkout: cleanup payment", "err", derr)
		}
		return CheckoutResult{}, errUnavailable
	}
	if !claimed {
		body := errJSON("HOLD_EXPIRED", "the reservation hold has expired", nil)
		if err := e.PG.FailPayment(wctx, pay.PaymentID, orderID, nil, 410, body, false); err != nil {
			e.Log.Error("checkout: fail payment", "err", err)
		}
		return CheckoutResult{Status: 410, Body: body, Outcome: "hold_expired"}, nil
	}

	pctx, pcancel := context.WithTimeout(wctx, e.Cfg.PSPTimeout)
	charge, err := e.PSP.Charge(pctx, scoped, order.AmountMinor)
	pcancel()
	if err != nil {
		return e.unknown(wctx, pay, err), nil
	}
	ref := charge.Reference
	pay.PSPReference = &ref

	if charge.Status != psp.StatusSucceeded {
		pay.Status = pg.PaymentFailed
		body := errJSON("PAYMENT_DECLINED", "the payment was declined", &pay)
		if err := e.PG.FailPayment(wctx, pay.PaymentID, orderID, &ref, 402, body, true); err != nil {
			e.Log.Error("checkout: record decline", "err", err)
			return e.unknown(wctx, pay, err), nil
		}
		if _, err := e.Redis.Release(wctx, order.ProductID, userID, orderID); err != nil {
			e.Log.Error("checkout: release after decline", "err", err)
		}
		return CheckoutResult{Status: 402, Body: body, Outcome: "declined"}, nil
	}

	return e.finalizeSuccess(wctx, pay, order, userID), nil
}

func (e *Engine) finalizeSuccess(ctx context.Context, pay pg.Payment, order pg.Order, userID string) CheckoutResult {
	pay.Status = pg.PaymentSucceeded
	body := paymentJSON(pay)
	err := e.PG.CompletePurchase(ctx, pay.PaymentID, order.OrderID, *pay.PSPReference, 200, body)
	if err != nil {
		e.Log.Error("checkout: complete purchase", "order_id", order.OrderID, "err", err)
		return e.unknown(ctx, pay, err)
	}
	if _, err := e.Redis.Commit(ctx, order.ProductID, userID, order.OrderID); err != nil {
		e.Log.Error("checkout: redis commit (reconciler will catch drift)", "err", err)
	}
	return CheckoutResult{Status: 200, Body: body, Outcome: "succeeded"}
}

// unknown parks the payment for the recovery worker and answers 202.
func (e *Engine) unknown(ctx context.Context, pay pg.Payment, cause error) CheckoutResult {
	if !errors.Is(cause, psp.ErrTimeout) {
		e.Log.Warn("checkout: payment outcome unknown", "payment_id", pay.PaymentID, "err", cause)
	}
	if err := e.PG.MarkPaymentUnknown(ctx, pay.PaymentID); err != nil {
		e.Log.Error("checkout: mark unknown", "err", err)
	}
	pay.Status = pg.PaymentUnknown
	return CheckoutResult{Status: 202, Body: paymentJSON(pay), Outcome: "unknown"}
}

func (e *Engine) replay(p pg.Payment, hash []byte) (CheckoutResult, error) {
	if !bytes.Equal(p.RequestHash, hash) {
		return CheckoutResult{}, appErr(422, "IDEMPOTENCY_KEY_REUSED", "idempotency key was used with a different request")
	}
	if p.ResponseCode != nil && len(p.ResponseBody) > 0 {
		return CheckoutResult{Status: *p.ResponseCode, Body: p.ResponseBody, Replayed: true, Outcome: "replayed"}, nil
	}
	switch p.Status {
	case pg.PaymentUnknown:
		return CheckoutResult{Status: 202, Body: paymentJSON(p), Replayed: true, Outcome: "replayed"}, nil
	default:
		ae := appErr(409, "REQUEST_IN_PROGRESS", "an identical request is in progress")
		ae.RetryAfter = 1
		return CheckoutResult{}, ae
	}
}
