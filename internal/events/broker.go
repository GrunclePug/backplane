// Package events implements an in-process pub/sub broker for Server-Sent Events.
package events

import (
	"sync"
)

// Event is a lightweight signal pushed over SSE to trigger fragment refreshes.
type Event struct {
	Topic   string `json:"topic"`
	Payload string `json:"payload,omitempty"`
}

// Broker fans out events to connected SSE clients without blocking publishers.
type Broker struct {
	mu   sync.RWMutex
	subs map[chan Event]struct{}
}

// NewBroker creates a ready-to-use Broker.
func NewBroker() *Broker {
	return &Broker{
		subs: make(map[chan Event]struct{}),
	}
}

// Subscribe registers a listener and returns its channel plus an unsubscribe function.
func (b *Broker) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 32)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()

	unsub := func() {
		b.mu.Lock()
		if _, ok := b.subs[ch]; ok {
			delete(b.subs, ch)
			close(ch)
		}
		b.mu.Unlock()
	}
	return ch, unsub
}

// Publish sends an event to every subscriber, dropping if a slow client's buffer is full.
func (b *Broker) Publish(topic, payload string) {
	ev := Event{Topic: topic, Payload: payload}
	b.mu.RLock()
	defer b.mu.RUnlock()
	for ch := range b.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}
