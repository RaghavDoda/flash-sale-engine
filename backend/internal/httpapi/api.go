// Package httpapi wires the Gin router, ingress middleware and handlers.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/raghavdoda/flash-sale-engine/backend/internal/auth"
	mw "github.com/raghavdoda/flash-sale-engine/backend/internal/middleware"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/ratelimit"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/service"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/sse"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/pg"
)

type API struct {
	eng    *service.Engine
	issuer *auth.Issuer
	hub    *sse.Hub
	global *ratelimit.Global
	users  *ratelimit.Keyed
	log    *slog.Logger
}

func New(eng *service.Engine, hub *sse.Hub, log *slog.Logger) *API {
	cfg := eng.Cfg
	return &API{
		eng:    eng,
		issuer: auth.NewIssuer(cfg.JWTSecret, 24*time.Hour),
		hub:    hub,
		global: ratelimit.NewGlobal(cfg.GlobalRPS, cfg.GlobalBurst),
		users:  ratelimit.NewKeyed(cfg.UserRPS, cfg.UserBurst, 5*time.Minute),
		log:    log,
	}
}

// SweepLimiters evicts idle per-user buckets; run periodically.
func (a *API) SweepLimiters(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			a.users.Sweep(now)
		}
	}
}

func (a *API) Router() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.HandleMethodNotAllowed = false
	r.Use(mw.RequestID(), mw.Recovery(a.log), mw.ServerTiming(), a.observe(), mw.NewCORS(a.eng.Cfg.CORSOrigins).Handler())

	r.GET("/healthz", func(c *gin.Context) { c.JSON(200, gin.H{"status": "ok"}) })
	r.GET("/readyz", a.ready)
	r.GET("/metrics", gin.WrapH(promhttp.HandlerFor(a.eng.Metrics.Registry, promhttp.HandlerOpts{})))

	v1 := r.Group("/api/v1")
	v1.POST("/auth/guest", a.globalLimit(), a.guest)
	v1.GET("/products", a.globalLimit(), a.listProducts)
	v1.GET("/products/:id", a.globalLimit(), a.getProduct)
	v1.GET("/stream/stock", a.streamStock)
	v1.GET("/ops/stats", func(c *gin.Context) { c.JSON(200, a.eng.OpsStats(c.Request.Context())) })

	user := v1.Group("", a.globalLimit(), a.authenticate())
	user.POST("/reservations", a.userLimit("reserve"), a.reserve)
	user.POST("/checkout", a.userLimit("checkout"), a.checkout)
	user.GET("/orders", a.listOrders)
	user.GET("/orders/:id", a.getOrder)

	admin := v1.Group("/admin", a.adminOnly())
	admin.POST("/sale/reset", a.resetSale)
	admin.GET("/sale/verify", a.verify)
	admin.GET("/psp", func(c *gin.Context) { c.JSON(200, a.eng.PSP.Config()) })
	admin.PUT("/psp", a.setPSP)

	r.NoRoute(func(c *gin.Context) { mw.AbortError(c, 404, "NOT_FOUND", "route not found", 0) })
	return r
}

// observe records Prometheus latency and the instance request-rate counter.
func (a *API) observe() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		if route == "/api/v1/stream/stock" {
			return
		}
		now := time.Now()
		if strings.HasPrefix(route, "/api/v1/") {
			a.eng.Stats.Requests.Inc(now)
		}
		a.eng.Metrics.HTTPDuration.WithLabelValues(route, c.Request.Method, strconv.Itoa(c.Writer.Status())).
			Observe(now.Sub(start).Seconds())
	}
}

func retrySeconds(d time.Duration) int {
	s := int((d + time.Second - 1) / time.Second)
	return max(s, 1)
}

func (a *API) globalLimit() gin.HandlerFunc {
	return func(c *gin.Context) {
		if ok, d := a.global.Allow(time.Now()); !ok {
			a.eng.Metrics.RateLimited.WithLabelValues("global").Inc()
			a.eng.Stats.Outcomes.RateLimited.Add(1)
			mw.AbortError(c, http.StatusTooManyRequests, "RATE_LIMITED", "server is shedding load; retry later", retrySeconds(d))
			return
		}
		c.Next()
	}
}

func (a *API) userLimit(scope string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if ok, d := a.users.Allow(c.GetString(mw.UserIDKey)+"|"+scope, time.Now()); !ok {
			a.eng.Metrics.RateLimited.WithLabelValues("user").Inc()
			a.eng.Stats.Outcomes.RateLimited.Add(1)
			mw.AbortError(c, http.StatusTooManyRequests, "RATE_LIMITED", "too many requests for this user", retrySeconds(d))
			return
		}
		c.Next()
	}
}

func bearer(c *gin.Context) string {
	h := c.GetHeader("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func (a *API) authenticate() gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, err := a.issuer.Verify(bearer(c))
		if err != nil {
			mw.AbortError(c, http.StatusUnauthorized, "UNAUTHORIZED", "missing or invalid bearer token", 0)
			return
		}
		c.Set(mw.UserIDKey, uid)
		c.Next()
	}
}

func (a *API) adminOnly() gin.HandlerFunc {
	return func(c *gin.Context) {
		if tok := bearer(c); tok == "" || tok != a.eng.Cfg.AdminToken {
			mw.AbortError(c, http.StatusUnauthorized, "UNAUTHORIZED", "admin token required", 0)
			return
		}
		c.Next()
	}
}

func writeErr(c *gin.Context, err error) {
	var ae *service.AppError
	if errors.As(err, &ae) {
		mw.AbortError(c, ae.Status, ae.Code, ae.Message, ae.RetryAfter)
		return
	}
	mw.AbortError(c, http.StatusInternalServerError, "INTERNAL", "internal error", 0)
}

func bindJSON(c *gin.Context, v any) bool {
	dec := json.NewDecoder(io.LimitReader(c.Request.Body, 1<<16))
	if err := dec.Decode(v); err != nil {
		mw.AbortError(c, http.StatusBadRequest, "INVALID_REQUEST", "invalid JSON body", 0)
		return false
	}
	return true
}

func (a *API) ready(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	status := gin.H{"postgres": "ok", "redis": "ok"}
	code := 200
	if err := a.eng.PG.Pool.Ping(ctx); err != nil {
		status["postgres"], code = err.Error(), 503
	}
	if err := a.eng.Redis.Client().Ping(ctx).Err(); err != nil {
		status["redis"], code = err.Error(), 503
	}
	c.JSON(code, status)
}

func (a *API) guest(c *gin.Context) {
	tok, err := a.issuer.IssueGuest()
	if err != nil {
		writeErr(c, err)
		return
	}
	c.JSON(200, tok)
}

func (a *API) listProducts(c *gin.Context) {
	list, err := a.eng.Products(c.Request.Context())
	if err != nil {
		writeErr(c, err)
		return
	}
	c.JSON(200, gin.H{"products": list})
}

func (a *API) getProduct(c *gin.Context) {
	p, err := a.eng.Product(c.Request.Context(), c.Param("id"))
	if err != nil {
		writeErr(c, err)
		return
	}
	c.JSON(200, p)
}

func (a *API) reserve(c *gin.Context) {
	start := time.Now()
	var body struct {
		ProductID string `json:"product_id"`
	}
	if !bindJSON(c, &body) {
		return
	}
	if body.ProductID == "" {
		mw.AbortError(c, 400, "INVALID_REQUEST", "product_id is required", 0)
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if len(key) > 128 {
		mw.AbortError(c, 400, "INVALID_REQUEST", "Idempotency-Key too long", 0)
		return
	}
	res, status, err := a.eng.Reserve(c.Request.Context(), c.GetString(mw.UserIDKey), body.ProductID, key)
	outcome := "reserved"
	stats := &a.eng.Stats.Outcomes
	if err != nil {
		var ae *service.AppError
		switch {
		case errors.As(err, &ae) && ae.Code == "SOLD_OUT":
			outcome = "sold_out"
			stats.SoldOut.Add(1)
		case errors.As(err, &ae) && ae.Status < 500:
			outcome = strings.ToLower(ae.Code)
		default:
			outcome = "error"
			stats.Errors.Add(1)
		}
		writeErr(c, err)
	} else {
		if status == 200 {
			outcome = "replayed"
			stats.Replayed.Add(1)
		} else {
			stats.Reserved.Add(1)
		}
		c.JSON(status, res)
	}
	a.eng.Metrics.Reservations.WithLabelValues(outcome).Inc()
	a.eng.Stats.Reservation.Observe(time.Now(), time.Since(start))
}

func (a *API) checkout(c *gin.Context) {
	start := time.Now()
	var body struct {
		OrderID string `json:"order_id"`
	}
	if !bindJSON(c, &body) {
		return
	}
	if body.OrderID == "" {
		mw.AbortError(c, 400, "INVALID_REQUEST", "order_id is required", 0)
		return
	}
	res, err := a.eng.Checkout(c.Request.Context(), c.GetString(mw.UserIDKey), body.OrderID, c.GetHeader("Idempotency-Key"))
	stats := &a.eng.Stats.Outcomes
	outcome := res.Outcome
	if err != nil {
		var ae *service.AppError
		if errors.As(err, &ae) && ae.Status == 409 {
			outcome = "conflict"
			stats.CheckoutConflict.Add(1)
		} else if errors.As(err, &ae) {
			outcome = strings.ToLower(ae.Code)
			stats.CheckoutFailed.Add(1)
		} else {
			outcome = "error"
			stats.Errors.Add(1)
		}
		writeErr(c, err)
	} else {
		switch {
		case res.Replayed:
			stats.CheckoutReplayed.Add(1)
			c.Header("Idempotent-Replayed", "true")
		case res.Status == 200:
			stats.CheckoutSucceeded.Add(1)
		default:
			stats.CheckoutFailed.Add(1)
		}
		c.Data(res.Status, "application/json; charset=utf-8", res.Body)
	}
	a.eng.Metrics.Checkouts.WithLabelValues(outcome).Inc()
	a.eng.Stats.Checkout.Observe(time.Now(), time.Since(start))
}

func (a *API) listOrders(c *gin.Context) {
	list, err := a.eng.PG.ListOrders(c.Request.Context(), c.GetString(mw.UserIDKey), 20)
	if err != nil {
		mw.AbortError(c, 503, "UNAVAILABLE", "database unavailable", 0)
		return
	}
	c.JSON(200, gin.H{"orders": list})
}

func (a *API) getOrder(c *gin.Context) {
	o, err := a.eng.PG.GetOrder(c.Request.Context(), c.Param("id"))
	if errors.Is(err, pg.ErrNotFound) || (err == nil && o.UserID != c.GetString(mw.UserIDKey)) {
		mw.AbortError(c, 404, "ORDER_NOT_FOUND", "order not found", 0)
		return
	}
	if err != nil {
		mw.AbortError(c, 503, "UNAVAILABLE", "database unavailable", 0)
		return
	}
	c.JSON(200, o)
}

func (a *API) resetSale(c *gin.Context) {
	var req service.ResetRequest
	if !bindJSON(c, &req) {
		return
	}
	res, err := a.eng.ResetSale(c.Request.Context(), req)
	if err != nil {
		writeErr(c, err)
		return
	}
	c.JSON(200, res)
}

func (a *API) verify(c *gin.Context) {
	pid := c.Query("product_id")
	if pid == "" {
		if sku := c.Query("sku"); sku != "" {
			id, err := a.eng.PG.ProductIDBySKU(c.Request.Context(), sku)
			if err != nil {
				mw.AbortError(c, 404, "PRODUCT_NOT_FOUND", "product not found", 0)
				return
			}
			pid = id
		}
	}
	if pid == "" {
		mw.AbortError(c, 400, "INVALID_REQUEST", "product_id or sku query parameter is required", 0)
		return
	}
	v, err := a.eng.Verify(c.Request.Context(), pid)
	if err != nil {
		writeErr(c, err)
		return
	}
	c.JSON(200, v)
}

func (a *API) setPSP(c *gin.Context) {
	cfg := a.eng.PSP.Config()
	if !bindJSON(c, &cfg) {
		return
	}
	if err := a.eng.PSP.SetConfig(cfg); err != nil {
		mw.AbortError(c, 400, "INVALID_REQUEST", err.Error(), 0)
		return
	}
	c.JSON(200, a.eng.PSP.Config())
}

func (a *API) streamStock(c *gin.Context) {
	h := c.Writer.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	c.Status(200)
	ch := a.hub.Subscribe()
	defer a.hub.Unsubscribe(ch)
	_, _ = io.WriteString(c.Writer, "retry: 2000\n\n")
	c.Writer.Flush()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	ctx := c.Request.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			if _, err := io.WriteString(c.Writer, "event: stock\ndata: "+string(msg)+"\n\n"); err != nil {
				return
			}
			c.Writer.Flush()
		case <-heartbeat.C:
			if _, err := io.WriteString(c.Writer, ": ping\n\n"); err != nil {
				return
			}
			c.Writer.Flush()
		}
	}
}
