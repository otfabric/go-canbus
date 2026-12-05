// SPDX-License-Identifier: MIT

package isotp

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/internal/isolated"
	"github.com/otfabric/go-canbus/virtual"
)

// panickingSendPort is a bus transport whose first Send panics instead of
// sending.
type panickingSendPort struct {
	*virtual.Port
	once sync.Once
}

func (p *panickingSendPort) Send(ctx context.Context, f *canbus.Frame) error {
	first := false
	p.once.Do(func() { first = true })
	if first {
		panic("transport Send panics")
	}
	return p.Port.Send(ctx, f)
}

// entryLog records the log entries and their error attributes.
type entryLog struct {
	mu      sync.Mutex
	entries []string
}

func (l *entryLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *entryLog) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *entryLog) WithGroup(string) slog.Handler            { return l }
func (l *entryLog) Handle(_ context.Context, r slog.Record) error {
	e := r.Message
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "error" {
			e += ": " + fmt.Sprint(a.Value.Any())
		}
		return true
	})
	l.mu.Lock()
	l.entries = append(l.entries, e)
	l.mu.Unlock()
	return nil
}

func (l *entryLog) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.entries, "; ")
}

// TestC10FlowControlSendPanicRecovered (C10): the receiving goroutine
// sends flow controls through the bus's transport. A panic in its Send
// does not end the process: it is logged as a flow control not sent, and
// reception goes on on a new goroutine after that send, so the message is
// reassembled and the next first frame is answered. The scenario runs in
// a child process first (isolated.Run).
func TestC10FlowControlSendPanicRecovered(t *testing.T) {
	isolated.Run(t, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			vb := virtual.New(virtual.Config{})
			defer vb.Close()
			port, _ := vb.Open()
			peer, _ := vb.Open()
			bus, err := canbus.NewBus(&panickingSendPort{Port: port})
			if err != nil {
				t.Fatal(err)
			}
			defer bus.Close()
			logs := &entryLog{}
			c, err := Dial(bus, Config{TxID: 0x7E0, RxID: 0x7E8, Logger: slog.New(logs)})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			peerSendHex(t, peer, "1014000102030405")
			if got := sent(t, peer); len(got) != 0 {
				t.Fatalf("flow controls sent: %v, want none (the transport panicked)", got)
			}
			peerSendHex(t, peer, "2106070809000102")
			peerSendHex(t, peer, "2203040506070809")
			got, err := c.Receive(context.Background())
			if err != nil || hex.EncodeToString(got) != "0001020304050607080900010203040506070809" {
				t.Fatalf("message after the panic: %x, %v", got, err)
			}
			receiveTwenty(t, c, peer, []string{"300000"})
			synctest.Wait()
			if e := logs.all(); !strings.Contains(e, "isotp: flow control not sent: isotp: the bus transport's Send panicked: transport Send panics") {
				t.Errorf("log entries: %s; want the panic as a flow control not sent", e)
			}
			if st := c.Stats(); st.AbandonedTotal != 0 {
				t.Errorf("AbandonedTotal %d, want 0", st.AbandonedTotal)
			}
		})
	})
}
