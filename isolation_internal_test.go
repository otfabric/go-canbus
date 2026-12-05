// SPDX-License-Identifier: MIT

package canbus

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/otfabric/go-canbus/internal/observe"
)

// TestEvictEmpty: a queue the subscriber emptied meanwhile has nothing to
// evict.
func TestEvictEmpty(t *testing.T) {
	ch := make(chan Frame, 1)
	if _, ok := evict(ch); ok {
		t.Fatal("evicted from an empty queue")
	}
	ch <- Frame{ID: 7}
	if f, ok := evict(ch); !ok || f.ID != 7 {
		t.Fatal("evict", f, ok)
	}
}

// TestReceiveAfterAbandon: a reader Close gave up on makes no further
// call into the transport.
func TestReceiveAfterAbandon(t *testing.T) {
	var gauge atomic.Int64
	b := &Bus{rcall: observe.NewCall(&gauge)}
	b.rcall.Abandon()
	if b.receive(&b.rd) {
		t.Fatal("receive went on after Close gave up on the reader")
	}
}

// idleTransport receives nothing until its context ends.
type idleTransport struct{}

func (idleTransport) Send(context.Context, *Frame) error { return nil }
func (idleTransport) Receive(ctx context.Context, _ *Frame) error {
	<-ctx.Done()
	return ErrClosed
}
func (idleTransport) Close() error { return nil }

// TestDeliverAfterSubscriptionsEnded: a frame the reader took before
// Close ended the subscriptions, and delivers after, reaches none of
// them.
func TestDeliverAfterSubscriptionsEnded(t *testing.T) {
	b, err := NewBus(idleTransport{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	s, _ := b.Subscribe()
	b.dmu.Lock()
	b.subsEnded = true // as Close does before it ends them
	b.dmu.Unlock()
	rd := reader{f: Frame{ID: 0x42, Len: 1}}
	b.deliver(&rd)
	if n := len(s.ch); n != 0 {
		t.Fatalf("%d frames queued after the subscriptions ended", n)
	}
	b.dmu.Lock()
	b.subsEnded = false
	b.dmu.Unlock()
	b.deliver(&rd) // the control: before Close it is queued
	if n := len(s.ch); n != 1 {
		t.Fatalf("%d frames queued before Close", n)
	}
}
