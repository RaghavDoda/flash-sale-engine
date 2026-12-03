package redisstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// batcher coalesces concurrent hot-path calls into one pipelined round trip (auto-pipelining).
// Several workers drain a shared queue without timers, so an idle system adds no latency while a
// burst is served with one syscall pair per batch instead of per request.
type batcher struct {
	rdb      *redis.Client
	queue    chan *op
	maxBatch int
	done     chan struct{}
}

type opKind int

const (
	opReserve opKind = iota
	opHoldGet
)

type op struct {
	ctx                      context.Context
	kind                     opKind
	productID, userID, order string
	ttl                      time.Duration
	reply                    chan redis.Cmder
}

func newBatcher(rdb *redis.Client, workers, maxBatch int) *batcher {
	b := &batcher{rdb: rdb, queue: make(chan *op, workers*maxBatch), maxBatch: maxBatch, done: make(chan struct{})}
	for i := 0; i < workers; i++ {
		go b.worker()
	}
	return b
}

func (b *batcher) close() { close(b.done) }

var errBatcherClosed = errors.New("redis batcher closed")

func (b *batcher) submit(o *op) (redis.Cmder, error) {
	o.reply = make(chan redis.Cmder, 1)
	select {
	case b.queue <- o:
	case <-o.ctx.Done():
		return nil, o.ctx.Err()
	case <-b.done:
		return nil, errBatcherClosed
	}
	select {
	case cmd := <-o.reply:
		return cmd, nil
	case <-o.ctx.Done():
		// The command may still run; an orphaned hold simply expires via its TTL.
		return nil, o.ctx.Err()
	}
}

func (b *batcher) worker() {
	batch := make([]*op, 0, b.maxBatch)
	for {
		select {
		case <-b.done:
			return
		case o := <-b.queue:
			batch = append(batch[:0], o)
		}
	drain:
		for len(batch) < b.maxBatch {
			select {
			case o := <-b.queue:
				batch = append(batch, o)
			default:
				break drain
			}
		}
		b.flush(batch)
	}
}

func (b *batcher) flush(batch []*op) {
	live := make([]*op, 0, len(batch))
	for _, o := range batch {
		if o.ctx.Err() == nil {
			live = append(live, o)
		}
	}
	if len(live) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmds := b.exec(ctx, live)

	// After a Redis restart the script cache is empty: reload and retry only the commands that never ran.
	var retry []int
	for i, c := range cmds {
		if isNoScript(c.Err()) {
			retry = append(retry, i)
		}
	}
	if len(retry) > 0 {
		_ = reserveScript.Load(ctx, b.rdb).Err()
		sub := make([]*op, len(retry))
		for j, i := range retry {
			sub[j] = live[i]
		}
		for j, c := range b.exec(ctx, sub) {
			cmds[retry[j]] = c
		}
	}
	for i, o := range live {
		o.reply <- cmds[i]
	}
}

func (b *batcher) exec(ctx context.Context, ops []*op) []redis.Cmder {
	pipe := b.rdb.Pipeline()
	cmds := make([]redis.Cmder, len(ops))
	for i, o := range ops {
		k := KeysFor(o.productID)
		switch o.kind {
		case opReserve:
			cmds[i] = reserveScript.EvalSha(ctx, pipe, []string{k.Stock, k.Hold(o.userID), k.Holds},
				o.order, o.ttl.Milliseconds(), o.userID, 1)
		case opHoldGet:
			cmds[i] = pipe.Get(ctx, k.Hold(o.userID))
		}
	}
	_, _ = pipe.Exec(ctx)
	return cmds
}

func isNoScript(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "NOSCRIPT")
}

func parseReserve(cmd *redis.Cmd) (ReserveResult, error) {
	vals, err := cmd.Slice()
	if err != nil {
		return ReserveResult{}, fmt.Errorf("reserve script: %w", err)
	}
	if len(vals) != 4 {
		return ReserveResult{}, fmt.Errorf("reserve script: unexpected reply %v", vals)
	}
	code, _ := vals[0].(int64)
	oid, _ := vals[1].(string)
	expMs, _ := vals[2].(int64)
	remaining, _ := vals[3].(int64)
	return ReserveResult{Outcome: Outcome(code), OrderID: oid, ExpiresAt: time.UnixMilli(expMs), Remaining: remaining}, nil
}
