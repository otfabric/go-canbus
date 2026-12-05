// SPDX-License-Identifier: MIT

package canbus_test

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
)

// TestDropOldestAnnouncesLossOnTheNextFrame: under DropOldest a full queue
// discards its oldest frames. The receive methods announce each loss on
// the frame that follows it: with frames 1 to 5 into a queue of 2, frames
// 1 to 3 are lost before frame 4, which says so, and frame 5 follows frame
// 4 without loss. The same holds for a subscription opened WithXL.
func TestDropOldestAnnouncesLossOnTheNextFrame(t *testing.T) {
	for _, xl := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			tr := newScriptTransport()
			b, err := canbus.NewBus(tr)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			opts := []canbus.SubscribeOption{canbus.WithQueueSize(2)} // DropOldest, the default
			if xl {
				opts = append(opts, canbus.WithXL())
			}
			s, _ := b.Subscribe(opts...)
			for id := canbus.ID(1); id <= 5; id++ {
				tr.frame(t, id)
			}
			synctest.Wait()
			want := []struct {
				id   canbus.ID
				lost uint64
			}{{4, 3}, {5, 0}}
			for _, w := range want {
				var f canbus.Frame
				var x canbus.XLFrame
				if _, err := s.ReceiveAny(context.Background(), &f, &x); err != nil {
					t.Fatal(err)
				}
				if f.ID != w.id || f.LostBefore != w.lost {
					t.Errorf("XL %v: frame %d reports LostBefore %d; want frame %d with %d (the frames discarded come before the frame that follows them)",
						xl, f.ID, f.LostBefore, w.id, w.lost)
				}
			}
			if s.Dropped() != 3 {
				t.Errorf("Dropped %d, want 3", s.Dropped())
			}
			// A receive that waits gets the next frame with the losses
			// before it.
			got := make(chan canbus.Frame, 1)
			go func() {
				var f canbus.Frame
				var x canbus.XLFrame
				_, _ = s.ReceiveAny(context.Background(), &f, &x)
				got <- f
			}()
			synctest.Wait()
			tr.frame(t, 6)
			if f := <-got; f.ID != 6 || f.LostBefore != 0 {
				t.Errorf("XL %v: waiting receive got frame %d with LostBefore %d", xl, f.ID, f.LostBefore)
			}
		})
	}
}

// TestFramesFlushesFullQueue: once Frames was called a full DropOldest
// queue is discarded whole, also on consecutive overflows; every frame
// discarded is counted and announced on the next frame read, those lost
// before Frames was called included, on the frame then at the head.
func TestFramesFlushesFullQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := newScriptTransport()
		b, err := canbus.NewBus(tr)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		s, _ := b.Subscribe(canbus.WithQueueSize(2))
		for id := canbus.ID(1); id <= 3; id++ { // 1 discarded before Frames
			tr.frame(t, id)
		}
		synctest.Wait()
		ch := s.Frames() //nolint:staticcheck // SA1019: the deprecated Frames is under test
		if f := <-ch; f.ID != 2 || f.LostBefore != 1 {
			t.Errorf("head after Frames: frame %d announcing %d, want 2 announcing 1", f.ID, f.LostBefore)
		}
		// Queue [3]; 4 fills it; 5 flushes 3 and 4; 6 fills it; 7 flushes
		// 5 and 6 (consecutive overflows).
		for id := canbus.ID(4); id <= 7; id++ {
			tr.frame(t, id)
		}
		synctest.Wait()
		if n := len(ch); n != 1 {
			t.Fatalf("%d frames queued, want 1", n)
		}
		if f := <-ch; f.ID != 7 || f.LostBefore != 4 {
			t.Errorf("frame %d announcing %d, want 7 announcing 4", f.ID, f.LostBefore)
		}
		if s.Dropped() != 5 || b.Stats().Dropped != 5 || s.Received() != 7 {
			t.Errorf("Dropped %d, Stats.Dropped %d, Received %d; want 5, 5, 7", s.Dropped(), b.Stats().Dropped, s.Received())
		}
	})
}

// xlScript is an application XLTransport whose ReceiveAny returns the
// frames the test queues, of either kind.
type xlScript struct {
	items  chan xlItem
	closed chan struct{}
	once   sync.Once
}

type xlItem struct {
	f  canbus.Frame
	x  canbus.XLFrame
	xl bool
}

func newXLScript() *xlScript {
	return &xlScript{items: make(chan xlItem, 16), closed: make(chan struct{})}
}

func (s *xlScript) Send(context.Context, *canbus.Frame) error     { return nil }
func (s *xlScript) SendXL(context.Context, *canbus.XLFrame) error { return nil }

func (s *xlScript) ReceiveAny(ctx context.Context, f *canbus.Frame, x *canbus.XLFrame) (bool, error) {
	select {
	case it := <-s.items:
		if it.xl {
			*x = it.x
		} else {
			*f = it.f
		}
		return it.xl, nil
	case <-ctx.Done():
		return false, ctx.Err()
	case <-s.closed:
		return false, canbus.ErrClosed
	}
}

func (s *xlScript) Receive(ctx context.Context, f *canbus.Frame) error {
	for {
		var x canbus.XLFrame
		xl, err := s.ReceiveAny(ctx, f, &x)
		if err != nil || !xl {
			return err
		}
	}
}

func (s *xlScript) Close() error { s.once.Do(func() { close(s.closed) }); return nil }

func (s *xlScript) frame(n int, xl bool) {
	if xl {
		s.items <- xlItem{xl: true, x: canbus.XLFrame{Priority: uint16(n), SDT: 1, Data: []byte{byte(n)}}}
		return
	}
	f, _ := canbus.NewStandard(canbus.ID(n), []byte{byte(n)})
	s.items <- xlItem{f: f}
}

// TestSkippedFrameKeepsLossAnnouncement: on a subscription opened WithXL,
// Receive skips CAN XL frames and ReceiveXL skips CAN frames. A loss
// announced on a skipped frame moves to the frame returned: one frame of
// the reader's kind, then two of the other kind, into a queue of 2
// (DropOldest) lose the first; the next frame of the reader's kind says
// so.
func TestSkippedFrameKeepsLossAnnouncement(t *testing.T) {
	for _, xlReader := range []bool{true, false} {
		name := "Receive"
		if xlReader {
			name = "ReceiveXL"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tr := newXLScript()
				b, err := canbus.NewBus(tr)
				if err != nil {
					t.Fatal(err)
				}
				defer b.Close()
				s, _ := b.Subscribe(canbus.WithXL(), canbus.WithQueueSize(2)) // DropOldest
				tr.frame(1, xlReader)
				tr.frame(2, !xlReader)
				tr.frame(3, !xlReader)
				synctest.Wait()
				type got struct {
					lost uint64
					err  error
				}
				res := make(chan got, 1)
				go func() {
					if xlReader {
						x, err := s.ReceiveXL(context.Background())
						res <- got{x.LostBefore, err}
					} else {
						f, err := s.Receive(context.Background())
						res <- got{f.LostBefore, err}
					}
				}()
				synctest.Wait()
				tr.frame(4, xlReader)
				r := <-res
				if r.err != nil {
					t.Fatal(r.err)
				}
				if s.Dropped() != 1 || r.lost != 1 {
					t.Errorf("%s: frame 1 of its kind was discarded (Dropped %d) and the next frame it returns reports LostBefore %d, want 1",
						name, s.Dropped(), r.lost)
				}
			})
		})
	}
}

// TestSkippedLossKeptAcrossEndedReceive: a receive that skipped a frame
// carrying a loss and then ends with its context's error keeps the loss
// for the next frame it returns.
func TestSkippedLossKeptAcrossEndedReceive(t *testing.T) {
	for _, xlReader := range []bool{true, false} {
		name := "Receive"
		if xlReader {
			name = "ReceiveXL"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tr := newXLScript()
				b, err := canbus.NewBus(tr)
				if err != nil {
					t.Fatal(err)
				}
				defer b.Close()
				s, _ := b.Subscribe(canbus.WithXL(), canbus.WithQueueSize(2)) // DropOldest
				tr.frame(1, xlReader)
				tr.frame(2, !xlReader)
				tr.frame(3, !xlReader)
				synctest.Wait()
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				var lost uint64
				if xlReader {
					_, err = s.ReceiveXL(ctx)
				} else {
					_, err = s.Receive(ctx)
				}
				cancel()
				if err == nil {
					t.Fatal("a receive with nothing of its kind queued returned a frame")
				}
				tr.frame(4, xlReader)
				if xlReader {
					var x canbus.XLFrame
					x, err = s.ReceiveXL(context.Background())
					lost = x.LostBefore
				} else {
					var f canbus.Frame
					f, err = s.Receive(context.Background())
					lost = f.LostBefore
				}
				if err != nil || lost != 1 {
					t.Errorf("XL reader %v: the frame after an ended receive reports LostBefore %d (%v), want 1", xlReader, lost, err)
				}
			})
		})
	}
}
