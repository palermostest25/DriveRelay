package main

import (
	"sync"

	"github.com/palermostest25/DriveRelay/packages/store"
)

// Hub fans events out to live subscribers (SSE). Slow subscribers drop events rather
// than blocking the server; the persisted event log remains authoritative.
type Hub struct {
	mu   sync.Mutex
	subs map[chan *store.Event]struct{}
}

func NewHub() *Hub { return &Hub{subs: map[chan *store.Event]struct{}{}} }

func (h *Hub) Subscribe() (<-chan *store.Event, func()) {
	ch := make(chan *store.Event, 64)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

func (h *Hub) Publish(e *store.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- e:
		default:
		}
	}
}
