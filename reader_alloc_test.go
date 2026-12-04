// SPDX-License-Identifier: MIT

package canbus_test

import (
	"context"
	"testing"

	"github.com/otfabric/go-canbus"
)

// chanTransport is a Transport whose Receive takes frames from a channel:
// it allocates nothing, so an allocation count over Receive measures the
// bus reader alone.
type chanTransport struct {
	in   chan canbus.Frame
	done chan struct{}
}

func newChanTransport() *chanTransport {
	return &chanTransport{in: make(chan canbus.Frame), done: make(chan struct{})}
}

func (t *chanTransport) Send(context.Context, *canbus.Frame) error { return nil }

func (t *chanTransport) Receive(ctx context.Context, f *canbus.Frame) error {
	select {
	case *f = <-t.in:
		return nil
	case <-ctx.Done():
		return canbus.ErrClosed
	case <-t.done:
		return canbus.ErrClosed
	}
}

func (t *chanTransport) Close() error { close(t.done); return nil }

// countMetrics counts the frames and queue reports it sees.
type countMetrics struct {
	canbus.NopMetrics
	frames, queued int
}

func (m *countMetrics) OnFrameReceived(string, *canbus.Frame) { m.frames++ }
func (m *countMetrics) OnQueue(string, int, int)              { m.queued++ }

// TestReaderAllocations (C12): the bus reader receives a frame, delivers it
// to two subscriptions and reports it without allocating, with no Metrics
// configured and with Metrics that are then guarded.
func TestReaderAllocations(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []canbus.Option
	}{
		{"no metrics", nil},
		{"guarded metrics", []canbus.Option{canbus.WithMetrics(&countMetrics{})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := newChanTransport()
			b, err := canbus.NewBus(tr, tc.opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			s1, _ := b.Subscribe()
			s2, _ := b.Subscribe(canbus.WithOverflow(canbus.DropOldest), canbus.WithQueueSize(1))
			f, _ := canbus.NewStandard(0x123, []byte{1, 2, 3, 4, 5, 6, 7, 8})
			ctx := context.Background()
			round := func() {
				tr.in <- f
				if _, err := s1.Receive(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := s2.Receive(ctx); err != nil {
					t.Fatal(err)
				}
			}
			round() // warm up: the reader's buffers
			if allocs := testing.AllocsPerRun(200, round); allocs != 0 {
				t.Errorf("%v allocations per frame on the reader path, want 0", allocs)
			}
		})
	}
}
