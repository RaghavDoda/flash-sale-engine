// Package redisstore implements the hot-path inventory gate on Redis using atomic Lua scripts.
package redisstore

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	//go:embed lua/reserve.lua
	reserveSrc string
	//go:embed lua/claim.lua
	claimSrc string
	//go:embed lua/commit.lua
	commitSrc string
	//go:embed lua/release.lua
	releaseSrc string
	//go:embed lua/expire.lua
	expireSrc string

	reserveScript = redis.NewScript(reserveSrc)
	claimScript   = redis.NewScript(claimSrc)
	commitScript  = redis.NewScript(commitSrc)
	releaseScript = redis.NewScript(releaseSrc)
	expireScript  = redis.NewScript(expireSrc)
)

type Outcome int

const (
	SaleNotActive Outcome = -1
	SoldOut       Outcome = 0
	Existing      Outcome = 1
	Reserved      Outcome = 2
)

func (o Outcome) String() string {
	switch o {
	case SaleNotActive:
		return "sale_not_active"
	case SoldOut:
		return "sold_out"
	case Existing:
		return "existing"
	case Reserved:
		return "reserved"
	}
	return "unknown"
}

type ReserveResult struct {
	Outcome   Outcome
	OrderID   string
	ExpiresAt time.Time
	Remaining int64
}

// Keys for one product; the {pid} hash tag keeps them in one cluster slot.
type Keys struct {
	Stock, Holds, Paying, HoldPrefix string
}

func KeysFor(productID string) Keys {
	tag := "fs:{" + productID + "}"
	return Keys{Stock: tag + ":stock", Holds: tag + ":holds", Paying: tag + ":paying", HoldPrefix: tag + ":hold:"}
}

func (k Keys) Hold(userID string) string { return k.HoldPrefix + userID }

func Member(userID, orderID string) string { return userID + "|" + orderID }

func SplitMember(m string) (userID, orderID string, ok bool) {
	i := strings.LastIndexByte(m, '|')
	if i <= 0 {
		return "", "", false
	}
	return m[:i], m[i+1:], true
}

type Store struct {
	rdb     *redis.Client
	batcher *batcher
}

// Options tunes the store; zero PipelineWorkers disables auto-pipelining.
type Options struct {
	PipelineWorkers int
	MaxBatch        int
}

func New(rdb *redis.Client) *Store {
	return NewWithOptions(rdb, Options{PipelineWorkers: 16, MaxBatch: 256})
}

func NewWithOptions(rdb *redis.Client, o Options) *Store {
	s := &Store{rdb: rdb}
	if o.PipelineWorkers > 0 {
		if o.MaxBatch <= 0 {
			o.MaxBatch = 256
		}
		s.batcher = newBatcher(rdb, o.PipelineWorkers, o.MaxBatch)
	}
	return s
}

// Close stops the pipelining workers.
func (s *Store) Close() {
	if s.batcher != nil {
		s.batcher.close()
	}
}

// LoadScripts preloads Lua scripts so the first burst doesn't pay NOSCRIPT round trips.
func (s *Store) LoadScripts(ctx context.Context) error {
	for _, sc := range []*redis.Script{reserveScript, claimScript, commitScript, releaseScript, expireScript} {
		if err := sc.Load(ctx, s.rdb).Err(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Client() *redis.Client { return s.rdb }

func (s *Store) Reserve(ctx context.Context, productID, userID, orderID string, ttl time.Duration) (ReserveResult, error) {
	k := KeysFor(productID)
	if s.batcher == nil {
		return parseReserve(reserveScript.Run(ctx, s.rdb, []string{k.Stock, k.Hold(userID), k.Holds},
			orderID, ttl.Milliseconds(), userID, 1))
	}
	cmd, err := s.batcher.submit(&op{ctx: ctx, kind: opReserve, productID: productID, userID: userID, order: orderID, ttl: ttl})
	if err != nil {
		return ReserveResult{}, err
	}
	return parseReserve(cmd.(*redis.Cmd))
}

// HoldOrder returns the order id of the user's live hold, if any (a single GET; batched when enabled).
func (s *Store) HoldOrder(ctx context.Context, productID, userID string) (string, bool, error) {
	var cmd *redis.StringCmd
	if s.batcher == nil {
		cmd = s.rdb.Get(ctx, KeysFor(productID).Hold(userID))
	} else {
		c, err := s.batcher.submit(&op{ctx: ctx, kind: opHoldGet, productID: productID, userID: userID})
		if err != nil {
			return "", false, err
		}
		cmd = c.(*redis.StringCmd)
	}
	v, err := cmd.Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	return v, err == nil, err
}

// Claim moves a live hold into the paying set. Returns false if the hold is gone or expired.
func (s *Store) Claim(ctx context.Context, productID, userID, orderID string, lease time.Duration) (bool, error) {
	k := KeysFor(productID)
	n, err := claimScript.Run(ctx, s.rdb, []string{k.Holds, k.Paying, k.Hold(userID)},
		Member(userID, orderID), lease.Milliseconds(), orderID).Int64()
	if err != nil {
		return false, fmt.Errorf("claim script: %w", err)
	}
	return n == 1, nil
}

func (s *Store) Commit(ctx context.Context, productID, userID, orderID string) (bool, error) {
	k := KeysFor(productID)
	n, err := commitScript.Run(ctx, s.rdb, []string{k.Paying, k.Holds, k.Hold(userID)},
		Member(userID, orderID), orderID).Int64()
	if err != nil {
		return false, fmt.Errorf("commit script: %w", err)
	}
	return n == 1, nil
}

// Release returns the unit to stock if this caller wins the ZREM race.
func (s *Store) Release(ctx context.Context, productID, userID, orderID string) (bool, error) {
	k := KeysFor(productID)
	n, err := releaseScript.Run(ctx, s.rdb, []string{k.Stock, k.Paying, k.Holds, k.Hold(userID)},
		Member(userID, orderID), orderID).Int64()
	if err != nil {
		return false, fmt.Errorf("release script: %w", err)
	}
	return n >= 0, nil
}

// ExpireDue expires up to limit due holds and returns their members.
func (s *Store) ExpireDue(ctx context.Context, productID string, limit int) ([]string, error) {
	k := KeysFor(productID)
	res, err := expireScript.Run(ctx, s.rdb, []string{k.Stock, k.Holds, k.HoldPrefix}, limit).StringSlice()
	if err != nil {
		return nil, fmt.Errorf("expire script: %w", err)
	}
	return res, nil
}

type Snapshot struct {
	Available   int64
	StockExists bool
	Holds       int64
	Paying      int64
}

func (s *Store) Snapshot(ctx context.Context, productID string) (Snapshot, error) {
	k := KeysFor(productID)
	pipe := s.rdb.Pipeline()
	st := pipe.Get(ctx, k.Stock)
	h := pipe.ZCard(ctx, k.Holds)
	p := pipe.ZCard(ctx, k.Paying)
	_, err := pipe.Exec(ctx)
	if err != nil && !errors.Is(err, redis.Nil) {
		return Snapshot{}, err
	}
	var snap Snapshot
	if v, err := st.Int64(); err == nil {
		snap.Available, snap.StockExists = v, true
	} else if !errors.Is(err, redis.Nil) {
		return Snapshot{}, err
	}
	snap.Holds, snap.Paying = h.Val(), p.Val()
	return snap, nil
}

// StockMany returns available stock for many products in one round trip; missing keys are omitted.
func (s *Store) StockMany(ctx context.Context, productIDs []string) (map[string]int64, error) {
	out := make(map[string]int64, len(productIDs))
	if len(productIDs) == 0 {
		return out, nil
	}
	keys := make([]string, len(productIDs))
	for i, id := range productIDs {
		keys[i] = KeysFor(id).Stock
	}
	// MGET across hash tags is fine on a single node; a pipeline of GETs keeps it cluster-safe.
	pipe := s.rdb.Pipeline()
	cmds := make([]*redis.StringCmd, len(keys))
	for i, key := range keys {
		cmds[i] = pipe.Get(ctx, key)
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	for i, c := range cmds {
		if v, err := strconv.ParseInt(c.Val(), 10, 64); err == nil && c.Err() == nil {
			out[productIDs[i]] = v
		}
	}
	return out, nil
}

// ResetProduct wipes all Redis state for a product and sets its stock.
func (s *Store) ResetProduct(ctx context.Context, productID string, stock int64) error {
	k := KeysFor(productID)
	var cursor uint64
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, k.HoldPrefix+"*", 1000).Result()
		if err != nil {
			return err
		}
		if len(keys) > 0 {
			if err := s.rdb.Del(ctx, keys...).Err(); err != nil {
				return err
			}
		}
		if cursor = next; cursor == 0 {
			break
		}
	}
	pipe := s.rdb.TxPipeline()
	pipe.Del(ctx, k.Holds, k.Paying)
	pipe.Set(ctx, k.Stock, stock, 0)
	_, err := pipe.Exec(ctx)
	return err
}

type RebuildHold struct {
	UserID, OrderID string
	ExpiresAt       time.Time
}

// Rebuild restores Redis state from Postgres truth when the stock key is lost.
func (s *Store) Rebuild(ctx context.Context, productID string, available int64, holds []RebuildHold) error {
	k := KeysFor(productID)
	pipe := s.rdb.TxPipeline()
	pipe.Del(ctx, k.Holds, k.Paying)
	now := time.Now()
	for _, h := range holds {
		ttl := h.ExpiresAt.Sub(now)
		if ttl < time.Second {
			ttl = time.Second
		}
		pipe.ZAdd(ctx, k.Holds, redis.Z{Score: float64(h.ExpiresAt.UnixMilli()), Member: Member(h.UserID, h.OrderID)})
		pipe.Set(ctx, k.Hold(h.UserID), h.OrderID, ttl)
	}
	pipe.SetNX(ctx, k.Stock, available, 0)
	_, err := pipe.Exec(ctx)
	return err
}

func (s *Store) StockExists(ctx context.Context, productID string) (bool, error) {
	n, err := s.rdb.Exists(ctx, KeysFor(productID).Stock).Result()
	return n == 1, err
}

// PayingMembers returns paying members whose lease expired before cutoff.
func (s *Store) ExpiredLeases(ctx context.Context, productID string, cutoff time.Time) ([]string, error) {
	return s.rdb.ZRangeByScore(ctx, KeysFor(productID).Paying, &redis.ZRangeBy{
		Min: "-inf", Max: strconv.FormatInt(cutoff.UnixMilli(), 10),
	}).Result()
}

// TryLock acquires (or renews, if owned) a leader lease.
func (s *Store) TryLock(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	key := "fs:lock:" + name
	ok, err := s.rdb.SetNX(ctx, key, owner, ttl).Result()
	if err != nil || ok {
		return ok, err
	}
	cur, err := s.rdb.Get(ctx, key).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return false, nil
		}
		return false, err
	}
	if cur == owner {
		return true, s.rdb.PExpire(ctx, key, ttl).Err()
	}
	return false, nil
}
