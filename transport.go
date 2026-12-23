// SPDX-License-Identifier: MIT

package canbus

import "context"

// Transport is one endpoint on a CAN bus: a SocketCAN socket, a port of a
// virtual bus, or a future hardware adapter.
//
// Send transmits a frame and Receive waits for the next one; neither
// retains the frame after it returns. Implementations allow Send from
// several goroutines at once and one Receive at a time. Both honour the
// context: a cancelled or expired context ends a blocked call with the
// context's error. Close ends blocked calls with [ErrClosed]; later calls
// return [ErrClosed] too.
type Transport interface {
	Send(ctx context.Context, f *Frame) error
	Receive(ctx context.Context, f *Frame) error
	Close() error
}

// XLTransport is implemented by transports that carry CAN XL frames: a
// SocketCAN socket opened with CAN XL, a virtual bus port. SendXL
// transmits a CAN XL frame (copying its payload). ReceiveAny waits for the
// next frame of any kind, a CAN or CAN FD frame in f (xl false) or a CAN XL
// frame in x (xl true), reusing x.Data's storage; Receive skips CAN XL
// frames. A [Bus] on an XLTransport receives with ReceiveAny.
type XLTransport interface {
	Transport
	SendXL(ctx context.Context, x *XLFrame) error
	ReceiveAny(ctx context.Context, f *Frame, x *XLFrame) (xl bool, err error)
}

// Filterer is implemented by transports that filter in the kernel, in
// hardware or as frames arrive. Frames that do not pass are never
// delivered to Receive.
type Filterer interface {
	SetFilters(FilterSet) error
}

// Statser is implemented by transports that keep counters.
type Statser interface {
	Stats() Stats
}

// Namer is implemented by transports bound to a named interface.
type Namer interface {
	Name() string
}

// DropCounter is implemented by transports that lose frames before
// Receive returns them, for example to a kernel receive queue overflow.
// Drops returns the running total and the reason; a [Bus] reports the
// increments to its [Metrics].
type DropCounter interface {
	Drops() (total uint64, reason DropReason)
}

// Capabilitier is implemented by transports that describe themselves.
type Capabilitier interface {
	Capabilities() Capabilities
}

// Capabilities describes what a transport supports.
type Capabilities struct {
	FD            bool // sends and receives CAN FD frames
	XL            bool // sends and receives CAN XL frames ([XLFrame])
	ErrorFrames   bool // can deliver error frames
	KernelFilters bool // filters before delivery (Filterer)
	Timestamps    bool // frames carry receive timestamps
	RecvOwn       bool // can deliver its own transmissions
	Physical      bool // attached to a real or virtual network device, not simulated in process
}

// Stats are frame counters of a transport or bus.
type Stats struct {
	TxFrames  uint64 // frames sent
	TxBytes   uint64 // payload bytes sent
	RxFrames  uint64 // frames received
	RxBytes   uint64 // payload bytes received
	RxErrors  uint64 // error frames received
	Dropped   uint64 // frames lost: kernel receive queue overflow, full subscription queues, injected faults
	TxErrors  uint64 // failed send attempts
	RxFailure uint64 // failed receive attempts other than cancellation

	// ObservationsDropped counts the calls into Metrics for frames and
	// queue depths and the log records of a [Bus] (or a transport) that
	// were not made because its observation queue was full or Close ended
	// it. Security observations are counted apart
	// (SecurityObservationsDropped).
	ObservationsDropped uint64
	// Abandoned is the number of calls into application code (Metrics, a
	// log handler, a transport's Receive or Close, a method of the error
	// its Receive returned) that a bounded Close stopped waiting for and
	// that have not returned yet: a gauge.
	Abandoned uint64
	// AbandonedTotal is the number of such calls Close has stopped
	// waiting for since the bus (or transport) was created, returned or
	// not: a cumulative count that never decreases. Abandoned is at most
	// AbandonedTotal.
	AbandonedTotal uint64
	// SecurityObservationsDropped counts the calls into Metrics.OnDrop,
	// OnError and OnStateChange of a [Bus] that were not made because their
	// queue ([SecurityObservationQueueSize]) was full or Close ended it.
	SecurityObservationsDropped uint64
}
