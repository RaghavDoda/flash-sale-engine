-- +goose Up
-- Store idempotent responses byte-for-byte (JSONB would normalize key order and whitespace).
ALTER TABLE payments ALTER COLUMN response_body TYPE TEXT USING response_body::text;

-- +goose Down
ALTER TABLE payments ALTER COLUMN response_body TYPE JSONB USING response_body::jsonb;
