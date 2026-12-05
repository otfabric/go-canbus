// SPDX-License-Identifier: MIT

package isotp

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"
)

// The C10 tests of policy 1.8 (TESTING.md): code the receiving goroutine
// calls ends it with runtime.Goexit, or the logger's handler panics. The
// connection goes on as if the call had returned: the reception in
// progress continues, N_Cr runs, the next messages arrive, and Close ends
// every goroutine (the synctest bubble fails the test on one left behind).

// goexitConn is bubbleConn with Metrics on the bus too.
func goexitConn(t *testing.T, cfg Config, busOpts ...canbus.Option) (c *Conn, bus *canbus.Bus, peer *virtual.Port, closeAll func()) {
	t.Helper()
	vb := virtual.New(virtual.Config{})
	port, _ := vb.Open(virtual.WithFD())
	peer, _ = vb.Open(virtual.WithFD())
	bus, err := canbus.NewBus(port, busOpts...)
	if err != nil {
		t.Fatal(err)
	}
	cfg.TxID, cfg.RxID = 0x7E0, 0x7E8
	if c, err = Dial(bus, cfg); err != nil {
		t.Fatal(err)
	}
	return c, bus, peer, func() {
		_ = c.Close()
		_ = bus.Close()
		_ = vb.Close()
	}
}

func peerSendHex(t *testing.T, peer *virtual.Port, hexPayload string) {
	t.Helper()
	b, _ := hex.DecodeString(hexPayload)
	f, _ := canbus.NewStandard(0x7E8, b)
	if err := peer.Send(context.Background(), &f); err != nil {
		t.Fatal(err)
	}
}

// receiveTwenty has the peer send a 20-byte message in three frames,
// answering the flow controls the connection sends, and checks it
// arrives.
func receiveTwenty(t *testing.T, c *Conn, peer *virtual.Port, wantFC []string) {
	t.Helper()
	peerSendHex(t, peer, "1014000102030405")
	if got := sent(t, peer); strings.Join(got, ",") != strings.Join(wantFC, ",") {
		t.Fatalf("flow controls: %v, want %v", got, wantFC)
	}
	peerSendHex(t, peer, "2106070809000102")
	peerSendHex(t, peer, "2203040506070809")
	got, err := c.Receive(context.Background())
	if err != nil || hex.EncodeToString(got) != "0001020304050607080900010203040506070809" {
		t.Fatalf("message: %x, %v", got, err)
	}
}

// TestReceiveCallbackGoexit (C10): OnMessageReceived and OnError for
// "receive" call runtime.Goexit. Each message is delivered, the N_Cr
// timeout is reported, a multi-frame message is reassembled, and each
// Goexit is logged.
func TestReceiveCallbackGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &failureLog{}
		m := &hookMetrics{received: runtime.Goexit, failure: func(string) { runtime.Goexit() }}
		c, _, peer, closeAll := goexitConn(t, Config{Metrics: m, Logger: slog.New(logs)})
		defer closeAll()
		for _, want := range []string{"aa", "bb"} {
			peerSendHex(t, peer, "01"+want)
			if got, err := c.Receive(context.Background()); err != nil || hex.EncodeToString(got) != want {
				t.Fatalf("message after a Goexit in OnMessageReceived: % X, %v", got, err)
			}
		}
		// A first frame without consecutive frames: N_Cr, then OnError.
		peerSendHex(t, peer, "1014010203040506")
		if _, err := c.Receive(context.Background()); !errors.Is(err, ErrTimeout) {
			t.Fatalf("Receive: %v, want ErrTimeout", err)
		}
		_ = sent(t, peer)
		receiveTwenty(t, c, peer, []string{"300000"})
		logs.mu.Lock()
		defer logs.mu.Unlock()
		for _, name := range []string{"Metrics.OnMessageReceived", "Metrics.OnError"} {
			if _, ok := logs.entries[name]; !ok {
				t.Errorf("no log entry for %s (other entries: %v)", name, logs.other)
			}
		}
	})
}

// exitOnSend is canbus Metrics whose OnFrameSent calls runtime.Goexit for
// flow control frames: they are sent on the receiving goroutine.
type exitOnSend struct {
	canbus.NopMetrics
	mu    sync.Mutex
	exits int
}

func (m *exitOnSend) OnFrameSent(_ string, f *canbus.Frame) {
	if f.Payload()[0]>>4 == pciFC {
		m.mu.Lock()
		m.exits++
		m.mu.Unlock()
		runtime.Goexit()
	}
}

// TestFlowControlSendGoexit (C10): the bus's Metrics end the receiving
// goroutine while it sends a flow control. Every flow control is sent
// once, N_Cr starts after the last, and the message is reassembled; a
// first frame without consecutive frames still times out.
func TestFlowControlSendGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &exitOnSend{}
		c, _, peer, closeAll := goexitConn(t, Config{SendFlowWait: 2}, canbus.WithMetrics(m))
		defer closeAll()
		receiveTwenty(t, c, peer, []string{"310000", "310000", "300000"})
		start := time.Now()
		peerSendHex(t, peer, "1014010203040506")
		if _, err := c.Receive(context.Background()); !errors.Is(err, ErrTimeout) {
			t.Fatalf("Receive: %v, want ErrTimeout", err)
		}
		if d := time.Since(start); d != time.Second {
			t.Errorf("N_Cr after %v, want the default 1s", d)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.exits != 6 {
			t.Errorf("%d flow controls ended the goroutine, want 6", m.exits)
		}
	})
}

// TestReceiveOverflowGoexit: a first frame larger than MaxMessageSize is
// answered with OVERFLOW and reported as ErrTooLarge, also when sending
// the flow control ends the goroutine.
func TestReceiveOverflowGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, peer, closeAll := goexitConn(t, Config{MaxMessageSize: 10}, canbus.WithMetrics(&exitOnSend{}))
		defer closeAll()
		peerSendHex(t, peer, "1014010203040506")
		if _, err := c.Receive(context.Background()); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("Receive: %v, want ErrTooLarge", err)
		}
		if got := sent(t, peer); len(got) != 1 || got[0] != "320000" {
			t.Fatalf("flow controls: %v", got)
		}
		peerSendHex(t, peer, "01aa")
		if got, err := c.Receive(context.Background()); err != nil || hex.EncodeToString(got) != "aa" {
			t.Fatalf("message: % X, %v", got, err)
		}
	})
}

// exitHandler is a slog.Handler that calls runtime.Goexit or panics on
// the entries of the receiving goroutine.
type exitHandler struct {
	failureLog
	panics bool
}

func (h *exitHandler) Handle(ctx context.Context, rec slog.Record) error {
	if strings.HasPrefix(rec.Message, "isotp: receive failed") || strings.HasPrefix(rec.Message, "isotp: unexpected flow control") {
		if h.panics {
			panic("handler failed")
		}
		runtime.Goexit()
	}
	return h.failureLog.Handle(ctx, rec)
}

// TestLoggerFailure (C10): the logger's handler calls runtime.Goexit or
// panics on the entries of the receiving goroutine; the connection goes
// on. A panic is reported through the handler.
func TestLoggerFailure(t *testing.T) {
	for _, panics := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			h := &exitHandler{panics: panics}
			c, bus, peer, closeAll := goexitConn(t, Config{Logger: slog.New(h)})
			defer closeAll()
			peerSendHex(t, peer, "300000") // a stray flow control, logged
			peerSendHex(t, peer, "1014010203040506")
			peerSendHex(t, peer, "2306070809000102") // wrong sequence number, logged
			if _, err := c.Receive(context.Background()); !errors.Is(err, ErrSequence) {
				t.Fatalf("Receive: %v, want ErrSequence", err)
			}
			peerSendHex(t, peer, "01aa")
			if got, err := c.Receive(context.Background()); err != nil || hex.EncodeToString(got) != "aa" {
				t.Fatalf("message: % X, %v", got, err)
			}
			// The bus ends: ErrClosed once, logged, and the goroutine stops.
			_ = bus.Close()
			if _, err := c.Receive(context.Background()); !errors.Is(err, canbus.ErrClosed) {
				t.Fatalf("Receive after the bus closed: %v", err)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			if len(c.rx) != 0 {
				t.Errorf("%d results left after ErrClosed", len(c.rx))
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			reported := strings.Contains(strings.Join(h.other, "\n"), "isotp: log handler did not return normally")
			if reported != panics {
				t.Errorf("panics %v: entries %v", panics, h.other)
			}
		})
	}
}

// exitingSendPort is a bus transport whose first Send calls
// runtime.Goexit instead of sending.
type exitingSendPort struct {
	*virtual.Port
	once   sync.Once
	exited chan struct{}
}

func (p *exitingSendPort) Send(ctx context.Context, f *canbus.Frame) error {
	first := false
	p.once.Do(func() { first = true })
	if first {
		close(p.exited)
		runtime.Goexit()
	}
	return p.Port.Send(ctx, f)
}

// TestTransportSendGoexitOnReceiver: the bus transport's Send ends the
// receiving goroutine while it sends a flow control. Reception goes on on
// a new goroutine after that send: the message is reassembled, and the
// next first frame is answered.
func TestTransportSendGoexitOnReceiver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		vb := virtual.New(virtual.Config{})
		defer vb.Close()
		port, _ := vb.Open()
		peer, _ := vb.Open()
		tr := &exitingSendPort{Port: port, exited: make(chan struct{})}
		bus, err := canbus.NewBus(tr)
		if err != nil {
			t.Fatal(err)
		}
		defer bus.Close()
		c, err := Dial(bus, Config{TxID: 0x7E0, RxID: 0x7E8})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		peerSendHex(t, peer, "1014000102030405")
		<-tr.exited
		peerSendHex(t, peer, "2106070809000102")
		peerSendHex(t, peer, "2203040506070809")
		got, err := c.Receive(context.Background())
		if err != nil || hex.EncodeToString(got) != "0001020304050607080900010203040506070809" {
			t.Fatalf("message after the Goexit: %x, %v", got, err)
		}
		receiveTwenty(t, c, peer, []string{"300000"})
	})
}
