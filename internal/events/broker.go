// Package events implements an in-process pub/sub broker for Server-Sent Events.
package events

import (
	"errors"
	"sync"
)

// DefaultMaxSubscribers caps concurrent SSE listeners to avoid resource exhaustion.
const DefaultMaxSubscribers = 128

var (
	// ErrTooManySubscribers is returned when the broker reaches its concurrent listener cap.
	ErrTooManySubscribers = errors.New("too many concurrent event subscribers")
	// ErrClosed is returned when subscribing to a closed broker.
	ErrClosed = errors.New("event broker is closed")
)

// Event is a lightweight signal pushed over SSE to trigger fragment or telemetry refreshes.
type Event struct {
	Topic   string `json:"topic"`
	Payload string `json:"payload,omitempty"`
}

type subscriber struct {
	ch     chan Event
	topics map[string]struct{} // nil means receive all topics
}

// Broker fans out events to connected SSE clients without blocking publishers.
type Broker struct {
	mu      sync.RWMutex
	maxSubs int
	subs    map[chan Event]*subscriber
	done    chan struct{}
	closed  bool
}

// NewBroker creates a ready-to-use Broker with DefaultMaxSubscribers.
func NewBroker() *Broker {
	return NewBrokerWithLimit(DefaultMaxSubscribers)
}

// NewBrokerWithLimit creates a Broker with an explicit concurrent subscriber cap.
func NewBrokerWithLimit(maxSubs int) *Broker {
	if maxSubs < 1 {
		maxSubs = DefaultMaxSubscribers
	}
	return &Broker{
		maxSubs: maxSubs,
		subs:    make(map[chan Event]*subscriber),
		done:    make(chan struct{}),
	}
}

// Done returns a channel that is closed when Close is called.
func (b *Broker) Done() <-chan struct{} {
	return b.done
}

// Subscribe registers a listener and returns its channel plus an unsubscribe function.
// When topics is empty, all published topics are delivered; otherwise only listed topics match.
func (b *Broker) Subscribe(topics ...string) (<-chan Event, func(), error) {
	var topicSet map[string]struct{}
	if len(topics) > 0 {
		topicSet = make(map[string]struct{}, len(topics))
		for _, t := range topics {
			if t != "" {
				topicSet[t] = struct{}{}
			}
		}
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, func() {}, ErrClosed
	}
	if len(b.subs) >= b.maxSubs {
		b.mu.Unlock()
		return nil, func() {}, ErrTooManySubscribers
	}
	ch := make(chan Event, 32)
	b.subs[ch] = &subscriber{ch: ch, topics: topicSet}
	b.mu.Unlock()

	unsub := func() {
		b.mu.Lock()
		if _, ok := b.subs[ch]; ok {
			delete(b.subs, ch)
			close(ch)
		}
		b.mu.Unlock()
	}
	return ch, unsub, nil
}

// Publish sends an event to matching subscribers, dropping if a slow client's buffer is full.
func (b *Broker) Publish(topic, payload string) {
	ev := Event{Topic: topic, Payload: payload}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return
	}
	for _, sub := range b.subs {
		if sub.topics != nil {
			if _, ok := sub.topics[topic]; !ok {
				continue
			}
		}
		select {
		case sub.ch <- ev:
		default:
		}
	}
}

// Close shuts down the broker and closes all active subscriber channels so SSE handlers exit immediately.
func (b *Broker) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	close(b.done)
	for ch := range b.subs {
		delete(b.subs, ch)
		close(ch)
	}
}

// SubscriberCount reports the current number of active SSE subscribers.
func (b *Broker) SubscriberCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subs)
}
