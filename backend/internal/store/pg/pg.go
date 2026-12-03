// Package pg is the Postgres source of truth: products, inventory, orders and payments.
package pg

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/raghavdoda/flash-sale-engine/backend/migrations"
)

var (
	ErrNotFound          = errors.New("not found")
	ErrAlreadyPurchased  = errors.New("user already has an active or completed order for this product")
	ErrDuplicateOrderKey = errors.New("order idempotency key already used")
	ErrPaymentExists     = errors.New("a live payment already exists for this order")
	ErrStateConflict     = errors.New("state transition not allowed")
)

const (
	OrderPending   = "PENDING"
	OrderCompleted = "COMPLETED"
	OrderExpired   = "EXPIRED"
	OrderFailed    = "FAILED"

	PaymentProcessing = "PROCESSING"
	PaymentSucceeded  = "SUCCEEDED"
	PaymentFailed     = "FAILED"
	PaymentUnknown    = "UNKNOWN"
)

type Product struct {
	ProductID    string `json:"product_id"`
	SKU          string `json:"sku"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	PriceMinor   int64  `json:"price_minor"`
	Currency     string `json:"currency"`
	InitialStock int64  `json:"initial_stock"`
	StockCount   int64  `json:"-"`
}

type Payment struct {
	PaymentID    string          `json:"payment_id"`
	OrderID      string          `json:"order_id"`
	Status       string          `json:"status"`
	AmountMinor  int64           `json:"amount_minor"`
	Currency     string          `json:"currency"`
	PSPReference *string         `json:"psp_reference"`
	CreatedAt    time.Time       `json:"created_at"`
	IdemKey      string          `json:"-"`
	RequestHash  []byte          `json:"-"`
	ResponseCode *int            `json:"-"`
	ResponseBody json.RawMessage `json:"-"`
	UpdatedAt    time.Time       `json:"-"`
}

type Order struct {
	OrderID     string    `json:"order_id"`
	ProductID   string    `json:"product_id"`
	UserID      string    `json:"user_id"`
	Status      string    `json:"status"`
	AmountMinor int64     `json:"amount_minor"`
	Currency    string    `json:"currency"`
	ExpiresAt   time.Time `json:"expires_at"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	Payment     *Payment  `json:"payment"`
	IdemKey     string    `json:"-"`
}

type Store struct {
	Pool *pgxpool.Pool
}

func Connect(ctx context.Context, dsn string, maxConns int32) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	cfg.MaxConns = maxConns
	cfg.MinConns = min(4, maxConns)
	cfg.MaxConnIdleTime = 5 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &Store{Pool: pool}, nil
}

func (s *Store) Close() { s.Pool.Close() }

func (s *Store) Migrate(ctx context.Context) error {
	db := stdlib.OpenDBFromPool(s.Pool)
	defer func(db *sql.DB) { _ = db.Close() }(db)
	goose.SetBaseFS(migrations.FS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("postgres"); err != nil {
		return err
	}
	// Serialize concurrent migrators (multiple replicas starting at once).
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(727274)"); err != nil {
		return err
	}
	defer func() { _, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock(727274)") }()
	return goose.UpContext(ctx, db, ".")
}

func NewID() string { return uuid.Must(uuid.NewV7()).String() }

func isUnique(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && (constraint == "" || pgErr.ConstraintName == constraint)
}

func isCheck(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514"
}

// ---------- products ----------

const productCols = `p.product_id::text, p.sku, p.name, p.description, p.price_minor, p.currency, i.initial_stock, i.stock_count`

func scanProduct(row pgx.Row) (Product, error) {
	var p Product
	err := row.Scan(&p.ProductID, &p.SKU, &p.Name, &p.Description, &p.PriceMinor, &p.Currency, &p.InitialStock, &p.StockCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

func (s *Store) ListProducts(ctx context.Context) ([]Product, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+productCols+` FROM products p JOIN inventory i USING (product_id) ORDER BY p.sku`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Product
	for rows.Next() {
		p, err := scanProduct(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) GetProduct(ctx context.Context, id string) (Product, error) {
	if _, err := uuid.Parse(id); err != nil {
		return Product{}, ErrNotFound
	}
	return scanProduct(s.Pool.QueryRow(ctx, `SELECT `+productCols+` FROM products p JOIN inventory i USING (product_id) WHERE p.product_id = $1`, id))
}

type SeedProduct struct {
	SKU, Name, Description string
	PriceMinor             int64
	Stock                  int64
}

var DemoProducts = []SeedProduct{
	{"FLASH-001", "Limited Edition Sneakers", "Hand-numbered drop. One pair per customer.", 499900, 100},
	{"FLASH-002", "Wireless Earbuds Pro", "ANC earbuds with 36h battery, flash-sale price.", 249900, 50},
	{"FLASH-003", "Mechanical Keyboard", "Hot-swappable 75% board with gasket mount.", 699900, 25},
}

// SeedIfEmpty inserts demo products when the catalog is empty and reports whether it did.
func (s *Store) SeedIfEmpty(ctx context.Context) (bool, error) {
	var n int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM products`).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return false, nil
	}
	for _, p := range DemoProducts {
		if _, err := s.UpsertSale(ctx, p); err != nil {
			return false, err
		}
	}
	return true, nil
}

// UpsertSale creates or resets a product by SKU: deletes its orders/payments and restores inventory.
func (s *Store) UpsertSale(ctx context.Context, p SeedProduct) (string, error) {
	var id string
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO products (product_id, sku, name, description, price_minor, currency)
			VALUES ($1, $2, $3, $4, $5, 'INR')
			ON CONFLICT (sku) DO UPDATE SET
				name = COALESCE(NULLIF($3, ''), products.name),
				description = CASE WHEN $4 = '' THEN products.description ELSE $4 END,
				price_minor = CASE WHEN $5 > 0 THEN $5 ELSE products.price_minor END
			RETURNING product_id::text`,
			NewID(), p.SKU, p.Name, p.Description, p.PriceMinor).Scan(&id)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM orders WHERE product_id = $1`, id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO inventory (product_id, stock_count, initial_stock) VALUES ($1, $2, $2)
			ON CONFLICT (product_id) DO UPDATE SET stock_count = $2, initial_stock = $2, updated_at = now()`, id, p.Stock)
		return err
	})
	return id, err
}

func (s *Store) ProductIDBySKU(ctx context.Context, sku string) (string, error) {
	var id string
	err := s.Pool.QueryRow(ctx, `SELECT product_id::text FROM products WHERE sku = $1`, sku).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// ---------- orders ----------

const orderCols = `order_id::text, product_id::text, user_id, status, amount_minor, currency, expires_at, created_at, updated_at, idempotency_key`

func scanOrder(row pgx.Row) (Order, error) {
	var o Order
	err := row.Scan(&o.OrderID, &o.ProductID, &o.UserID, &o.Status, &o.AmountMinor, &o.Currency, &o.ExpiresAt, &o.CreatedAt, &o.UpdatedAt, &o.IdemKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, ErrNotFound
	}
	return o, err
}

// CreatePendingOrder expires the user's stale pending order for the product (if its hold already lapsed)
// and inserts the new PENDING order in one transaction.
func (s *Store) CreatePendingOrder(ctx context.Context, o Order) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE orders SET status = 'EXPIRED'
			WHERE user_id = $1 AND product_id = $2 AND status = 'PENDING' AND expires_at <= now()
			  AND NOT EXISTS (SELECT 1 FROM payments p WHERE p.order_id = orders.order_id AND p.status IN ('PROCESSING','UNKNOWN','SUCCEEDED'))`,
			o.UserID, o.ProductID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO orders (order_id, user_id, product_id, status, amount_minor, currency, idempotency_key, expires_at)
			VALUES ($1, $2, $3, 'PENDING', $4, $5, $6, $7)`,
			o.OrderID, o.UserID, o.ProductID, o.AmountMinor, o.Currency, o.IdemKey, o.ExpiresAt)
		switch {
		case isUnique(err, "orders_one_active_per_user_product"):
			return ErrAlreadyPurchased
		case isUnique(err, "orders_idempotency_key_key"):
			return ErrDuplicateOrderKey
		}
		return err
	})
}

func (s *Store) GetOrder(ctx context.Context, id string) (Order, error) {
	if _, err := uuid.Parse(id); err != nil {
		return Order{}, ErrNotFound
	}
	o, err := scanOrder(s.Pool.QueryRow(ctx, `SELECT `+orderCols+` FROM orders WHERE order_id = $1`, id))
	if err != nil {
		return o, err
	}
	if p, err := s.LatestPaymentForOrder(ctx, id); err == nil {
		o.Payment = &p
	} else if !errors.Is(err, ErrNotFound) {
		return o, err
	}
	return o, nil
}

func (s *Store) GetOrderByKey(ctx context.Context, key string) (Order, error) {
	return scanOrder(s.Pool.QueryRow(ctx, `SELECT `+orderCols+` FROM orders WHERE idempotency_key = $1`, key))
}

func (s *Store) ListOrders(ctx context.Context, userID string, limit int) ([]Order, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+orderCols+` FROM orders WHERE user_id = $1 ORDER BY created_at DESC LIMIT $2`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Order{}
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if p, err := s.LatestPaymentForOrder(ctx, out[i].OrderID); err == nil {
			out[i].Payment = &p
		}
	}
	return out, nil
}

// ExpireOrder marks a PENDING order EXPIRED; returns false if it was not pending.
func (s *Store) ExpireOrder(ctx context.Context, orderID string) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE orders SET status = 'EXPIRED' WHERE order_id = $1 AND status = 'PENDING'`, orderID)
	return tag.RowsAffected() == 1, err
}

func (s *Store) PendingOrders(ctx context.Context, productID string) ([]Order, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+orderCols+` FROM orders WHERE product_id = $1 AND status = 'PENDING'`, productID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ---------- payments ----------

const paymentCols = `payment_id::text, order_id::text, status, amount_minor, currency, psp_reference, created_at, updated_at, idempotency_key, request_hash, response_code, response_body`

func scanPayment(row pgx.Row) (Payment, error) {
	var p Payment
	var body []byte
	err := row.Scan(&p.PaymentID, &p.OrderID, &p.Status, &p.AmountMinor, &p.Currency, &p.PSPReference, &p.CreatedAt, &p.UpdatedAt, &p.IdemKey, &p.RequestHash, &p.ResponseCode, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	p.ResponseBody = body
	return p, err
}

func (s *Store) GetPaymentByKey(ctx context.Context, key string) (Payment, error) {
	return scanPayment(s.Pool.QueryRow(ctx, `SELECT `+paymentCols+` FROM payments WHERE idempotency_key = $1`, key))
}

func (s *Store) GetPayment(ctx context.Context, id string) (Payment, error) {
	return scanPayment(s.Pool.QueryRow(ctx, `SELECT `+paymentCols+` FROM payments WHERE payment_id = $1`, id))
}

func (s *Store) LatestPaymentForOrder(ctx context.Context, orderID string) (Payment, error) {
	return scanPayment(s.Pool.QueryRow(ctx, `SELECT `+paymentCols+` FROM payments WHERE order_id = $1
		ORDER BY (status = 'SUCCEEDED') DESC, created_at DESC LIMIT 1`, orderID))
}

// InsertPayment creates a PROCESSING payment. inserted=false means the idempotency key already exists.
func (s *Store) InsertPayment(ctx context.Context, p Payment) (inserted bool, err error) {
	tag, err := s.Pool.Exec(ctx, `INSERT INTO payments (payment_id, order_id, status, amount_minor, currency, idempotency_key, request_hash)
		VALUES ($1, $2, 'PROCESSING', $3, $4, $5, $6) ON CONFLICT (idempotency_key) DO NOTHING`,
		p.PaymentID, p.OrderID, p.AmountMinor, p.Currency, p.IdemKey, p.RequestHash)
	if isUnique(err, "payments_one_live_per_order") {
		return false, ErrPaymentExists
	}
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// CompletePurchase atomically sells the unit: order COMPLETED, inventory -1, payment SUCCEEDED with stored response.
func (s *Store) CompletePurchase(ctx context.Context, paymentID, orderID, pspRef string, respCode int, respBody []byte) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var productID string
		err := tx.QueryRow(ctx, `UPDATE orders SET status = 'COMPLETED' WHERE order_id = $1 AND status = 'PENDING' RETURNING product_id::text`, orderID).Scan(&productID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStateConflict
		}
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE inventory SET stock_count = stock_count - 1, updated_at = now() WHERE product_id = $1 AND stock_count >= 1`, productID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("inventory exhausted for %s: %w", productID, ErrStateConflict)
		}
		tag, err = tx.Exec(ctx, `UPDATE payments SET status = 'SUCCEEDED', psp_reference = $2, response_code = $3, response_body = $4
			WHERE payment_id = $1 AND status IN ('PROCESSING','UNKNOWN')`, paymentID, pspRef, respCode, string(respBody))
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrStateConflict
		}
		return nil
	})
}

// FailPayment marks payment FAILED with a stored response and optionally fails the PENDING order.
func (s *Store) FailPayment(ctx context.Context, paymentID, orderID string, pspRef *string, respCode int, respBody []byte, failOrder bool) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE payments SET status = 'FAILED', psp_reference = COALESCE($2, psp_reference), response_code = $3, response_body = $4
			WHERE payment_id = $1 AND status IN ('PROCESSING','UNKNOWN')`, paymentID, pspRef, respCode, string(respBody))
		if err != nil {
			if isCheck(err) {
				return ErrStateConflict
			}
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrStateConflict
		}
		if failOrder {
			if _, err := tx.Exec(ctx, `UPDATE orders SET status = 'FAILED' WHERE order_id = $1 AND status = 'PENDING'`, orderID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) MarkPaymentUnknown(ctx context.Context, paymentID string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE payments SET status = 'UNKNOWN', attempts = attempts + 1 WHERE payment_id = $1 AND status IN ('PROCESSING','UNKNOWN')`, paymentID)
	return err
}

// DeleteProcessingPayment removes a payment that never reached the PSP so the key can be retried.
func (s *Store) DeleteProcessingPayment(ctx context.Context, paymentID string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM payments WHERE payment_id = $1 AND status = 'PROCESSING' AND psp_reference IS NULL`, paymentID)
	return err
}

func (s *Store) HasLivePayment(ctx context.Context, orderID string) (bool, error) {
	var ok bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payments WHERE order_id = $1 AND status IN ('PROCESSING','UNKNOWN','SUCCEEDED'))`, orderID).Scan(&ok)
	return ok, err
}

type UnsettledPayment struct {
	Payment
	UserID    string
	ProductID string
}

// UnsettledPayments returns UNKNOWN payments older than unknownBefore and PROCESSING ones older than processingBefore.
func (s *Store) UnsettledPayments(ctx context.Context, unknownBefore, processingBefore time.Time, limit int) ([]UnsettledPayment, error) {
	rows, err := s.Pool.Query(ctx, `SELECT p.payment_id::text, p.order_id::text, p.status, p.amount_minor, p.currency, p.psp_reference, p.created_at, p.updated_at,
			p.idempotency_key, p.request_hash, p.response_code, p.response_body, o.user_id, o.product_id::text
		FROM payments p JOIN orders o USING (order_id)
		WHERE (p.status = 'UNKNOWN' AND p.updated_at < $1) OR (p.status = 'PROCESSING' AND p.updated_at < $2)
		ORDER BY p.updated_at LIMIT $3`, unknownBefore, processingBefore, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnsettledPayment
	for rows.Next() {
		var u UnsettledPayment
		var body []byte
		if err := rows.Scan(&u.PaymentID, &u.OrderID, &u.Status, &u.AmountMinor, &u.Currency, &u.PSPReference, &u.CreatedAt, &u.UpdatedAt,
			&u.IdemKey, &u.RequestHash, &u.ResponseCode, &body, &u.UserID, &u.ProductID); err != nil {
			return nil, err
		}
		u.ResponseBody = body
		out = append(out, u)
	}
	return out, rows.Err()
}

// ---------- verification ----------

type Counts struct {
	InitialStock      int64
	StockCount        int64
	Completed         int64
	Pending           int64
	Expired           int64
	Failed            int64
	SucceededPayments int64
	DoubleCharged     int64
}

func (s *Store) Counts(ctx context.Context, productID string) (Counts, error) {
	var c Counts
	err := s.Pool.QueryRow(ctx, `
		SELECT i.initial_stock, i.stock_count,
			count(o.*) FILTER (WHERE o.status = 'COMPLETED'),
			count(o.*) FILTER (WHERE o.status = 'PENDING'),
			count(o.*) FILTER (WHERE o.status = 'EXPIRED'),
			count(o.*) FILTER (WHERE o.status = 'FAILED')
		FROM inventory i LEFT JOIN orders o ON o.product_id = i.product_id
		WHERE i.product_id = $1
		GROUP BY i.initial_stock, i.stock_count`, productID).
		Scan(&c.InitialStock, &c.StockCount, &c.Completed, &c.Pending, &c.Expired, &c.Failed)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, err
	}
	err = s.Pool.QueryRow(ctx, `
		SELECT coalesce(sum(n), 0), count(*) FILTER (WHERE n > 1)
		FROM (SELECT p.order_id, count(*) AS n FROM payments p JOIN orders o USING (order_id)
		      WHERE o.product_id = $1 AND p.status = 'SUCCEEDED' GROUP BY p.order_id) x`, productID).
		Scan(&c.SucceededPayments, &c.DoubleCharged)
	return c, err
}
