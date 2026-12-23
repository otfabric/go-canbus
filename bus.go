// SPDX-License-Identifier: MIT

package canbus

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canbus/internal/logguard"
	"github.com/otfabric/go-canbus/internal/observe"
)

// Overflow is the policy of a subscription whose queue is full. Under
// every policy the bus reader never waits for a subscriber: a frame that
// cannot be queued is lost for that subscription, counted
// ([Subscription.Dropped], [Stats].Dropped) and announced on the next
// frame it delivers ([Frame.LostBefore]).
type Overflow uint8

// Overflow policies.
const (
	// DropNewest discards the frame that does not fit.
	DropNewest Overflow = iota
	// DropOldest discards the oldest queued frame to make room, so the
	// queue holds the newest frames (the default since v0.12.0).
	DropOldest
	// Block is DropNewest.
	//
	// Deprecated: Block made the bus reader wait until the subscriber
	// took the frame, so one slow subscriber held up every other
	// subscription of the bus. Since v0.12.0 no subscriber can: Block
	// discards the frame that does not fit, as DropNewest. Size the queue
	// ([WithQueueSize]) for the bursts the subscriber must absorb, and
	// watch [Frame.LostBefore].
	Block
)

// DefaultQueueSize is the queue capacity of a subscription that does not
// set one.
const DefaultQueueSize = 1024

// DefaultObservationQueueSize is the number of observations (calls into
// [Metrics], log records) a [Bus] holds for its observation goroutine
// when [WithObservationQueueSize] does not set it.
const DefaultObservationQueueSize = 1024

// SecurityObservationQueueSize is the number of security observations
// (calls into [Metrics] OnDrop, OnError and OnStateChange) that wait for
// the bus's security observation goroutine; one that does not fit is
// dropped and counted in [Stats].SecurityObservationsDropped. Frames,
// queue depths and log records never take their place, and losses (OnDrop,
// one per frame at worst) leave a quarter of it to failures and state
// changes.
const SecurityObservationQueueSize = 256

// DefaultCloseTimeout bounds [Bus.Close] when [WithCloseTimeout] does not
// set it.
const DefaultCloseTimeout = time.Second

// MaxCloseTimeout is the largest close timeout [WithCloseTimeout] accepts.
// Close is bounded so that a shutdown cannot hang on application code;
// a bound longer than this would be one in name only.
const MaxCloseTimeout = time.Minute

// Bus shares one [Transport] between many users. A single reader
// goroutine receives every frame and hands a copy to each [Subscription]
// whose filters it passes; Send may be called from any goroutine.
//
// The Bus owns the transport: Close closes it. Subscriptions can be added
// and closed at any time, also while frames arrive. A frame read while no
// subscription exists reaches nobody: to receive from the first frame on,
// create the bus with [WithStartOnSubscribe].
//
// The reader runs no application code other than the transport: it never
// waits for a subscriber, and [Metrics] and the logger run on the bus's
// observation goroutine (see [Metrics]).
//
// On an [XLTransport] the bus also carries CAN XL frames: [Bus.SendXL]
// sends them and subscriptions opened [WithXL] receive them.
type Bus struct {
	t         Transport
	xt        XLTransport // t, when it carries CAN XL
	iface     string
	log       *slog.Logger
	metrics   Metrics
	xlMetrics XLMetrics // metrics, when it observes CAN XL
	observe   bool      // metrics are not NopMetrics: the bus reports to them
	logs      bool      // a logger is configured: the bus logs to it
	dc        DropCounter

	obs          *observe.Lane[observation] // nil when neither observe nor logs
	obsSize      int
	obsDropped   uint64                     // observation drops already logged (the observation goroutine's)
	secDropped   uint64                     // security observation drops already logged (the observation goroutine's)
	sec          *observe.Lane[observation] // the security observations; nil when not observe
	closeTimeout time.Duration
	abandoned    observe.Abandonment
	rcall        *observe.Call // the reader's calls into the transport

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{} // closed when the reader has stopped

	mu   sync.Mutex
	subs atomic.Pointer[[]*Subscription] // copy on write
	err  error                           // why the reader stopped

	dmu       sync.RWMutex // the reader delivers under RLock; Close ends the subscriptions under Lock
	subsEnded bool

	state     atomic.Uint32
	closing   atomic.Bool
	closed    chan struct{} // closed when Close has returned
	startOnce sync.Once
	lazy      bool // WithStartOnSubscribe

	txFrames, txBytes, rxFrames, rxBytes, rxErrors, dropped, txErrors, rxFailures atomic.Uint64
	tdrops                                                                        atomic.Uint64 // the transport's drop total, as the reader last read it

	rd reader // the state of the reader goroutine
}

// Option configures a [Bus].
type Option func(*Bus) error

// WithLogger logs bus events (state changes, receive errors, drops) to l.
// A nil logger, the default, logs nothing.
//
// The bus calls l's handler (Enabled included) only on its observation
// goroutine, never on the reader or on the goroutine that calls Send; see
// [Metrics] for that goroutine. The handler is guarded: an entry whose
// handler panics is lost, the failure is reported once more through the
// handler (dropped when that panics too), and the bus goes on. A handler
// that calls runtime.Goexit loses the entry, and the observation goroutine
// goes on on a new goroutine.
func WithLogger(l *slog.Logger) Option {
	return func(b *Bus) error { b.log = l; return nil }
}

// WithMetrics reports frames, drops, errors and state changes to m. See
// [Metrics] for the goroutine the callbacks run on, what they may call
// and what happens when one does not return normally.
func WithMetrics(m Metrics) Option {
	return func(b *Bus) error { b.metrics = m; return nil }
}

// WithObservationQueueSize sets how many observations (calls into
// [Metrics] for frames and queue depths, log records) wait for the
// observation goroutine (default [DefaultObservationQueueSize]). The
// security observations have [SecurityObservationQueueSize] of their own. An observation that does not fit is
// dropped and counted ([Stats].ObservationsDropped). n must be positive.
func WithObservationQueueSize(n int) Option {
	return func(b *Bus) error {
		if n <= 0 {
			return fmt.Errorf("%w: observation queue size %d", ErrInvalidOption, n)
		}
		b.obsSize = n
		return nil
	}
}

// WithCloseTimeout bounds [Bus.Close] (default [DefaultCloseTimeout]): how
// long it waits for the transport's Close, for the reader and for the
// observations still queued; the reader, the security observations and the
// other observations each get at least a grace of 50 ms after the
// transport's Close. d must be positive
// and at most [MaxCloseTimeout].
func WithCloseTimeout(d time.Duration) Option {
	return func(b *Bus) error {
		if d <= 0 || d > MaxCloseTimeout {
			return fmt.Errorf("%w: close timeout %v", ErrInvalidOption, d)
		}
		b.closeTimeout = d
		return nil
	}
}

// WithStartOnSubscribe defers the bus's reader until the first
// [Bus.Subscribe]. Until then frames wait in the transport (a SocketCAN
// socket's receive buffer), so the first subscription sees them all;
// without this option the reader starts in NewBus and frames that arrive
// before the first subscription are lost. Error state ([Bus.State]) is
// tracked once the reader runs.
func WithStartOnSubscribe() Option {
	return func(b *Bus) error { b.lazy = true; return nil }
}

// WithInterfaceName sets the name reported to logs and metrics. By default
// it is the transport's [Namer] name, if any.
func WithInterfaceName(name string) Option {
	return func(b *Bus) error { b.iface = name; return nil }
}

// NewBus starts a bus on t. The reader goroutine starts at once and keeps
// draining the transport even while there are no subscriptions, so that
// a transport's own receive queue does not overflow.
func NewBus(t Transport, opts ...Option) (*Bus, error) {
	if t == nil {
		return nil, fmt.Errorf("%w: nil transport", ErrInvalidOption)
	}
	b := &Bus{t: t, done: make(chan struct{}), closed: make(chan struct{}),
		obsSize: DefaultObservationQueueSize, closeTimeout: DefaultCloseTimeout}
	if n, ok := t.(Namer); ok {
		b.iface = n.Name()
	}
	for _, o := range opts {
		if err := o(b); err != nil {
			return nil, err
		}
	}
	if b.log == nil {
		b.log = slog.New(discardHandler{})
	} else {
		b.log = logguard.Logger(b.log, "canbus")
		b.logs = true
	}
	if b.metrics == nil {
		b.metrics = NopMetrics{}
	}
	_, nop := b.metrics.(NopMetrics)
	b.observe = !nop
	b.metrics = guardMetrics(b.metrics, func(callback string, value any, stack []byte) {
		logCallback(b.log, callback, value, stack)
	}, func(callback string, value any, stack []byte) {
		// On the security goroutine, which never waits for the logger.
		if b.logs {
			b.push(observation{kind: reportCallbackLog, op: callback, value: value}, stack)
		}
	})
	b.xlMetrics, _ = b.metrics.(XLMetrics)
	b.xt, _ = t.(XLTransport)
	b.dc, _ = t.(DropCounter)
	b.rcall = observe.NewCall(&b.abandoned)
	if b.observe || b.logs {
		b.obs = observe.NewLane(b.obsSize, &b.abandoned, b.deliverObservation)
	}
	if b.observe {
		b.sec = observe.NewLane(SecurityObservationQueueSize, &b.abandoned, b.deliverSecurity)
	}
	empty := []*Subscription{}
	b.subs.Store(&empty)
	b.ctx, b.cancel = context.WithCancel(context.Background())
	b.setState(StateActive)
	if !b.lazy {
		b.start()
	}
	return b, nil
}

func (b *Bus) start() { b.startOnce.Do(func() { go b.run() }) }

// Name returns the interface name of the bus, possibly "".
func (b *Bus) Name() string { return b.iface }

// Transport returns the transport of the bus. Do not call its Receive: the
// bus reader does.
func (b *Bus) Transport() Transport { return b.t }

// Send validates the frame and transmits it. It is safe for concurrent
// use. Its [Metrics] calls are made on the bus's
// observation goroutines.
func (b *Bus) Send(ctx context.Context, f *Frame) error {
	if err := f.Validate(); err != nil {
		return err
	}
	select {
	case <-b.ctx.Done():
		return ErrClosed
	default:
	}
	if err := b.t.Send(ctx, f); err != nil {
		if ctx.Err() == nil || !errors.Is(err, ctx.Err()) {
			b.txErrors.Add(1)
			if b.observe {
				b.push(observation{kind: reportError, op: "send", err: err}, nil)
			}
		}
		return err
	}
	b.txFrames.Add(1)
	b.txBytes.Add(uint64(len(f.Payload())))
	if b.observe {
		b.push(observation{kind: reportFrameSent, f: *f}, nil)
	}
	return nil
}

// SendXL validates a CAN XL frame and transmits it. It fails with
// [ErrUnsupported] when the transport does not carry CAN XL (is not an
// [XLTransport]). It is safe for concurrent use.
func (b *Bus) SendXL(ctx context.Context, x *XLFrame) error {
	if err := x.Validate(); err != nil {
		return err
	}
	if b.xt == nil {
		return fmt.Errorf("%w: the transport does not carry CAN XL frames", ErrUnsupported)
	}
	select {
	case <-b.ctx.Done():
		return ErrClosed
	default:
	}
	if err := b.xt.SendXL(ctx, x); err != nil {
		if ctx.Err() == nil || !errors.Is(err, ctx.Err()) {
			b.txErrors.Add(1)
			if b.observe {
				b.push(observation{kind: reportError, op: "send", err: err}, nil)
			}
		}
		return err
	}
	b.txFrames.Add(1)
	b.txBytes.Add(uint64(len(x.Data)))
	if b.observe && b.xlMetrics != nil {
		o := observation{kind: reportXLFrameSent, x: *x}
		o.x.Data = nil
		b.push(o, x.Data)
	}
	return nil
}

// State returns the current bus state.
func (b *Bus) State() State { return State(b.state.Load() & 0xFF) }

// setState changes the state and queues its reports.
func (b *Bus) setState(s State) {
	old := State(b.state.Swap(uint32(s)) & 0xFF) // state only ever holds a State
	if old == s {
		return
	}
	if b.observe {
		b.push(observation{kind: reportState, from: old, to: s}, nil)
	}
	if b.logs && old != StateUnknown {
		b.push(observation{kind: reportStateLog, from: old, to: s}, nil)
	}
}

// Stats returns the bus counters.
func (b *Bus) Stats() Stats {
	st := Stats{
		TxFrames: b.txFrames.Load(), TxBytes: b.txBytes.Load(),
		RxFrames: b.rxFrames.Load(), RxBytes: b.rxBytes.Load(), RxErrors: b.rxErrors.Load(),
		Dropped: b.dropped.Load(), TxErrors: b.txErrors.Load(), RxFailure: b.rxFailures.Load(),
	}
	if b.obs != nil {
		st.ObservationsDropped = b.obs.Dropped()
	}
	if b.sec != nil {
		st.SecurityObservationsDropped = b.sec.Dropped()
	}
	st.Abandoned = b.abandoned.Now() // before the total: never above it
	st.AbandonedTotal = b.abandoned.Total()
	return st
}

// Err returns why the reader stopped: nil while it runs, [ErrClosed] after
// Close, or the transport error that ended it.
func (b *Bus) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}

// Done returns a channel closed when the bus reader has stopped. After a
// Close that abandoned the reader (its transport's Receive ignored Close),
// it closes once that Receive returns.
func (b *Bus) Done() <-chan struct{} { return b.done }

// Close stops the reader, closes every subscription and the transport,
// and delivers the observations still queued. It waits for each at most
// until the close timeout ([WithCloseTimeout]) after it started, and gives
// the reader, the security observations and the other observations each at
// least a grace of 50 ms after the transport's Close, so Close returns at
// most 150 ms after the close timeout. A transport's Close or Receive (a method of the error Receive
// returned included), or a [Metrics] callback or log handler, that has not
// returned by then is abandoned (counted in [Stats].Abandoned until it
// returns and in [Stats].AbandonedTotal; nothing the bus does depends on
// its result), and the observations still queued are dropped and counted.
//
// Close returns the error of the transport's Close, an error naming the
// panic when that Close panicked (recovered, and logged), or an error
// wrapping [ErrTimeout] when it did not return in time. Close is safe to
// call more than once and from multiple goroutines: a later call waits
// for the first to finish (within the same bound) and returns nil. Blocked
// Send calls and the blocked Receive calls of the subscriptions return
// [ErrClosed]. A callback may call Close; that Close waits for the
// goroutine that runs the callback, so it returns at the close timeout and counts the callback as abandoned until it returns.
func (b *Bus) Close() error {
	if !b.closing.CompareAndSwap(false, true) {
		<-b.closed
		return nil
	}
	defer close(b.closed)
	deadline := time.Now().Add(b.closeTimeout)
	b.mu.Lock()
	if b.err == nil {
		b.err = ErrClosed
	}
	b.mu.Unlock()
	b.cancel()
	err := b.closeTransport(deadline)
	b.startOnce.Do(func() { close(b.done) }) // a deferred reader that never started
	step, _ := observe.StepDeadline(deadline)
	t := time.NewTimer(time.Until(step))
	select {
	case <-b.done:
	case <-t.C:
		b.rcall.Abandon()
	}
	t.Stop()
	b.closeSubs()
	b.setState(StateClosed)
	if b.sec != nil { // first: a callback that fails there is logged by obs
		step, _ = observe.StepDeadline(deadline)
		b.sec.Close(step)
	}
	if b.obs != nil {
		step, _ = observe.StepDeadline(deadline)
		b.obs.Close(step)
	}
	return err
}

// closeTransport closes the transport on a goroutine of its own and waits
// for it until deadline. A panic there is recovered, logged and returned.
func (b *Bus) closeTransport(deadline time.Time) error {
	err, ok := observe.Run(&b.abandoned, deadline, errTransportExited, b.t.Close)
	if !ok {
		return fmt.Errorf("%w: the transport's Close did not return within %v", ErrTimeout, b.closeTimeout)
	}
	if pe, isPanic := err.(*observe.PanicError); isPanic {
		pe.Op = "canbus: the transport's Close"
		if b.logs {
			b.push(observation{kind: reportCloseLog, err: pe}, nil)
		}
	}
	return err
}

// push queues an observation for the goroutine that delivers its kind.
func (b *Bus) push(o observation, payload []byte) {
	if o.kind.security() {
		if b.sec != nil {
			keep := 0
			if o.kind == reportDrop { // one per frame at worst: leave room for the rest
				keep = SecurityObservationQueueSize / 4
			}
			b.sec.PushKeep(o, payload, keep)
		}
		return
	}
	if b.obs != nil {
		b.obs.Push(o, payload)
	}
}

// run is the reader goroutine. It calls no application code but the
// transport: its Receive, ReceiveAny and Drops, and the methods of the
// error Receive returned (errors.Is), all between rcall's Enter and Leave.
// That code may end the goroutine with runtime.Goexit: the reader then
// goes on on a new goroutine, after that call (its state is in b.rd). It
// may panic: the reader recovers, counts a failed receive and ends the
// bus with an error naming the panic. Either way, when Close abandoned
// the call meanwhile, the reader ends.
func (b *Bus) run() {
	returned := false
	defer func() {
		if returned {
			b.closeSubs()
			close(b.done)
			return
		}
		var p any
		if b.rd.inTransport {
			p = recover() // nil after a runtime.Goexit
		}
		if !b.rcall.Leave() {
			close(b.done) // Close abandoned the call and ends the subscriptions
			return
		}
		if p == nil {
			go b.run()
			return
		}
		b.transportPanicked(p)
		b.closeSubs()
		close(b.done)
	}()
	b.read(&b.rd)
	returned = true
}

// errTransportExited is the receive error the reader reports when the
// transport's Receive or Drops, or a method of the error Receive returned,
// ended the reader goroutine.
var errTransportExited = errors.New("canbus: the transport ended the reader goroutine (runtime.Goexit)")

// transportPanic is the error a bus ends with when its transport's
// Receive, ReceiveAny or Drops, or a method of the error Receive
// returned, panicked on the reader. Its message formats the panic value
// only when asked, on the asking goroutine.
type transportPanic struct{ value any }

func (e *transportPanic) Error() string {
	return fmt.Sprintf("canbus: the transport panicked on the reader: %v", e.value)
}

// transportPanicked records a panic of the transport on the reader: a
// failed receive, reported to Metrics and the logger, and the reason the
// bus ends.
func (b *Bus) transportPanicked(p any) {
	err := &transportPanic{value: p}
	b.rxFailures.Add(1)
	b.setState(StateDown)
	if b.observe {
		b.push(observation{kind: reportError, op: "receive", err: err}, nil)
	}
	if b.logs {
		b.push(observation{kind: reportErrorLog, err: err}, nil)
	}
	b.mu.Lock()
	if b.err == nil {
		b.err = err
	}
	b.mu.Unlock()
}

// readerStage is the step the reader takes next.
type readerStage uint8

const (
	stageReceive readerStage = iota // read the next frame
	stageDeliver                    // deliver the frame read
	stageBackoff                    // wait after a failed receive
)

// reader is the state of the bus reader. Only the reader goroutine uses
// it; a goroutine that replaces one ended by runtime.Goexit takes it over
// (the go statement orders the two).
type reader struct {
	f           Frame
	x           XLFrame
	xl          bool // the frame read is x
	lastDrops   uint64
	backoff     time.Duration
	stage       readerStage
	inTransport bool // in a call of the transport
}

// reportKind is the call an observation makes.
type reportKind uint8

const (
	reportDrop        reportKind = iota + 1 // Metrics.OnDrop
	reportDropLog                           // the log entry of a transport's drops
	reportError                             // Metrics.OnError
	reportErrorLog                          // the log entry of a failed receive
	reportCloseLog                          // the log entry of a transport's Close that panicked
	reportState                             // Metrics.OnStateChange
	reportStateLog                          // the log entry of a state change
	reportFrame                             // Metrics.OnFrameReceived
	reportXLFrame                           // XLMetrics.OnXLFrameReceived
	reportQueue                             // Metrics.OnQueue
	reportFrameSent                         // Metrics.OnFrameSent
	reportXLFrameSent                       // XLMetrics.OnXLFrameSent
	reportCallbackLog                       // the log entry of a security callback that did not return normally
)

// security reports whether k is a security observation: a loss, a failure
// or a state change. They have a queue and a goroutine of their own, so
// that neither the traffic nor a callback or log handler that waits takes
// their place.
func (k reportKind) security() bool {
	return k == reportDrop || k == reportError || k == reportState
}

// observation is one call into Metrics or the logger, with the values it
// needs, owned by the bus. A CAN XL frame's payload travels beside it.
type observation struct {
	kind            reportKind
	reason          DropReason
	from, to        State
	n               uint64
	depth, capacity int
	op              string
	err             error
	value           any // what a callback ended with
	f               Frame
	x               XLFrame // Data: the payload given with it
}

// deliverObservation makes the call of o on the observation goroutine.
func (b *Bus) deliverObservation(o *observation, payload []byte) {
	if d := b.obs.Dropped(); d > b.obsDropped && b.logs {
		b.log.Warn("canbus: observations dropped", "interface", b.iface, "count", d-b.obsDropped)
		b.obsDropped = d
	}
	if b.sec != nil && b.logs {
		if d := b.sec.Dropped(); d > b.secDropped {
			b.log.Warn("canbus: security observations dropped", "interface", b.iface, "count", d-b.secDropped)
			b.secDropped = d
		}
	}
	switch o.kind {
	case reportDropLog:
		b.log.Warn("canbus: frames lost", "interface", b.iface, "reason", o.reason.String(), "count", o.n)
	case reportErrorLog:
		b.log.Warn("canbus: receive failed", "interface", b.iface, "error", o.err)
	case reportCloseLog:
		b.log.Error("canbus: close failed", "interface", b.iface, "error", o.err)
	case reportStateLog:
		b.log.Info("canbus: state changed", "interface", b.iface, "from", o.from.String(), "to", o.to.String())
	case reportFrame:
		b.metrics.OnFrameReceived(b.iface, &o.f)
	case reportXLFrame:
		x := o.x
		x.Data = payload
		b.xlMetrics.OnXLFrameReceived(b.iface, &x)
	case reportQueue:
		b.metrics.OnQueue(b.iface, o.depth, o.capacity)
	case reportFrameSent:
		b.metrics.OnFrameSent(b.iface, &o.f)
	case reportXLFrameSent:
		x := o.x
		x.Data = payload
		b.xlMetrics.OnXLFrameSent(b.iface, &x)
	case reportCallbackLog:
		logCallback(b.log, o.op, o.value, payload)
	case reportDrop, reportError, reportState: // on the security lane (push)
	}
}

// deliverSecurity makes the call of o on the security observation
// goroutine. It never calls the logger.
func (b *Bus) deliverSecurity(o *observation, _ []byte) {
	switch o.kind {
	case reportDrop:
		b.metrics.OnDrop(b.iface, o.reason, o.n)
	case reportError:
		b.metrics.OnError(b.iface, o.op, o.err)
	case reportState:
		b.metrics.OnStateChange(b.iface, o.from, o.to)
	case reportDropLog, reportErrorLog, reportCloseLog, reportStateLog, reportFrame, reportXLFrame,
		reportQueue, reportFrameSent, reportXLFrameSent, reportCallbackLog: // on the ordinary lane (push)
	}
}

// read runs the reader until the bus closes or the transport ends. It
// starts where a previous goroutine left rd.
func (b *Bus) read(rd *reader) {
	if rd.inTransport {
		// The transport ended the previous goroutine: a failed receive.
		rd.inTransport = false
		b.receiveFailed(rd, errTransportExited, false)
	}
	for {
		switch rd.stage {
		case stageReceive:
			if !b.receive(rd) {
				return
			}
		case stageDeliver:
			rd.stage = stageReceive
			b.deliver(rd)
		case stageBackoff:
			// Back off on repeated failures so a failing transport does
			// not spin, but stay responsive to Close.
			rd.stage = stageReceive
			t := time.NewTimer(rd.backoff)
			select {
			case <-b.ctx.Done():
				t.Stop()
			case <-t.C:
			}
		}
	}
}

// deliver hands the frame read to every subscription whose filters it
// passes. Nothing here waits: a full queue loses the frame for that
// subscription.
func (b *Bus) deliver(rd *reader) {
	b.dmu.RLock()
	defer b.dmu.RUnlock()
	if b.subsEnded {
		return
	}
	for _, s := range *b.subs.Load() {
		if rd.xl {
			s.deliverXL(&rd.x, rd.lastDrops)
		} else {
			s.deliver(&rd.f, rd.lastDrops)
		}
	}
}

// receive reads the next frame into rd and records what it changes. It
// reports false when the reader is to stop.
func (b *Bus) receive(rd *reader) bool {
	if !b.rcall.Enter() {
		return false // Close gave up on the reader
	}
	var err error
	rd.inTransport = true
	if b.xt != nil {
		rd.xl, err = b.xt.ReceiveAny(b.ctx, &rd.f, &rd.x)
	} else {
		rd.xl = false
		err = b.t.Receive(b.ctx, &rd.f)
	}
	if b.dc != nil {
		if n, reason := b.dc.Drops(); n > rd.lastDrops {
			d := n - rd.lastDrops
			rd.lastDrops = n
			b.tdrops.Store(n)
			b.dropped.Add(d)
			if b.observe {
				b.push(observation{kind: reportDrop, reason: reason, n: d}, nil)
			}
			if b.logs {
				b.push(observation{kind: reportDropLog, reason: reason, n: d}, nil)
			}
		}
	}
	// The error's methods are the transport's code: classify it before
	// leaving the transport, so that Close counts a call that does not
	// return and a runtime.Goexit or panic there is handled as in Receive.
	var closed, down bool
	if err != nil {
		closed = b.ctx.Err() != nil || errors.Is(err, ErrClosed)
		down = !closed && errors.Is(err, ErrInterfaceDown)
	}
	rd.inTransport = false
	if !b.rcall.Leave() {
		return false // Close abandoned the reader while it was in the transport
	}
	if err != nil {
		if closed {
			b.mu.Lock()
			if b.err == nil {
				b.err = err
			}
			b.mu.Unlock()
			return false
		}
		b.receiveFailed(rd, err, down)
		return true
	}
	rd.backoff = 0
	if b.State() == StateDown {
		b.setState(StateActive)
	}
	b.rxFrames.Add(1)
	if rd.xl {
		b.rxBytes.Add(uint64(len(rd.x.Data)))
		if b.observe && b.xlMetrics != nil {
			o := observation{kind: reportXLFrame, x: rd.x}
			o.x.Data = nil
			b.push(o, rd.x.Data)
		}
	} else {
		if rd.f.Flags&FlagError != 0 {
			b.rxErrors.Add(1)
			b.trackErrorState(rd)
		} else {
			b.rxBytes.Add(uint64(len(rd.f.Payload())))
		}
		if b.observe {
			b.push(observation{kind: reportFrame, f: rd.f}, nil)
		}
	}
	rd.stage = stageDeliver
	return true
}

// receiveFailed records a receive that failed with err (down: it wraps
// ErrInterfaceDown); the reader backs off before the next.
func (b *Bus) receiveFailed(rd *reader, err error, down bool) {
	b.rxFailures.Add(1)
	if b.observe {
		b.push(observation{kind: reportError, op: "receive", err: err}, nil)
	}
	if b.logs {
		b.push(observation{kind: reportErrorLog, err: err}, nil)
	}
	if down {
		b.setState(StateDown)
	}
	rd.backoff = min(max(2*rd.backoff, time.Millisecond), time.Second)
	rd.stage = stageBackoff
}

// trackErrorState follows the controller state reported by the error
// frame in rd.
func (b *Bus) trackErrorState(rd *reader) {
	info, _ := ParseError(&rd.f)
	switch {
	case info.Class&ErrClassBusOff != 0:
		b.setState(StateBusOff)
	case info.Class&ErrClassRestarted != 0:
		b.setState(StateActive)
	case info.Class&ErrClassController != 0:
		c := info.Controller
		switch {
		case c&(CtrlRxPassive|CtrlTxPassive) != 0:
			b.setState(StatePassive)
		case c&(CtrlRxWarning|CtrlTxWarning) != 0:
			b.setState(StateWarning)
		case c&CtrlActive != 0:
			b.setState(StateActive)
		}
	}
}

// closeSubs ends every subscription with the reason the reader stopped.
// No frame is delivered after it.
func (b *Bus) closeSubs() {
	b.dmu.Lock()
	b.subsEnded = true
	b.dmu.Unlock()
	b.mu.Lock()
	subs := *b.subs.Load()
	empty := []*Subscription{}
	b.subs.Store(&empty)
	err := b.err
	b.mu.Unlock()
	for _, s := range subs {
		s.end(err)
	}
}

// SubscribeOption configures a [Subscription].
type SubscribeOption func(*Subscription)

// WithFilters selects the frames the subscription receives. Without it,
// every data and remote frame is received and no error frame.
func WithFilters(fs FilterSet) SubscribeOption {
	return func(s *Subscription) {
		fs.Filters = append([]Filter(nil), fs.Filters...)
		s.filters = fs
	}
}

// WithXL makes the subscription receive CAN XL frames too: CAN, CAN FD
// and CAN XL frames share its queue in arrival order and are read with
// [Subscription.ReceiveAny] ([Subscription.Receive] and
// [Subscription.ReceiveXL] skip the other kind, as does
// [Subscription.TryReceive]; [Subscription.Frames] is nil). The subscription's filters select CAN XL frames as Linux's
// CAN_RAW_FILTER does ([FilterSet.MatchXL]). Without it, CAN XL frames are
// not delivered, as to a SocketCAN socket without CAN_RAW_XL_FRAMES.
func WithXL() SubscribeOption {
	return func(s *Subscription) { s.xl = true }
}

// WithQueueSize sets the queue capacity (default [DefaultQueueSize]).
func WithQueueSize(n int) SubscribeOption {
	return func(s *Subscription) {
		if n > 0 {
			s.capacity = n
		}
	}
}

// WithOverflow sets the policy when the queue is full (default
// [DropOldest]: the newest frames are kept).
func WithOverflow(o Overflow) SubscribeOption {
	return func(s *Subscription) { s.overflow = o }
}

// WithoutEcho drops frames the transport marks as this socket's own
// transmissions ([Frame.Echo]).
func WithoutEcho() SubscribeOption {
	return func(s *Subscription) { s.noEcho = true }
}

// Subscribe adds a subscription. It returns [ErrClosed] when the bus is
// closed.
func (b *Bus) Subscribe(opts ...SubscribeOption) (*Subscription, error) {
	s := &Subscription{bus: b, capacity: DefaultQueueSize, overflow: DropOldest, done: make(chan struct{}),
		ready: make(chan struct{}, 1)}
	for _, o := range opts {
		o(s)
	}
	if s.xl {
		s.ach = make(chan anyFrame, s.capacity)
	} else {
		s.ch = make(chan Frame, s.capacity)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return nil, ErrClosed
	}
	s.seen = b.tdrops.Load()
	old := *b.subs.Load()
	next := make([]*Subscription, len(old), len(old)+1)
	copy(next, old)
	next = append(next, s)
	b.subs.Store(&next)
	b.start()
	return s, nil
}

func (b *Bus) unsubscribe(s *Subscription) {
	b.mu.Lock()
	defer b.mu.Unlock()
	old := *b.subs.Load()
	next := make([]*Subscription, 0, len(old))
	for _, o := range old {
		if o != s {
			next = append(next, o)
		}
	}
	b.subs.Store(&next)
}

// Subscription receives the frames of a [Bus] that pass its filters,
// through a bounded queue. The bus reader never waits for it: a frame
// that does not fit is lost for this subscription (see [Overflow]),
// counted in [Subscription.Dropped], and the next frame it delivers says
// how many were lost before it ([Frame.LostBefore],
// [XLFrame.LostBefore]). Its methods may be used from several
// goroutines; each frame goes to one receiver.
type Subscription struct {
	bus      *Bus
	filters  FilterSet
	capacity int
	overflow Overflow
	noEcho   bool
	xl       bool

	ch       chan Frame    // without WithXL
	ach      chan anyFrame // WithXL: every kind, in arrival order
	done     chan struct{}
	endOnce  sync.Once
	errMu    sync.Mutex
	err      error
	received atomic.Uint64
	dropped  atomic.Uint64

	// Under qmu: the frames lost since the last frame queued, and the
	// transport's drop total when it was queued.
	gap, seen uint64

	// Under DropOldest the reader discards the head of the queue, so the
	// loss precedes the frame the consumer takes next, which is already
	// queued: the receive methods and TryReceive add it when they take
	// that frame. Once Frames was called the consumer reads the queue
	// directly, so the reader discards the whole queue instead and the
	// next frame queued, the next one read, announces the loss. qmu orders
	// the reader's queueing and discards with a take and with Frames.
	qmu     sync.Mutex
	pending uint64        // under qmu: discarded since the consumer's last take
	raw     atomic.Bool   // Frames was called (set under qmu)
	ready   chan struct{} // a frame was queued: wakes a waiting receive (Ready)
}

// lost returns the LostBefore of the next frame queued when the
// transport's drop total is tdrops.
func (s *Subscription) lost(tdrops uint64) uint64 {
	return s.gap + (tdrops - s.seen)
}

// queued records that a frame was queued.
func (s *Subscription) queued() {
	s.signal()
	if s.bus.observe {
		s.bus.push(observation{kind: reportQueue, depth: len(s.ch) + len(s.ach), capacity: s.capacity}, nil)
	}
}

// signal makes Ready ready, unless it is already.
func (s *Subscription) signal() {
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

// deliver queues f for s on the reader; tdrops is the transport's drop
// total.
func (s *Subscription) deliver(f *Frame, tdrops uint64) {
	if s.noEcho && f.Echo {
		return
	}
	if !s.filters.Match(f) {
		return
	}
	// Count before queueing: a consumer that has the frame sees it counted.
	s.received.Add(1)
	var ok bool
	if s.xl {
		a := anyFrame{f: *f}
		ok = s.enqueueAny(&a, tdrops)
	} else {
		v := *f
		ok = s.enqueue(&v, tdrops)
	}
	if !ok {
		s.received.Add(^uint64(0))
		return
	}
	s.queued()
}

// anyFrame is a queued frame of a subscription opened WithXL: f, or the
// CAN XL frame x (with its own payload).
type anyFrame struct {
	f  Frame
	x  XLFrame
	xl bool
}

func (a *anyFrame) setLost(n uint64) {
	if a.xl {
		a.x.LostBefore = n
	} else {
		a.f.LostBefore = n
	}
}

func (a anyFrame) lostBefore() uint64 {
	if a.xl {
		return a.x.LostBefore
	}
	return a.f.LostBefore
}

// deliverXL is deliver for a CAN XL frame.
func (s *Subscription) deliverXL(x *XLFrame, tdrops uint64) {
	if !s.xl || (s.noEcho && x.Echo) || !s.filters.MatchXL(x) {
		return
	}
	s.received.Add(1)
	a := anyFrame{x: x.Clone(), xl: true} // the bus reader reuses x.Data
	if !s.enqueueAny(&a, tdrops) {
		s.received.Add(^uint64(0))
		return
	}
	s.queued()
}

// enqueue queues v following the subscription's overflow policy, with its
// LostBefore set. It reports false when v was not queued. It never waits.
func (s *Subscription) enqueue(v *Frame, tdrops uint64) bool {
	s.qmu.Lock()
	defer s.qmu.Unlock()
	for {
		v.LostBefore = s.lost(tdrops)
		select {
		case s.ch <- *v:
			s.gap, s.seen = 0, tdrops
			return true
		default:
		}
		if s.overflow != DropOldest {
			s.drop()
			return false
		}
		evictOldest(s, s.ch, frameLost)
	}
}

// evictOldest discards the oldest frame of a full queue (under qmu),
// unless the subscriber took it meanwhile (there is room then). The frame
// and the losses it carried precede the frame now at the head: a receive
// method or TryReceive adds them when it takes that frame. Once Frames was
// called the consumer reads the queue directly, so a queued frame cannot
// carry them: evictOldest then discards the whole queue, and the next
// frame queued, which is then the next one read, announces every frame
// discarded and the losses they carried.
func evictOldest[T any](s *Subscription, ch chan T, lostBefore func(T) uint64) {
	raw := s.raw.Load()
	n := uint64(0)
	for {
		select {
		case old := <-ch:
			n++
			if raw {
				s.gap += 1 + lostBefore(old)
				continue
			}
			s.pending += 1 + lostBefore(old)
		default:
		}
		break
	}
	s.countDrops(n)
}

// enqueueAny is enqueue for a subscription opened WithXL.
func (s *Subscription) enqueueAny(a *anyFrame, tdrops uint64) bool {
	s.qmu.Lock()
	defer s.qmu.Unlock()
	for {
		a.setLost(s.lost(tdrops))
		select {
		case s.ach <- *a:
			s.gap, s.seen = 0, tdrops
			return true
		default:
		}
		if s.overflow != DropOldest {
			s.drop()
			return false
		}
		evictOldest(s, s.ach, anyFrame.lostBefore)
	}
}

// drop counts a frame this subscription lost, announced on the next frame
// queued.
func (s *Subscription) drop() {
	s.gap++
	s.countDrops(1)
}

// countDrops counts n frames this subscription lost, each in the
// cumulative totals ([Subscription.Dropped], [Stats].Dropped).
func (s *Subscription) countDrops(n uint64) {
	if n == 0 {
		return
	}
	s.dropped.Add(n)
	s.bus.dropped.Add(n)
	if s.bus.observe {
		s.bus.push(observation{kind: reportDrop, reason: DropQueueFull, n: n}, nil)
	}
}

// take takes the next value of a queue, if any, with the frames
// discarded before it added (addLost).
func take[T any](s *Subscription, ch chan T, addLost func(T, uint64) T) (T, bool) {
	s.qmu.Lock()
	defer s.qmu.Unlock()
	select {
	case v := <-ch:
		if s.pending > 0 {
			v = addLost(v, s.pending)
			s.pending = 0
		}
		if len(ch) > 0 {
			s.signal() // more is queued: wake another waiting receive
		}
		return v, true
	default:
		var zero T
		return zero, false
	}
}

// testHookEmptyTake, when set, runs in receive after a take found the
// queue empty and before receive looks at the end of the subscription.
var testHookEmptyTake func()

// receive takes the next value of a queue, like [Subscription.Receive].
func receive[T any](ctx context.Context, s *Subscription, ch chan T, addLost func(T, uint64) T) (T, error) {
	var zero T
	for {
		if v, ok := take(s, ch, addLost); ok {
			return v, nil
		}
		if testHookEmptyTake != nil {
			testHookEmptyTake()
		}
		select {
		case <-s.done:
			// Ended. The reader may have queued a last frame after the
			// take above and before it ended the subscription.
			if v, ok := take(s, ch, addLost); ok {
				return v, nil
			}
			return zero, s.Err()
		default:
		}
		select {
		case <-s.ready:
		case <-s.done: // take what was queued before the end
		case <-ctx.Done():
			return zero, ctx.Err()
		}
	}
}

// The values pass by copy: a pointer through a func value would move
// them to the heap.

func frameLost(f Frame) uint64 { return f.LostBefore }

func addLostFrame(f Frame, n uint64) Frame { f.LostBefore += n; return f }

func addLostAny(a anyFrame, n uint64) anyFrame { a.setLost(a.lostBefore() + n); return a }

// keepLost keeps n frames lost before a value a receive method skipped,
// for the next value taken, when the receive ended without a value.
func (s *Subscription) keepLost(n uint64) {
	if n == 0 {
		return
	}
	s.qmu.Lock()
	s.pending += n // take adds it to the next value, also once Frames was called
	s.qmu.Unlock()
}

// Receive returns the next frame. It returns the context's error when ctx
// ends first, and, once the queue is empty, [ErrClosed] after Close or
// the error that stopped the bus. On a subscription opened [WithXL] it
// skips CAN XL frames (use [Subscription.ReceiveAny]); the frame it
// returns then counts in LostBefore the frames of both kinds lost before
// it, those announced on the frames it skipped included.
func (s *Subscription) Receive(ctx context.Context) (Frame, error) {
	if !s.xl {
		return receive(ctx, s, s.ch, addLostFrame)
	}
	var skipped uint64 // lost before the CAN XL frames skipped
	for {
		a, err := receive(ctx, s, s.ach, addLostAny)
		if err != nil {
			s.keepLost(skipped)
			return a.f, err
		}
		if !a.xl {
			a.f.LostBefore += skipped
			return a.f, nil
		}
		skipped += a.x.LostBefore
	}
}

// ReceiveXL returns the next CAN XL frame of a subscription opened
// [WithXL], like [Subscription.Receive], skipping CAN and CAN FD frames;
// the frame it returns counts in LostBefore the frames of both kinds lost
// before it, those announced on the frames it skipped included. Without
// WithXL it returns [ErrUnsupported].
func (s *Subscription) ReceiveXL(ctx context.Context) (XLFrame, error) {
	if !s.xl {
		return XLFrame{}, fmt.Errorf("%w: subscription opened without WithXL", ErrUnsupported)
	}
	var skipped uint64 // lost before the CAN and CAN FD frames skipped
	for {
		a, err := receive(ctx, s, s.ach, addLostAny)
		if err != nil {
			s.keepLost(skipped)
			return a.x, err
		}
		if a.xl {
			a.x.LostBefore += skipped
			return a.x, nil
		}
		skipped += a.f.LostBefore
	}
}

// ReceiveAny returns the next frame of any kind, in the order the bus
// received them: a CAN or CAN FD frame in f (xl false) or a CAN XL frame
// in x (xl true; x.Data is the subscription's copy, owned by the caller
// afterwards). Without [WithXL] it is [Subscription.Receive] into f.
func (s *Subscription) ReceiveAny(ctx context.Context, f *Frame, x *XLFrame) (xl bool, err error) {
	if !s.xl {
		*f, err = receive(ctx, s, s.ch, addLostFrame)
		return false, err
	}
	a, err := receive(ctx, s, s.ach, addLostAny)
	if err != nil {
		return false, err
	}
	if a.xl {
		*x = a.x
	} else {
		*f = a.f
	}
	return a.xl, nil
}

// Ready returns a channel that has a value when a frame may be queued,
// for use in select statements together with [Subscription.Done]: after
// a value from Ready, call [Subscription.TryReceive] until it reports
// false. A value may come with nothing queued (another receive took the
// frame); none is lost while frames are queued. The channel is never
// closed: once Done is closed, TryReceive returns what is still queued.
func (s *Subscription) Ready() <-chan struct{} { return s.ready }

// TryReceive returns the next frame, if one is queued, without waiting.
// It announces losses as the receive methods do: [Frame.LostBefore]
// counts the frames lost just before the frame it returns, under
// [DropOldest] those discarded from the queue included. On a
// subscription opened [WithXL] it skips CAN XL frames, as
// [Subscription.Receive] does. It may be called from several goroutines;
// each frame goes to one of them.
//
// It replaces Frames in a select loop:
//
//	for {
//		select {
//		case <-sub.Ready():
//			for f, ok := sub.TryReceive(); ok; f, ok = sub.TryReceive() {
//				handle(f) // f.LostBefore: frames lost just before f
//			}
//		case <-sub.Done():
//			for f, ok := sub.TryReceive(); ok; f, ok = sub.TryReceive() {
//				handle(f)
//			}
//			return sub.Err()
//		case <-ctx.Done():
//			return ctx.Err()
//		}
//	}
func (s *Subscription) TryReceive() (Frame, bool) {
	if !s.xl {
		return take(s, s.ch, addLostFrame)
	}
	var skipped uint64 // lost before the CAN XL frames skipped
	for {
		a, ok := take(s, s.ach, addLostAny)
		if !ok {
			s.keepLost(skipped)
			return Frame{}, false
		}
		if !a.xl {
			a.f.LostBefore += skipped
			return a.f, true
		}
		skipped += a.x.LostBefore
	}
}

// Frames returns the queue as a channel, for use in select statements
// together with [Subscription.Done]. The channel is never closed. A
// subscription opened [WithXL] has none (nil).
//
// Under [DropOldest], once Frames was called, a full queue discards all
// its frames, not only the oldest: a frame in the channel cannot be
// changed to announce a loss before it, so the next frame queued, which
// is the next one read, announces every frame discarded
// ([Frame.LostBefore]); each is counted ([Subscription.Dropped],
// [Stats].Dropped). Frames lost before Frames was first called are
// announced on the frame then at the head.
//
// Deprecated: use [Subscription.Ready] and [Subscription.TryReceive],
// which keep the newest frames of a full queue under DropOldest and
// announce each loss on the frame that follows it.
func (s *Subscription) Frames() <-chan Frame {
	if !s.raw.Load() {
		s.qmu.Lock()
		if !s.raw.Load() {
			s.rawLocked()
		}
		s.qmu.Unlock()
	}
	return s.ch
}

// rawLocked switches the subscription to Frames (under qmu). The losses
// a receive method would have added to the head of the queue are added
// to it now: the queue is taken out and put back, its head carrying them
// (the reader waits for qmu, and the queue was full at most).
func (s *Subscription) rawLocked() {
	if s.pending > 0 && s.ch != nil {
		q := make([]Frame, 0, len(s.ch))
	drain:
		for {
			select {
			case f := <-s.ch:
				q = append(q, f)
			default:
				break drain
			}
		}
		if len(q) > 0 {
			q[0].LostBefore += s.pending
		} else {
			s.gap += s.pending // the next frame queued announces them
		}
		s.pending = 0
		for _, f := range q {
			s.ch <- f
		}
	}
	s.raw.Store(true)
}

// Done returns a channel closed when the subscription ends.
func (s *Subscription) Done() <-chan struct{} { return s.done }

// Err returns why the subscription ended, or nil while it is open.
func (s *Subscription) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

// Received returns the number of frames queued so far.
func (s *Subscription) Received() uint64 { return s.received.Load() }

// Dropped returns the number of frames lost because the queue was full.
// Each loss is also announced on the next frame queued
// ([Frame.LostBefore]).
func (s *Subscription) Dropped() uint64 { return s.dropped.Load() }

// Close ends the subscription. Frames still queued can be read with
// Receive until it returns [ErrClosed], or with TryReceive until it
// reports false; a Receive that waits returns it at once. Close is safe to call more than once and from multiple goroutines.
func (s *Subscription) Close() error {
	s.bus.unsubscribe(s)
	s.end(ErrClosed)
	return nil
}

func (s *Subscription) end(err error) {
	s.endOnce.Do(func() {
		if err == nil {
			err = ErrClosed
		}
		s.errMu.Lock()
		s.err = err
		s.errMu.Unlock()
		close(s.done)
	})
}

// discardHandler is a slog.Handler that drops everything (slog.DiscardHandler
// needs Go 1.24).
type discardHandler struct{}

func (discardHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (discardHandler) Handle(context.Context, slog.Record) error { return nil }
func (d discardHandler) WithAttrs([]slog.Attr) slog.Handler      { return d }
func (d discardHandler) WithGroup(string) slog.Handler           { return d }
