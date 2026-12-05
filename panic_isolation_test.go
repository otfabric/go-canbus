// SPDX-License-Identifier: MIT

package canbus_test

import (
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/internal/isolated"
)

// panicCloseTransport is an application Transport whose Close panics.
type panicCloseTransport struct{ *scriptTransport }

func (p panicCloseTransport) Close() error {
	_ = p.scriptTransport.Close()
	panic("transport Close panics")
}

// TestC10TransportClosePanicRecovered (C10): Bus.Close runs the
// transport's Close on a goroutine of its own. A panic there does not end
// the process: Close returns an error naming it and logs it, counts
// nothing as abandoned, and the bus ends as after any Close. The scenario
// runs in a child process first (isolated.Run).
func TestC10TransportClosePanicRecovered(t *testing.T) {
	isolated.Run(t, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := &logRecorder{}
			b, err := canbus.NewBus(panicCloseTransport{newScriptTransport()}, canbus.WithLogger(slog.New(logs)))
			if err != nil {
				t.Fatal(err)
			}
			s, _ := b.Subscribe()
			err = b.Close()
			if err == nil || !strings.Contains(err.Error(), "the transport's Close panicked: transport Close panics") {
				t.Errorf("Close: %v, want the transport's panic", err)
			}
			if st := b.Stats(); st.Abandoned != 0 || st.AbandonedTotal != 0 {
				t.Errorf("Abandoned %d, AbandonedTotal %d; want 0 and 0", st.Abandoned, st.AbandonedTotal)
			}
			if s.Err() == nil || b.State() != canbus.StateClosed {
				t.Errorf("after Close: subscription %v, state %v", s.Err(), b.State())
			}
			if !logs.has("canbus: close failed") {
				t.Errorf("no log entry for the panic: %v", logs.messages())
			}
		})
	})
}

// messages returns the messages logged so far.
func (r *logRecorder) messages() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, rec := range r.records {
		out = append(out, rec.Message)
	}
	return out
}

// has reports whether msg was logged.
func (r *logRecorder) has(msg string) bool {
	for _, m := range r.messages() {
		if m == msg {
			return true
		}
	}
	return false
}
