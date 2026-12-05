// SPDX-License-Identifier: MIT

package isotp

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
)

// dropScript is a Transport whose Receive returns the frames the test
// queues, each with the transport's drop total after it (DropCounter).
type dropScript struct {
	items  chan dropItem
	drops  atomic.Uint64
	closed chan struct{}
}

type dropItem struct {
	f     canbus.Frame
	drops uint64
}

func (s *dropScript) Send(context.Context, *canbus.Frame) error { return nil }

func (s *dropScript) Receive(ctx context.Context, f *canbus.Frame) error {
	select {
	case it := <-s.items:
		*f = it.f
		s.drops.Store(it.drops)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.closed:
		return canbus.ErrClosed
	}
}

func (s *dropScript) Close() error { close(s.closed); return nil }

func (s *dropScript) Drops() (uint64, canbus.DropReason) {
	return s.drops.Load(), canbus.DropKernelOverflow
}

// TestReassemblyEndsOnAnnouncedLoss: a segmented message loses 16
// consecutive frames in the transport, so the sequence numbers of the
// frames after the gap match again. The bus announces the loss on the
// frame that follows it, and the receiver ends the reception with
// ErrSequence instead of returning a message with wrong content. The
// cases: the gap in the middle of the message (the first frame announces
// 20 consecutive frames), and the last consecutive frame directly after
// the gap (it announces 2). The sender goes on to 36 consecutive frames.
func TestReassemblyEndsOnAnnouncedLoss(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfs  int // consecutive frames the first frame announces
	}{{"gap in the middle", 20}, {"last frame after the gap", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tr := &dropScript{items: make(chan dropItem, 64), closed: make(chan struct{})}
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
				length := 6 + 7*tc.cfs
				msg := make([]byte, 6+7*36)
				for i := range msg {
					msg[i] = byte(i)
				}
				frame := func(data ...byte) canbus.Frame {
					f, _ := canbus.NewStandard(0x7E8, data)
					return f
				}
				tr.items <- dropItem{f: frame(append([]byte{0x10, byte(length)}, msg[0:6]...)...)}
				var drops uint64
				for k := 1; k <= 36; k++ {
					if k >= 2 && k <= 17 {
						drops++ // consecutive frames 2 to 17 lost in the transport
						continue
					}
					off := 6 + 7*(k-1)
					tr.items <- dropItem{f: frame(append([]byte{0x20 | byte(k&0x0F)}, msg[off:off+7]...)...), drops: drops}
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				got, err := c.Receive(ctx)
				if err == nil {
					t.Fatalf("16 frames were lost and announced, and Receive returned a %d-byte message as a success (equal to the one sent: %v)",
						len(got), bytes.Equal(got, msg[:length]))
				}
				if !errors.Is(err, ErrSequence) {
					t.Errorf("Receive: %v, want ErrSequence", err)
				}
				// The connection goes on: the next message arrives whole.
				tr.items <- dropItem{f: frame(0x02, 0xAA, 0xBB), drops: drops}
				if got, err := c.Receive(ctx); err != nil || !bytes.Equal(got, []byte{0xAA, 0xBB}) {
					t.Errorf("next message: % X, %v", got, err)
				}
			})
		})
	}
}
