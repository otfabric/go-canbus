// SPDX-License-Identifier: MIT

package observe

import (
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestCall: the states of a Call and its abandonment count.
func TestCall(t *testing.T) {
	var gauge Abandonment
	c := NewCall(&gauge)
	if !c.Enter() || !c.Leave() || c.Stopped() {
		t.Fatal("enter and leave")
	}
	// Abandoned while inside: counted until it leaves.
	c.Enter()
	if !c.Abandon() || gauge.Now() != 1 || !c.Stopped() {
		t.Fatalf("abandon inside: gauge %d", gauge.Now())
	}
	if !c.Abandon() || gauge.Now() != 1 {
		t.Fatal("a second Abandon counts again")
	}
	if c.Leave() || gauge.Now() != 0 || gauge.Total() != 1 {
		t.Fatalf("leave after abandon: gauge %d, total %d", gauge.Now(), gauge.Total())
	}
	if c.Enter() || c.Abandon() || c.Leave() || gauge.Now() != 0 {
		t.Fatal("after the abandoned call left")
	}
	// Abandoned while idle: no count, no further call.
	d := NewCall(&gauge)
	if d.Abandon() || d.Enter() || !d.Stopped() || gauge.Now() != 0 || gauge.Total() != 1 {
		t.Fatal("abandon idle")
	}
}

// TestLaneOrderAndPayload: observations arrive in order with their own
// copy of the payload.
func TestLaneOrderAndPayload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gauge Abandonment
		var got []int
		var payloads []string
		l := NewLane(4, &gauge, func(v *int, p []byte) {
			got = append(got, *v)
			payloads = append(payloads, string(p))
		})
		buf := []byte("a")
		for i := range 3 {
			buf[0] = byte('a' + i)
			if !l.Push(i, buf) {
				t.Fatal("push")
			}
		}
		synctest.Wait()
		if !l.Close(time.Now().Add(time.Second)) {
			t.Fatal("Close did not deliver everything")
		}
		if len(got) != 3 || got[2] != 2 || payloads[0] != "a" || payloads[2] != "c" || l.Dropped() != 0 {
			t.Fatalf("got %v %v, dropped %d", got, payloads, l.Dropped())
		}
		if l.Push(9, nil) || l.Dropped() != 1 {
			t.Fatal("push after Close")
		}
	})
}

// TestLaneCloseNeverStarted: a lane nothing was pushed to closes at once.
func TestLaneCloseNeverStarted(t *testing.T) {
	var gauge Abandonment
	l := NewLane(1, &gauge, func(*int, []byte) { t.Error("called") })
	if !l.Close(time.Now()) {
		t.Fatal("Close")
	}
}

// TestLaneFullAndAbandon: while a call blocks, observations beyond the
// capacity are dropped; Close gives up at its deadline, drops what is
// queued and counts the call as abandoned until it returns; no call
// starts after Close.
func TestLaneFullAndAbandon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gauge Abandonment
		release := make(chan struct{})
		var calls atomic.Int32
		l := NewLane(2, &gauge, func(v *int, _ []byte) {
			calls.Add(1)
			if *v == 0 {
				<-release
			}
		})
		l.Push(0, nil)
		synctest.Wait() // 0 is being delivered
		l.Push(1, nil)
		l.Push(2, nil)
		if l.Push(3, nil) || l.Dropped() != 1 {
			t.Fatalf("full queue: dropped %d", l.Dropped())
		}
		start := time.Now()
		if l.Close(start.Add(time.Second)) {
			t.Fatal("Close reported everything delivered")
		}
		if time.Since(start) != time.Second || gauge.Now() != 1 || l.Dropped() != 3 {
			t.Fatalf("after Close: gauge %d, dropped %d", gauge.Now(), l.Dropped())
		}
		close(release)
		synctest.Wait()
		if gauge.Now() != 0 || calls.Load() != 1 {
			t.Fatalf("after the call returned: gauge %d, calls %d", gauge.Now(), calls.Load())
		}
	})
}

// TestLaneGoexit: a call that ends its goroutine with runtime.Goexit is
// followed by the next observation on a new goroutine; one that does so
// after Close abandoned it ends the lane.
func TestLaneGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gauge Abandonment
		var got []int
		release := make(chan struct{})
		l := NewLane(4, &gauge, func(v *int, _ []byte) {
			got = append(got, *v)
			switch *v {
			case 0:
				runtime.Goexit()
			case 2:
				<-release
				runtime.Goexit()
			}
		})
		l.Push(0, nil)
		l.Push(1, nil)
		synctest.Wait()
		if len(got) != 2 || got[1] != 1 {
			t.Fatalf("after a Goexit: %v", got)
		}
		l.Push(2, nil)
		synctest.Wait()
		l.Close(time.Now().Add(time.Millisecond))
		if gauge.Now() != 1 {
			t.Fatalf("gauge %d", gauge.Now())
		}
		close(release)
		synctest.Wait()
		if gauge.Now() != 0 || len(got) != 3 {
			t.Fatalf("after the abandoned Goexit: gauge %d, %v", gauge.Now(), got)
		}
	})
}

// TestLaneCloseRace: an observation taken from the queue after Close gave
// up is not delivered, and is counted.
func TestLaneCloseRace(t *testing.T) {
	var gauge Abandonment
	l := NewLane(2, &gauge, func(*int, []byte) { t.Error("delivered after Close") })
	l.mu.Lock()
	l.running = true // as if the goroutine were about to take it
	l.buf[0], l.n = 7, 1
	l.idle = false
	l.mu.Unlock()
	l.call.Abandon() // Close gave up while it was in library code
	done := make(chan struct{})
	go func() { l.loop(); close(done) }()
	<-done
	if l.Dropped() != 1 {
		t.Fatalf("dropped %d", l.Dropped())
	}
}

// TestLaneCloseDrains: Close waits for the call in progress and for the
// observations queued behind it when they finish before its deadline.
func TestLaneCloseDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gauge Abandonment
		release := make(chan struct{})
		var got []int
		l := NewLane(4, &gauge, func(v *int, _ []byte) {
			if *v == 0 {
				<-release
			}
			got = append(got, *v)
		})
		l.Push(0, nil)
		l.Push(1, nil)
		synctest.Wait()
		res := make(chan bool)
		go func() { res <- l.Close(time.Now().Add(time.Hour)) }()
		synctest.Wait()
		close(release)
		if !<-res || len(got) != 2 || gauge.Now() != 0 || l.Dropped() != 0 {
			t.Fatalf("drain: %v, gauge %d, dropped %d", got, gauge.Now(), l.Dropped())
		}
	})
}

// TestRun: a call that returns in time gives its result; one that does
// not is abandoned and counted until it returns; one that ends its
// goroutine gives the exited value.
func TestRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gauge Abandonment
		if v, ok := Run(&gauge, time.Now().Add(time.Second), -1, func() int { return 7 }); !ok || v != 7 {
			t.Fatalf("in time: %d %v", v, ok)
		}
		if v, ok := Run(&gauge, time.Now().Add(time.Second), -1, func() int { runtime.Goexit(); return 0 }); !ok || v != -1 {
			t.Fatalf("Goexit: %d %v", v, ok)
		}
		release := make(chan struct{})
		start := time.Now()
		if _, ok := Run(&gauge, start.Add(time.Second), -1, func() int { <-release; return 1 }); ok || time.Since(start) != time.Second || gauge.Now() != 1 {
			t.Fatalf("abandoned: %v, gauge %d", ok, gauge.Now())
		}
		close(release)
		synctest.Wait()
		if gauge.Now() != 0 || gauge.Total() != 1 {
			t.Fatalf("after it returned: gauge %d, total %d", gauge.Now(), gauge.Total())
		}
	})
}

// TestRunReturnsAtDeadline: a call that returns after the deadline passed
// but before it is abandoned gives its result.
func TestRunReturnsAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gauge Abandonment
		release := make(chan struct{})
		testHookBeforeAbandon = func() { close(release); synctest.Wait() }
		defer func() { testHookBeforeAbandon = nil }()
		if v, ok := Run(&gauge, time.Now().Add(time.Second), -1, func() int { <-release; return 3 }); !ok || v != 3 || gauge.Now() != 0 {
			t.Fatalf("%d %v, gauge %d", v, ok, gauge.Now())
		}
	})
}
