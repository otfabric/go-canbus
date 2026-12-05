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

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"
)

// The C10 tests of policy 1.8 (TESTING.md): code the bus reader calls ends
// its goroutine with runtime.Goexit, or the logger's handler panics. The
// bus goes on as if the call had returned: the frame is delivered to every
// subscription, no subscription is closed, Err stays nil, and Close ends
// every goroutine of the bus (the synctest bubble fails the test on one
// left behind).

// failureValues returns, per callback name, the value logged for a
// callback that did not return normally.
func (r *logRecorder) failureValues() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]string{}
	for _, rec := range r.records {
		if !strings.HasSuffix(rec.Message, "did not return normally") {
			continue
		}
		var name, value string
		rec.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "callback":
				name = a.Value.String()
			case "value":
				value = a.Value.String()
			}
			return true
		})
		out[name] = value
	}
	return out
}

// assertRunning fails the test when the bus or s has ended.
func assertRunning(t *testing.T, b *canbus.Bus, subs ...*canbus.Subscription) {
	t.Helper()
	select {
	case <-b.Done():
		t.Fatalf("the bus reader ended: Err %v", b.Err())
	default:
	}
	if err := b.Err(); err != nil {
		t.Fatalf("Err = %v while the bus runs", err)
	}
	for i, s := range subs {
		select {
		case <-s.Done():
			t.Fatalf("subscription %d ended: %v", i, s.Err())
		default:
		}
	}
}

// TestReaderCallbackGoexit (C10): every Metrics callback on the reader
// goroutine calls runtime.Goexit. The bus goes on after each call as if it
// had returned: the frame of OnFrameReceived reaches both subscriptions,
// the second subscription gets the frame whose OnQueue ended the reader
// for the first, a drop is counted, and the next frames arrive. Each
// Goexit is logged with the callback's name.
func TestReaderCallbackGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &hookMetrics{received: runtime.Goexit, xlRecv: runtime.Goexit, drop: runtime.Goexit,
			queue: runtime.Goexit, failure: func(string) { runtime.Goexit() },
			state: func(from, to canbus.State) {
				if from != canbus.StateUnknown && to != canbus.StateClosed { // on the reader, not in NewBus or Close
					runtime.Goexit()
				}
			}}
		logs := &logRecorder{}
		b, peer, vb := bubbleBus(t, canbus.WithMetrics(m), canbus.WithLogger(slog.New(logs)))
		s1, _ := b.Subscribe(canbus.WithXL(), canbus.WithQueueSize(1), canbus.WithOverflow(canbus.DropNewest))
		s2, _ := b.Subscribe(canbus.WithXL())

		// OnFrameReceived and OnQueue (both subscriptions), then OnDrop for
		// the second frame on s1, whose queue holds one.
		mustSend(t, peer, 0x42)
		mustSend(t, peer, 0x43)
		synctest.Wait()
		assertRunning(t, b, s1, s2)
		var f canbus.Frame
		var x canbus.XLFrame
		for i, s := range []*canbus.Subscription{s1, s2} {
			if xl, err := s.ReceiveAny(context.Background(), &f, &x); err != nil || xl || f.ID != 0x42 {
				t.Fatalf("subscription %d: frame after a Goexit in OnFrameReceived: %v, %v", i, f, err)
			}
		}
		if xl, err := s2.ReceiveAny(context.Background(), &f, &x); err != nil || xl || f.ID != 0x43 {
			t.Fatalf("second frame: %v, %v", f, err)
		}
		if st := b.Stats(); st.RxFrames != 2 || st.Dropped != 1 || s1.Dropped() != 1 {
			t.Errorf("stats %+v, s1 dropped %d", st, s1.Dropped())
		}
		// CAN XL.
		xf := canbus.XLFrame{Priority: 5, Data: []byte{1, 2, 3}}
		if err := peer.SendXL(context.Background(), &xf); err != nil {
			t.Fatal(err)
		}
		for i, s := range []*canbus.Subscription{s1, s2} {
			if xl, err := s.ReceiveAny(context.Background(), &f, &x); err != nil || !xl || x.Priority != 5 {
				t.Fatalf("subscription %d: CAN XL frame after a Goexit in OnXLFrameReceived: %v, %v", i, x, err)
			}
		}
		// A receive error and the state change it causes.
		vb.SetUp(false)
		synctest.Wait()
		assertRunning(t, b, s1, s2)
		if b.State() != canbus.StateDown || b.Stats().RxFailure == 0 {
			t.Fatalf("after the interface went down: %v, %+v", b.State(), b.Stats())
		}
		vb.SetUp(true)
		mustSend(t, peer, 0x44)
		if xl, err := s2.ReceiveAny(context.Background(), &f, &x); err != nil || xl || f.ID != 0x44 {
			t.Fatalf("frame after the failed callbacks: %v, %v", f, err)
		}
		if b.State() != canbus.StateActive {
			t.Errorf("state %v after the interface came back", b.State())
		}
		assertRunning(t, b, s1, s2)
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(b.Err(), canbus.ErrClosed) {
			t.Errorf("Err after Close: %v", b.Err())
		}
		got := logs.failureValues()
		for _, name := range []string{"Metrics.OnFrameReceived", "Metrics.OnDrop", "Metrics.OnError",
			"Metrics.OnQueue", "Metrics.OnStateChange", "XLMetrics.OnXLFrameReceived"} {
			if v, ok := got[name]; !ok || v != "runtime.Goexit" {
				t.Errorf("%s: logged value %q (logged: %v)", name, v, ok)
			}
		}
	})
}

// TestSendCallbackGoexit (C10): a runtime.Goexit in a send callback ends
// the observation goroutine's call, not the goroutine that called Send:
// Send returns, the frame is sent, the Goexit is logged, and the next
// observation is still delivered.
func TestSendCallbackGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var after atomic.Int32
		m := &hookMetrics{sent: runtime.Goexit, xlSent: runtime.Goexit, received: func() { after.Add(1) }}
		logs := &logRecorder{}
		b, peer, _ := bubbleBus(t, canbus.WithMetrics(m), canbus.WithLogger(slog.New(logs)))
		defer b.Close()
		out, _ := canbus.NewStandard(0x10, nil)
		xf := canbus.XLFrame{Priority: 6, Data: []byte{1}}
		if err := b.Send(context.Background(), &out); err != nil {
			t.Fatal(err)
		}
		if err := b.SendXL(context.Background(), &xf); err != nil {
			t.Fatal(err)
		}
		var f canbus.Frame
		var x canbus.XLFrame
		if xl, err := peer.ReceiveAny(context.Background(), &f, &x); err != nil || xl || f.ID != 0x10 {
			t.Fatalf("the frame sent: %v, %v", f, err)
		}
		if xl, err := peer.ReceiveAny(context.Background(), &f, &x); err != nil || !xl || x.Priority != 6 {
			t.Fatalf("the CAN XL frame sent: %v, %v", x, err)
		}
		mustSend(t, peer, 0x11)
		synctest.Wait()
		assertRunning(t, b)
		if after.Load() != 1 {
			t.Errorf("observations after the Goexits: %d", after.Load())
		}
		got := logs.failureValues()
		if got["Metrics.OnFrameSent"] != "runtime.Goexit" || got["XLMetrics.OnXLFrameSent"] != "runtime.Goexit" {
			t.Errorf("logged: %v", got)
		}
	})
}

// faultyHandler is a slog.Handler that panics or calls runtime.Goexit for
// the messages it is told to, and records the rest.
type faultyHandler struct {
	logRecorder
	panicOn, exitOn string
	failEnabled     bool
}

func (h *faultyHandler) Enabled(context.Context, slog.Level) bool {
	if h.failEnabled {
		panic("Enabled failed")
	}
	return true
}

func (h *faultyHandler) Handle(ctx context.Context, rec slog.Record) error {
	switch {
	case h.panicOn != "" && strings.Contains(rec.Message, h.panicOn):
		panic("handler failed")
	case h.exitOn != "" && strings.Contains(rec.Message, h.exitOn) && !closing(rec):
		runtime.Goexit() // on the reader; Close logs on its caller's goroutine
	}
	return h.logRecorder.Handle(ctx, rec)
}

// closing reports whether rec is the state change of Close.
func closing(rec slog.Record) bool {
	to := ""
	rec.Attrs(func(a slog.Attr) bool {
		if a.Key == "to" {
			to = a.Value.String()
		}
		return true
	})
	return to == "closed"
}

func (h *faultyHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *faultyHandler) WithGroup(string) slog.Handler      { return h }

func (h *faultyHandler) messages() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, r := range h.records {
		out = append(out, r.Message)
	}
	return out
}

// TestLogHandlerFailure (C10): the logger's handler panics, or calls
// runtime.Goexit, on the reader's entries (state changes, receive
// failures) and when a Metrics callback's failure is logged. The bus goes
// on; a panicking handler loses the entry and the failure is reported
// through the handler once more.
func TestLogHandlerFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    *faultyHandler
	}{
		{"panic", &faultyHandler{panicOn: "canbus: state changed"}},
		{"panic in every entry", &faultyHandler{panicOn: "canbus:"}},
		{"goexit", &faultyHandler{exitOn: "canbus:"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := &hookMetrics{received: func() { panic("callback failed") }}
				b, peer, vb := bubbleBus(t, canbus.WithMetrics(m), canbus.WithLogger(slog.New(tc.h)))
				s, _ := b.Subscribe()
				vb.SetUp(false) // a receive failure and a state change, logged
				synctest.Wait()
				vb.SetUp(true)
				mustSend(t, peer, 0x42) // a metrics failure, logged
				if f, err := s.Receive(context.Background()); err != nil || f.ID != 0x42 {
					t.Fatalf("frame after a failed log handler: %v, %v", f, err)
				}
				assertRunning(t, b, s)
				if b.State() != canbus.StateActive {
					t.Errorf("state %v", b.State())
				}
				if err := b.Close(); err != nil {
					t.Fatal(err)
				}
				msgs := strings.Join(tc.h.messages(), "\n")
				switch tc.name {
				case "panic":
					if !strings.Contains(msgs, "canbus: log handler did not return normally") ||
						!strings.Contains(msgs, "canbus: receive failed") {
						t.Errorf("logged:\n%s", msgs)
					}
				case "panic in every entry": // every entry lost, and every report of it
					if msgs != "" {
						t.Errorf("logged:\n%s", msgs)
					}
				default: // every entry lost but that of Close
					if msgs != "canbus: state changed" {
						t.Errorf("logged:\n%s", msgs)
					}
				}
			})
		})
	}
}

// TestLogHandlerEnabledFails: a handler whose Enabled panics does not end
// the reader: the entries are lost.
func TestLogHandlerEnabledFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &faultyHandler{failEnabled: true}
		b, peer, vb := bubbleBus(t, canbus.WithLogger(slog.New(h)))
		defer b.Close()
		s, _ := b.Subscribe()
		vb.SetUp(false)
		synctest.Wait()
		vb.SetUp(true)
		mustSend(t, peer, 0x42)
		if f, err := s.Receive(context.Background()); err != nil || f.ID != 0x42 {
			t.Fatalf("frame: %v, %v", f, err)
		}
		assertRunning(t, b, s)
		if len(h.messages()) != 0 {
			t.Errorf("logged with a failing Enabled: %v", h.messages())
		}
	})
}

// goexitTransport is a virtual port whose Receive or Drops calls
// runtime.Goexit once when armed.
type goexitTransport struct {
	*virtual.Port
	mu                sync.Mutex
	exitRecv, exitDrp bool
}

func (g *goexitTransport) take(flag *bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	v := *flag
	*flag = false
	return v
}

func (g *goexitTransport) Receive(ctx context.Context, f *canbus.Frame) error {
	err := g.Port.Receive(ctx, f)
	if g.take(&g.exitRecv) {
		runtime.Goexit()
	}
	return err
}

func (g *goexitTransport) Drops() (uint64, canbus.DropReason) {
	if g.take(&g.exitDrp) {
		runtime.Goexit()
	}
	return g.Port.Drops()
}

// TestTransportGoexit (C10): an application Transport whose Receive or
// Drops ends the reader goroutine. The bus counts a failed receive, reports
// it to OnError, and goes on with the next frame.
func TestTransportGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		vb := virtual.New(virtual.Config{Name: "exit0"})
		defer vb.Close()
		port, _ := vb.Open()
		peer, _ := vb.Open()
		tr := &goexitTransport{Port: port, exitRecv: true}
		var errs []error
		var mu sync.Mutex
		m := &errMetrics{record: func(err error) { mu.Lock(); errs = append(errs, err); mu.Unlock() }}
		b, err := canbus.NewBus(struct{ canbus.Transport }{tr}, canbus.WithMetrics(m), canbus.WithLogger(slog.New(&logRecorder{})))
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		s, _ := b.Subscribe()
		mustSend(t, peer, 0x41) // lost: Receive ended the reader with it
		synctest.Wait()
		mustSend(t, peer, 0x42)
		if f, err := s.Receive(context.Background()); err != nil || f.ID != 0x42 {
			t.Fatalf("frame after a Goexit in Receive: %v, %v", f, err)
		}
		assertRunning(t, b, s)
		if st := b.Stats(); st.RxFailure != 1 {
			t.Errorf("stats %+v", st)
		}
		mu.Lock()
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), "runtime.Goexit") {
			t.Errorf("OnError: %v", errs)
		}
		mu.Unlock()
	})
}

// TestDropCounterGoexit: the same for a DropCounter's Drops.
func TestDropCounterGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		vb := virtual.New(virtual.Config{Name: "exit1"})
		defer vb.Close()
		port, _ := vb.Open()
		peer, _ := vb.Open()
		tr := &goexitTransport{Port: port, exitDrp: true}
		b, err := canbus.NewBus(tr)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		s, _ := b.Subscribe()
		mustSend(t, peer, 0x41)
		synctest.Wait()
		mustSend(t, peer, 0x42)
		if f, err := s.Receive(context.Background()); err != nil || f.ID != 0x42 {
			t.Fatalf("frame after a Goexit in Drops: %v, %v", f, err)
		}
		assertRunning(t, b, s)
		if st := b.Stats(); st.RxFailure != 1 {
			t.Errorf("stats %+v", st)
		}
	})
}

// errMetrics records the errors of OnError.
type errMetrics struct {
	canbus.NopMetrics
	record func(error)
}

func (m *errMetrics) OnError(_, _ string, err error) { m.record(err) }
