// SPDX-License-Identifier: MIT

package canbus_test

import (
	"context"
	"testing"
	"testing/synctest"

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

// TestFramesAnnouncesLossOnTheNextFrameQueued: a consumer of Frames reads
// the frames as queued, so under DropOldest a loss is announced on the
// next frame queued after it; every lost frame is announced once, also
// those discarded before Frames was called.
func TestFramesAnnouncesLossOnTheNextFrameQueued(t *testing.T) {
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
		ch := s.Frames()
		tr.frame(t, 4) // 2 discarded
		synctest.Wait()
		var total uint64
		var ids []canbus.ID
		for range 2 {
			f := <-ch
			ids = append(ids, f.ID)
			total += f.LostBefore
		}
		if ids[0] != 3 || ids[1] != 4 || total != 2 || s.Dropped() != 2 {
			t.Errorf("frames %v announce %d lost, Dropped %d; want 3 and 4 announcing 2", ids, total, s.Dropped())
		}
	})
}
