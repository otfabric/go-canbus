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
)

// Overflow is the policy of a subscription whose queue is full.
type Overflow uint8

// Overflow policies.
const (
	// DropNewest discards the frame that does not fit (the default). The
	// reader never waits for a slow subscriber.
	DropNewest Overflow = iota
	// DropOldest discards the oldest queued frame to make room.
	DropOldest
	// Block makes the bus reader wait until the subscriber takes the
	// frame. A slow subscriber then delays every other subscription and
	// lets the transport's own queue overflow instead: use it only when
	// losing frames in this process is worse.
	Block
)

// DefaultQueueSize is the queue capacity of a subscription that does not
// set one.
const DefaultQueueSize = 1024

// Bus shares one [Transport] between many users. A single reader
// goroutine receives every frame and hands a copy to each [Subscription]
// whose filters it passes; Send may be called from any goroutine.
//
// The Bus owns the transport: Close closes it. Subscriptions can be added
// and closed at any time, also while frames arrive. A frame read while no
// subscription exists reaches nobody: to receive from the first frame on,
// create the bus with [WithStartOnSubscribe].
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
	observe   bool      // metrics are not NopMetrics: the reader reports to them
	logs      bool      // a logger is configured: the reader logs to it
	dc        DropCounter

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{} // closed when the reader has stopped

	mu   sync.Mutex
	subs atomic.Pointer[[]*Subscription] // copy on write
	err  error                           // why the reader stopped

	state     atomic.Uint32
	closeOnce sync.Once
	startOnce sync.Once
	lazy      bool // WithStartOnSubscribe

	txFrames, txBytes, rxFrames, rxBytes, rxErrors, dropped, txErrors, rxFailures atomic.Uint64

	rd reader // the state of the reader goroutine
}

// Option configures a [Bus].
type Option func(*Bus) error

// WithLogger logs bus events (state changes, receive errors, drops) to l.
// A nil logger, the default, logs nothing.
//
// The bus guards l's handler: an entry whose handler panics is lost, the
// failure is reported once more through the handler (dropped when that
// panics too), and the bus goes on. A handler that calls runtime.Goexit
// on the reader goroutine loses the entry, and the bus goes on on a new
// reader goroutine, as for a [Metrics] callback.
func WithLogger(l *slog.Logger) Option {
	return func(b *Bus) error { b.log = l; return nil }
}

// WithMetrics reports frames, drops, errors and state changes to m. See
// [Metrics] for the goroutines the callbacks run on, what they may call
// and what happens when one does not return normally.
func WithMetrics(m Metrics) Option {
	return func(b *Bus) error { b.metrics = m; return nil }
}

// WithStartOnSubscribe defers the bus's reader until the first
// [Bus.Subscribe] (or [Bus.Close]). Until then frames wait in the
// transport (a SocketCAN socket's receive buffer), so the first
// subscription sees them all; without this option the reader starts in
// NewBus and frames that arrive before the first subscription are lost.
// Error state ([Bus.State]) is tracked once the reader runs.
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
	b := &Bus{t: t, done: make(chan struct{})}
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
	b.metrics = guardMetrics(b.metrics, b.log)
	b.xlMetrics, _ = b.metrics.(XLMetrics)
	b.xt, _ = t.(XLTransport)
	b.dc, _ = t.(DropCounter)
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
// use.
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
			b.metrics.OnError(b.iface, "send", err)
		}
		return err
	}
	b.txFrames.Add(1)
	b.txBytes.Add(uint64(len(f.Payload())))
	b.metrics.OnFrameSent(b.iface, f)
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
			b.metrics.OnError(b.iface, "send", err)
		}
		return err
	}
	b.txFrames.Add(1)
	b.txBytes.Add(uint64(len(x.Data)))
	if b.xlMetrics != nil {
		b.xlMetrics.OnXLFrameSent(b.iface, x)
	}
	return nil
}

// State returns the current bus state.
func (b *Bus) State() State { return State(b.state.Load() & 0xFF) }

func (b *Bus) setState(s State) {
	old := State(b.state.Swap(uint32(s)) & 0xFF) // state only ever holds a State
	if old != s {
		b.metrics.OnStateChange(b.iface, old, s)
		if old != StateUnknown {
			b.log.Info("canbus: state changed", "interface", b.iface, "from", old.String(), "to", s.String())
		}
	}
}

// Stats returns the bus counters.
func (b *Bus) Stats() Stats {
	return Stats{
		TxFrames: b.txFrames.Load(), TxBytes: b.txBytes.Load(),
		RxFrames: b.rxFrames.Load(), RxBytes: b.rxBytes.Load(), RxErrors: b.rxErrors.Load(),
		Dropped: b.dropped.Load(), TxErrors: b.txErrors.Load(), RxFailure: b.rxFailures.Load(),
	}
}

// Err returns why the reader stopped: nil while it runs, [ErrClosed] after
// Close, or the transport error that ended it.
func (b *Bus) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}

// Done returns a channel closed when the bus reader has stopped.
func (b *Bus) Done() <-chan struct{} { return b.done }

// Close stops the reader, closes every subscription and the transport.
// It waits for the reader to stop. Close is safe to call more than once
// and from multiple goroutines; a call made while another one runs waits
// for it. Blocked Send calls and the blocked Receive calls of the
// subscriptions return [ErrClosed]. A [Metrics] callback on the reader
// goroutine must not call it (it would wait for itself): it starts it with
// "go bus.Close()".
func (b *Bus) Close() error {
	var err error
	b.closeOnce.Do(func() {
		b.mu.Lock()
		if b.err == nil {
			b.err = ErrClosed
		}
		b.mu.Unlock()
		b.cancel()
		err = b.t.Close()
		b.start() // a deferred reader ends at once and closes the subscriptions
		<-b.done
		b.setState(StateClosed)
	})
	return err
}

// run is the reader goroutine. Code the reader calls may end its goroutine
// with runtime.Goexit: a [Metrics] callback, the logger's handler, an
// application's [Transport]. The reader then goes on on a new goroutine,
// after that call: its state is in b.rd, and every call into such code is
// the last step the reader records before making it. A panic is not
// recovered here: Metrics and the logger are guarded where they are
// called, and a panic elsewhere ends the process.
func (b *Bus) run() {
	returned := false
	defer func() {
		if !returned {
			go b.run()
			return
		}
		b.closeSubs()
		close(b.done)
	}()
	b.read(&b.rd)
	returned = true
}

// errTransportExited is the receive error the reader reports when the
// transport's Receive or Drops ended the reader goroutine.
var errTransportExited = errors.New("canbus: the transport ended the reader goroutine (runtime.Goexit)")

// readerStage is the step the reader takes next.
type readerStage uint8

const (
	stageReceive       readerStage = iota // read the next frame
	stageSubscriptions                    // the frame's reports are made: take the subscriptions
	stageDeliver                          // deliver the frame to subs[sub:]
	stageBackoff                          // wait after a failed receive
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
	inTransport bool            // in a call of the transport
	subs        []*Subscription // the subscriptions of the frame (not modified: copy on write)
	sub         int             // the next subscription to deliver to
	reports     []report        // the calls into Metrics and the logger still to make, in order
	next        int             // the next report to make
}

func (rd *reader) add(r report) { rd.reports = append(rd.reports, r) }

// reportKind is the call a report makes.
type reportKind uint8

const (
	reportDrop     reportKind = iota + 1 // Metrics.OnDrop
	reportDropLog                        // the log entry of a transport's drops
	reportError                          // Metrics.OnError for "receive"
	reportErrorLog                       // the log entry of a failed receive
	reportState                          // Metrics.OnStateChange
	reportStateLog                       // the log entry of a state change
	reportFrame                          // Metrics.OnFrameReceived of the frame read
	reportXLFrame                        // XLMetrics.OnXLFrameReceived of the frame read
	reportQueue                          // Metrics.OnQueue
)

// report is one call of the reader into Metrics or the logger.
type report struct {
	kind            reportKind
	reason          DropReason
	from, to        State
	n               uint64
	depth, capacity int
	err             error
}

// read runs the reader until the bus closes or the transport ends. It
// starts where a previous goroutine left rd.
func (b *Bus) read(rd *reader) {
	if rd.inTransport {
		// The transport ended the previous goroutine: a failed receive.
		rd.inTransport = false
		b.receiveFailed(rd, errTransportExited)
	}
	for {
		b.emit(rd)
		switch rd.stage {
		case stageReceive:
			if !b.receive(rd) {
				b.emit(rd)
				return
			}
		case stageSubscriptions:
			rd.subs, rd.sub, rd.stage = *b.subs.Load(), 0, stageDeliver
		case stageDeliver:
			if rd.sub == len(rd.subs) {
				rd.subs, rd.stage = nil, stageReceive
				continue
			}
			s := rd.subs[rd.sub]
			rd.sub++
			if rd.xl {
				s.deliverXL(&rd.x, rd)
			} else {
				s.deliver(&rd.f, rd)
			}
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

// emit makes the reports still to make. Each is marked made before its
// call, so a goroutine that takes over after a runtime.Goexit goes on with
// the next.
func (b *Bus) emit(rd *reader) {
	if len(rd.reports) == 0 {
		return
	}
	for rd.next < len(rd.reports) {
		r := rd.reports[rd.next]
		rd.next++
		b.report(rd, r)
	}
	clear(rd.reports) // no error kept alive
	rd.reports, rd.next = rd.reports[:0], 0
}

func (b *Bus) report(rd *reader, r report) {
	switch r.kind {
	case reportDrop:
		b.metrics.OnDrop(b.iface, r.reason, r.n)
	case reportDropLog:
		b.log.Warn("canbus: frames lost", "interface", b.iface, "reason", r.reason.String(), "count", r.n)
	case reportError:
		b.metrics.OnError(b.iface, "receive", r.err)
	case reportErrorLog:
		b.log.Warn("canbus: receive failed", "interface", b.iface, "error", r.err)
	case reportState:
		b.metrics.OnStateChange(b.iface, r.from, r.to)
	case reportStateLog:
		b.log.Info("canbus: state changed", "interface", b.iface, "from", r.from.String(), "to", r.to.String())
	case reportFrame:
		b.metrics.OnFrameReceived(b.iface, &rd.f)
	case reportXLFrame:
		b.xlMetrics.OnXLFrameReceived(b.iface, &rd.x)
	case reportQueue:
		b.metrics.OnQueue(b.iface, r.depth, r.capacity)
	}
}

// receive reads the next frame into rd and records what it changes and
// the reports it needs. It reports false when the reader is to stop.
func (b *Bus) receive(rd *reader) bool {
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
			b.dropped.Add(d)
			if b.observe {
				rd.add(report{kind: reportDrop, reason: reason, n: d})
			}
			if b.logs {
				rd.add(report{kind: reportDropLog, reason: reason, n: d})
			}
		}
	}
	rd.inTransport = false
	if err != nil {
		if b.ctx.Err() != nil || errors.Is(err, ErrClosed) {
			b.mu.Lock()
			if b.err == nil {
				b.err = err
			}
			b.mu.Unlock()
			return false
		}
		b.receiveFailed(rd, err)
		return true
	}
	rd.backoff = 0
	if b.State() == StateDown {
		b.changeState(rd, StateActive)
	}
	b.rxFrames.Add(1)
	if rd.xl {
		b.rxBytes.Add(uint64(len(rd.x.Data)))
		if b.observe && b.xlMetrics != nil {
			rd.add(report{kind: reportXLFrame})
		}
	} else {
		if rd.f.Flags&FlagError != 0 {
			b.rxErrors.Add(1)
			b.trackErrorState(rd)
		} else {
			b.rxBytes.Add(uint64(len(rd.f.Payload())))
		}
		if b.observe {
			rd.add(report{kind: reportFrame})
		}
	}
	rd.stage = stageSubscriptions
	return true
}

// receiveFailed records a receive that failed with err; the reader backs
// off before the next.
func (b *Bus) receiveFailed(rd *reader, err error) {
	b.rxFailures.Add(1)
	if b.observe {
		rd.add(report{kind: reportError, err: err})
	}
	if b.logs {
		rd.add(report{kind: reportErrorLog, err: err})
	}
	if errors.Is(err, ErrInterfaceDown) {
		b.changeState(rd, StateDown)
	}
	rd.backoff = min(max(2*rd.backoff, time.Millisecond), time.Second)
	rd.stage = stageBackoff
}

// changeState is setState on the reader: the reports are made by emit.
func (b *Bus) changeState(rd *reader, s State) {
	old := State(b.state.Swap(uint32(s)) & 0xFF) // state only ever holds a State
	if old == s {
		return
	}
	if b.observe {
		rd.add(report{kind: reportState, from: old, to: s})
	}
	if b.logs && old != StateUnknown {
		rd.add(report{kind: reportStateLog, from: old, to: s})
	}
}

// trackErrorState follows the controller state reported by the error
// frame in rd.
func (b *Bus) trackErrorState(rd *reader) {
	info, _ := ParseError(&rd.f)
	switch {
	case info.Class&ErrClassBusOff != 0:
		b.changeState(rd, StateBusOff)
	case info.Class&ErrClassRestarted != 0:
		b.changeState(rd, StateActive)
	case info.Class&ErrClassController != 0:
		c := info.Controller
		switch {
		case c&(CtrlRxPassive|CtrlTxPassive) != 0:
			b.changeState(rd, StatePassive)
		case c&(CtrlRxWarning|CtrlTxWarning) != 0:
			b.changeState(rd, StateWarning)
		case c&CtrlActive != 0:
			b.changeState(rd, StateActive)
		}
	}
}

func (b *Bus) closeSubs() {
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
// [Subscription.ReceiveXL] skip the other kind; [Subscription.Frames] is
// nil). The subscription's filters select CAN XL frames as Linux's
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
// [DropNewest]).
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
	s := &Subscription{bus: b, capacity: DefaultQueueSize, done: make(chan struct{})}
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
// through a bounded queue. Its receive methods and Frames may be used
// from one goroutine at a time; Close and the counters from any.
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
}

// deliver queues f for s on the reader; its reports go to rd.
func (s *Subscription) deliver(f *Frame, rd *reader) {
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
		ok = enqueue(s, s.ach, anyFrame{f: *f}, rd)
	} else {
		ok = enqueue(s, s.ch, *f, rd)
	}
	if !ok {
		s.received.Add(^uint64(0))
		return
	}
	if s.bus.observe {
		rd.add(report{kind: reportQueue, depth: len(s.ch) + len(s.ach), capacity: s.capacity})
	}
}

// anyFrame is a queued frame of a subscription opened WithXL: f, or the
// CAN XL frame x (with its own payload).
type anyFrame struct {
	f  Frame
	x  XLFrame
	xl bool
}

// deliverXL is deliver for a CAN XL frame.
func (s *Subscription) deliverXL(x *XLFrame, rd *reader) {
	if !s.xl || (s.noEcho && x.Echo) || !s.filters.MatchXL(x) {
		return
	}
	s.received.Add(1)
	if !enqueue(s, s.ach, anyFrame{x: x.Clone(), xl: true}, rd) { // the bus reader reuses x.Data
		s.received.Add(^uint64(0))
		return
	}
	if s.bus.observe {
		rd.add(report{kind: reportQueue, depth: len(s.ach), capacity: s.capacity})
	}
}

// enqueue queues v following the subscription's overflow policy. It
// reports false when v was not queued. Drops are reported through rd.
func enqueue[T any](s *Subscription, ch chan T, v T, rd *reader) bool {
	switch s.overflow {
	case Block:
		select {
		case ch <- v:
			return true
		case <-s.done:
		case <-s.bus.ctx.Done():
		}
		return false
	case DropOldest:
		for {
			select {
			case ch <- v:
				return true
			default:
			}
			select {
			case <-ch:
				s.drop(rd)
			default:
			}
		}
	default:
		select {
		case ch <- v:
			return true
		default:
			s.drop(rd)
			return false
		}
	}
}

func (s *Subscription) drop(rd *reader) {
	s.dropped.Add(1)
	s.bus.dropped.Add(1)
	if s.bus.observe {
		rd.add(report{kind: reportDrop, reason: DropQueueFull, n: 1})
	}
}

// receive takes the next value of a queue, like [Subscription.Receive].
func receive[T any](ctx context.Context, s *Subscription, ch chan T) (T, error) {
	var zero T
	select {
	case v := <-ch:
		return v, nil
	default:
	}
	select {
	case v := <-ch:
		return v, nil
	case <-s.done:
		select {
		case v := <-ch:
			return v, nil
		default:
			return zero, s.Err()
		}
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// Receive returns the next frame. It returns the context's error when ctx
// ends first, and, once the queue is empty, [ErrClosed] after Close or
// the error that stopped the bus. On a subscription opened [WithXL] it
// skips CAN XL frames: use [Subscription.ReceiveAny].
func (s *Subscription) Receive(ctx context.Context) (Frame, error) {
	if !s.xl {
		return receive(ctx, s, s.ch)
	}
	for {
		a, err := receive(ctx, s, s.ach)
		if err != nil || !a.xl {
			return a.f, err
		}
	}
}

// ReceiveXL returns the next CAN XL frame of a subscription opened
// [WithXL], like [Subscription.Receive], skipping CAN and CAN FD frames.
// Without WithXL it returns [ErrUnsupported].
func (s *Subscription) ReceiveXL(ctx context.Context) (XLFrame, error) {
	if !s.xl {
		return XLFrame{}, fmt.Errorf("%w: subscription opened without WithXL", ErrUnsupported)
	}
	for {
		a, err := receive(ctx, s, s.ach)
		if err != nil || a.xl {
			return a.x, err
		}
	}
}

// ReceiveAny returns the next frame of any kind, in the order the bus
// received them: a CAN or CAN FD frame in f (xl false) or a CAN XL frame
// in x (xl true; x.Data is the subscription's copy, owned by the caller
// afterwards). Without [WithXL] it is [Subscription.Receive] into f.
func (s *Subscription) ReceiveAny(ctx context.Context, f *Frame, x *XLFrame) (xl bool, err error) {
	if !s.xl {
		*f, err = receive(ctx, s, s.ch)
		return false, err
	}
	a, err := receive(ctx, s, s.ach)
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

// Frames returns the queue as a channel, for use in select statements
// together with [Subscription.Done]. The channel is never closed. A
// subscription opened [WithXL] has none (nil): use
// [Subscription.ReceiveAny].
func (s *Subscription) Frames() <-chan Frame { return s.ch }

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
func (s *Subscription) Dropped() uint64 { return s.dropped.Load() }

// Close ends the subscription. Frames still queued can be read with
// Receive until it returns [ErrClosed]; a Receive that waits returns it at
// once. Close is safe to call more than once and from multiple goroutines.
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
