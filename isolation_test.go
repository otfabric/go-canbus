// SPDX-License-Identifier: MIT

package canbus_test

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"
)

// The callback isolation tests of policy 1.8 (TESTING.md, rows C1 to C12)
// for the Bus: application code the bus calls (Metrics, the logger's
// handler, the transport) and the subscribers it feeds. Each runs in a
// testing/synctest bubble unless it blocks on a mutex.

// appGate blocks the first call that reaches it until it is opened.
type appGate struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int64
}

func newAppGate() *appGate {
	return &appGate{entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *appGate) appBlock() {
	g.calls.Add(1)
	first := false
	g.once.Do(func() { first = true; close(g.entered) })
	if first {
		<-g.release
	}
}

func (g *appGate) open() {
	select {
	case <-g.release:
	default:
		close(g.release)
	}
}

func (g *appGate) isEntered() bool {
	select {
	case <-g.entered:
		return true
	default:
		return false
	}
}

// onlyID returns a subscription for one identifier.
func onlyID(t *testing.T, b *canbus.Bus, id canbus.ID) *canbus.Subscription {
	t.Helper()
	s, err := b.Subscribe(canbus.WithFilters(canbus.FilterSet{Filters: []canbus.Filter{canbus.ExactStandard(id)}}))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// withErrorFrames lets the bus's virtual port receive error frames.
func withErrorFrames(t *testing.T, b *canbus.Bus) {
	t.Helper()
	if err := b.Transport().(*virtual.Port).SetFilters(canbus.FilterSet{ErrorMask: canbus.ErrClassAll}); err != nil {
		t.Fatal(err)
	}
}

// TestC01BlockedMetricsDoNotStallSubscriptions (C1): a Metrics callback
// that blocks, for a received frame, a queued frame, a lost frame or a
// state change after an error frame, holds up no subscription: a later
// frame reaches an unrelated subscription, and Send still completes. When
// the callback returns, the observations queued meanwhile are delivered.
func TestC01BlockedMetricsDoNotStallSubscriptions(t *testing.T) {
	cases := []struct {
		name    string
		metrics func(g *appGate) *hookMetrics
		trigger func(t *testing.T, b *canbus.Bus, peer *virtual.Port, vb *virtual.Bus)
	}{
		{"OnFrameReceived", func(g *appGate) *hookMetrics { return &hookMetrics{received: g.appBlock} },
			func(t *testing.T, _ *canbus.Bus, peer *virtual.Port, _ *virtual.Bus) { mustSend(t, peer, 0x100) }},
		{"OnQueue", func(g *appGate) *hookMetrics { return &hookMetrics{queue: g.appBlock} },
			func(t *testing.T, b *canbus.Bus, peer *virtual.Port, _ *virtual.Bus) {
				if _, err := b.Subscribe(); err != nil {
					t.Fatal(err)
				}
				mustSend(t, peer, 0x100)
			}},
		{"OnDrop", func(g *appGate) *hookMetrics { return &hookMetrics{drop: g.appBlock} },
			func(t *testing.T, b *canbus.Bus, peer *virtual.Port, _ *virtual.Bus) {
				if _, err := b.Subscribe(canbus.WithQueueSize(1)); err != nil {
					t.Fatal(err)
				}
				mustSend(t, peer, 0x100)
				mustSend(t, peer, 0x101)
			}},
		{"OnStateChange", func(g *appGate) *hookMetrics {
			return &hookMetrics{state: func(from, _ canbus.State) {
				if from != canbus.StateUnknown {
					g.appBlock()
				}
			}}
		}, func(t *testing.T, b *canbus.Bus, _ *virtual.Port, vb *virtual.Bus) {
			withErrorFrames(t, b)
			if err := vb.InjectError(context.Background(), canbus.ErrorInfo{Class: canbus.ErrClassBusOff}); err != nil {
				t.Fatal(err)
			}
		}},
		{"OnFrameSent", func(g *appGate) *hookMetrics { return &hookMetrics{sent: g.appBlock} },
			func(t *testing.T, b *canbus.Bus, _ *virtual.Port, _ *virtual.Bus) {
				f, _ := canbus.NewStandard(0x200, nil)
				if err := b.Send(context.Background(), &f); err != nil {
					t.Fatal(err)
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newAppGate()
				m := c.metrics(g)
				b, peer, vb := bubbleBus(t, canbus.WithMetrics(m))
				other := onlyID(t, b, 0x7)
				c.trigger(t, b, peer, vb)
				synctest.Wait()
				if !g.isEntered() {
					t.Fatal("the callback was not called")
				}
				mustSend(t, peer, 0x7)
				out, _ := canbus.NewStandard(0x300, nil)
				if err := b.Send(context.Background(), &out); err != nil {
					t.Errorf("Send while %s blocks: %v", c.name, err)
				}
				synctest.Wait()
				if n := queuedFrames(other); n != 1 {
					t.Errorf("unrelated subscription got %d frames while %s blocked, want 1", n, c.name)
				}
				before := g.calls.Load()
				g.open()
				synctest.Wait()
				if g.calls.Load() == before && c.name != "OnStateChange" && c.name != "OnDrop" {
					t.Errorf("no %s observation delivered after the callback returned", c.name)
				}
				if err := b.Close(); err != nil {
					t.Fatal(err)
				}
				if st := b.Stats(); st.Abandoned != 0 {
					t.Errorf("abandoned %d", st.Abandoned)
				}
			})
		})
	}
}

// blockingHandler is a slog.Handler whose Enabled or Handle blocks.
type blockingHandler struct {
	g         *appGate
	inEnabled bool
	inHandle  bool
	minLevel  slog.Level
}

func (h *blockingHandler) Enabled(_ context.Context, l slog.Level) bool {
	if h.inEnabled {
		h.g.appBlock()
	}
	return l >= h.minLevel
}

func (h *blockingHandler) Handle(context.Context, slog.Record) error {
	if h.inHandle {
		h.g.appBlock()
	}
	return nil
}
func (h *blockingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *blockingHandler) WithGroup(string) slog.Handler      { return h }

// TestC01BlockedLogHandlerDoesNotStallSubscriptions (C1, logging): the
// logger's handler blocks in Handle, or in Enabled for a record its level
// filters out, for the state change an error frame causes. No
// subscription is held up.
func TestC01BlockedLogHandlerDoesNotStallSubscriptions(t *testing.T) {
	for _, c := range []struct {
		name string
		h    func(g *appGate) *blockingHandler
	}{
		{"Handle", func(g *appGate) *blockingHandler { return &blockingHandler{g: g, inHandle: true} }},
		{"Enabled", func(g *appGate) *blockingHandler {
			return &blockingHandler{g: g, inEnabled: true, minLevel: slog.LevelError}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newAppGate()
				b, peer, vb := bubbleBus(t, canbus.WithLogger(slog.New(c.h(g))))
				other := onlyID(t, b, 0x7)
				withErrorFrames(t, b)
				if err := vb.InjectError(context.Background(), canbus.ErrorInfo{Class: canbus.ErrClassBusOff}); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if !g.isEntered() {
					t.Fatal("the handler was not called")
				}
				mustSend(t, peer, 0x7)
				synctest.Wait()
				if n := queuedFrames(other); n != 1 {
					t.Errorf("unrelated subscription got %d frames while the handler blocked, want 1", n)
				}
				if b.State() != canbus.StateBusOff {
					t.Errorf("state %v", b.State())
				}
				g.open()
				synctest.Wait()
				_ = b.Close()
			})
		})
	}
}

// TestC01SlowSubscriberDoesNotHoldReader (C1): a subscription that stops
// taking frames, under each overflow policy, holds up no other
// subscription; its losses are counted and announced on the next frame it
// gets.
func TestC01SlowSubscriberDoesNotHoldReader(t *testing.T) {
	for _, o := range []canbus.Overflow{canbus.DropNewest, canbus.DropOldest, canbus.Block} {
		synctest.Test(t, func(t *testing.T) {
			b, peer, _ := bubbleBus(t)
			slow, _ := b.Subscribe(canbus.WithOverflow(o), canbus.WithQueueSize(1))
			other := onlyID(t, b, 0x7)
			mustSend(t, peer, 0x100)
			mustSend(t, peer, 0x101)
			mustSend(t, peer, 0x7)
			synctest.Wait()
			if n := queuedFrames(other); n != 1 {
				t.Errorf("overflow %d: unrelated subscription got %d frames, want 1", o, n)
			}
			if slow.Dropped() != 2 || b.Stats().Dropped != 2 {
				t.Errorf("overflow %d: dropped %d (bus %d), want 2", o, slow.Dropped(), b.Stats().Dropped)
			}
			f, err := slow.Receive(context.Background())
			wantID, wantLost := canbus.ID(0x100), uint64(0)
			if o == canbus.DropOldest {
				wantID, wantLost = 0x7, 2 // 0x100 and 0x101 made room for it
			}
			if err != nil || f.ID != wantID || f.LostBefore != wantLost {
				t.Errorf("overflow %d: first frame %v lost %d, %v", o, f.ID, f.LostBefore, err)
			}
			if o != canbus.DropOldest {
				mustSend(t, peer, 0x8)
				if f, err := slow.Receive(context.Background()); err != nil || f.ID != 0x8 || f.LostBefore != 2 {
					t.Errorf("overflow %d: frame after the losses %v lost %d, %v", o, f.ID, f.LostBefore, err)
				}
			}
			_ = b.Close()
		})
	}
}

// dropTransport delivers the frames put into in and reports drops as a
// kernel socket would.
type dropTransport struct {
	in    chan canbus.Frame
	done  chan struct{}
	drops atomic.Uint64
}

func (d *dropTransport) Send(context.Context, *canbus.Frame) error { return nil }
func (d *dropTransport) Receive(ctx context.Context, f *canbus.Frame) error {
	select {
	case *f = <-d.in:
		return nil
	case <-d.done:
		return canbus.ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (d *dropTransport) Close() error { close(d.done); return nil }
func (d *dropTransport) Drops() (uint64, canbus.DropReason) {
	return d.drops.Load(), canbus.DropKernelOverflow
}

// TestTransportDropsAnnounced: frames the transport reports lost
// (DropCounter) are announced on the first frame each subscription gets
// after the report; a subscription opened later does not see earlier
// losses.
func TestTransportDropsAnnounced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &dropTransport{in: make(chan canbus.Frame), done: make(chan struct{})}
		b, err := canbus.NewBus(d)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		s, _ := b.Subscribe()
		next := func(s *canbus.Subscription, id canbus.ID, lost uint64) {
			t.Helper()
			f, err := s.Receive(context.Background())
			if err != nil || f.ID != id || f.LostBefore != lost {
				t.Fatalf("frame %v lost %d, %v; want %v lost %d", f.ID, f.LostBefore, err, id, lost)
			}
		}
		d.drops.Store(2)
		d.in <- canbus.Frame{ID: 1}
		next(s, 1, 2)
		d.in <- canbus.Frame{ID: 2}
		next(s, 2, 0)
		d.drops.Store(5)
		d.in <- canbus.Frame{ID: 3}
		next(s, 3, 3)
		late, _ := b.Subscribe()
		d.in <- canbus.Frame{ID: 4}
		next(s, 4, 0)
		next(late, 4, 0)
		if st := b.Stats(); st.Dropped != 5 {
			t.Errorf("bus drops %d", st.Dropped)
		}
	})
}

// TestC08ObservationQueueBounded (C8): while a callback blocks, the
// observations that do not fit the queue are dropped and counted, frames
// keep flowing, and the loss is logged once the goroutine goes on.
func TestC08ObservationQueueBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newAppGate()
		logs := &logRecorder{}
		b, peer, _ := bubbleBus(t, canbus.WithMetrics(&hookMetrics{received: g.appBlock}),
			canbus.WithLogger(slog.New(logs)), canbus.WithObservationQueueSize(4))
		s, _ := b.Subscribe(canbus.WithQueueSize(64))
		for i := range 20 {
			mustSend(t, peer, canbus.ID(0x100+i))
		}
		synctest.Wait()
		if n := queuedFrames(s); n != 20 {
			t.Errorf("%d of 20 frames delivered while a callback blocks", n)
		}
		if st := b.Stats(); st.ObservationsDropped == 0 {
			t.Errorf("no observation dropped: %+v", st)
		}
		g.open()
		synctest.Wait()
		logs.mu.Lock()
		found := false
		for _, r := range logs.records {
			found = found || r.Message == "canbus: observations dropped"
		}
		logs.mu.Unlock()
		if !found {
			t.Error("the dropped observations were not logged")
		}
		_ = b.Close()
	})
}

// TestObservationOptions: the option values are checked.
func TestObservationOptions(t *testing.T) {
	p := mustPort(t)
	for _, o := range []canbus.Option{canbus.WithObservationQueueSize(0), canbus.WithCloseTimeout(0),
		canbus.WithCloseTimeout(canbus.MaxCloseTimeout + time.Nanosecond)} {
		if _, err := canbus.NewBus(p, o); !errors.Is(err, canbus.ErrInvalidOption) {
			t.Errorf("NewBus: %v", err)
		}
	}
	b, err := canbus.NewBus(p, canbus.WithCloseTimeout(canbus.MaxCloseTimeout))
	if err != nil {
		t.Fatalf("NewBus with the largest close timeout: %v", err)
	}
	_ = b.Close()
}

// TestC11CloseBoundedWithBlockedCallback (C11): Close while a Metrics
// callback blocks returns at the close timeout, and so does a concurrent
// Close; the callback counts as abandoned until it returns, and no
// callback starts after Close returned.
func TestC11CloseBoundedWithBlockedCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newAppGate()
		var afterClose atomic.Int32
		var closedAt atomic.Bool
		m := &hookMetrics{received: func() {
			if closedAt.Load() {
				afterClose.Add(1)
			}
			g.appBlock()
		}}
		b, peer, _ := bubbleBus(t, canbus.WithMetrics(m), canbus.WithCloseTimeout(500*time.Millisecond))
		mustSend(t, peer, 0x100)
		mustSend(t, peer, 0x101) // queued behind the blocked callback
		synctest.Wait()
		start := time.Now()
		errs := make(chan error, 2)
		for range 2 {
			go func() { errs <- b.Close() }()
		}
		for range 2 {
			if err := <-errs; err != nil {
				t.Errorf("Close: %v", err)
			}
		}
		closedAt.Store(true)
		if d := time.Since(start); d != 500*time.Millisecond {
			t.Errorf("Close took %v, want the close timeout", d)
		}
		if st := b.Stats(); st.Abandoned != 1 || st.ObservationsDropped == 0 {
			t.Errorf("after Close: %+v", st)
		}
		g.open()
		synctest.Wait()
		if n := b.Stats().Abandoned; n != 0 {
			t.Errorf("abandoned %d after the callback returned", n)
		}
		if n := afterClose.Load(); n != 0 {
			t.Errorf("%d callbacks after Close returned", n)
		}
	})
}

// TestC04CloseFromCallback (C4): a callback that closes the bus, directly
// or through a goroutine it waits for, gets Close's result within the
// close timeout.
func TestC04CloseFromCallback(t *testing.T) {
	for _, indirect := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			var b *canbus.Bus
			result := make(chan error, 1)
			var once sync.Once
			m := &hookMetrics{received: func() {
				once.Do(func() {
					if !indirect {
						result <- b.Close()
						return
					}
					done := make(chan error)
					go func() { done <- b.Close() }()
					result <- <-done
				})
			}}
			var peer *virtual.Port
			b, peer, _ = bubbleBus(t, canbus.WithMetrics(m), canbus.WithCloseTimeout(200*time.Millisecond))
			start := time.Now()
			mustSend(t, peer, 0x100)
			if err := <-result; err != nil {
				t.Errorf("indirect %v: Close from a callback: %v", indirect, err)
			}
			if d := time.Since(start); d > 200*time.Millisecond {
				t.Errorf("indirect %v: Close took %v", indirect, d)
			}
			synctest.Wait()
			if !errors.Is(b.Err(), canbus.ErrClosed) || b.Stats().Abandoned != 0 {
				t.Errorf("indirect %v: %v, %+v", indirect, b.Err(), b.Stats())
			}
		})
	}
}

// stuckTransport's Receive ignores its context and Close until released;
// its Close can be held too.
type stuckTransport struct {
	canbus.Transport
	in           chan struct{}
	release      chan struct{}
	once         sync.Once
	closeRelease chan struct{} // nil: Close returns at once
}

func (s *stuckTransport) Receive(context.Context, *canbus.Frame) error {
	s.once.Do(func() { close(s.in) })
	<-s.release
	return canbus.ErrClosed
}

func (s *stuckTransport) Close() error {
	if s.closeRelease != nil {
		<-s.closeRelease
	}
	return s.Transport.Close()
}

// TestC11CloseBoundedWithStuckTransport (C11): a transport whose Receive
// ignores Close, and one whose Close does not return, hold Close only
// until the close timeout; each is counted as abandoned until it returns,
// and the subscriptions end at once.
func TestC11CloseBoundedWithStuckTransport(t *testing.T) {
	for _, holdClose := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			st := &stuckTransport{Transport: mustPort(t), in: make(chan struct{}), release: make(chan struct{})}
			if holdClose {
				st.closeRelease = make(chan struct{})
			}
			b, err := canbus.NewBus(st, canbus.WithCloseTimeout(300*time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			s, _ := b.Subscribe()
			<-st.in
			start := time.Now()
			err = b.Close()
			took := 300 * time.Millisecond
			if holdClose {
				took += 50 * time.Millisecond // the reader's grace after a Close that spent the timeout
			}
			if d := time.Since(start); d != took {
				t.Errorf("Close took %v, want %v", d, took)
			}
			want := uint64(1)
			if holdClose {
				want = 2
				if !errors.Is(err, canbus.ErrTimeout) {
					t.Errorf("Close with a held transport Close: %v", err)
				}
			} else if err != nil {
				t.Errorf("Close: %v", err)
			}
			if n := b.Stats().Abandoned; n != want {
				t.Errorf("abandoned %d, want %d", n, want)
			}
			if _, err := s.Receive(context.Background()); !errors.Is(err, canbus.ErrClosed) {
				t.Errorf("Receive after Close: %v", err)
			}
			close(st.release)
			if holdClose {
				close(st.closeRelease)
			}
			synctest.Wait()
			if n := b.Stats().Abandoned; n != 0 {
				t.Errorf("abandoned %d after the transport returned", n)
			}
			select {
			case <-b.Done():
			default:
				t.Error("Done not closed after the reader returned")
			}
		})
	}
}

// TestC12NothingConfiguredNoObservationGoroutine (C12): without Metrics
// and logger the bus starts no observation goroutine.
func TestC12NothingConfiguredNoObservationGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, peer, _ := bubbleBus(t)
		s, _ := b.Subscribe()
		mustSend(t, peer, 0x1)
		if _, err := s.Receive(context.Background()); err != nil {
			t.Fatal(err)
		}
		if st := b.Stats(); st.ObservationsDropped != 0 || st.Abandoned != 0 {
			t.Errorf("%+v", st)
		}
		if strings.Contains(stackOf(), "observe.(*Lane") {
			t.Error("an observation goroutine runs")
		}
		_ = b.Close()
	})
}

func stackOf() string {
	buf := make([]byte, 1<<20)
	return string(buf[:runtime.Stack(buf, true)])
}

// TestXLSubscriptionKeepsNewest: a WithXL subscription under the default
// policy discards its oldest frame and announces it on the next one.
func TestXLSubscriptionKeepsNewest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, peer, _ := bubbleBus(t)
		defer b.Close()
		s, _ := b.Subscribe(canbus.WithXL(), canbus.WithQueueSize(1))
		mustSend(t, peer, 0x41)
		mustSend(t, peer, 0x42)
		mustSend(t, peer, 0x43)
		synctest.Wait()
		var f canbus.Frame
		var x canbus.XLFrame
		if xl, err := s.ReceiveAny(context.Background(), &f, &x); err != nil || xl || f.ID != 0x43 || f.LostBefore != 2 {
			t.Fatalf("got %v lost %d, %v", f.ID, f.LostBefore, err)
		}
	})
}

// queuedFrames takes the frames queued for s and returns how many.
func queuedFrames(s *canbus.Subscription) int {
	n := 0
	for _, ok := s.TryReceive(); ok; _, ok = s.TryReceive() {
		n++
	}
	return n
}
