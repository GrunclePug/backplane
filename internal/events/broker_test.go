package events

import (
	"errors"
	"testing"
	"time"
)

func TestBrokerTopicFilteringCapAndClose(t *testing.T) {
	b := NewBrokerWithLimit(2)

	allCh, unsubAll, err := b.Subscribe()
	if err != nil {
		t.Fatalf("subscribe wildcard: %v", err)
	}
	defer unsubAll()

	scopedCh, unsubScoped, err := b.Subscribe("probes", "dashboard:1")
	if err != nil {
		t.Fatalf("subscribe scoped: %v", err)
	}
	defer unsubScoped()

	// Exceed subscriber cap.
	if _, _, err := b.Subscribe(); !errors.Is(err, ErrTooManySubscribers) {
		t.Fatalf("expected ErrTooManySubscribers, got %v", err)
	}

	b.Publish("live", "integration:1")
	b.Publish("probes", "probe:7")

	// Wildcard sees both.
	ev1 := <-allCh
	ev2 := <-allCh
	if ev1.Topic != "live" || ev2.Topic != "probes" {
		t.Fatalf("unexpected wildcard events: %+v %+v", ev1, ev2)
	}

	// Scoped sees ONLY probes.
	select {
	case ev := <-scopedCh:
		if ev.Topic != "probes" || ev.Payload != "probe:7" {
			t.Fatalf("unexpected scoped event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for scoped event")
	}

	// Close terminates Done() and closes subscriber channels immediately.
	b.Close()
	select {
	case <-b.Done():
	case <-time.After(time.Second):
		t.Fatal("expected Done() closed")
	}
	if _, open := <-scopedCh; open {
		t.Fatal("expected scoped channel closed after broker.Close()")
	}
	if _, _, err := b.Subscribe(); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed after Close(), got %v", err)
	}
}
