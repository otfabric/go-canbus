// SPDX-License-Identifier: MIT

package slcan

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/internal/isolated"
)

// hookDevice is an application device whose methods run the test's hooks:
// Read runs read first, then waits until Close; SetWriteDeadline runs
// deadline; Close runs closing first.
type hookDevice struct {
	*appDevice
	read, deadline, closing func()
}

func (d *hookDevice) Read(p []byte) (int, error) {
	if d.read != nil {
		d.read()
	}
	return d.appDevice.Read(p)
}

func (d *hookDevice) SetWriteDeadline(time.Time) error {
	if d.deadline != nil {
		d.deadline()
	}
	return nil
}

func (d *hookDevice) Close() error {
	if d.closing != nil {
		d.closing()
	}
	return d.appDevice.Close()
}

// TestC10DeviceReadPanicRecovered (C10): a panic in the device's Read, on
// the Conn's reader, does not end the process: the reader stops, Receive
// reports ErrInterfaceDown naming the panic, and Close returns nil (the
// device is gone) without counting anything as abandoned. The scenario
// runs in a child process first (isolated.Run).
func TestC10DeviceReadPanicRecovered(t *testing.T) {
	isolated.Run(t, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dev := &hookDevice{appDevice: newAppDevice(), read: func() { panic("device Read panics") }}
			c, err := New(dev, Config{NoCommands: true})
			if err != nil {
				t.Fatal(err)
			}
			var f canbus.Frame
			err = c.Receive(context.Background(), &f)
			if !errors.Is(err, canbus.ErrInterfaceDown) || !strings.Contains(err.Error(), "the device panicked in Read: device Read panics") {
				t.Errorf("Receive: %v, want ErrInterfaceDown naming the panic", err)
			}
			if err := c.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
			if st := c.Stats(); st.Abandoned != 0 || st.AbandonedTotal != 0 {
				t.Errorf("Abandoned %d, AbandonedTotal %d; want 0 and 0", st.Abandoned, st.AbandonedTotal)
			}
		})
	})
}

// TestC10DeviceReadGoexitCause (C10): a runtime.Goexit in the device's
// Read ends the reader, and Receive reports ErrInterfaceDown with a
// defined cause.
func TestC10DeviceReadGoexitCause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dev := &hookDevice{appDevice: newAppDevice(), read: runtime.Goexit}
		c, err := New(dev, Config{NoCommands: true})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		var f canbus.Frame
		err = c.Receive(context.Background(), &f)
		if !errors.Is(err, canbus.ErrInterfaceDown) || !strings.Contains(err.Error(), "runtime.Goexit") {
			t.Errorf("Receive: %v, want ErrInterfaceDown naming the runtime.Goexit", err)
		}
	})
}

// TestC10DeviceClosePanicRecovered (C10): Close runs the device's Close
// on a goroutine of its own. A panic there does not end the process:
// Close returns an error naming it, and counts nothing as abandoned.
func TestC10DeviceClosePanicRecovered(t *testing.T) {
	isolated.Run(t, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dev := &hookDevice{appDevice: newAppDevice()}
			dev.closing = func() {
				_ = dev.appDevice.Close() // ends the reader's Read
				panic("device Close panics")
			}
			c, err := New(dev, Config{NoCommands: true})
			if err != nil {
				t.Fatal(err)
			}
			err = c.Close()
			if err == nil || !strings.Contains(err.Error(), "slcan: the device's Close panicked: device Close panics") {
				t.Errorf("Close: %v, want the device's panic", err)
			}
			if st := c.Stats(); st.Abandoned != 0 || st.AbandonedTotal != 0 {
				t.Errorf("Abandoned %d, AbandonedTotal %d; want 0 and 0", st.Abandoned, st.AbandonedTotal)
			}
		})
	})
}

// TestC10ClosingWritePanicRecovered (C10): the closing "C" runs the
// device's SetWriteDeadline and Write on a goroutine of its own. A panic
// there does not end the process: it counts as a failed send
// (TxErrors), Close returns an error naming it and closes the device.
func TestC10ClosingWritePanicRecovered(t *testing.T) {
	isolated.Run(t, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dev := &hookDevice{appDevice: newAppDevice()}
			c, err := New(dev, Config{})
			if err != nil {
				t.Fatal(err)
			}
			dev.deadline = func() { panic("device SetWriteDeadline panics") }
			err = c.Close()
			if err == nil || !strings.Contains(err.Error(), "slcan: the device's closing write panicked: device SetWriteDeadline panics") {
				t.Errorf("Close: %v, want the closing write's panic", err)
			}
			select {
			case <-dev.closed:
			default:
				t.Error("Close did not close the device")
			}
			if st := c.Stats(); st.TxErrors != 1 || st.AbandonedTotal != 0 {
				t.Errorf("TxErrors %d, AbandonedTotal %d; want 1 and 0", st.TxErrors, st.AbandonedTotal)
			}
		})
	})
}

// TestClosingWritePanicAfterAbandon: a closing write that panics after
// Close stopped waiting for it is recovered too, and its abandonment
// ends.
func TestClosingWritePanicAfterAbandon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		defer g.open()
		dev := &hookDevice{appDevice: newAppDevice()}
		c, err := New(dev, Config{})
		if err != nil {
			t.Fatal(err)
		}
		dev.deadline = func() { g.block(); panic("late SetWriteDeadline panic") }
		if err := c.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if st := c.Stats(); st.Abandoned != 1 {
			t.Fatalf("Abandoned %d, want 1", st.Abandoned)
		}
		g.open()
		synctest.Wait()
		if st := c.Stats(); st.Abandoned != 0 || st.AbandonedTotal != 1 || st.TxErrors != 1 {
			t.Errorf("after the panic: Abandoned %d, AbandonedTotal %d, TxErrors %d; want 0, 1, 1", st.Abandoned, st.AbandonedTotal, st.TxErrors)
		}
	})
}

// TestCloseReportsStepNotWaitedFor: when the closing write spends the
// whole CloseTimeout, the device's Close gets a grace only; one that does
// not return within it is reported as not waited for, not as one that
// had CloseTimeout.
func TestCloseReportsStepNotWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wg, cg := newGate(), newGate()
		defer wg.open()
		defer cg.open()
		dev := &hookDevice{appDevice: newAppDevice(), closing: cg.block}
		c, err := New(dev, Config{})
		if err != nil {
			t.Fatal(err)
		}
		dev.writeGate = wg
		dev.writing.Store(true)
		took, ok, err := closeWithin(c, time.Minute)
		if !ok || took != CloseTimeout+2*50*time.Millisecond {
			t.Fatalf("Close returned %v after %v, want after %v and two grace periods", ok, took, CloseTimeout)
		}
		if !errors.Is(err, canbus.ErrTimeout) || !strings.Contains(err.Error(), "was not waited for beyond a grace of 50ms") {
			t.Errorf("Close: %v, want the device's Close reported as not waited for", err)
		}
	})
}

// TestClosePanicsJoined: when both the closing write and the device's
// Close panic, Close returns both.
func TestClosePanicsJoined(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dev := &hookDevice{appDevice: newAppDevice()}
		dev.closing = func() {
			_ = dev.appDevice.Close()
			panic("device Close panics")
		}
		c, err := New(dev, Config{})
		if err != nil {
			t.Fatal(err)
		}
		dev.deadline = func() { panic("device SetWriteDeadline panics") }
		err = c.Close()
		if err == nil || !strings.Contains(err.Error(), "closing write panicked: device SetWriteDeadline panics") ||
			!strings.Contains(err.Error(), "the device's Close panicked: device Close panics") {
			t.Errorf("Close: %v, want both panics", err)
		}
	})
}

// TestPolledCloseReportsPanicAfterReadError: on a polled device (a serial
// port) whose reader already ended with a read error, errors of closing
// the device are not reported, but a panic of its Close is.
func TestPolledCloseReportsPanicAfterReadError(t *testing.T) {
	for _, panics := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			dev := &hookDevice{appDevice: newAppDevice()}
			dev.readErr = errors.New("device gone")
			dev.closing = func() {
				_ = dev.appDevice.Close()
				if panics {
					panic("device Close panics")
				}
			}
			c, err := newConn(dev, Config{NoCommands: true}, true)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait() // the reader ended with the read error
			err = c.Close()
			if got := err != nil && strings.Contains(err.Error(), "device Close panics"); got != panics {
				t.Errorf("panics %v: Close returned %v", panics, err)
			}
		})
	}
}
