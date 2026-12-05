// SPDX-License-Identifier: MIT

package canbus

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/otfabric/go-canbus/internal/observe"
)

// TestEvictEmpty: a queue the subscriber emptied meanwhile has nothing to
// discard; a frame discarded is announced on the frame a receive method
// takes next. Once Frames was called, a full queue is discarded whole and
// the next frame queued announces every frame discarded.
func TestEvictEmpty(t *testing.T) {
	b := &Bus{}
	s := &Subscription{bus: b, ch: make(chan Frame, 2), ready: make(chan struct{}, 1)}
	lost := frameLost
	evictOldest(s, s.ch, lost)
	if s.pending != 0 || s.dropped.Load() != 0 {
		t.Fatal("discarded from an empty queue")
	}
	s.ch <- Frame{ID: 7, LostBefore: 2}
	s.ch <- Frame{ID: 8}
	evictOldest(s, s.ch, lost)
	if s.pending != 3 || s.gap != 0 || s.dropped.Load() != 1 || len(s.ch) != 1 {
		t.Fatalf("pending %d, gap %d, dropped %d, queued %d", s.pending, s.gap, s.dropped.Load(), len(s.ch))
	}
	s.Frames() // the head (frame 8) takes the pending loss with it
	if s.pending != 0 || len(s.ch) != 1 {
		t.Fatalf("after Frames: pending %d, queued %d", s.pending, len(s.ch))
	}
	s.ch <- Frame{ID: 9, LostBefore: 1}
	evictOldest(s, s.ch, lost) // flushes 8 (carrying 3) and 9 (carrying 1)
	if s.gap != 2+3+1 || len(s.ch) != 0 || s.dropped.Load() != 3 || s.lost(0) != 6 {
		t.Fatalf("Frames: gap %d, queued %d, dropped %d", s.gap, len(s.ch), s.dropped.Load())
	}
}

// TestFramesSwitchWithEmptyQueue: losses pending when Frames is first
// called with nothing queued go to the next frame queued.
func TestFramesSwitchWithEmptyQueue(t *testing.T) {
	s := &Subscription{bus: &Bus{}, ch: make(chan Frame, 2), pending: 4}
	s.Frames()
	if s.pending != 0 || s.lost(0) != 4 {
		t.Fatalf("pending %d, next LostBefore %d", s.pending, s.lost(0))
	}
}

// TestReceiveAfterAbandon: a reader Close gave up on makes no further
// call into the transport.
func TestReceiveAfterAbandon(t *testing.T) {
	var gauge observe.Abandonment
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

// TestReceiveTakesFrameQueuedBeforeEnd: the reader may queue a last frame
// after a receive found the queue empty, and then end the subscription,
// before the receive looks at the end. The receive returns that frame,
// not the end error; the next receive returns the end error. The hook
// runs the reader's two steps at exactly that point.
func TestReceiveTakesFrameQueuedBeforeEnd(t *testing.T) {
	for _, xl := range []bool{false, true} {
		b, err := NewBus(idleTransport{})
		if err != nil {
			t.Fatal(err)
		}
		opts := []SubscribeOption{}
		if xl {
			opts = append(opts, WithXL())
		}
		s, _ := b.Subscribe(opts...)
		hooked := false
		testHookEmptyTake = func() {
			if hooked {
				return
			}
			hooked = true
			f := Frame{ID: 0x42, Len: 1}
			s.deliver(&f, 0)
			b.closeSubs()
		}
		f, err := s.Receive(context.Background())
		testHookEmptyTake = nil
		if err != nil || f.ID != 0x42 {
			t.Errorf("XL %v: Receive returned frame %#x, %v; want the frame queued before the end", xl, uint32(f.ID), err)
		}
		if _, err := s.Receive(context.Background()); err == nil {
			t.Errorf("XL %v: the second Receive returned no error after the end", xl)
		}
		_ = b.Close()
	}
}

// TestWaitingReceiversEachWoken: two receivers wait on an empty queue;
// two frames are then queued with one wake-up, as the reader leaves them
// when it queues both before either receiver runs. The receiver woken
// takes one frame and wakes the other for the second.
func TestWaitingReceiversEachWoken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, err := NewBus(idleTransport{})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		s, _ := b.Subscribe(WithQueueSize(4))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		got := make(chan ID, 2)
		for range 2 {
			go func() {
				if f, err := s.Receive(ctx); err == nil {
					got <- f.ID
				}
			}()
		}
		synctest.Wait() // both wait for a wake-up
		s.ch <- Frame{ID: 1}
		s.ch <- Frame{ID: 2}
		select { // one wake-up for both frames
		case s.ready <- struct{}{}:
		default:
		}
		synctest.Wait()
		if n := len(got); n != 2 {
			t.Errorf("%d of 2 waiting receivers took a queued frame", n)
		}
	})
}
