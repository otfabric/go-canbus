// SPDX-License-Identifier: MIT

package virtual_test

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"
)

func stdFrame(t *testing.T, id canbus.ID) *canbus.Frame {
	t.Helper()
	f, err := canbus.NewStandard(id, []byte{1})
	if err != nil {
		t.Fatal(err)
	}
	return &f
}

// TestClockRunsOnSender: Config.Clock runs on the goroutine that sends,
// not on the bus's delivery goroutine: while it blocks for one sender,
// frames of another sender are delivered, and its timestamp is used.
func TestClockRunsOnSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		var blocked atomic.Bool
		var once sync.Once
		vb := virtual.New(virtual.Config{Clock: func() time.Time {
			if blocked.Load() {
				once.Do(func() { <-release })
			}
			return stamp
		}})
		defer vb.Close()
		a, _ := vb.Open()
		b, _ := vb.Open()
		c, _ := vb.Open()
		blocked.Store(true)
		sent := make(chan error, 1)
		go func() { sent <- a.Send(context.Background(), stdFrame(t, 1)) }()
		synctest.Wait()
		blocked.Store(false)
		if err := c.Send(context.Background(), stdFrame(t, 2)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		var f canbus.Frame
		if err := b.Receive(ctx, &f); err != nil || f.ID != 2 || !f.Timestamp.Equal(stamp) {
			t.Errorf("frame while another sender's Clock blocks: %v %v, %v", f.ID, f.Timestamp, err)
		}
		close(release)
		if err := <-sent; err != nil {
			t.Fatal(err)
		}
	})
}

// TestClockGoexitEndsOnlyTheSender: a Clock that calls runtime.Goexit ends
// the sending goroutine; the bus goes on delivering.
func TestClockGoexitEndsOnlyTheSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n atomic.Int32
		vb := virtual.New(virtual.Config{Clock: func() time.Time {
			if n.Add(1) == 1 {
				runtime.Goexit()
			}
			return time.Now()
		}})
		defer vb.Close()
		a, _ := vb.Open()
		b, _ := vb.Open()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = a.Send(context.Background(), stdFrame(t, 1))
		}()
		<-done
		if err := a.Send(context.Background(), stdFrame(t, 2)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		var f canbus.Frame
		if err := b.Receive(ctx, &f); err != nil || f.ID != 2 {
			t.Errorf("frame after a Goexit in Clock: %v, %v", f.ID, err)
		}
	})
}

// TestClockWithDelay: a delayed frame carries the Clock's time plus the
// delay.
func TestClockWithDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		vb := virtual.New(virtual.Config{Clock: func() time.Time { return stamp }})
		defer vb.Close()
		vb.SetFaults(virtual.Faults{Delay: 1, DelayBy: 30 * time.Millisecond})
		a, _ := vb.Open()
		b, _ := vb.Open()
		if err := a.Send(context.Background(), stdFrame(t, 1)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		var f canbus.Frame
		if err := b.Receive(ctx, &f); err != nil || !f.Timestamp.Equal(stamp.Add(30*time.Millisecond)) {
			t.Errorf("delayed frame: %v, %v", f.Timestamp, err)
		}
	})
}
