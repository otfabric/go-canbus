// SPDX-License-Identifier: MIT

package canbus_test

import (
	"context"
	"log/slog"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
)

// The tests of review rule OBS-R03 (security-event capacity, policy 1.11):
// losses, failures and state changes have a queue, a goroutine and a loss
// counter of their own.

func busOff(t *testing.T, inject func(context.Context, canbus.ErrorInfo) error) {
	t.Helper()
	if err := inject(context.Background(), canbus.ErrorInfo{Class: canbus.ErrClassBusOff}); err != nil {
		t.Fatal(err)
	}
}

// TestSecurityObservationsPastBlockedConsumer: a frame callback or a log
// handler that blocks, with the ordinary queue overflowing, holds up no
// security observation; only the ordinary loss counter moves.
func TestSecurityObservationsPastBlockedConsumer(t *testing.T) {
	for _, blocked := range []string{"frame callback", "log handler"} {
		t.Run(blocked, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newAppGate()
				var off, drops atomic.Int32
				m := &hookMetrics{drop: func() { drops.Add(1) }, state: func(_, to canbus.State) {
					if to == canbus.StateBusOff {
						off.Add(1)
					}
				}}
				opts := []canbus.Option{canbus.WithMetrics(m), canbus.WithObservationQueueSize(4)}
				if blocked == "frame callback" {
					m.received = g.appBlock
				} else {
					opts = append(opts, canbus.WithLogger(slog.New(gatedHandler{g})))
				}
				b, peer, vb := bubbleBus(t, opts...)
				defer func() { g.open(); _ = b.Close() }()
				withErrorFrames(t, b)
				if _, err := b.Subscribe(canbus.WithQueueSize(1)); err != nil {
					t.Fatal(err)
				}
				// A state change, logged, and its error frame block either consumer.
				warning := canbus.ErrorInfo{Class: canbus.ErrClassController, Controller: canbus.CtrlRxWarning}
				if err := vb.InjectError(context.Background(), warning); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if !g.isEntered() {
					t.Fatal("the consumer is not blocked")
				}
				for i := range 20 {
					mustSend(t, peer, canbus.ID(0x100+i))
				}
				busOff(t, vb.InjectError)
				synctest.Wait()
				if off.Load() != 1 || drops.Load() == 0 {
					t.Errorf("bus-off reported %d times, losses %d times, while an ordinary consumer blocks", off.Load(), drops.Load())
				}
				if st := b.Stats(); st.ObservationsDropped == 0 || st.SecurityObservationsDropped != 0 {
					t.Errorf("dropped: %d ordinary, %d security; want only ordinary", st.ObservationsDropped, st.SecurityObservationsDropped)
				}
			})
		})
	}
}

// gatedHandler is a slog.Handler whose Handle blocks at its gate.
type gatedHandler struct{ g *appGate }

func (h gatedHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h gatedHandler) Handle(context.Context, slog.Record) error {
	h.g.appBlock()
	return nil
}
func (h gatedHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h gatedHandler) WithGroup(string) slog.Handler      { return h }

// TestSecurityObservationFlood: a flood of losses with the security
// callback blocked is bounded: frames keep flowing, no goroutine is added,
// what does not fit is counted as a security loss only and logged; Close
// is bounded and counts the rest. A state change still finds room.
func TestSecurityObservationFlood(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newAppGate()
		logs := &logRecorder{}
		var received atomic.Int32
		b, peer, vb := bubbleBus(t, canbus.WithLogger(slog.New(logs)), canbus.WithCloseTimeout(500*time.Millisecond),
			canbus.WithObservationQueueSize(4096),
			canbus.WithMetrics(&hookMetrics{drop: g.appBlock, received: func() { received.Add(1) }}))
		withErrorFrames(t, b)
		if _, err := b.Subscribe(canbus.WithQueueSize(1)); err != nil {
			t.Fatal(err)
		}
		mustSend(t, peer, 1)
		mustSend(t, peer, 2)
		synctest.Wait()
		if !g.isEntered() {
			t.Fatal("OnDrop was not called")
		}
		before := runtime.NumGoroutine()
		const flood = 2 * canbus.SecurityObservationQueueSize
		for i := range flood {
			mustSend(t, peer, canbus.ID(i))
			synctest.Wait()
		}
		if n := runtime.NumGoroutine(); n > before {
			t.Errorf("%d goroutines, %d before the flood", n, before)
		}
		if n := received.Load(); n != flood+2 {
			t.Errorf("%d frames reported while OnDrop blocks, want %d", n, flood+2)
		}
		st := b.Stats()
		// Losses leave a quarter of the queue free.
		if want := uint64(flood - canbus.SecurityObservationQueueSize*3/4); st.SecurityObservationsDropped != want || st.ObservationsDropped != 0 {
			t.Errorf("dropped: %d security (want %d), %d ordinary (want 0)", st.SecurityObservationsDropped, want, st.ObservationsDropped)
		}
		logs.mu.Lock()
		logged := false
		for _, r := range logs.records {
			logged = logged || r.Message == "canbus: security observations dropped"
		}
		logs.mu.Unlock()
		if !logged {
			t.Error("the lost security observations were not logged")
		}
		dropped := st.SecurityObservationsDropped
		busOff(t, vb.InjectError)
		synctest.Wait()
		if n := b.Stats().SecurityObservationsDropped; n != dropped || b.State() != canbus.StateBusOff {
			t.Errorf("the bus-off found no room behind the losses: %d dropped, %d before; state %v", n, dropped, b.State())
		}
		start := time.Now()
		_ = b.Close()
		if d := time.Since(start); d > 650*time.Millisecond {
			t.Errorf("Close took %v", d)
		}
		// Those queued are lost, the changes to bus-off and closed included.
		if st := b.Stats(); st.Abandoned != 1 || st.SecurityObservationsDropped != flood+2 {
			t.Errorf("after Close: %+v", st)
		}
		g.open()
		synctest.Wait()
		if n := b.Stats().Abandoned; n != 0 {
			t.Errorf("%d abandoned after the callback returned", n)
		}
	})
}

// TestSecurityCallbackFailureOffLogger: a security callback that panics is
// logged on the observation goroutine: a log handler that blocks holds up
// no later security observation.
func TestSecurityCallbackFailureOffLogger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newAppGate()
		var states atomic.Int32
		m := &hookMetrics{state: func(_, to canbus.State) {
			if states.Add(1); to == canbus.StateBusOff {
				panic("application")
			}
		}}
		b, _, vb := bubbleBus(t, canbus.WithMetrics(m), canbus.WithLogger(slog.New(gatedHandler{g})))
		defer func() { g.open(); _ = b.Close() }()
		withErrorFrames(t, b)
		synctest.Wait()
		n := states.Load()
		busOff(t, vb.InjectError)
		if err := vb.InjectError(context.Background(), canbus.ErrorInfo{Class: canbus.ErrClassRestarted}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !g.isEntered() {
			t.Fatal("the log handler is not blocked")
		}
		if got := states.Load() - n; got != 2 {
			t.Errorf("%d state changes reported, want 2", got)
		}
	})
}
