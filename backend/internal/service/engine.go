// Package service holds the flash-sale business logic shared by HTTP handlers and background workers.
package service

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/raghavdoda/flash-sale-engine/backend/internal/config"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/metrics"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/opsstats"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/psp"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/pg"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/redisstore"
)

// AppError is a client-facing error with an HTTP status and stable code.
type AppError struct {
	Status     int
	Code       string
	Message    string
	RetryAfter int
}

func (e *AppError) Error() string { return e.Code + ": " + e.Message }

func appErr(status int, code, msg string) *AppError {
	return &AppError{Status: status, Code: code, Message: msg}
}

var errUnavailable = appErr(503, "UNAVAILABLE", "a backing store is unavailable; please retry")

type Engine struct {
	Cfg     config.Config
	PG      *pg.Store
	Redis   *redisstore.Store
	PSP     *psp.Mock
	Metrics *metrics.Metrics
	Stats   *opsstats.Stats
	Log     *slog.Logger

	products     atomic.Pointer[productCache]
	refreshMu    sync.Mutex
	driftStreak  sync.Map // product_id -> int
	soldOutUntil sync.Map // product_id -> unix nanos; local negative cache for the sold-out fast path
}

type productCache struct {
	byID  map[string]pg.Product
	order []string
}

func New(cfg config.Config, pgs *pg.Store, rs *redisstore.Store, m *metrics.Metrics, log *slog.Logger) *Engine {
	e := &Engine{
		Cfg: cfg, PG: pgs, Redis: rs, Metrics: m, Stats: opsstats.New(), Log: log,
		PSP: psp.NewMock(rs.Client(), psp.Config{
			LatencyMS: int(cfg.PSPLatency.Milliseconds()), JitterMS: int(cfg.PSPJitter.Milliseconds()),
			FailRate: cfg.PSPFailRate, TimeoutAfterSuccessRate: cfg.PSPTimeoutRate,
		}),
	}
	e.products.Store(&productCache{byID: map[string]pg.Product{}})
	return e
}

// RefreshProducts reloads the in-memory catalog (prices, initial stock, PG unsold count).
func (e *Engine) RefreshProducts(ctx context.Context) error {
	e.refreshMu.Lock()
	defer e.refreshMu.Unlock()
	list, err := e.PG.ListProducts(ctx)
	if err != nil {
		return err
	}
	c := &productCache{byID: make(map[string]pg.Product, len(list))}
	for _, p := range list {
		c.byID[p.ProductID] = p
		c.order = append(c.order, p.ProductID)
	}
	e.products.Store(c)
	return nil
}

func (e *Engine) product(ctx context.Context, id string) (pg.Product, bool) {
	if p, ok := e.products.Load().byID[id]; ok {
		return p, true
	}
	p, err := e.PG.GetProduct(ctx, id)
	if err != nil {
		return pg.Product{}, false
	}
	_ = e.RefreshProducts(ctx)
	return p, true
}

func (e *Engine) ProductIDs() []string {
	return append([]string(nil), e.products.Load().order...)
}

func (e *Engine) cachedProducts() []pg.Product {
	c := e.products.Load()
	out := make([]pg.Product, 0, len(c.order))
	for _, id := range c.order {
		out = append(out, c.byID[id])
	}
	return out
}

// ProductView is the API representation with live stock.
type ProductView struct {
	pg.Product
	Available int64 `json:"available"`
	Sold      int64 `json:"sold"`
}

func (e *Engine) Products(ctx context.Context) ([]ProductView, error) {
	list := e.cachedProducts()
	ids := make([]string, len(list))
	for i, p := range list {
		ids[i] = p.ProductID
	}
	stock, err := e.Redis.StockMany(ctx, ids)
	if err != nil {
		return nil, errUnavailable
	}
	out := make([]ProductView, 0, len(list))
	for _, p := range list {
		out = append(out, ProductView{Product: p, Available: stock[p.ProductID], Sold: p.InitialStock - p.StockCount})
	}
	return out, nil
}

func (e *Engine) Product(ctx context.Context, id string) (ProductView, error) {
	p, err := e.PG.GetProduct(ctx, id)
	if errors.Is(err, pg.ErrNotFound) {
		return ProductView{}, appErr(404, "PRODUCT_NOT_FOUND", "product not found")
	}
	if err != nil {
		return ProductView{}, errUnavailable
	}
	stock, err := e.Redis.StockMany(ctx, []string{id})
	if err != nil {
		return ProductView{}, errUnavailable
	}
	return ProductView{Product: p, Available: stock[id], Sold: p.InitialStock - p.StockCount}, nil
}

// Bootstrap seeds demo data and makes sure Redis has state for every product.
func (e *Engine) Bootstrap(ctx context.Context) error {
	if e.Cfg.SeedDemo {
		seeded, err := e.PG.SeedIfEmpty(ctx)
		if err != nil {
			return err
		}
		if seeded {
			e.Log.Info("seeded demo products")
			if err := e.RefreshProducts(ctx); err != nil {
				return err
			}
			for _, p := range e.cachedProducts() {
				if err := e.Redis.ResetProduct(ctx, p.ProductID, p.StockCount); err != nil {
					return err
				}
			}
		}
	}
	if err := e.RefreshProducts(ctx); err != nil {
		return err
	}
	for _, id := range e.ProductIDs() {
		if err := e.rebuildIfMissing(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func isRedisDown(err error) bool {
	return err != nil && !errors.Is(err, redis.Nil)
}

func detached(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}
