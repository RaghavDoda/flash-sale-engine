// Package psp is a mock payment service provider with configurable chaos and an idempotent,
// Redis-backed charge ledger (so it outlives API crashes, like a real external PSP).
package psp

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

type Config struct {
	LatencyMS               int     `json:"latency_ms"`
	JitterMS                int     `json:"jitter_ms"`
	FailRate                float64 `json:"fail_rate"`
	TimeoutAfterSuccessRate float64 `json:"timeout_after_success_rate"`
}

func (c Config) Validate() error {
	if c.LatencyMS < 0 || c.LatencyMS > 60000 || c.JitterMS < 0 || c.JitterMS > 60000 {
		return errors.New("latency_ms and jitter_ms must be within [0,60000]")
	}
	if c.FailRate < 0 || c.FailRate > 1 || c.TimeoutAfterSuccessRate < 0 || c.TimeoutAfterSuccessRate > 1 {
		return errors.New("rates must be within [0,1]")
	}
	return nil
}

const (
	StatusSucceeded = "SUCCEEDED"
	StatusDeclined  = "DECLINED"
	StatusRefunded  = "REFUNDED"
)

type Charge struct {
	Key       string
	Status    string
	Reference string
	Amount    int64
}

var (
	ErrTimeout  = errors.New("psp: request timed out")
	ErrNotFound = errors.New("psp: charge not found")
)

type Mock struct {
	rdb *redis.Client
	mu  sync.RWMutex
	cfg Config
}

func NewMock(rdb *redis.Client, cfg Config) *Mock { return &Mock{rdb: rdb, cfg: cfg} }

func (m *Mock) Config() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

func (m *Mock) SetConfig(c Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	m.cfg = c
	m.mu.Unlock()
	return nil
}

func ledgerKey(k string) string { return "psp:charge:" + k }

// Idempotent ledger write: first writer decides the outcome.
var chargeScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then
  return redis.call('HMGET', KEYS[1], 'status', 'reference', 'amount')
end
redis.call('HSET', KEYS[1], 'status', ARGV[1], 'reference', ARGV[2], 'amount', ARGV[3])
redis.call('EXPIRE', KEYS[1], 604800)
return {ARGV[1], ARGV[2], ARGV[3]}
`)

// Charge executes (or replays) a charge. A timeout-after-success records SUCCEEDED but returns ErrTimeout.
func (m *Mock) Charge(ctx context.Context, key string, amount int64) (Charge, error) {
	cfg := m.Config()
	delay := time.Duration(cfg.LatencyMS) * time.Millisecond
	if cfg.JitterMS > 0 {
		delay += time.Duration(rand.IntN(cfg.JitterMS+1)) * time.Millisecond
	}
	select {
	case <-time.After(delay):
	case <-ctx.Done():
		return Charge{}, ErrTimeout
	}
	status := StatusSucceeded
	if rand.Float64() < cfg.FailRate {
		status = StatusDeclined
	}
	ref := fmt.Sprintf("psp_%d%04d", time.Now().UnixNano(), rand.IntN(10000))
	vals, err := chargeScript.Run(ctx, m.rdb, []string{ledgerKey(key)}, status, ref, amount).StringSlice()
	if err != nil {
		if ctx.Err() != nil {
			return Charge{}, ErrTimeout
		}
		return Charge{}, fmt.Errorf("psp ledger: %w", err)
	}
	ch := Charge{Key: key, Status: vals[0], Reference: vals[1], Amount: amount}
	if ch.Status == StatusSucceeded && rand.Float64() < cfg.TimeoutAfterSuccessRate {
		return Charge{}, ErrTimeout
	}
	return ch, nil
}

func (m *Mock) Get(ctx context.Context, key string) (Charge, error) {
	vals, err := m.rdb.HMGet(ctx, ledgerKey(key), "status", "reference", "amount").Result()
	if err != nil {
		return Charge{}, err
	}
	st, _ := vals[0].(string)
	if st == "" {
		return Charge{}, ErrNotFound
	}
	ref, _ := vals[1].(string)
	return Charge{Key: key, Status: st, Reference: ref}, nil
}

// Refund marks a succeeded charge refunded (idempotent).
func (m *Mock) Refund(ctx context.Context, key string) error {
	return m.rdb.HSet(ctx, ledgerKey(key), "status", StatusRefunded).Err()
}

// Fence records a DECLINED outcome if no charge exists yet so a late in-flight charge can never succeed.
func (m *Mock) Fence(ctx context.Context, key string) (Charge, error) {
	vals, err := chargeScript.Run(ctx, m.rdb, []string{ledgerKey(key)}, StatusDeclined, "fenced", 0).StringSlice()
	if err != nil {
		return Charge{}, err
	}
	return Charge{Key: key, Status: vals[0], Reference: vals[1]}, nil
}
