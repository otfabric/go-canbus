// SPDX-License-Identifier: MIT

package isotp

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"
)

// Paths of the receiving goroutine that the C10 tests do not take: the
// reports it leaves for the logger, the end of the bus with frames still
// queued, and the resumption of an N_Cr expiry.

// logged returns the messages logged through l other than the callback
// failures.
func logged(l *failureLog) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.other)
}

// TestReceiveQueueFullLogged: a message that finds Receive's queue full
// is dropped and logged; the queued one is still delivered.
func TestReceiveQueueFullLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &failureLog{}
		c, peer, closeAll := bubbleConn(t, Config{QueueSize: 1, Logger: slog.New(logs)})
		defer closeAll()
		peerSendHex(t, peer, "01aa")
		peerSendHex(t, peer, "01bb")
		synctest.Wait()
		if got := logged(logs); !slices.Contains(got, "isotp: receive queue full, message dropped") {
			t.Fatalf("logged %q", got)
		}
		if got, err := c.Receive(context.Background()); err != nil || hex.EncodeToString(got) != "aa" {
			t.Fatalf("message: % X, %v", got, err)
		}
	})
}

// failSend is a transport whose Send fails.
type failSend struct{ *virtual.Port }

func (failSend) Send(context.Context, *canbus.Frame) error { return errors.New("send failed") }

// TestFlowControlNotSentLogged: a flow control the bus fails to send is
// logged, and N_Cr still runs.
func TestFlowControlNotSentLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		vb := virtual.New(virtual.Config{})
		defer vb.Close()
		port, _ := vb.Open()
		peer, _ := vb.Open()
		bus, err := canbus.NewBus(failSend{port})
		if err != nil {
			t.Fatal(err)
		}
		defer bus.Close()
		logs := &failureLog{}
		c, err := Dial(bus, Config{TxID: 0x7E0, RxID: 0x7E8, Logger: slog.New(logs)})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		peerSendHex(t, peer, "1014000102030405")
		if _, err := c.Receive(context.Background()); !errors.Is(err, ErrTimeout) {
			t.Fatalf("Receive: %v, want ErrTimeout", err)
		}
		if got := logged(logs); !slices.Contains(got, "isotp: flow control not sent") {
			t.Fatalf("logged %q", got)
		}
	})
}

// TestFlowControlsBeyondBufferLogged: flow controls that arrive while a
// transfer waits for one, beyond the buffer the transfer reads them from,
// are dropped and logged.
func TestFlowControlsBeyondBufferLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &failureLog{}
		c, peer, closeAll := bubbleConn(t, Config{Logger: slog.New(logs)})
		defer closeAll()
		c.awaitFC.Store(true) // as a Send does; none reads them here
		for range cap(c.fc) + 1 {
			peerSendHex(t, peer, "310000")
		}
		synctest.Wait()
		if n := len(c.fc); n != cap(c.fc) {
			t.Fatalf("%d flow controls buffered, want %d", n, cap(c.fc))
		}
		if got := logged(logs); !slices.Contains(got, "isotp: flow control frames dropped") {
			t.Fatalf("logged %q", got)
		}
		c.awaitFC.Store(false)
	})
}

// TestEscapedFirstFrameTooLargeInterrupts: a first frame with the length
// escape announcing more than MaxMessageSize interrupts the reception in
// progress, is answered with OVERFLOW and reported as ErrTooLarge.
func TestEscapedFirstFrameTooLargeInterrupts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, peer, closeAll := bubbleConn(t, Config{MaxMessageSize: 5000})
		defer closeAll()
		peerSendHex(t, peer, "1014000102030405")
		peerSendHex(t, peer, "1000000020000102") // 8192 bytes
		for _, want := range []error{ErrInterrupted, ErrTooLarge} {
			if _, err := c.Receive(context.Background()); !errors.Is(err, want) {
				t.Fatalf("Receive: %v, want %v", err, want)
			}
		}
		if got := sent(t, peer); !slices.Equal(got, []string{"300000", "320000"}) {
			t.Fatalf("flow controls: %v", got)
		}
	})
}

// TestBusEndDeliversQueuedFrames: when the bus ends while frames wait in
// the connection's subscription, the messages they carry are delivered
// before Receive reports the end. A callback holds the receiving
// goroutine while the frames queue and the bus closes.
func TestBusEndDeliversQueuedFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held, release := make(chan struct{}), make(chan struct{})
		first := true
		m := &hookMetrics{received: func() {
			if first {
				first = false
				close(held)
				<-release
			}
		}}
		const queued = 16
		c, bus, peer, closeAll := goexitConn(t, Config{Metrics: m, QueueSize: queued + 2})
		defer closeAll()
		peerSendHex(t, peer, "0100")
		<-held
		for i := range queued {
			peerSendHex(t, peer, hex.EncodeToString([]byte{1, byte(i + 1)}))
		}
		synctest.Wait()
		if err := bus.Close(); err != nil {
			t.Fatal(err)
		}
		close(release)
		for i := range queued + 1 {
			got, err := c.Receive(context.Background())
			if err != nil || len(got) != 1 || got[0] != byte(i) {
				t.Fatalf("message %d: % X, %v", i, got, err)
			}
		}
		if _, err := c.Receive(context.Background()); !errors.Is(err, canbus.ErrClosed) {
			t.Fatalf("Receive after the bus ended: %v, want ErrClosed", err)
		}
	})
}

// TestResumeFinishesExpiry: a receiving goroutine that ended inside an
// N_Cr expiry (while it handled a frame queued before it) leaves the
// reception on with N_Cr no longer running. The goroutine that goes on
// finishes the expiry: it reports ErrTimeout. The state is set by hand on
// a closed connection, whose goroutine has ended, and receive runs on the
// test's goroutine.
func TestResumeFinishesExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, closeAll := bubbleConn(t, Config{})
		closeAll()
		for len(c.rx) > 0 { // the end of the bus, if reported
			<-c.rx
		}
		c.rxOn, c.crC, c.ended = true, nil, false
		c.receive()
		select {
		case r := <-c.rx:
			if !errors.Is(r.err, ErrTimeout) {
				t.Fatalf("result %v, want ErrTimeout", r.err)
			}
		default:
			t.Fatal("no result")
		}
		if c.rxOn {
			t.Error("reception still on")
		}
	})
}

// TestReceiveTakesFramesQueuedAtTheEnd: frames still queued when the bus
// ended are handled before the end is reported, by the end of the bus or,
// when an N_Cr expiry is resumed, by the expiry first (a frame queued
// before the expiry arrived in time). The connection's goroutine has
// ended; receive runs on the test's goroutine on a subscription of a bus
// that ended with two single frames queued and no wake-up left, so the
// end of the bus is the only ready case.
func TestReceiveTakesFramesQueuedAtTheEnd(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(map[bool]string{false: "end", true: "expiry"}[resume], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _, closeAll := bubbleConn(t, Config{})
				closeAll()
				for len(c.rx) > 0 {
					<-c.rx
				}
				vb := virtual.New(virtual.Config{})
				port, _ := vb.Open(virtual.WithFD())
				peer, _ := vb.Open(virtual.WithFD())
				bus, err := canbus.NewBus(port)
				if err != nil {
					t.Fatal(err)
				}
				sub, _ := bus.Subscribe()
				peerSendHex(t, peer, "0100")
				peerSendHex(t, peer, "0101")
				synctest.Wait()
				_ = bus.Close()
				_ = vb.Close()
				select { // the wake-up for the frames queued
				case <-sub.Ready():
				default:
				}
				c.sub, c.done, c.ended, c.rxOn, c.crC = sub, make(chan struct{}), false, resume, nil
				c.receive()
				var got []string
				for len(c.rx) > 0 {
					r := <-c.rx
					switch {
					case r.err == nil:
						got = append(got, hex.EncodeToString(r.data))
					case errors.Is(r.err, canbus.ErrClosed):
						got = append(got, "closed")
					default:
						got = append(got, r.err.Error())
					}
				}
				want := []string{"00", "01", "closed"}
				if resume {
					want = append([]string{ErrInterrupted.Error()}, want...)
				}
				if !slices.Equal(got, want) {
					t.Errorf("results %q, want %q", got, want)
				}
			})
		})
	}
}
