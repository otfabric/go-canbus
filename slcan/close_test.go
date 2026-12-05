// SPDX-License-Identifier: MIT

package slcan

import (
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/internal/observe"
)

// heldRW is an application io.ReadWriteCloser whose Read ignores Close
// until released; its Close can be held too.
type heldRW struct {
	in           chan struct{}
	release      chan struct{}
	closeRelease chan struct{}
	started      atomic.Bool
}

func (h *heldRW) Read([]byte) (int, error) {
	if h.started.CompareAndSwap(false, true) {
		close(h.in)
	}
	<-h.release
	return 0, errors.New("closed")
}
func (h *heldRW) Write(p []byte) (int, error) { return len(p), nil }
func (h *heldRW) Close() error {
	if h.closeRelease != nil {
		<-h.closeRelease
	}
	return nil
}

// TestC11CloseBoundedWithHeldDevice (C11): Close waits for a Read that
// ignores Close, and for a device Close that does not return, at most
// CloseTimeout; each is counted as abandoned until it returns.
func TestC11CloseBoundedWithHeldDevice(t *testing.T) {
	for _, holdClose := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			rw := &heldRW{in: make(chan struct{}), release: make(chan struct{})}
			if holdClose {
				rw.closeRelease = make(chan struct{})
			}
			c, err := New(rw, Config{NoCommands: true})
			if err != nil {
				t.Fatal(err)
			}
			<-rw.in
			start := time.Now()
			err = c.Close()
			took := CloseTimeout
			if holdClose {
				took += 50 * time.Millisecond // the reader's grace after a device Close that spent the timeout
			}
			if d := time.Since(start); d != took {
				t.Errorf("Close took %v, want %v", d, took)
			}
			want := uint64(1)
			if holdClose {
				want = 2
				if !errors.Is(err, canbus.ErrTimeout) {
					t.Errorf("Close with a held device Close: %v", err)
				}
			} else if err != nil {
				t.Errorf("Close: %v", err)
			}
			if n := c.Stats().Abandoned; n != want {
				t.Errorf("abandoned %d, want %d", n, want)
			}
			close(rw.release)
			if holdClose {
				close(rw.closeRelease)
			}
			synctest.Wait()
			if n := c.Stats().Abandoned; n != 0 {
				t.Errorf("abandoned %d after the device returned", n)
			}
		})
	}
}

// TestReaderAfterAbandon: a reader Close gave up on reads no more.
func TestReaderAfterAbandon(t *testing.T) {
	var gauge observe.Abandonment
	c := &Conn{ended: make(chan struct{}), rcall: observe.NewCall(&gauge)}
	c.rcall.Abandon()
	c.read() // a Read would dereference the nil device
	<-c.ended
}
