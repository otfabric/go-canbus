// SPDX-License-Identifier: MIT

package canbus

import (
	"log/slog"
	"runtime/debug"
)

// DropReason says why frames were lost.
type DropReason uint8

// Drop reasons.
const (
	DropQueueFull      DropReason = iota + 1 // a subscription's queue was full
	DropKernelOverflow                       // the kernel's socket receive queue overflowed
	DropFault                                // an injected fault (virtual bus)
	DropFiltered                             // not delivered because of the port's format (FD frame to a classical port)
)

// String names the reason.
func (r DropReason) String() string {
	switch r {
	case DropQueueFull:
		return "queue-full"
	case DropKernelOverflow:
		return "kernel-overflow"
	case DropFault:
		return "fault"
	case DropFiltered:
		return "filtered"
	}
	return "unknown"
}

// State is the state of a bus as far as the library can tell: whether it
// runs, and the controller's error state reported by error frames.
type State uint8

// Bus states.
const (
	StateUnknown State = iota
	StateActive        // running; controller error active (or no report)
	StateWarning       // error warning (an error counter reached 96)
	StatePassive       // error passive (an error counter reached 128)
	StateBusOff        // bus off
	StateDown          // the interface is down
	StateClosed        // closed by the application
)

// String names the state.
func (s State) String() string {
	names := [...]string{"unknown", "active", "warning", "passive", "bus-off", "down", "closed"}
	if int(s) < len(names) {
		return names[s]
	}
	return "unknown"
}

// Metrics is an optional callback interface for observing a [Bus]. A nil
// Metrics disables collection.
//
// Where they are called: every callback runs on the bus's observation
// goroutine, one at a time, in the order the bus observed the events
// (frames received and sent, drops, errors, state changes). The bus
// reader and the goroutines that call Send only queue an owned copy of
// what they observed; they never wait for a callback. The queue holds
// [DefaultObservationQueueSize] observations unless
// [WithObservationQueueSize] sets another size; an observation that does
// not fit is dropped and counted ([Stats].ObservationsDropped, and a log
// entry once the goroutine catches up). So a callback that waits holds up
// only the callbacks after it, never a subscription or a Send. With no
// Metrics and no logger configured there is no such goroutine and nothing
// is queued. The frame passed to a callback is the bus's copy, valid
// during the call: do not retain or modify it. Embed [NopMetrics] to
// implement only some callbacks and to stay compatible when methods are
// added.
//
// A callback may call any method of the bus and of its subscriptions.
// [Bus.Close] from a callback waits for the observation goroutine, that
// is for the callback itself: it returns after the close timeout
// ([WithCloseTimeout]) and counts the callback as abandoned
// ([Stats].Abandoned) until it returns; starting it with "go bus.Close()"
// avoids the wait. Close delivers the observations queued before it
// within its bound; those it cannot deliver are dropped and counted, and
// no callback is started after it returns.
//
// A callback that does not return normally is logged at error level, with
// the value it ended with (a panic's value, or "runtime.Goexit") and the
// stack, to the logger of the bus ([WithLogger]). A panic is stopped where
// the bus calls the callback; after a runtime.Goexit the observation
// goroutine goes on on a new goroutine. Either way the next observation
// is delivered, and the bus itself is not affected.
type Metrics interface {
	// OnFrameSent is called after a frame was handed to the transport.
	OnFrameSent(iface string, f *Frame)
	// OnFrameReceived is called for every frame read from the transport,
	// before filtering by subscriptions.
	OnFrameReceived(iface string, f *Frame)
	// OnDrop is called when n frames were lost.
	OnDrop(iface string, reason DropReason, n uint64)
	// OnError is called when a send or receive failed.
	OnError(iface, op string, err error)
	// OnQueue is called after a frame was queued for a subscription with
	// the queue's depth and capacity.
	OnQueue(iface string, depth, capacity int)
	// OnStateChange is called when the bus state changes.
	OnStateChange(iface string, from, to State)
}

// guardMetrics returns m with every callback guarded: one that does not
// return normally is logged to log at error level with its stack, and the
// caller goes on as if it had returned. The bus calls its metrics only on
// its observation goroutine, holding no lock. [NopMetrics] is returned as it
// is. The result is an [XLMetrics] when m is one.
func guardMetrics(m Metrics, log *slog.Logger) Metrics {
	if _, nop := m.(NopMetrics); nop {
		return m
	}
	g := guardedMetrics{m: m, log: log}
	if x, ok := m.(XLMetrics); ok {
		return guardedXLMetrics{guardedMetrics: g, x: x}
	}
	return g
}

type guardedMetrics struct {
	m   Metrics
	log *slog.Logger
}

// goexit is the value logged for a callback that called runtime.Goexit.
const goexit = "runtime.Goexit"

// ended is deferred around a callback; returned is set after the call.
// When the callback does not return normally it logs that: a panic is
// recovered and the caller goes on; a runtime.Goexit cannot be stopped
// and goes on ending the goroutine (the observation goroutine then goes
// on on a new one, see internal/observe).
func (g guardedMetrics) ended(callback string, returned *bool) {
	if *returned {
		return
	}
	var v any = goexit
	if r := recover(); r != nil {
		v = r
	}
	g.log.Error("canbus: callback did not return normally", "callback", callback, "value", v, "stack", string(debug.Stack()))
}

func (g guardedMetrics) OnFrameSent(iface string, f *Frame) {
	returned := false
	defer g.ended("Metrics.OnFrameSent", &returned)
	g.m.OnFrameSent(iface, f)
	returned = true
}

func (g guardedMetrics) OnFrameReceived(iface string, f *Frame) {
	returned := false
	defer g.ended("Metrics.OnFrameReceived", &returned)
	g.m.OnFrameReceived(iface, f)
	returned = true
}

func (g guardedMetrics) OnDrop(iface string, reason DropReason, n uint64) {
	returned := false
	defer g.ended("Metrics.OnDrop", &returned)
	g.m.OnDrop(iface, reason, n)
	returned = true
}

func (g guardedMetrics) OnError(iface, op string, err error) {
	returned := false
	defer g.ended("Metrics.OnError", &returned)
	g.m.OnError(iface, op, err)
	returned = true
}

func (g guardedMetrics) OnQueue(iface string, depth, capacity int) {
	returned := false
	defer g.ended("Metrics.OnQueue", &returned)
	g.m.OnQueue(iface, depth, capacity)
	returned = true
}

func (g guardedMetrics) OnStateChange(iface string, from, to State) {
	returned := false
	defer g.ended("Metrics.OnStateChange", &returned)
	g.m.OnStateChange(iface, from, to)
	returned = true
}

// guardedXLMetrics is guardedMetrics for a Metrics that is an XLMetrics.
type guardedXLMetrics struct {
	guardedMetrics
	x XLMetrics
}

func (g guardedXLMetrics) OnXLFrameSent(iface string, x *XLFrame) {
	returned := false
	defer g.ended("XLMetrics.OnXLFrameSent", &returned)
	g.x.OnXLFrameSent(iface, x)
	returned = true
}

func (g guardedXLMetrics) OnXLFrameReceived(iface string, x *XLFrame) {
	returned := false
	defer g.ended("XLMetrics.OnXLFrameReceived", &returned)
	g.x.OnXLFrameReceived(iface, x)
	returned = true
}

// NopMetrics is a [Metrics] that does nothing. Embed it in your own type.
type NopMetrics struct{}

// OnFrameSent does nothing.
func (NopMetrics) OnFrameSent(string, *Frame) {}

// OnFrameReceived does nothing.
func (NopMetrics) OnFrameReceived(string, *Frame) {}

// OnDrop does nothing.
func (NopMetrics) OnDrop(string, DropReason, uint64) {}

// OnError does nothing.
func (NopMetrics) OnError(string, string, error) {}

// OnQueue does nothing.
func (NopMetrics) OnQueue(string, int, int) {}

// OnStateChange does nothing.
func (NopMetrics) OnStateChange(string, State, State) {}

// XLMetrics is implemented by [Metrics] that also observe CAN XL frames.
// A Bus calls these instead of OnFrameSent and OnFrameReceived for CAN XL
// frames; Metrics without them see CAN XL frames only in the counters of
// [Bus.Stats]. [NopMetrics] implements it.
type XLMetrics interface {
	// OnXLFrameSent is called after a CAN XL frame was handed to the
	// transport.
	OnXLFrameSent(iface string, x *XLFrame)
	// OnXLFrameReceived is called for every CAN XL frame read from the
	// transport, before filtering by subscriptions.
	OnXLFrameReceived(iface string, x *XLFrame)
}

// OnXLFrameSent does nothing.
func (NopMetrics) OnXLFrameSent(string, *XLFrame) {}

// OnXLFrameReceived does nothing.
func (NopMetrics) OnXLFrameReceived(string, *XLFrame) {}
