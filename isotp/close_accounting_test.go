// SPDX-License-Identifier: MIT

package isotp

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// TestC11AbandonedTotalKeptAfterReturn (C11): a Metrics callback that
// Close abandons is counted in the gauge (Abandoned) until it returns and
// in the cumulative total (AbandonedTotal) for good.
func TestC11AbandonedTotalKeptAfterReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newAppGate()
		release := sync.OnceFunc(func() { close(g.release) })
		defer release()
		c, _, peer, closeAll := goexitConn(t, Config{Metrics: &gateMetrics{received: g.appBlock}})
		defer closeAll()
		peerSendHex(t, peer, "01aa")
		synctest.Wait()
		if !g.isEntered() {
			t.Fatal("the callback was not called")
		}
		_ = c.Close()
		if st := c.Stats(); st.Abandoned != 1 || st.AbandonedTotal != 1 {
			t.Fatalf("after Close: Abandoned %d, AbandonedTotal %d; want 1 and 1", st.Abandoned, st.AbandonedTotal)
		}
		release()
		synctest.Wait()
		if st := c.Stats(); st.Abandoned != 0 || st.AbandonedTotal != 1 {
			t.Errorf("after the abandoned callback returned: Abandoned %d, AbandonedTotal %d; want 0 and 1 (the total keeps the abandonment)", st.Abandoned, st.AbandonedTotal)
		}
	})
}

// TestC11CloseEndsFlowControlDelay (C11): Close while the receiving
// goroutine waits out FlowControlDelay before a flow control does not wait
// for the delay: the goroutine ends at once, Close returns without
// abandoning anything, and no flow control follows.
func TestC11CloseEndsFlowControlDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, peer, closeAll := bubbleConn(t, Config{FlowControlDelay: time.Second, SendFlowWait: 5})
		defer closeAll()
		peerSendHex(t, peer, "1014010203040506") // first frame of a 20-byte message
		time.Sleep(1500 * time.Millisecond)      // one WAIT sent, the next one's delay running
		if got := sent(t, peer); len(got) != 1 {
			t.Fatalf("flow controls before Close: %v, want one WAIT", got)
		}
		start := time.Now()
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if d := time.Since(start); d != 0 {
			t.Errorf("Close took %v (CloseTimeout %v): it waited for the receiving goroutine's flow control delay", d, CloseTimeout)
		}
		if st := c.Stats(); st.Abandoned != 0 {
			t.Errorf("after Close: Abandoned %d", st.Abandoned)
		}
		time.Sleep(10 * time.Second)
		if got := sent(t, peer); len(got) != 0 {
			t.Errorf("flow controls after Close: %v", got)
		}
	})
}

// TestC12NothingConfiguredNoObservationGoroutine (C12): with no Metrics
// and no Logger a connection has no observation lane, so no observation
// goroutine starts; it receives and sends as usual and counts nothing.
// With Metrics it has one.
func TestC12NothingConfiguredNoObservationGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, peer, closeAll := bubbleConn(t, Config{})
		defer closeAll()
		if c.obs != nil {
			t.Fatal("an observation lane without Metrics and Logger")
		}
		receiveTwenty(t, c, peer, []string{"300000"})
		if err := c.Send(context.Background(), []byte{0x3E, 0x00}); err != nil {
			t.Fatal(err)
		}
		if st := c.Stats(); st != (Stats{}) {
			t.Errorf("Stats %+v", st)
		}
		m, _, closeM := bubbleConn(t, Config{Metrics: &gateMetrics{received: func() {}}})
		defer closeM()
		if m.obs == nil {
			t.Error("no observation lane with Metrics")
		}
	})
}
