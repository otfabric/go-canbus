// SPDX-License-Identifier: MIT

package canbus

import (
	"sync/atomic"
	"testing"

	"github.com/otfabric/go-canbus/internal/observe"
)

// TestEvictEmpty: a queue the subscriber emptied meanwhile has nothing to
// evict.
func TestEvictEmpty(t *testing.T) {
	ch := make(chan Frame, 1)
	if _, ok := evict(ch); ok {
		t.Fatal("evicted from an empty queue")
	}
	ch <- Frame{ID: 7}
	if f, ok := evict(ch); !ok || f.ID != 7 {
		t.Fatal("evict", f, ok)
	}
}

// TestReceiveAfterAbandon: a reader Close gave up on makes no further
// call into the transport.
func TestReceiveAfterAbandon(t *testing.T) {
	var gauge atomic.Int64
	b := &Bus{rcall: observe.NewCall(&gauge)}
	b.rcall.Abandon()
	if b.receive(&b.rd) {
		t.Fatal("receive went on after Close gave up on the reader")
	}
}
