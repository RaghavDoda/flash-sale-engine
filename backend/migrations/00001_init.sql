-- +goose Up
CREATE TABLE products (
    product_id   UUID PRIMARY KEY,
    sku          TEXT NOT NULL UNIQUE,
    name         TEXT NOT NULL,
    description  TEXT NOT NULL DEFAULT '',
    price_minor  BIGINT NOT NULL CHECK (price_minor > 0),
    currency     CHAR(3) NOT NULL DEFAULT 'INR',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE inventory (
    product_id    UUID PRIMARY KEY REFERENCES products(product_id) ON DELETE CASCADE,
    stock_count   INT  NOT NULL CHECK (stock_count >= 0),
    initial_stock INT  NOT NULL CHECK (initial_stock >= 0),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT stock_le_initial CHECK (stock_count <= initial_stock)
);

CREATE TABLE orders (
    order_id        UUID PRIMARY KEY,
    user_id         TEXT NOT NULL,
    product_id      UUID NOT NULL REFERENCES products(product_id),
    quantity        INT  NOT NULL DEFAULT 1 CHECK (quantity = 1),
    status          TEXT NOT NULL DEFAULT 'PENDING'
                    CHECK (status IN ('PENDING','COMPLETED','EXPIRED','FAILED')),
    amount_minor    BIGINT NOT NULL CHECK (amount_minor > 0),
    currency        CHAR(3) NOT NULL,
    idempotency_key TEXT NOT NULL UNIQUE,
    expires_at      TIMESTAMPTZ NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- At most one live order per user per product (DB-level backstop to the Redis hold key)
CREATE UNIQUE INDEX orders_one_active_per_user_product
    ON orders (user_id, product_id) WHERE status IN ('PENDING','COMPLETED');
CREATE INDEX orders_pending_expiry ON orders (expires_at) WHERE status = 'PENDING';
CREATE INDEX orders_product_status ON orders (product_id, status);
CREATE INDEX orders_user_created ON orders (user_id, created_at DESC);

CREATE TABLE payments (
    payment_id      UUID PRIMARY KEY,
    order_id        UUID NOT NULL REFERENCES orders(order_id) ON DELETE CASCADE,
    status          TEXT NOT NULL DEFAULT 'PROCESSING'
                    CHECK (status IN ('PROCESSING','SUCCEEDED','FAILED','UNKNOWN')),
    amount_minor    BIGINT NOT NULL CHECK (amount_minor > 0),
    currency        CHAR(3) NOT NULL,
    idempotency_key TEXT  NOT NULL UNIQUE,
    request_hash    BYTEA NOT NULL,
    psp_reference   TEXT,
    response_code   INT,
    response_body   JSONB,
    attempts        INT NOT NULL DEFAULT 1,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- Exactly-once even if a client sends a different idempotency key for the same order
CREATE UNIQUE INDEX payments_one_live_per_order
    ON payments (order_id) WHERE status IN ('PROCESSING','SUCCEEDED','UNKNOWN');
CREATE INDEX payments_unsettled ON payments (updated_at) WHERE status IN ('PROCESSING','UNKNOWN');

-- +goose StatementBegin
CREATE FUNCTION enforce_order_transition() RETURNS trigger AS $$
BEGIN
    IF NEW.status = OLD.status THEN RETURN NEW; END IF;
    IF OLD.status = 'PENDING' AND NEW.status IN ('COMPLETED','EXPIRED','FAILED') THEN
        NEW.updated_at := now();
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'illegal order transition % -> %', OLD.status, NEW.status
        USING ERRCODE = 'check_violation';
END $$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION enforce_payment_transition() RETURNS trigger AS $$
BEGIN
    IF NEW.status = OLD.status THEN NEW.updated_at := now(); RETURN NEW; END IF;
    IF (OLD.status = 'PROCESSING' AND NEW.status IN ('SUCCEEDED','FAILED','UNKNOWN'))
    OR (OLD.status = 'UNKNOWN'    AND NEW.status IN ('SUCCEEDED','FAILED')) THEN
        NEW.updated_at := now();
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'illegal payment transition % -> %', OLD.status, NEW.status
        USING ERRCODE = 'check_violation';
END $$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER orders_state_machine BEFORE UPDATE OF status ON orders
    FOR EACH ROW EXECUTE FUNCTION enforce_order_transition();
CREATE TRIGGER payments_state_machine BEFORE UPDATE OF status ON payments
    FOR EACH ROW EXECUTE FUNCTION enforce_payment_transition();

-- +goose Down
DROP TABLE payments;
DROP TABLE orders;
DROP TABLE inventory;
DROP TABLE products;
DROP FUNCTION enforce_order_transition();
DROP FUNCTION enforce_payment_transition();
