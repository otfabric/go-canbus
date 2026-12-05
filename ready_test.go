// SPDX-License-Identifier: MIT

package canbus_test

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/otfabric/go-canbus"
)

// newScriptBus returns a bus on a script transport and a DropOldest
// subscription with a queue of n.
func newScriptBus(t *testing.T, n int, opts ...canbus.SubscribeOption) (*scriptTransport, *canbus.Bus, *canbus.Subscription) {
	t.Helper()
	tr := newScriptTransport()
	b, err := canbus.NewBus(tr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	s, err := b.Subscribe(append([]canbus.SubscribeOption{canbus.WithQueueSize(n)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return tr, b, s
}

// TestTryReceiveAnnouncesLossOnTheFollowingFrame: under DropOldest a full
// queue keeps its newest frames, also on consecutive overflows, and
// TryReceive announces each loss on the frame that follows it: frames 1
// to 4 are lost before frame 5, and frame 6 follows frame 5 without loss.
func TestTryReceiveAnnouncesLossOnTheFollowingFrame(t *testing.T) {
	for _, xl := range []bool{false, true} {
		t.Run(map[bool]string{false: "classic", true: "WithXL"}[xl], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var opts []canbus.SubscribeOption
				if xl {
					opts = append(opts, canbus.WithXL())
				}
				tr, b, s := newScriptBus(t, 2, opts...)
				for id := canbus.ID(1); id <= 6; id++ {
					tr.frame(t, id)
				}
				synctest.Wait()
				want := []struct {
					id   canbus.ID
					lost uint64
				}{{5, 4}, {6, 0}}
				for _, w := range want {
					f, ok := s.TryReceive()
					if !ok || f.ID != w.id || f.LostBefore != w.lost {
						t.Fatalf("TryReceive: frame %d announcing %d (%v), want %d announcing %d", f.ID, f.LostBefore, ok, w.id, w.lost)
					}
				}
				if f, ok := s.TryReceive(); ok {
					t.Fatalf("TryReceive on an empty queue: frame %d", f.ID)
				}
				if s.Dropped() != 4 || b.Stats().Dropped != 4 {
					t.Errorf("Dropped %d, Stats.Dropped %d, want 4", s.Dropped(), b.Stats().Dropped)
				}
				tr.frame(t, 7) // no loss since frame 6
				synctest.Wait()
				if f, ok := s.TryReceive(); !ok || f.ID != 7 || f.LostBefore != 0 {
					t.Errorf("frame %d announcing %d (%v), want 7 announcing 0", f.ID, f.LostBefore, ok)
				}
			})
		})
	}
}

// TestReadyWakesWhileFramesAreQueued: a consumer that takes one frame per
// value from Ready is woken again while frames remain queued, so it takes
// every frame queued in one burst.
func TestReadyWakesWhileFramesAreQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, _, s := newScriptBus(t, 8)
		var mu sync.Mutex
		var got []canbus.ID
		quit := make(chan struct{})
		go func() {
			for {
				select {
				case <-s.Ready():
					if f, ok := s.TryReceive(); ok {
						mu.Lock()
						got = append(got, f.ID)
						mu.Unlock()
					}
				case <-quit:
					return
				}
			}
		}()
		synctest.Wait()
		for id := canbus.ID(1); id <= 3; id++ {
			tr.frame(t, id)
		}
		synctest.Wait()
		mu.Lock()
		n := len(got)
		mu.Unlock()
		close(quit)
		if n != 3 {
			t.Errorf("one frame per Ready value: %d of 3 frames taken", n)
		}
	})
}

// TestTryReceiveAfterDone: once the bus ended, TryReceive returns the
// frames still queued, the first announcing the frames DropOldest
// discarded before it, and then reports false; Ready stays open.
func TestTryReceiveAfterDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, b, s := newScriptBus(t, 2)
		for id := canbus.ID(1); id <= 6; id++ {
			tr.frame(t, id)
		}
		synctest.Wait()
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
		<-s.Done()
		var total uint64
		var ids []canbus.ID
		for f, ok := s.TryReceive(); ok; f, ok = s.TryReceive() {
			ids = append(ids, f.ID)
			total += f.LostBefore
		}
		if len(ids) != 2 || ids[0] != 5 || ids[1] != 6 || total != 4 || s.Dropped() != 4 {
			t.Errorf("after Done: frames %v announcing %d, Dropped %d; want 5 and 6 announcing 4", ids, total, s.Dropped())
		}
		select {
		case <-s.Ready():
		default:
		}
		select {
		case <-s.Ready():
			t.Error("Ready has a value with nothing queued after the end")
		default:
		}
	})
}

// TestConcurrentReceiveTakesEachFrameOnce: receivers on several goroutines
// (Receive, and TryReceive after Ready) take each frame once, and the
// frames they take announce every frame lost (stress, for -race).
func TestConcurrentReceiveTakesEachFrameOnce(t *testing.T) {
	tr, b, s := newScriptBus(t, 4)
	const frames = 2000
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	seen := make(map[canbus.ID]int)
	var announced uint64
	record := func(f canbus.Frame) {
		mu.Lock()
		seen[f.ID]++
		announced += f.LostBefore
		mu.Unlock()
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			for {
				f, err := s.Receive(ctx)
				if err != nil {
					return
				}
				record(f)
			}
		})
		wg.Go(func() {
			for {
				select {
				case <-s.Ready():
					for f, ok := s.TryReceive(); ok; f, ok = s.TryReceive() {
						record(f)
					}
				case <-s.Done():
					for f, ok := s.TryReceive(); ok; f, ok = s.TryReceive() {
						record(f)
					}
					return
				}
			}
		})
	}
	for i := range frames {
		tr.frame(t, canbus.ID(1+i)) // standard IDs, each once
	}
	waitFor(t, func() bool { return s.Received() == frames })
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	var taken uint64
	for id, n := range seen {
		taken += uint64(n)
		if n != 1 {
			t.Errorf("frame %d taken %d times", id, n)
		}
	}
	if taken+s.Dropped() != frames || announced != s.Dropped() {
		t.Errorf("taken %d, Dropped %d, announced %d; want taken+Dropped %d and announced = Dropped", taken, s.Dropped(), announced, frames)
	}
}

// TestTryReceiveKeepsLossOfSkippedFrames: on a subscription opened
// WithXL, TryReceive skips CAN XL frames; a loss announced on one moves to
// the next CAN or CAN FD frame it returns, also across a TryReceive that
// found only CAN XL frames.
func TestTryReceiveKeepsLossOfSkippedFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := newXLScript()
		b, err := canbus.NewBus(tr)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		s, _ := b.Subscribe(canbus.WithXL(), canbus.WithQueueSize(2)) // DropOldest
		tr.frame(1, false)
		tr.frame(2, true)
		tr.frame(3, true) // discards frame 1
		synctest.Wait()
		if f, ok := s.TryReceive(); ok {
			t.Fatalf("TryReceive returned frame %d; only CAN XL frames were queued", f.ID)
		}
		tr.frame(4, false)
		synctest.Wait()
		if f, ok := s.TryReceive(); !ok || f.ID != 4 || f.LostBefore != 1 || s.Dropped() != 1 {
			t.Errorf("frame %d announcing %d (%v), Dropped %d; want 4 announcing 1", f.ID, f.LostBefore, ok, s.Dropped())
		}
	})
}
