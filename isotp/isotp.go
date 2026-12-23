// SPDX-License-Identifier: MIT

// Package isotp implements ISO 15765-2 (ISO-TP), the transport protocol
// that carries messages of up to 4095 bytes (or 4 GiB with the escape
// sequence) over CAN frames, in userspace on top of a canbus.Bus.
//
// It supports normal addressing (also with 29-bit identifiers, as normal
// fixed addressing uses them), extended addressing (target address in the
// first payload byte) and mixed addressing (address extension in the first
// byte); single, first, consecutive and flow control frames; block size
// and STmin, including the 100–900 µs values; flow control WAIT with a
// limit and OVERFLOW; sequence number wrap-around; the N_Bs and N_Cr
// timeouts; padding; classical CAN and CAN FD frames (TX_DL 8 to 64,
// single frame escape) and the first frame escape for messages larger
// than 4095 bytes. Message sizes are bounded by Config.MaxMessageSize.
// A single frame in a CAN FD frame of more than 8 bytes is read in the
// escape form only; the short form there is ignored, as the Linux kernel
// ignores it.
//
// The Linux kernel's ISO-TP sockets offer the same with the same Config:
// see socketcan.DialISOTP. Both implement [Endpoint].
//
// ISO 15765-2 is not publicly available; this implementation follows
// public descriptions and is tested against independent implementations
// (the Linux kernel and python-can-isotp). It makes no conformance claim.
package isotp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/internal/logguard"
)

// Endpoint is an ISO-TP connection: the userspace [Conn] or a kernel
// socket.
type Endpoint interface {
	Send(ctx context.Context, payload []byte) error
	Receive(ctx context.Context) ([]byte, error)
	Close() error
}

// Addressing selects how N_AI is carried.
type Addressing uint8

// Addressing modes.
const (
	// Normal: the CAN identifiers alone address the peers. Normal fixed
	// addressing is normal addressing with 29-bit identifiers that
	// encode the addresses (0x18DA<TA><SA>): give those identifiers.
	Normal Addressing = iota
	// Extended: the first payload byte is the target address.
	Extended
	// Mixed: the first payload byte is the address extension.
	Mixed
)

// String names the mode.
func (a Addressing) String() string {
	return [...]string{"normal", "extended", "mixed"}[min(int(a), 2)]
}

// Errors. They are wrapped with detail; test with errors.Is.
var (
	// ErrTimeout reports a peer that did not send a flow control frame in
	// time (N_Bs) or a consecutive frame in time (N_Cr).
	ErrTimeout = errors.New("isotp: timeout")
	// ErrOverflow reports a receiver that answered OVERFLOW: the message
	// is larger than it accepts.
	ErrOverflow = errors.New("isotp: receiver overflow")
	// ErrWaitLimit reports more consecutive WAIT flow controls than
	// Config.MaxWait.
	ErrWaitLimit = errors.New("isotp: too many flow control WAIT frames")
	// ErrSequence reports a consecutive frame with a wrong sequence
	// number, or frames of the connection lost during a reception (the
	// bus announced them: [canbus.Frame.LostBefore]); the message being
	// received is dropped.
	ErrSequence = errors.New("isotp: wrong sequence number")
	// ErrTooLarge reports a message larger than Config.MaxMessageSize or
	// than the protocol allows.
	ErrTooLarge = errors.New("isotp: message too large")
	// ErrInterrupted reports a reception that a new single or first
	// frame replaced.
	ErrInterrupted = errors.New("isotp: reception interrupted by a new message")
	// ErrProtocol reports an invalid flow control frame.
	ErrProtocol = errors.New("isotp: protocol error")
)

// Config configures an ISO-TP connection. The same Config works for the
// userspace [Conn] and the kernel socket.
type Config struct {
	// TxID is the identifier of frames this side sends, RxID that of the
	// frames it receives. ExtendedIDs makes both 29-bit.
	TxID, RxID  canbus.ID
	ExtendedIDs bool

	// Addressing mode; TxAddress is the first byte of frames sent and
	// RxAddress the first byte expected in frames received (extended
	// and mixed addressing).
	Addressing           Addressing
	TxAddress, RxAddress byte

	// FD sends CAN FD frames of up to TxDL bytes (8, 12, 16, 20, 24, 32,
	// 48 or 64; default 64 with FD, 8 without). BRS sets bit rate
	// switching on them.
	FD   bool
	TxDL int
	BRS  bool

	// BlockSize and STmin are sent in the flow control frames of this
	// receiver: how many consecutive frames the sender may send before
	// the next flow control (0: all), and the minimum gap between them
	// (0 to 127 ms, or 100 µs steps from 100 to 900 µs).
	BlockSize uint8
	STmin     time.Duration
	// ForceTxSTmin, when set, replaces the STmin the peer asks for.
	ForceTxSTmin *time.Duration

	// Padding pads every frame to its full length (8 bytes, or the CAN
	// FD length) with PadByte (default 0xCC). CAN FD frames are always
	// padded to a valid CAN FD length.
	Padding bool
	PadByte *byte

	// TimeoutBs is N_Bs, the wait for a flow control frame (default 1 s);
	// TimeoutCr is N_Cr, the wait for a consecutive frame (default 1 s).
	TimeoutBs, TimeoutCr time.Duration
	// MaxWait is the number of WAIT flow controls accepted in a row
	// (WFTmax; default 10).
	MaxWait int
	// MaxMessageSize bounds received and sent messages (default 4095;
	// up to 1<<32−1 with the first frame escape). A larger first frame
	// is answered with OVERFLOW.
	MaxMessageSize int
	// FlowControlDelay (N_Br) waits this long before each flow control
	// frame of this receiver (default 0). On a virtual interface the Linux
	// kernel's ISO-TP sender can miss a flow control that answers a block
	// faster than the kernel processes the echo of its own last frame
	// (it enters its wait state only then, net/can/isotp.c): a few hundred
	// microseconds avoid that race. Real buses need no delay.
	FlowControlDelay time.Duration
	// ListenOnly reassembles messages without ever transmitting: no flow
	// control is sent and Send fails (as the kernel's
	// CAN_ISOTP_LISTEN_MODE). Use it to monitor a transfer between two
	// other nodes; it then sees the messages sent on RxID.
	ListenOnly bool
	// SendFlowWait makes this receiver answer the first frame with this
	// many WAIT flow controls before CTS (for tests of peers).
	SendFlowWait int
	// QueueSize is the number of received messages (and errors) held
	// for Receive (default 16).
	QueueSize int

	// Logger receives the connection's log entries (nil: none), on the
	// connection's observation goroutine only (see [Metrics]). Its
	// handler is guarded as the bus guards its logger
	// ([canbus.WithLogger]): an entry whose handler panics or calls
	// runtime.Goexit is lost and the connection goes on.
	Logger  *slog.Logger
	Metrics Metrics
}

// ObservationQueueSize is the number of observations (calls into
// [Metrics], log records) a [Conn] holds for its observation goroutine;
// one that does not fit is dropped and counted ([Stats]).
const ObservationQueueSize = 256

// SecurityObservationQueueSize is the number of security observations
// (calls into [Metrics] OnError) a [Conn] holds for the goroutine that
// makes them; one that does not fit is dropped and counted in
// [Stats].SecurityObservationsDropped. Messages and log records never take
// their place.
const SecurityObservationQueueSize = 64

// CloseTimeout bounds [Conn.Close].
const CloseTimeout = time.Second

// Stats are a connection's counters.
type Stats struct {
	// ObservationsDropped counts the other calls into Metrics and the log
	// records that were not made because the observation queue was full
	// or Close ended it.
	ObservationsDropped uint64
	// Abandoned is the number of calls into application code (Metrics, a
	// log handler, the bus transport's Send) that Close stopped waiting
	// for and that have not returned yet: a gauge.
	Abandoned uint64
	// AbandonedTotal is the number of such calls Close has stopped
	// waiting for, returned or not: a cumulative count that never
	// decreases. Abandoned is at most AbandonedTotal.
	AbandonedTotal uint64
	// SecurityObservationsDropped counts the calls into Metrics.OnError
	// that were not made because their queue
	// ([SecurityObservationQueueSize]) was full or Close ended it.
	SecurityObservationsDropped uint64
	// MessagesDropped counts the received messages, and reception errors,
	// that found the receive queue (Config.QueueSize) full.
	MessagesDropped uint64
	// FlowControlsNotSent counts the flow controls that could not be sent.
	FlowControlsNotSent uint64
	// FlowControlsDropped counts the flow controls received that no
	// transfer waited for, or beyond those a transfer can hold.
	FlowControlsDropped uint64
}

// Metrics observes an ISO-TP connection. Methods must be safe for
// concurrent use. Embed [NopMetrics].
//
// Where they are called: on two goroutines of the connection. OnError, the
// security observation, runs on one; OnMessageSent and OnMessageReceived on
// the other, the observation goroutine, with the log records. Each makes its
// calls one at a time, in the order of the events; between the two there is
// no order and calls may overlap. The goroutine that receives the
// connection's frames and the goroutine that calls Send only queue the observation ([ObservationQueueSize],
// [SecurityObservationQueueSize]; one that does not fit is dropped and
// counted for its queue in [Conn.Stats]), so a callback that waits holds up
// only the callbacks after it on its goroutine, never reception, the flow
// controls of a transfer or a Send; a message callback or log handler that
// waits never holds up OnError. With no Metrics and no Logger
// there is neither goroutine.
//
// A callback may call any method of the connection. [Conn.Close] from a
// callback waits for the callback itself: it returns after
// [CloseTimeout] with the callback counted as abandoned; "go conn.Close()"
// avoids the wait.
//
// A callback that does not return normally is logged at error level, with
// the value it ended with (a panic's value, or "runtime.Goexit") and the
// stack, to Config.Logger. A panic is stopped where the connection calls
// the callback; after a runtime.Goexit its goroutine goes on on a new
// goroutine. Either way the next observation is delivered.
type Metrics interface {
	OnMessageSent(size int, d time.Duration)
	OnMessageReceived(size int, d time.Duration)
	OnError(op string, err error)
}

// NopMetrics is a [Metrics] that does nothing.
type NopMetrics struct{}

// OnMessageSent does nothing.
func (NopMetrics) OnMessageSent(int, time.Duration) {}

// OnMessageReceived does nothing.
func (NopMetrics) OnMessageReceived(int, time.Duration) {}

// OnError does nothing.
func (NopMetrics) OnError(string, error) {}

// guardMetrics returns m with every callback guarded: one that does not
// return normally is passed to failed, or to securityFailed for OnError, and
// the caller goes on as if it had returned. The connection calls its metrics
// only on its two observation goroutines, holding no lock. [NopMetrics] is returned as it is.
func guardMetrics(m Metrics, failed, securityFailed callbackFailed) Metrics {
	if _, nop := m.(NopMetrics); nop {
		return m
	}
	return guardedMetrics{m: m, failed: failed, securityFailed: securityFailed}
}

type guardedMetrics struct {
	m                      Metrics
	failed, securityFailed callbackFailed
}

// callbackFailed reports a callback that did not return normally, with the
// value it ended with and the stack.
type callbackFailed func(callback string, value any, stack []byte)

// ended is deferred around a callback; returned is set after the call.
// When the callback does not return normally it logs that: a panic is
// recovered and the caller goes on; a runtime.Goexit cannot be stopped
// and goes on ending the goroutine (the observation goroutine then goes
// on on a new one).
func ended(failed callbackFailed, callback string, returned *bool) {
	if *returned {
		return
	}
	var v any = "runtime.Goexit"
	if r := recover(); r != nil {
		v = r
	}
	failed(callback, v, debug.Stack())
}

func (g guardedMetrics) OnMessageSent(size int, d time.Duration) {
	returned := false
	defer ended(g.failed, "Metrics.OnMessageSent", &returned)
	g.m.OnMessageSent(size, d)
	returned = true
}

func (g guardedMetrics) OnMessageReceived(size int, d time.Duration) {
	returned := false
	defer ended(g.failed, "Metrics.OnMessageReceived", &returned)
	g.m.OnMessageReceived(size, d)
	returned = true
}

func (g guardedMetrics) OnError(op string, err error) {
	returned := false
	defer ended(g.securityFailed, "Metrics.OnError", &returned)
	g.m.OnError(op, err)
	returned = true
}

// withDefaults validates the configuration and fills defaults.
func (c Config) withDefaults() (Config, error) {
	bad := func(format string, args ...any) (Config, error) {
		return c, fmt.Errorf("%w: isotp: "+format, append([]any{canbus.ErrInvalidOption}, args...)...)
	}
	maxID := canbus.MaxStandardID
	if c.ExtendedIDs {
		maxID = canbus.MaxExtendedID
	}
	if c.TxID > maxID || c.RxID > maxID {
		return bad("identifier out of range")
	}
	if c.Addressing > Mixed {
		return bad("unknown addressing %d", c.Addressing)
	}
	if c.TxDL == 0 {
		c.TxDL = 8
		if c.FD {
			c.TxDL = 64
		}
	}
	if !canbus.ValidFDLen(c.TxDL) || c.TxDL < 8 || !c.FD && c.TxDL != 8 {
		return bad("TX_DL %d (8 for classical CAN, 8..64 CAN FD lengths with FD)", c.TxDL)
	}
	if c.BRS && !c.FD {
		return bad("BRS needs FD")
	}
	if _, err := encodeSTmin(c.STmin); err != nil {
		return c, err
	}
	if c.ForceTxSTmin != nil && (*c.ForceTxSTmin < 0 || *c.ForceTxSTmin > 127*time.Millisecond) {
		return bad("ForceTxSTmin %v", *c.ForceTxSTmin)
	}
	if c.PadByte == nil {
		b := byte(0xCC)
		c.PadByte = &b
	}
	if c.TimeoutBs <= 0 {
		c.TimeoutBs = time.Second
	}
	if c.TimeoutCr <= 0 {
		c.TimeoutCr = time.Second
	}
	if c.FlowControlDelay < 0 || c.FlowControlDelay > time.Second {
		return bad("FlowControlDelay %v (0..1s)", c.FlowControlDelay)
	}
	if c.MaxWait <= 0 {
		c.MaxWait = 10
	}
	if c.MaxMessageSize <= 0 {
		c.MaxMessageSize = 4095
	}
	if int64(c.MaxMessageSize) > 1<<32-1 {
		return bad("MaxMessageSize %d exceeds 2^32-1", c.MaxMessageSize)
	}
	if c.QueueSize <= 0 {
		c.QueueSize = 16
	}
	if c.Logger == nil {
		c.Logger = slog.New(discard{})
	} else {
		c.Logger = logguard.Logger(c.Logger, "isotp")
	}
	if c.Metrics == nil {
		c.Metrics = NopMetrics{}
	}
	return c, nil
}

// encodeSTmin converts a duration to the STmin byte.
func encodeSTmin(d time.Duration) (byte, error) {
	switch {
	case d < 0:
	case d < time.Millisecond && d%(100*time.Microsecond) == 0 && d > 0:
		return byte(0xF0 + d/(100*time.Microsecond)), nil
	case d%time.Millisecond == 0 && d <= 127*time.Millisecond:
		return byte(d / time.Millisecond), nil
	}
	return 0, fmt.Errorf("%w: isotp: STmin %v (0..127 ms in ms steps, or 100..900 µs in 100 µs steps)", canbus.ErrInvalidOption, d)
}

// EncodeSTmin is the STmin byte of a duration, for kernel sockets and
// tools.
func EncodeSTmin(d time.Duration) (byte, error) { return encodeSTmin(d) }

// DecodeSTmin converts an STmin byte to a duration. Reserved values mean
// 127 ms, as ISO 15765-2 requires of a sender.
func DecodeSTmin(b byte) time.Duration {
	switch {
	case b <= 0x7F:
		return time.Duration(b) * time.Millisecond
	case b >= 0xF1 && b <= 0xF9:
		return time.Duration(b-0xF0) * 100 * time.Microsecond
	}
	return 127 * time.Millisecond
}

type discard struct{}

func (discard) Enabled(context.Context, slog.Level) bool  { return false }
func (discard) Handle(context.Context, slog.Record) error { return nil }
func (d discard) WithAttrs([]slog.Attr) slog.Handler      { return d }
func (d discard) WithGroup(string) slog.Handler           { return d }
