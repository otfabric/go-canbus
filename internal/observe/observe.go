// SPDX-License-Identifier: MIT

// Package observe keeps application code off the library's protocol
// goroutines. Observations (calls into Metrics, log records) go through a
// bounded queue to one goroutine of their own ([Lane]); a full queue drops
// the observation and counts it. Calls into code the library waits for
// (a transport) are marked ([Call]) so that a bounded Close can stop
// waiting for them and count them as abandoned until they return.
package observe

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Execution states of a [Call] and of a [Lane]'s goroutine.
const (
	idle      int32 = iota // in library code
	inside                 // in application code
	abandoned              // in application code, which Close stopped waiting for
	stopped                // no further application code runs
)

// Abandonment counts the calls into application code that a bounded Close
// stopped waiting for: a gauge of those that have not returned yet and a
// cumulative total of every one ever abandoned.
type Abandonment struct {
	now   atomic.Int64  // abandoned and not returned yet
	total atomic.Uint64 // abandoned, ever
}

// begin counts a call that was just abandoned. The total is raised first,
// so a reader that loads Now before Total never sees Now above Total.
func (a *Abandonment) begin() {
	a.total.Add(1)
	a.now.Add(1)
}

// end counts an abandoned call that returned.
func (a *Abandonment) end() { a.now.Add(-1) }

// Now returns the number of abandoned calls that have not returned yet.
func (a *Abandonment) Now() uint64 {
	if n := a.now.Load(); n > 0 { // an end may briefly precede its begin
		return uint64(n)
	}
	return 0
}

// Total returns the number of calls abandoned so far; it never decreases.
func (a *Abandonment) Total() uint64 { return a.total.Load() }

// Call accounts for one goroutine of the library that calls application
// code the library may stop waiting for. Enter before the call, Leave
// after it; Abandon from Close.
type Call struct {
	state atomic.Int32
	count *Abandonment
}

// NewCall returns a Call that counts abandonment in a.
func NewCall(a *Abandonment) *Call { return &Call{count: a} }

// Enter marks the goroutine as in application code. It reports false when
// the call must not be made (Abandon or Stop came first).
func (c *Call) Enter() bool { return c.state.CompareAndSwap(idle, inside) }

// Leave marks the goroutine as back in library code. It reports false when
// Close abandoned the call meanwhile: the abandonment is then accounted for
// as ended, and the goroutine must make no further call.
func (c *Call) Leave() bool {
	if c.state.CompareAndSwap(inside, idle) {
		return true
	}
	if c.state.CompareAndSwap(abandoned, stopped) {
		c.count.end()
	}
	return false
}

// Abandon stops the goroutine from making further calls. When it is in
// application code it counts as abandoned until it leaves, and Abandon
// reports true.
func (c *Call) Abandon() bool {
	for {
		switch s := c.state.Load(); s {
		case idle:
			if c.state.CompareAndSwap(idle, stopped) {
				return false
			}
		case inside:
			if c.state.CompareAndSwap(inside, abandoned) {
				c.count.begin()
				return true
			}
		default:
			return s == abandoned
		}
	}
}

// Stopped reports whether Abandon was called.
func (c *Call) Stopped() bool { return c.state.Load() >= abandoned }

// Grace is the least time a bounded Close gives each of its steps after
// the first, also when an earlier step spent the whole close timeout: a
// call that returns at once is then not counted as abandoned.
const Grace = 50 * time.Millisecond

// StepDeadline returns the deadline of a later step of a Close bounded by
// deadline: deadline, or [Grace] from now when less is left. spent reports
// that deadline had passed when the step started, so the step was waited
// for only during the grace.
func StepDeadline(deadline time.Time) (step time.Time, spent bool) {
	now := time.Now()
	if g := now.Add(Grace); g.After(deadline) {
		return g, !now.Before(deadline)
	}
	return deadline, false
}

// testHookBeforeAbandon, when set, runs in [Run] after the deadline passed
// and before the call is abandoned.
var testHookBeforeAbandon func()

// PanicError is the result [Run] gives for an f that panicked. Its
// message formats the panic value only when asked, on the asking
// goroutine.
type PanicError struct {
	Op    string // what panicked, set by the caller of Run; "" for f
	Value any    // the value f panicked with
}

func (e *PanicError) Error() string {
	if e.Op == "" {
		return fmt.Sprintf("panic: %v", e.Value)
	}
	return fmt.Sprintf("%s panicked: %v", e.Op, e.Value)
}

// Run calls f on a goroutine of its own and waits for it until deadline.
// It returns f's result and true, or, when f has not returned by then,
// false: f is abandoned and counted in a. A runtime.Goexit in f gives the
// result exited; a panic in f is recovered and gives a [*PanicError], also
// after f was abandoned (the result is then discarded).
func Run(a *Abandonment, deadline time.Time, exited error, f func() error) (error, bool) {
	call := NewCall(a)
	call.Enter()
	res := make(chan error, 1)
	go func() {
		v := exited
		defer func() {
			if p := recover(); p != nil {
				v = &PanicError{Value: p}
			}
			call.Leave()
			res <- v
		}()
		v = f()
	}()
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	select {
	case v := <-res:
		return v, true
	case <-t.C:
	}
	if testHookBeforeAbandon != nil {
		testHookBeforeAbandon()
	}
	if call.Abandon() {
		return nil, false
	}
	return <-res, true // f returned meanwhile
}

// Lane delivers observations of type T to application code on a goroutine
// of its own, in the order they were pushed. Its queue holds at most a
// fixed number; an observation that does not fit is dropped and counted.
// An observation may carry a payload, copied into storage the lane owns
// and reuses, so pushing allocates nothing once the queue's storage has
// grown.
type Lane[T any] struct {
	deliver func(v *T, payload []byte)
	mu      sync.Mutex
	buf     []T
	data    [][]byte
	head, n int
	closed  bool
	running bool // the goroutine was started
	idle    bool // the goroutine waits for work (queue empty, nothing in flight)
	wake    chan struct{}
	drained chan struct{} // closed by the goroutine when closed is set and it is idle

	dropped atomic.Uint64
	call    Call

	cur     T      // the observation being delivered (the goroutine's)
	payload []byte // its payload (the goroutine's)
}

// NewLane returns a lane of capacity size that calls deliver for each
// observation; abandonment at Close is counted in a. The goroutine starts
// with the first Push.
func NewLane[T any](size int, a *Abandonment, deliver func(v *T, payload []byte)) *Lane[T] {
	return &Lane[T]{deliver: deliver, buf: make([]T, size), data: make([][]byte, size),
		wake: make(chan struct{}, 1), drained: make(chan struct{}), call: Call{count: a}, idle: true}
}

// Push queues v with a copy of payload. It reports false when the queue is
// full or the lane closed: v is dropped and counted.
func (l *Lane[T]) Push(v T, payload []byte) bool { return l.PushKeep(v, payload, 0) }

// PushKeep is Push for an observation that must leave keep places of the
// queue free, for the others.
func (l *Lane[T]) PushKeep(v T, payload []byte, keep int) bool {
	l.mu.Lock()
	if l.closed || l.n >= len(l.buf)-keep {
		l.mu.Unlock()
		l.dropped.Add(1)
		return false
	}
	i := (l.head + l.n) % len(l.buf)
	l.buf[i] = v
	l.data[i] = append(l.data[i][:0], payload...)
	l.n++
	start := !l.running
	l.running = true
	l.mu.Unlock()
	if start {
		go l.run()
	}
	select {
	case l.wake <- struct{}{}:
	default:
	}
	return true
}

// Dropped returns the number of observations dropped so far.
func (l *Lane[T]) Dropped() uint64 { return l.dropped.Load() }

// pop takes the oldest observation into l.cur and l.payload. It reports
// false when the queue is empty; then, once the lane is closed, it closes
// drained.
func (l *Lane[T]) pop() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n == 0 {
		if !l.idle {
			l.idle = true
			if l.closed {
				close(l.drained)
			}
		}
		return false
	}
	l.idle = false
	var zero T
	l.cur, l.buf[l.head] = l.buf[l.head], zero // nothing kept alive by the queue
	l.payload, l.data[l.head] = l.data[l.head], l.payload[:0]
	l.head = (l.head + 1) % len(l.buf)
	l.n--
	return true
}

// run is the lane's goroutine. Application code it calls may end it with
// runtime.Goexit: a new goroutine then goes on with the next observation,
// unless Close abandoned the lane meanwhile.
func (l *Lane[T]) run() {
	returned := false
	defer func() {
		if !returned && l.call.Leave() {
			go l.run()
		}
	}()
	l.loop()
	returned = true
}

func (l *Lane[T]) loop() {
	for {
		if !l.pop() {
			<-l.wake
			l.mu.Lock()
			done := l.closed && l.n == 0
			l.mu.Unlock()
			if done && l.call.Stopped() {
				return
			}
			continue
		}
		if !l.call.Enter() {
			l.dropped.Add(1) // taken from the queue after Close gave up
			return
		}
		l.deliver(&l.cur, l.payload)
		if !l.call.Leave() {
			return
		}
	}
}

// Close stops accepting observations and waits until those queued have
// been delivered or until deadline. It then stops the goroutine: the
// observations still queued are dropped and counted, and a call still in
// application code is abandoned (in the gauge until it returns, and in the
// total).
// Close reports whether everything was delivered. It is called once.
func (l *Lane[T]) Close(deadline time.Time) bool {
	l.mu.Lock()
	l.closed = true
	wait := l.running && (l.n > 0 || !l.idle)
	l.mu.Unlock()
	if wait {
		select {
		case l.wake <- struct{}{}:
		default:
		}
		t := time.NewTimer(time.Until(deadline))
		select {
		case <-l.drained:
		case <-t.C:
		}
		t.Stop()
	}
	abandonedCall := l.call.Abandon()
	l.mu.Lock()
	lost := l.n
	for l.n > 0 {
		var zero T
		l.buf[l.head] = zero
		l.head = (l.head + 1) % len(l.buf)
		l.n--
	}
	l.mu.Unlock()
	l.dropped.Add(uint64(lost))
	select {
	case l.wake <- struct{}{}: // an idle goroutine ends
	default:
	}
	return lost == 0 && !abandonedCall
}
