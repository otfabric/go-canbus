// SPDX-License-Identifier: MIT

package isotp

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// secMetrics blocks where its gates say and counts errors.
type secMetrics struct {
	NopMetrics
	received func()
	failed   func(error)
}

func (m *secMetrics) OnMessageReceived(int, time.Duration) {
	if m.received != nil {
		m.received()
	}
}
func (m *secMetrics) OnError(_ string, err error) { m.failed(err) }

// TestSecurityObservationsPastBlockedConsumer (OBS-R03, policy 1.11): with
// a message callback blocked and the ordinary queue overflowing, a failed
// reception still reaches OnError, and only the ordinary counter moves.
// With OnError blocked too, a flood of failures is bounded and counted as
// security losses.
func TestSecurityObservationsPastBlockedConsumer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		msg, fail := newAppGate(), newAppGate()
		var c *Conn
		var last error
		m := &secMetrics{received: msg.appBlock, failed: func(err error) { last = err; fail.appBlock() }}
		c, _, _, closeAll := goexitConn(t, Config{Metrics: m})
		defer func() { close(msg.release); close(fail.release); closeAll() }()
		for range 2 * ObservationQueueSize {
			c.metric(report{kind: reportReceived})
		}
		c.metric(report{kind: reportFailed, err: ErrSequence})
		synctest.Wait()
		if !msg.isEntered() || !fail.isEntered() || !errors.Is(last, ErrSequence) {
			t.Fatalf("message callback blocked %v; OnError called %v with %v", msg.isEntered(), fail.isEntered(), last)
		}
		ord := c.Stats()
		if ord.ObservationsDropped == 0 || ord.SecurityObservationsDropped != 0 {
			t.Errorf("dropped: %+v, want only ordinary", ord)
		}
		for range 2 * SecurityObservationQueueSize {
			c.metric(report{kind: reportFailed, err: ErrSequence})
		}
		if st := c.Stats(); st.SecurityObservationsDropped != SecurityObservationQueueSize || st.ObservationsDropped != ord.ObservationsDropped {
			t.Errorf("dropped after the flood: %+v, want %d security and no more ordinary", st, SecurityObservationQueueSize)
		}
	})
}

// TestSecurityCallbackFailureLogged: an OnError that panics is logged on
// the observation goroutine, and the next one is delivered.
func TestSecurityCallbackFailureLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := 0
		m := &secMetrics{failed: func(error) {
			if n++; n == 1 {
				panic("application")
			}
		}}
		c, _, _, closeAll := goexitConn(t, Config{Metrics: m})
		defer closeAll()
		c.metric(report{kind: reportFailed, err: ErrSequence})
		c.metric(report{kind: reportSendFailed, err: ErrSequence})
		synctest.Wait()
		if n != 2 {
			t.Errorf("OnError called %d times, want 2", n)
		}
	})
}

// TestLossesCounted (OBS-R02, OBS-R03): messages lost to a full receive
// queue and flow controls nobody waits for are counted without Metrics or
// Logger, through no queue.
func TestLossesCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, peer, closeAll := goexitConn(t, Config{QueueSize: 1})
		defer closeAll()
		for range 5 {
			peerSendHex(t, peer, "0142")
		}
		for range 3 {
			peerSendHex(t, peer, "300000")
		}
		synctest.Wait()
		if st := c.Stats(); st.MessagesDropped != 4 || st.FlowControlsDropped != 3 || st.FlowControlsNotSent != 0 {
			t.Errorf("%+v, want 4 messages and 3 flow controls dropped", st)
		}
	})
}
