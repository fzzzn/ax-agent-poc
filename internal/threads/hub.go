// Package threads manages persistent agent conversations, checkpointed AX
// sandboxes with LRU slot eviction and idle auto-suspend, and SSE streaming.
package threads

import (
	"sync"
)

// Event is pushed over the in-memory per-thread SSE hub without touching SQLite
// on every token delta.
type Event struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data,omitempty"`
}

// Hub fans out live thread events to active SSE subscribers.
type Hub struct {
	mu   sync.RWMutex
	subs map[string]map[chan Event]struct{}
}

func NewHub() *Hub {
	return &Hub{subs: map[string]map[chan Event]struct{}{}}
}

// Subscribe registers a buffered listener for threadID and returns an unsubscribe fn.
func (h *Hub) Subscribe(threadID string) (<-chan Event, func()) {
	ch := make(chan Event, 128)
	h.mu.Lock()
	if h.subs[threadID] == nil {
		h.subs[threadID] = map[chan Event]struct{}{}
	}
	h.subs[threadID][ch] = struct{}{}
	h.mu.Unlock()

	return ch, func() {
		h.mu.Lock()
		if m := h.subs[threadID]; m != nil {
			delete(m, ch)
			if len(m) == 0 {
				delete(h.subs, threadID)
			}
		}
		h.mu.Unlock()
	}
}

// Publish broadcasts an event to all current subscribers of threadID without blocking.
func (h *Hub) Publish(threadID string, ev Event) {
	h.mu.RLock()
	m := h.subs[threadID]
	for ch := range m {
		select {
		case ch <- ev:
		default:
		}
	}
	h.mu.RUnlock()
}
