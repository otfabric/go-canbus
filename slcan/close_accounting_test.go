// SPDX-License-Identifier: MIT

package slcan

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// gate blocks the first call that reaches it until it is opened.
type gate struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
	opened  sync.Once
}

func newGate() *gate { return &gate{entered: make(chan struct{}), release: make(chan struct{})} }

func (g *gate) block() {
	first := false
	g.once.Do(func() { first = true; close(g.entered) })
	if first {
		<-g.release
	}
}

func (g *gate) open() { g.opened.Do(func() { close(g.release) }) }

// appDevice is an application io.ReadWriteCloser. Read returns readErr
// once, then waits until Close. With writeDeadline set it has write
// deadlines; SetWriteDeadline blocks on deadlineGate and Write on
// writeGate when they are set.
type appDevice struct {
	closed       chan struct{}
	once         sync.Once
	readErr      error
	errTaken     atomic.Bool
	deadlineGate *gate
	writeGate    *gate
	writing      atomic.Bool // a Write may block on writeGate
}

func newAppDevice() *appDevice { return &appDevice{closed: make(chan struct{})} }

func (d *appDevice) Read([]byte) (int, error) {
	if d.readErr != nil && d.errTaken.CompareAndSwap(false, true) {
		return 0, d.readErr
	}
	<-d.closed
	return 0, errors.New("device closed")
}

func (d *appDevice) Write(p []byte) (int, error) {
	if d.writeGate != nil && d.writing.Load() {
		d.writeGate.block()
	}
	return len(p), nil
}

func (d *appDevice) Close() error { d.once.Do(func() { close(d.closed) }); return nil }

// deadlineDevice is an appDevice with write deadlines.
type deadlineDevice struct{ *appDevice }

func (d deadlineDevice) SetWriteDeadline(time.Time) error {
	if d.deadlineGate != nil {
		d.deadlineGate.block()
	}
	return nil
}

// blockingTimeout is a read error whose Timeout method blocks on a gate.
type blockingTimeout struct{ g *gate }

func (e blockingTimeout) Error() string { return "read timed out" }
func (e blockingTimeout) Timeout() bool { e.g.block(); return true }

// closeWithin runs Close and reports how long it took, whether it
// returned within d (fake time) and its result.
func closeWithin(c *Conn, d time.Duration) (took time.Duration, ok bool, err error) {
	res := make(chan error, 1)
	start := time.Now()
	go func() { res <- c.Close() }()
	select {
	case err = <-res:
		return time.Since(start), true, err
	case <-time.After(d):
		return d, false, nil
	}
}

// TestC11CloseBoundedWithBlockedWriteDeadline (C11): Close sends the
// closing "C" on a goroutine of its own, the device's SetWriteDeadline
// included. One that does not return holds Close for the closing "C"'s
// 100 ms only; it is counted as abandoned until it returns.
func TestC11CloseBoundedWithBlockedWriteDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		defer g.open()
		dev := deadlineDevice{newAppDevice()}
		c, err := New(dev, Config{})
		if err != nil {
			t.Fatal(err)
		}
		dev.deadlineGate = g
		took, ok, err := closeWithin(c, time.Minute)
		if !ok {
			g.open()
			t.Fatalf("Close has not returned a minute after it started (CloseTimeout %v): it waits for the device's SetWriteDeadline", CloseTimeout)
		}
		if err != nil || took != closeWriteTimeout {
			t.Errorf("Close: %v after %v, want nil after %v", err, took, closeWriteTimeout)
		}
		if st := c.Stats(); st.Abandoned != 1 || st.AbandonedTotal != 1 {
			t.Errorf("after Close: Abandoned %d, AbandonedTotal %d; want 1 and 1", st.Abandoned, st.AbandonedTotal)
		}
		g.open()
		synctest.Wait()
		if st := c.Stats(); st.Abandoned != 0 || st.AbandonedTotal != 1 {
			t.Errorf("after SetWriteDeadline returned: Abandoned %d, AbandonedTotal %d", st.Abandoned, st.AbandonedTotal)
		}
	})
}

// TestCloseWaitsForWriteDeadline: on a device with write deadlines, Close
// waits for a closing "C" whose write ignores its deadline at most until
// CloseTimeout, then counts it as abandoned until it returns. The later
// steps (the device's Close, the reader) each get a grace and return at
// once, so they are not counted: AbandonedTotal is exactly 1.
func TestCloseWaitsForWriteDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		defer g.open()
		dev := deadlineDevice{newAppDevice()}
		c, err := New(dev, Config{})
		if err != nil {
			t.Fatal(err)
		}
		dev.writeGate = g
		dev.writing.Store(true)
		took, ok, err := closeWithin(c, time.Minute)
		if !ok || took != CloseTimeout || err != nil {
			t.Fatalf("Close returned %v after %v (%v), want nil after %v", ok, took, err, CloseTimeout)
		}
		if st := c.Stats(); st.Abandoned != 1 || st.AbandonedTotal != 1 {
			t.Errorf("after Close: Abandoned %d, AbandonedTotal %d; want 1 and 1 (the closing write only)", st.Abandoned, st.AbandonedTotal)
		}
		g.open()
		synctest.Wait()
		if st := c.Stats(); st.Abandoned != 0 || st.AbandonedTotal != 1 {
			t.Errorf("after the write returned: Abandoned %d, AbandonedTotal %d", st.Abandoned, st.AbandonedTotal)
		}
	})
}

// TestC11CloseCountsReaderInReadError (C11): Close while the reader is in
// a method of the device's read error (Timeout) returns at CloseTimeout and
// counts the reader as abandoned until it returns.
func TestC11CloseCountsReaderInReadError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		defer g.open()
		dev := newAppDevice()
		dev.readErr = blockingTimeout{g: g}
		c, err := New(dev, Config{NoCommands: true})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		<-g.entered
		start := time.Now()
		_ = c.Close()
		if d := time.Since(start); d != CloseTimeout {
			t.Errorf("Close took %v, want %v", d, CloseTimeout)
		}
		if st := c.Stats(); st.Abandoned != 1 {
			t.Errorf("Close returned with the reader still in the read error's Timeout: Abandoned %d, want 1", st.Abandoned)
		}
		g.open()
		synctest.Wait()
		if st := c.Stats(); st.Abandoned != 0 {
			t.Errorf("after Timeout returned: Abandoned %d", st.Abandoned)
		}
	})
}

// TestC11AbandonedTotalKeptAfterReturn (C11): a device Read that ignores
// Close is counted in the gauge (Abandoned) until it returns and in the
// cumulative total (AbandonedTotal) for good.
func TestC11AbandonedTotalKeptAfterReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rw := &heldRW{in: make(chan struct{}), release: make(chan struct{})}
		c, err := New(rw, Config{NoCommands: true})
		if err != nil {
			t.Fatal(err)
		}
		<-rw.in
		_ = c.Close()
		if st := c.Stats(); st.Abandoned != 1 || st.AbandonedTotal != 1 {
			t.Fatalf("after Close: Abandoned %d, AbandonedTotal %d; want 1 and 1", st.Abandoned, st.AbandonedTotal)
		}
		close(rw.release)
		synctest.Wait()
		if st := c.Stats(); st.Abandoned != 0 || st.AbandonedTotal != 1 {
			t.Errorf("after the abandoned Read returned: Abandoned %d, AbandonedTotal %d; want 0 and 1 (the total keeps the abandonment)", st.Abandoned, st.AbandonedTotal)
		}
	})
}
