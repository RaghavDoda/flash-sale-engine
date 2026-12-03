// Package sse fans out live stock snapshots to Server-Sent Events subscribers from a single poller.
package sse

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"sync"
	"time"
)

type StockFunc func(ctx context.Context) (map[string]int64, error)

type Hub struct {
	fetch    StockFunc
	interval time.Duration
	log      *slog.Logger

	mu   sync.Mutex
	subs map[chan []byte]struct{}
	last []byte
}

func NewHub(fetch StockFunc, interval time.Duration, log *slog.Logger) *Hub {
	return &Hub{fetch: fetch, interval: interval, log: log, subs: map[chan []byte]struct{}{}}
}

type frame struct {
	TS    int64            `json:"ts"`
	Stock map[string]int64 `json:"stock"`
}

// Run polls stock and broadcasts on change until ctx is done, then closes all subscribers.
func (h *Hub) Run(ctx context.Context) {
	t := time.NewTicker(h.interval)
	defer t.Stop()
	var prev map[string]int64
	for {
		select {
		case <-ctx.Done():
			h.mu.Lock()
			for ch := range h.subs {
				close(ch)
				delete(h.subs, ch)
			}
			h.mu.Unlock()
			return
		case <-t.C:
		}
		h.mu.Lock()
		n := len(h.subs)
		h.mu.Unlock()
		if n == 0 && prev != nil {
			continue
		}
		fctx, cancel := context.WithTimeout(ctx, h.interval)
		stock, err := h.fetch(fctx)
		cancel()
		if err != nil {
			continue
		}
		if prev != nil && maps.Equal(prev, stock) {
			continue
		}
		prev = stock
		msg, _ := json.Marshal(frame{TS: time.Now().UnixMilli(), Stock: stock})
		h.broadcast(msg)
	}
}

func (h *Hub) broadcast(msg []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.last = msg
	for ch := range h.subs {
		select {
		case ch <- msg:
		default:
			// Slow consumer: drop it rather than block the fan-out.
			close(ch)
			delete(h.subs, ch)
		}
	}
}

// Subscribe returns a channel primed with the latest snapshot.
func (h *Hub) Subscribe() chan []byte {
	ch := make(chan []byte, 8)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	if h.last != nil {
		ch <- h.last
	}
	h.mu.Unlock()
	return ch
}

func (h *Hub) Unsubscribe(ch chan []byte) {
	h.mu.Lock()
	if _, ok := h.subs[ch]; ok {
		delete(h.subs, ch)
		close(ch)
	}
	h.mu.Unlock()
}

func (h *Hub) Subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}
