// SPDX-License-Identifier: MIT

package isotp

import (
	"context"
	"encoding/hex"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/internal/observe"
)

// The callback isolation tests of policy 1.8 (TESTING.md, rows C1 to C12)
// for Conn: its Metrics and Logger, and the bus's Metrics of the flow
// controls it sends, never run on the goroutine that receives its frames.

type appGate struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func newAppGate() *appGate {
	return &appGate{entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *appGate) appBlock() {
	first := false
	g.once.Do(func() { first = true; close(g.entered) })
	if first {
		<-g.release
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

type gateMetrics struct {
	NopMetrics
	received func()
}

func (m *gateMetrics) OnMessageReceived(int, time.Duration) { m.received() }

type gateBusMetrics struct {
	canbus.NopMetrics
	sent func()
}

func (m *gateBusMetrics) OnFrameSent(string, *canbus.Frame) { m.sent() }

type gateHandler struct{ g *appGate }

func (h gateHandler) Enabled(context.Context, slog.Level) bool  { h.g.appBlock(); return false }
func (h gateHandler) Handle(context.Context, slog.Record) error { return nil }
func (h gateHandler) WithAttrs([]slog.Attr) slog.Handler        { return h }
func (h gateHandler) WithGroup(string) slog.Handler             { return h }

func receiveWithin(c *Conn, d time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return c.Receive(ctx)
}

// TestC01BlockedMetricsDoNotStallReception (C1): while OnMessageReceived
// blocks, the peer's next message is received and the connection's own
// Send completes (the peer's flow control is read).
func TestC01BlockedMetricsDoNotStallReception(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newAppGate()
		c, _, peer, closeAll := goexitConn(t, Config{Metrics: &gateMetrics{received: g.appBlock}})
		defer closeAll()
		defer close(g.release)
		peerSendHex(t, peer, "021122")
		synctest.Wait()
		if !g.isEntered() {
			t.Fatal("OnMessageReceived not called")
		}
		if _, err := receiveWithin(c, time.Second); err != nil {
			t.Fatalf("first message: %v", err)
		}
		peerSendHex(t, peer, "023344")
		if got, err := receiveWithin(c, 5*time.Second); err != nil || hex.EncodeToString(got) != "3344" {
			t.Errorf("second message while OnMessageReceived blocks: %x, %v", got, err)
		}
		errc := make(chan error, 1)
		go func() { errc <- c.Send(context.Background(), make([]byte, 20)) }()
		synctest.Wait()
		peerSendHex(t, peer, "300000")
		if err := <-errc; err != nil {
			t.Errorf("Send while OnMessageReceived blocks: %v", err)
		}
	})
}

// TestC01BlockedLogHandlerDoesNotStallReception (C1, logging): a stray
// flow control from the peer is logged; while the handler's Enabled
// blocks, the peer's next message is received.
func TestC01BlockedLogHandlerDoesNotStallReception(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newAppGate()
		c, _, peer, closeAll := goexitConn(t, Config{Logger: slog.New(gateHandler{g})})
		defer closeAll()
		defer close(g.release)
		peerSendHex(t, peer, "300000") // stray: no transfer waits
		synctest.Wait()
		if !g.isEntered() {
			t.Fatal("logger not called for a stray flow control")
		}
		peerSendHex(t, peer, "023344")
		if got, err := receiveWithin(c, 5*time.Second); err != nil || hex.EncodeToString(got) != "3344" {
			t.Errorf("message while the log handler blocks: %x, %v", got, err)
		}
	})
}

// TestC01BusSendMetricsOffReceiver (C1): the bus's OnFrameSent for the
// flow control that answers the peer's first frame blocks; the rest of
// the message is still received.
func TestC01BusSendMetricsOffReceiver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newAppGate()
		c, _, peer, closeAll := goexitConn(t, Config{}, canbus.WithMetrics(&gateBusMetrics{sent: g.appBlock}))
		defer closeAll()
		defer close(g.release)
		peerSendHex(t, peer, "1014000102030405")
		synctest.Wait()
		if !g.isEntered() {
			t.Fatal("bus OnFrameSent not called for the flow control")
		}
		peerSendHex(t, peer, "2106070809000102")
		peerSendHex(t, peer, "2203040506070809")
		if got, err := receiveWithin(c, 5*time.Second); err != nil || len(got) != 20 {
			t.Errorf("message while the bus's OnFrameSent blocks: %x, %v", got, err)
		}
	})
}

// TestC11CloseBoundedWithBlockedMetrics (C11): Close while OnMessageReceived
// blocks returns at CloseTimeout with the callback counted as abandoned
// until it returns; a concurrent Close returns too.
func TestC11CloseBoundedWithBlockedMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newAppGate()
		c, _, peer, closeAll := goexitConn(t, Config{Metrics: &gateMetrics{received: g.appBlock}})
		defer closeAll()
		peerSendHex(t, peer, "021122")
		peerSendHex(t, peer, "023344") // its observation waits behind the blocked one
		synctest.Wait()
		start := time.Now()
		errs := make(chan error, 2)
		for range 2 {
			go func() { errs <- c.Close() }()
		}
		for range 2 {
			if err := <-errs; err != nil {
				t.Errorf("Close: %v", err)
			}
		}
		if d := time.Since(start); d != CloseTimeout {
			t.Errorf("Close took %v", d)
		}
		if st := c.Stats(); st.Abandoned != 1 || st.ObservationsDropped != 1 {
			t.Errorf("after Close: %+v", st)
		}
		close(g.release)
		synctest.Wait()
		if st := c.Stats(); st.Abandoned != 0 {
			t.Errorf("after the callback returned: %+v", st)
		}
	})
}

// TestC04CloseFromMetrics (C4): a callback that closes the connection
// gets Close's result within CloseTimeout.
func TestC04CloseFromMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c *Conn
		result := make(chan error, 1)
		var once sync.Once
		m := &gateMetrics{received: func() { once.Do(func() { result <- c.Close() }) }}
		var peer interface {
			Send(context.Context, *canbus.Frame) error
		}
		cc, _, p, closeAll := goexitConn(t, Config{Metrics: m})
		c, peer = cc, p
		defer closeAll()
		f, _ := canbus.NewStandard(0x7E8, []byte{0x02, 0x11, 0x22})
		if err := peer.Send(context.Background(), &f); err != nil {
			t.Fatal(err)
		}
		if err := <-result; err != nil {
			t.Errorf("Close from a callback: %v", err)
		}
		synctest.Wait()
		if st := c.Stats(); st.Abandoned != 0 {
			t.Errorf("%+v", st)
		}
	})
}

// stuckSendTransport delivers the frames given to rx and holds every
// Send, ignoring its context, until release is closed.
type stuckSendTransport struct {
	rx      chan canbus.Frame
	sending chan struct{}
	once    sync.Once
	release chan struct{}
}

func (s *stuckSendTransport) Send(context.Context, *canbus.Frame) error {
	s.once.Do(func() { close(s.sending) })
	<-s.release
	return nil
}

func (s *stuckSendTransport) Receive(ctx context.Context, f *canbus.Frame) error {
	select {
	case fr := <-s.rx:
		*f = fr
		return nil
	case <-ctx.Done():
		return canbus.ErrClosed
	}
}

func (s *stuckSendTransport) Close() error { return nil }

// TestC11CloseBoundedWithStuckFlowControl (C11): a flow control held in
// the bus's transport holds the receiving goroutine; Close returns at
// CloseTimeout with it counted as abandoned until the send returns.
func TestC11CloseBoundedWithStuckFlowControl(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &stuckSendTransport{rx: make(chan canbus.Frame, 1), sending: make(chan struct{}), release: make(chan struct{})}
		bus, err := canbus.NewBus(tr)
		if err != nil {
			t.Fatal(err)
		}
		defer bus.Close()
		c, err := Dial(bus, Config{TxID: 0x7E0, RxID: 0x7E8})
		if err != nil {
			t.Fatal(err)
		}
		ff, _ := canbus.NewStandard(0x7E8, []byte{0x10, 0x14, 1, 2, 3, 4, 5, 6}) // a first frame: a flow control answers it
		tr.rx <- ff
		<-tr.sending
		start := time.Now()
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != CloseTimeout || c.Stats().Abandoned != 1 {
			t.Errorf("Close took %v, %+v", d, c.Stats())
		}
		close(tr.release)
		synctest.Wait()
		if st := c.Stats(); st.Abandoned != 0 {
			t.Errorf("after the send returned: %+v", st)
		}
	})
}

// TestFlowControlAfterAbandon: a receiving goroutine Close gave up on
// sends no flow control.
func TestFlowControlAfterAbandon(t *testing.T) {
	var gauge atomic.Int64
	c := &Conn{cfg: Config{TimeoutBs: time.Second}, rcall: observe.NewCall(&gauge)}
	c.rcall.Abandon()
	c.sendFC(0) // a send would dereference the nil bus
}
