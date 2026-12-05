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
)

// Application code the bus reader runs besides the transport's Receive:
// the methods of the error Receive returned. It runs inside the reader's
// record of transport calls, so Close counts it, a runtime.Goexit there is
// a failed receive and a panic there or in Receive ends the bus with an
// error instead of the process. Each test runs in a testing/synctest
// bubble, so a goroutine left behind fails it.

// scriptItem is what scriptTransport's Receive returns next.
type scriptItem struct {
	f   canbus.Frame
	err error
}

// scriptTransport is an application Transport whose Receive returns the
// items the test queues; its Receive panics once when armed.
type scriptTransport struct {
	items     chan scriptItem
	closed    chan struct{}
	once      sync.Once
	panicRecv atomic.Bool
}

func newScriptTransport() *scriptTransport {
	return &scriptTransport{items: make(chan scriptItem, 16), closed: make(chan struct{})}
}

func (s *scriptTransport) Send(context.Context, *canbus.Frame) error { return nil }

func (s *scriptTransport) Receive(ctx context.Context, f *canbus.Frame) error {
	if s.panicRecv.CompareAndSwap(true, false) {
		panic("transport Receive panics")
	}
	select {
	case it := <-s.items:
		if it.err != nil {
			return it.err
		}
		*f = it.f
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.closed:
		return canbus.ErrClosed
	}
}

func (s *scriptTransport) Close() error { s.once.Do(func() { close(s.closed) }); return nil }

func (s *scriptTransport) frame(t *testing.T, id canbus.ID) {
	t.Helper()
	f, err := canbus.NewStandard(id, []byte{byte(id)})
	if err != nil {
		t.Fatal(err)
	}
	s.items <- scriptItem{f: f}
}

// receiveErr is a transport's receive error whose Is method runs the
// test's code.
type receiveErr struct{ is func() }

func (e *receiveErr) Error() string { return "receive failed" }
func (e *receiveErr) Is(error) bool { e.is(); return false }

// TestC11AbandonedTotalKeptAfterReturn (C11): a Metrics callback that Close
// abandons is counted in the gauge (Abandoned) until it returns and in the
// cumulative total (AbandonedTotal) for good.
func TestC11AbandonedTotalKeptAfterReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newAppGate()
		defer g.open()
		b, peer, _ := bubbleBus(t, canbus.WithMetrics(&hookMetrics{received: g.appBlock}))
		mustSend(t, peer, 0x100)
		synctest.Wait()
		if !g.isEntered() {
			t.Fatal("the callback was not called")
		}
		_ = b.Close()
		if st := b.Stats(); st.Abandoned != 1 || st.AbandonedTotal != 1 {
			t.Fatalf("after Close: Abandoned %d, AbandonedTotal %d; want 1 and 1", st.Abandoned, st.AbandonedTotal)
		}
		g.open()
		synctest.Wait()
		if st := b.Stats(); st.Abandoned != 0 || st.AbandonedTotal != 1 {
			t.Errorf("after the abandoned callback returned: Abandoned %d, AbandonedTotal %d; want 0 and 1 (the total keeps the abandonment)", st.Abandoned, st.AbandonedTotal)
		}
	})
}

// TestC10TransportErrorGoexitRestartsReader (C10): a runtime.Goexit in the
// Is method of the transport's receive error is a failed receive, as one
// in Receive: the reader goes on on a new goroutine, the next frame
// arrives, and the bus and its subscription keep running.
func TestC10TransportErrorGoexitRestartsReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := newScriptTransport()
		b, err := canbus.NewBus(tr)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		s, _ := b.Subscribe()
		var exited atomic.Bool
		tr.items <- scriptItem{err: &receiveErr{is: func() {
			if exited.CompareAndSwap(false, true) {
				runtime.Goexit()
			}
		}}}
		synctest.Wait()
		tr.frame(t, 0x123)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		f, err := s.Receive(ctx)
		if err != nil || f.ID != 0x123 {
			ended := false
			select {
			case <-b.Done():
				ended = true
			default:
			}
			t.Fatalf("next frame after a runtime.Goexit in the receive error's Is: %v, %v (subscription error %v, reader ended %v, Err %v)",
				f.ID, err, s.Err(), ended, b.Err())
		}
		assertRunning(t, b, s)
		if st := b.Stats(); st.RxFailure != 1 {
			t.Errorf("RxFailure %d, want 1", st.RxFailure)
		}
	})
}

// TestC11CloseCountsReaderInTransportError (C11): Close while the reader
// is in the Is method of the transport's receive error returns at the
// close timeout and counts the reader as abandoned until it returns; the
// reader then ends.
func TestC11CloseCountsReaderInTransportError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := newScriptTransport()
		b, err := canbus.NewBus(tr, canbus.WithCloseTimeout(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		g := newAppGate()
		defer g.open()
		tr.items <- scriptItem{err: &receiveErr{is: g.appBlock}}
		synctest.Wait()
		if !g.isEntered() {
			t.Fatal("the error's Is was not called")
		}
		start := time.Now()
		if err := b.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if d := time.Since(start); d != time.Second {
			t.Errorf("Close took %v, want the close timeout", d)
		}
		if st := b.Stats(); st.Abandoned != 1 {
			t.Errorf("Close returned with the reader still in the receive error's Is: Abandoned %d, want 1", st.Abandoned)
		}
		g.open()
		synctest.Wait()
		select {
		case <-b.Done():
		default:
			t.Error("the reader runs on after the abandoned Is returned")
		}
		if st := b.Stats(); st.Abandoned != 0 {
			t.Errorf("after Is returned: Abandoned %d", st.Abandoned)
		}
	})
}

// TestC10TransportPanicEndsBus (C10): a panic in the transport's Receive,
// or in the Is method of its receive error, does not end the process. The
// bus counts a failed receive, reports it to OnError and the logger, and
// ends: its state is StateDown, and its subscriptions end with an error
// naming the panic, as does Err. A panic in a Receive that Close
// abandoned ends only that reader.
func TestC10TransportPanicEndsBus(t *testing.T) {
	for _, where := range []string{"Receive", "error Is"} {
		t.Run(where, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tr := newScriptTransport()
				var ops []string
				var mu sync.Mutex
				m := &errMetrics{record: func(err error) { mu.Lock(); ops = append(ops, err.Error()); mu.Unlock() }}
				logs := &logRecorder{}
				b, err := canbus.NewBus(tr, canbus.WithMetrics(m), canbus.WithLogger(slog.New(logs)), canbus.WithStartOnSubscribe())
				if err != nil {
					t.Fatal(err)
				}
				defer b.Close()
				if where == "Receive" {
					tr.panicRecv.Store(true)
				} else {
					tr.items <- scriptItem{err: &receiveErr{is: func() { panic("transport error Is panics") }}}
				}
				s, _ := b.Subscribe()
				synctest.Wait()
				select {
				case <-b.Done():
				default:
					t.Fatal("the bus runs on after its transport panicked")
				}
				if st := b.State(); st != canbus.StateDown {
					t.Errorf("State %v after the transport panicked, want %v", st, canbus.StateDown)
				}
				for name, err := range map[string]error{"Err": b.Err(), "subscription": s.Err()} {
					if err == nil || !strings.Contains(err.Error(), "panicked") || !strings.Contains(err.Error(), "panics") {
						t.Errorf("%s: %v, want the transport's panic", name, err)
					}
				}
				if _, err := s.Receive(context.Background()); err == nil || errors.Is(err, canbus.ErrClosed) {
					t.Errorf("Receive after the panic: %v", err)
				}
				if err := b.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
				if st := b.Stats(); st.RxFailure != 1 {
					t.Errorf("RxFailure %d, want 1", st.RxFailure)
				}
				mu.Lock()
				if len(ops) != 1 || !strings.Contains(ops[0], "panicked") {
					t.Errorf("OnError: %v", ops)
				}
				mu.Unlock()
			})
		})
	}
	t.Run("after Close abandoned it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := newAppGate()
			defer g.open()
			tr := newScriptTransport()
			b, err := canbus.NewBus(tr, canbus.WithCloseTimeout(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			tr.items <- scriptItem{err: &receiveErr{is: func() { g.appBlock(); panic("transport error Is panics") }}}
			synctest.Wait()
			_ = b.Close()
			if st := b.Stats(); st.Abandoned != 1 {
				t.Fatalf("Abandoned %d, want 1", st.Abandoned)
			}
			g.open()
			synctest.Wait()
			<-b.Done()
			if st := b.Stats(); st.Abandoned != 0 || st.AbandonedTotal != 1 || st.RxFailure != 0 {
				t.Errorf("after the abandoned call panicked: %+v", st)
			}
			if !errors.Is(b.Err(), canbus.ErrClosed) {
				t.Errorf("Err %v, want ErrClosed", b.Err())
			}
		})
	})
}
