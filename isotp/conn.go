// SPDX-License-Identifier: MIT

package isotp

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/internal/observe"
)

// PCI types (high nibble of the first PCI byte).
const (
	pciSF = 0
	pciFF = 1
	pciCF = 2
	pciFC = 3

	fcCTS      = 0
	fcWait     = 1
	fcOverflow = 2
)

// rxPrealloc bounds the buffer a first frame preallocates.
const rxPrealloc = 64 << 10

type result struct {
	data []byte
	err  error
}

type flowControl struct {
	status, bs, stmin byte
}

// Conn is a userspace ISO-TP connection on a [canbus.Bus]. Send may be
// called from several goroutines (calls are serialized), Receive from
// one at a time. The connection does not own the bus.
type Conn struct {
	cfg Config
	bus *canbus.Bus
	sub *canbus.Subscription
	off int // 1 with extended or mixed addressing

	rx chan result
	fc chan flowControl
	// awaitFC is set while Send waits for a flow control: from just
	// before the frame that solicits one (the first frame, the last
	// consecutive frame of a block) until a CTS, OVERFLOW or invalid
	// status ends the wait or the transfer ends. Flow control frames
	// that arrive while it is clear are stray and dropped.
	awaitFC atomic.Bool
	// sem is held by the one Send in progress; a channel rather than a
	// mutex so that a Send waiting for it follows its context and Close.
	sem     chan struct{}
	done    chan struct{}
	rdone   chan struct{} // closed when the receiving goroutine has stopped
	closing atomic.Bool
	closed  chan struct{} // closed when Close has returned

	obs       *observe.Lane[report] // nil when neither observe nor logs
	sec       *observe.Lane[report] // the security observations; nil when not observe
	abandoned observe.Abandonment
	rcall     *observe.Call // the receiving goroutine's sends through the bus
	// Losses that Metrics does not report; see Stats.
	messagesDropped, fcNotSent, fcDropped atomic.Uint64
	inBus                                 bool // the receiving goroutine is in the bus's Send (its own)

	// Reception state, owned by the receiving goroutine and kept across
	// the goroutines that run it (see run).
	rxBuf   []byte
	rxLen   int
	rxSN    byte
	rxBlock int
	rxStart time.Time
	rxOn    bool
	timer   *time.Timer      // N_Cr
	crC     <-chan time.Time // timer.C while N_Cr runs
	pend    pending          // the steps of the current frame still to take
	ended   bool             // the subscription ended and that was reported
	observe bool             // Metrics are not NopMetrics
	logs    bool             // a Logger is configured
}

// pending are the steps a frame's handling still has to take after a
// flow control is sent: a flow control is sent through the bus, whose
// Metrics may end the goroutine, so each step is marked taken before it.
type pending struct {
	waits    int   // WAIT flow controls to send
	overflow bool  // an OVERFLOW flow control to send
	cts      bool  // a CTS flow control to send
	startCr  bool  // start N_Cr
	failure  error // a reception error to report
}

// reportKind is the call a report makes.
type reportKind uint8

const (
	reportReceived      reportKind = iota + 1 // Metrics.OnMessageReceived
	reportFailed                              // Metrics.OnError for "receive"
	reportFailedLog                           // the log entry of a reception error
	reportQueueFull                           // the log entry of a message lost to a full queue
	reportFCNotSent                           // the log entry of a flow control that was not sent
	reportFCStray                             // the log entry of an unexpected flow control
	reportFCDropped                           // the log entry of flow controls lost to a full buffer
	reportSent                                // Metrics.OnMessageSent
	reportSendFailed                          // Metrics.OnError for "send"
	reportSendFailedLog                       // the log entry of a failed send
	reportCallbackLog                         // the log entry of an OnError that did not return normally
)

// security reports whether k is a security observation: a failed send or
// reception. They have a queue and a goroutine of their own, so that
// neither the messages nor a callback or log handler that waits takes
// their place.
func (k reportKind) security() bool { return k == reportFailed || k == reportSendFailed }

// report is one call into Metrics or the logger, made on the
// connection's observation goroutine.
type report struct {
	kind   reportKind
	op     string // the callback that did not return normally
	size   int
	d      time.Duration
	err    error
	status byte
	value  any // what a callback ended with
}

// Dial starts an ISO-TP connection on bus: it subscribes to RxID and
// starts the goroutine that receives frames.
func Dial(bus *canbus.Bus, cfg Config) (*Conn, error) {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	f := canbus.ExactStandard(cfg.RxID)
	if cfg.ExtendedIDs {
		f = canbus.ExactExtended(cfg.RxID)
	}
	f.Remote = canbus.RemoteDataOnly
	sub, err := bus.Subscribe(canbus.WithFilters(canbus.FilterSet{Filters: []canbus.Filter{f}}),
		canbus.WithoutEcho(), canbus.WithQueueSize(4096),
		// A full queue keeps the frames of the reception in progress, and
		// the frame queued next announces the loss (see handle).
		canbus.WithOverflow(canbus.DropNewest))
	if err != nil {
		return nil, err
	}
	c := &Conn{cfg: cfg, bus: bus, sub: sub, rx: make(chan result, cfg.QueueSize),
		fc: make(chan flowControl, 64), sem: make(chan struct{}, 1), done: make(chan struct{}),
		rdone: make(chan struct{}), closed: make(chan struct{}), timer: time.NewTimer(time.Hour)}
	c.timer.Stop()
	_, nop := cfg.Metrics.(NopMetrics)
	c.observe = !nop
	_, quiet := cfg.Logger.Handler().(discard)
	c.logs = !quiet
	c.rcall = observe.NewCall(&c.abandoned)
	if c.observe || c.logs {
		c.obs = observe.NewLane(ObservationQueueSize, &c.abandoned, c.deliver)
	}
	if c.observe {
		c.sec = observe.NewLane(SecurityObservationQueueSize, &c.abandoned, c.deliverSecurity)
	}
	c.cfg.Metrics = guardMetrics(cfg.Metrics, c.logCallback, func(callback string, value any, stack []byte) {
		// On the security goroutine, which never waits for the logger.
		if c.logs {
			c.obs.Push(report{kind: reportCallbackLog, op: callback, value: value}, stack)
		}
	})
	if cfg.Addressing != Normal {
		c.off = 1
	}
	go c.run()
	return c, nil
}

// Close stops the connection. It waits for the goroutine that receives
// its frames, then delivers the observations still queued (calls into
// [Metrics], log records), each at most until [CloseTimeout] after it
// started, the security observations and then the
// others at least for a grace of 50 ms (so Close returns at most 100 ms
// after CloseTimeout): a send of that goroutine
// through the bus (its transport) or a
// Metrics callback or log handler that has not returned by then is
// abandoned (counted in [Conn.Stats] until it returns), and the
// observations still queued are dropped and counted. Blocked Send and
// Receive calls return [canbus.ErrClosed]. Close is safe to call more
// than once and from multiple goroutines: a later call waits for the
// first to finish (within the same bound) and returns nil. A callback may
// call Close: that Close waits for the callback itself, so it returns at
// the close timeout with the callback counted as abandoned.
func (c *Conn) Close() error {
	if !c.closing.CompareAndSwap(false, true) {
		<-c.closed
		return nil
	}
	defer close(c.closed)
	deadline := time.Now().Add(CloseTimeout)
	close(c.done)
	_ = c.sub.Close()
	t := time.NewTimer(time.Until(deadline))
	select {
	case <-c.rdone:
	case <-t.C:
		c.rcall.Abandon()
	}
	t.Stop()
	if c.sec != nil { // first: a callback that fails there is logged by obs
		step, _ := observe.StepDeadline(deadline)
		c.sec.Close(step)
	}
	if c.obs != nil {
		step, _ := observe.StepDeadline(deadline)
		c.obs.Close(step)
	}
	return nil
}

// Stats returns the connection's counters of messages, flow controls and
// observations dropped and of calls into application code abandoned by
// Close.
func (c *Conn) Stats() Stats {
	var st Stats
	if c.obs != nil {
		st.ObservationsDropped = c.obs.Dropped()
	}
	if c.sec != nil {
		st.SecurityObservationsDropped = c.sec.Dropped()
	}
	st.MessagesDropped = c.messagesDropped.Load()
	st.FlowControlsNotSent = c.fcNotSent.Load()
	st.FlowControlsDropped = c.fcDropped.Load()
	st.Abandoned = c.abandoned.Now() // before the total: never above it
	st.AbandonedTotal = c.abandoned.Total()
	return st
}

// Receive returns the next complete message, or a reception error
// (ErrTimeout for N_Cr, ErrSequence, ErrInterrupted) as the kernel's
// ISO-TP sockets report them.
func (c *Conn) Receive(ctx context.Context) ([]byte, error) {
	select {
	case r := <-c.rx:
		return r.data, r.err
	case <-c.done:
		return nil, canbus.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// frame builds a frame of the connection's format from PCI and data.
func (c *Conn) frame(body []byte) canbus.Frame {
	var f canbus.Frame
	f.ID = c.cfg.TxID
	if c.cfg.ExtendedIDs {
		f.Flags |= canbus.FlagExtended
	}
	n := 0
	if c.off == 1 {
		f.Data[0] = c.cfg.TxAddress
		n = 1
	}
	n += copy(f.Data[n:], body)
	size := n
	switch {
	case c.cfg.FD:
		f.Flags |= canbus.FlagFD
		if c.cfg.BRS {
			f.Flags |= canbus.FlagBRS
		}
		if c.cfg.Padding && size < 8 {
			size = 8
		}
		size = canbus.RoundUpFDLen(size)
	case c.cfg.Padding:
		size = 8
	}
	for i := n; i < size; i++ {
		f.Data[i] = *c.cfg.PadByte
	}
	f.Len = uint8(size)
	return f
}

func (c *Conn) send(ctx context.Context, body []byte) error {
	f := c.frame(body)
	return c.bus.Send(ctx, &f)
}

// sfMax returns the largest single frame payload.
func (c *Conn) sfMax() int {
	if c.cfg.TxDL > 8 {
		return c.cfg.TxDL - 2 - c.off
	}
	return 7 - c.off
}

// Send transmits one message and returns when its last frame was sent.
// Calls are serialized: a Send that waits for another one to finish ends
// with its context or with Close, and then sends nothing.
func (c *Conn) Send(ctx context.Context, payload []byte) error {
	start := time.Now()
	err := c.sendMessage(ctx, payload)
	if err != nil {
		c.metric(report{kind: reportSendFailed, err: err})
		c.logEntry(report{kind: reportSendFailedLog, size: len(payload), err: err})
		return err
	}
	c.metric(report{kind: reportSent, size: len(payload), d: time.Since(start)})
	return nil
}

func (c *Conn) sendMessage(ctx context.Context, p []byte) error {
	n := len(p)
	switch {
	case n == 0:
		return fmt.Errorf("%w: isotp: empty message", canbus.ErrInvalidOption)
	case n > c.cfg.MaxMessageSize:
		return fmt.Errorf("%w: %d bytes, MaxMessageSize is %d", ErrTooLarge, n, c.cfg.MaxMessageSize)
	case c.cfg.ListenOnly:
		return fmt.Errorf("%w: isotp: a listen-only connection cannot send", canbus.ErrUnsupported)
	}
	select {
	case <-c.done:
		return canbus.ErrClosed
	default:
	}
	select {
	case c.sem <- struct{}{}:
	case <-c.done:
		return canbus.ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-c.sem }()
	// Close or the end of ctx may have come with the turn (select takes
	// any ready case): nothing is sent after either.
	select {
	case <-c.done:
		return canbus.ErrClosed
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Single frame.
	// n is at most MaxMessageSize (< 2^32): the masks below only drop
	// bits that are zero.
	if n <= 7-c.off {
		return c.send(ctx, append([]byte{byte(n & 0x0F)}, p...))
	}
	if n <= c.sfMax() {
		return c.send(ctx, append([]byte{0, byte(n & 0xFF)}, p...))
	}
	defer c.awaitFC.Store(false)
	var first []byte
	if n <= 4095 {
		first = []byte{0x10 | byte(n>>8&0x0F), byte(n & 0xFF)}
	} else {
		first = []byte{0x10, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(first[2:], uint32(int64(n)&0xFFFFFFFF))
	}
	room := c.cfg.TxDL - c.off - len(first)
	sent := room
	c.armFC()
	if err := c.send(ctx, append(first, p[:room]...)); err != nil {
		return err
	}
	cfRoom := c.cfg.TxDL - 1 - c.off
	sn := byte(1)
	for sent < n {
		fc, err := c.waitFC(ctx)
		if err != nil {
			return err
		}
		gap := DecodeSTmin(fc.stmin)
		if c.cfg.ForceTxSTmin != nil {
			gap = *c.cfg.ForceTxSTmin
		}
		for blk := 0; sent < n && (fc.bs == 0 || blk < int(fc.bs)); blk++ {
			if blk > 0 && gap > 0 {
				if err := sleep(ctx, c.done, gap); err != nil {
					return err
				}
			}
			end := min(sent+cfRoom, n)
			if fc.bs != 0 && blk == int(fc.bs)-1 && end < n {
				// The last frame of the block solicits the next flow
				// control.
				c.armFC()
			}
			if err := c.send(ctx, append([]byte{0x20 | sn}, p[sent:end]...)); err != nil {
				return err
			}
			sent = end
			sn = (sn + 1) & 0x0F
		}
	}
	return nil
}

// armFC starts waiting for a flow control: it drops the ones queued
// so far (left over from an earlier transfer or stray) and accepts new
// ones. Call it before sending the frame that solicits the flow control.
func (c *Conn) armFC() {
	c.awaitFC.Store(true)
	for {
		select {
		case <-c.fc:
		default:
			return
		}
	}
}

func sleep(ctx context.Context, done <-chan struct{}, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-done:
		return canbus.ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// waitFC waits for a CTS flow control, following WAIT up to MaxWait.
func (c *Conn) waitFC(ctx context.Context) (flowControl, error) {
	waits := 0
	t := time.NewTimer(c.cfg.TimeoutBs)
	defer t.Stop()
	for {
		select {
		case fc := <-c.fc:
			switch fc.status {
			case fcCTS:
				c.awaitFC.Store(false)
				return fc, nil
			case fcWait:
				waits++
				if waits > c.cfg.MaxWait {
					c.awaitFC.Store(false)
					return fc, fmt.Errorf("%w (%d)", ErrWaitLimit, waits)
				}
				t.Reset(c.cfg.TimeoutBs)
			case fcOverflow:
				c.awaitFC.Store(false)
				return fc, ErrOverflow
			default:
				c.awaitFC.Store(false)
				return fc, fmt.Errorf("%w: flow status %d", ErrProtocol, fc.status)
			}
		case <-t.C:
			return flowControl{}, fmt.Errorf("%w: no flow control within N_Bs (%v)", ErrTimeout, c.cfg.TimeoutBs)
		case <-c.done:
			return flowControl{}, canbus.ErrClosed
		case <-ctx.Done():
			return flowControl{}, ctx.Err()
		}
	}
}

// run is the receiving goroutine. It calls no application code but the
// bus's transport, through the flow controls it sends, which may panic or
// end it with runtime.Goexit. A panic there is recovered and logged as a
// flow control not sent. Either way the connection goes on on a new
// goroutine, after that call (the reception state is in c, and each step
// is marked taken before it), unless Close abandoned it meanwhile.
func (c *Conn) run() {
	returned := false
	defer func() {
		if !returned {
			var p any
			if c.inBus {
				c.inBus = false
				p = recover() // nil after a runtime.Goexit
			}
			if c.rcall.Leave() {
				if p != nil {
					c.lost(&c.fcNotSent, report{kind: reportFCNotSent, err: &sendPanic{value: p}})
				}
				go c.run()
				return
			}
		}
		c.timer.Stop()
		close(c.rdone)
	}()
	c.receive()
	returned = true
}

// sendPanic is the error of a flow control whose send panicked in the
// bus's transport. Its message formats the panic value only when asked,
// on the asking goroutine.
type sendPanic struct{ value any }

func (e *sendPanic) Error() string {
	return fmt.Sprintf("isotp: the bus transport's Send panicked: %v", e.value)
}

// receive receives until Close or the end of the bus, starting where a
// previous goroutine left the connection.
func (c *Conn) receive() {
	c.proceed()
	if c.ended {
		return
	}
	if c.rxOn && c.crC == nil {
		// The previous goroutine ended while N_Cr expired (rxOn holds
		// only while N_Cr runs, outside expire).
		c.expire()
	}
	for {
		select {
		case <-c.done:
			return
		case <-c.sub.Done():
			// The bus ended: drain what is queued, then stop.
			for {
				f, ok := c.sub.TryReceive()
				if !ok {
					c.ended = true
					c.result(nil, canbus.ErrClosed)
					c.emit()
					return
				}
				c.handleFrame(&f)
			}
		case <-c.crC:
			c.crC = nil
			c.expire()
		case <-c.sub.Ready():
			// One frame per value: Ready has another while more is
			// queued, so the next select still sees the timer and Close.
			if f, ok := c.sub.TryReceive(); ok {
				c.handleFrame(&f)
			}
		}
	}
}

// expire ends a reception whose N_Cr expired. N_Cr ends at the reception
// of the next consecutive frame: one already queued arrived in time,
// though this goroutine sees it only now (select picks either ready case).
func (c *Conn) expire() {
	for {
		f, ok := c.sub.TryReceive()
		if !ok {
			break
		}
		c.handleFrame(&f)
	}
	if c.rxOn && c.crC == nil {
		c.rxOn = false
		c.result(nil, fmt.Errorf("%w: no consecutive frame within N_Cr (%v)", ErrTimeout, c.cfg.TimeoutCr))
		c.emit()
	}
}

// handleFrame handles f and then takes the steps and makes the reports it
// left.
func (c *Conn) handleFrame(f *canbus.Frame) {
	c.handle(f)
	c.proceed()
}

// proceed takes the pending steps and makes the reports.
func (c *Conn) proceed() {
	p := &c.pend
	for p.waits > 0 {
		p.waits--
		c.sendFC(fcWait)
	}
	if p.overflow {
		p.overflow = false
		c.sendFC(fcOverflow)
	}
	if p.cts {
		p.cts = false
		c.sendFC(fcCTS)
	}
	if p.startCr {
		p.startCr = false
		c.startCr()
	}
	if err := p.failure; err != nil {
		p.failure = nil
		c.result(nil, err)
	}
	c.emit()
}

// emit is kept for the structure of the receiving goroutine: reports
// are queued for the observation goroutine as they are made.
func (c *Conn) emit() {}

// deliver makes the call of r on the observation goroutine.
func (c *Conn) deliver(r *report, payload []byte) {
	switch r.kind {
	case reportReceived:
		c.cfg.Metrics.OnMessageReceived(r.size, r.d)
	case reportFailedLog:
		c.cfg.Logger.Debug("isotp: receive failed", "rx", uint32(c.cfg.RxID), "error", r.err)
	case reportQueueFull:
		c.cfg.Logger.Warn("isotp: receive queue full, message dropped", "rx", uint32(c.cfg.RxID))
	case reportFCNotSent:
		c.cfg.Logger.Warn("isotp: flow control not sent", "error", r.err)
	case reportFCStray:
		c.cfg.Logger.Debug("isotp: unexpected flow control dropped", "rx", uint32(c.cfg.RxID), "status", r.status)
	case reportFCDropped:
		c.cfg.Logger.Warn("isotp: flow control frames dropped", "rx", uint32(c.cfg.RxID))
	case reportSent:
		c.cfg.Metrics.OnMessageSent(r.size, r.d)
	case reportSendFailedLog:
		c.cfg.Logger.Debug("isotp: send failed", "tx", uint32(c.cfg.TxID), "size", r.size, "error", r.err)
	case reportCallbackLog:
		c.logCallback(r.op, r.value, payload)
	case reportFailed, reportSendFailed: // on the security lane (metric)
	}
}

// deliverSecurity makes the call of r on the security observation
// goroutine. It never calls the logger.
func (c *Conn) deliverSecurity(r *report, _ []byte) {
	op := "receive"
	if r.kind == reportSendFailed {
		op = "send"
	}
	c.cfg.Metrics.OnError(op, r.err)
}

// logCallback logs a callback that did not return normally.
func (c *Conn) logCallback(callback string, value any, stack []byte) {
	c.cfg.Logger.Error("isotp: callback did not return normally", "callback", callback, "value", value, "stack", string(stack))
}

func (c *Conn) metric(r report) {
	switch {
	case !c.observe:
	case r.kind.security():
		c.sec.Push(r, nil)
	default:
		c.obs.Push(r, nil)
	}
}

// lost counts, in n, and logs a message or flow control that was lost. The
// count goes through no queue, so nothing can take its place.
func (c *Conn) lost(n *atomic.Uint64, r report) {
	n.Add(1)
	c.logEntry(r)
}

func (c *Conn) logEntry(r report) {
	if c.logs {
		c.obs.Push(r, nil)
	}
}

// result queues a received message or a reception error for Receive; its
// reports are made by emit.
func (c *Conn) result(data []byte, err error) {
	if err != nil {
		c.metric(report{kind: reportFailed, err: err})
		c.logEntry(report{kind: reportFailedLog, err: err})
	} else {
		c.metric(report{kind: reportReceived, size: len(data), d: time.Since(c.rxStart)})
	}
	select {
	case c.rx <- result{data, err}:
	default:
		c.lost(&c.messagesDropped, report{kind: reportQueueFull})
	}
}

func (c *Conn) sendFC(status byte) {
	if c.cfg.ListenOnly {
		return
	}
	if c.cfg.FlowControlDelay > 0 {
		t := time.NewTimer(c.cfg.FlowControlDelay)
		select {
		case <-t.C:
		case <-c.done: // Close does not wait for the delay
			t.Stop()
		}
	}
	select {
	case <-c.done:
		return // no flow control after Close
	default:
	}
	st, _ := encodeSTmin(c.cfg.STmin)
	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.TimeoutBs)
	defer cancel()
	if !c.rcall.Enter() {
		return // Close gave up on this goroutine
	}
	c.inBus = true
	err := c.send(ctx, []byte{0x30 | status, c.cfg.BlockSize, st})
	c.inBus = false
	if !c.rcall.Leave() {
		return
	}
	if err != nil {
		c.lost(&c.fcNotSent, report{kind: reportFCNotSent, err: err})
	}
}

func (c *Conn) stopCr() {
	c.timer.Stop()
	c.crC = nil
}

// startCr (re)starts N_Cr. Reset discards an expiry not yet received
// (Go 1.23 timers; go.mod requires a later Go).
func (c *Conn) startCr() {
	c.timer.Reset(c.cfg.TimeoutCr)
	c.crC = c.timer.C
}

// handle handles f: it changes the reception state and leaves the flow
// controls to send in c.pend and the calls into application code in
// c.reports. It makes no such call itself.
func (c *Conn) handle(f *canbus.Frame) {
	if f.LostBefore > 0 && c.rxOn {
		// Frames of RxID were lost: the reception has a gap, even when
		// the sequence numbers of the frames after it match again.
		c.rxOn = false
		c.stopCr()
		c.result(nil, fmt.Errorf("%w: %d frames lost during the reception", ErrSequence, f.LostBefore))
	}
	data := f.Payload()
	if c.off == 1 {
		if len(data) < 1 || data[0] != c.cfg.RxAddress {
			return
		}
		data = data[1:]
	}
	if len(data) < 1 {
		return
	}
	switch data[0] >> 4 {
	case pciSF:
		var msg []byte
		if l := int(data[0] & 0x0F); l != 0 {
			// The short form belongs to frames of up to 8 bytes: a CAN FD
			// frame of more carries a single frame in the escape form
			// only, as the Linux kernel's receiver reads it.
			if l > len(data)-1 || l > 7-c.off || len(f.Payload()) > canbus.MaxClassicalLen {
				return
			}
			msg = data[1 : 1+l]
		} else {
			if len(data) < 2 || data[1] == 0 || int(data[1]) > len(data)-2 || len(data) <= 8 {
				return // escape sequence only in CAN FD frames of more than 8 bytes
			}
			msg = data[2 : 2+int(data[1])]
		}
		if c.rxOn {
			c.rxOn = false
			c.stopCr()
			c.result(nil, ErrInterrupted)
		}
		c.rxStart = time.Now()
		c.result(append([]byte(nil), msg...), nil)
	case pciFF:
		if len(data) < 2 {
			return
		}
		l := int(data[0]&0x0F)<<8 | int(data[1])
		hdr := 2
		if l == 0 {
			if len(data) < 6 {
				return
			}
			u := binary.BigEndian.Uint32(data[2:6])
			hdr = 6
			if u <= 4095 {
				return // the escape is for lengths above 4095 only
			}
			if int64(u) > int64(c.cfg.MaxMessageSize) {
				if c.rxOn {
					c.rxOn = false
					c.stopCr()
					c.result(nil, ErrInterrupted)
				}
				c.pend.overflow = true
				c.pend.failure = fmt.Errorf("%w: first frame announces %d bytes, MaxMessageSize is %d", ErrTooLarge, u, c.cfg.MaxMessageSize)
				return
			}
			l = int(u)
		}
		if l <= len(data)-hdr || l < 8-c.off {
			return // would have fitted a single frame
		}
		if c.rxOn {
			c.rxOn = false
			c.stopCr()
			c.result(nil, ErrInterrupted)
		}
		if l > c.cfg.MaxMessageSize {
			c.pend.overflow = true
			c.pend.failure = fmt.Errorf("%w: first frame announces %d bytes, MaxMessageSize is %d", ErrTooLarge, l, c.cfg.MaxMessageSize)
			return
		}
		c.rxStart = time.Now()
		// The buffer grows with the consecutive frames that arrive: a
		// first frame alone must not make the receiver allocate the
		// (up to 4 GiB) length it announces.
		c.rxBuf = append(make([]byte, 0, min(l, rxPrealloc)), data[hdr:]...)
		c.rxLen, c.rxSN, c.rxBlock, c.rxOn = l, 1, 0, true
		c.pend = pending{waits: c.cfg.SendFlowWait, cts: true, startCr: true}
	case pciCF:
		if !c.rxOn {
			return
		}
		if sn := data[0] & 0x0F; sn != c.rxSN {
			c.rxOn = false
			c.stopCr()
			c.result(nil, fmt.Errorf("%w: got %d, want %d", ErrSequence, sn, c.rxSN))
			return
		}
		need := c.rxLen - len(c.rxBuf)
		c.rxBuf = append(c.rxBuf, data[1:min(len(data), 1+need)]...)
		c.rxSN = (c.rxSN + 1) & 0x0F
		if len(c.rxBuf) == c.rxLen {
			c.rxOn = false
			c.stopCr()
			c.result(c.rxBuf, nil)
			c.rxBuf = nil
			return
		}
		c.rxBlock++
		if !c.cfg.ListenOnly && c.cfg.BlockSize > 0 && c.rxBlock == int(c.cfg.BlockSize) {
			c.rxBlock = 0
			c.pend.cts = true
		}
		c.pend.startCr = true
	case pciFC:
		if len(data) < 3 {
			return
		}
		fc := flowControl{status: data[0] & 0x0F, bs: data[1], stmin: data[2]}
		if !c.awaitFC.Load() {
			// No transfer of this connection waits for a flow control:
			// a stray or duplicated one must not change the next block.
			c.lost(&c.fcDropped, report{kind: reportFCStray, status: fc.status})
			return
		}
		// Every flow control counts (a burst of WAITs must reach the
		// sender's WFTmax check); a flood beyond the buffer is dropped.
		select {
		case c.fc <- fc:
		default:
			c.lost(&c.fcDropped, report{kind: reportFCDropped})
		}
	}
}
