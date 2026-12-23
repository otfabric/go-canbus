# go-canbus Releases

Releases are made with the Release workflow (Actions → Release → bump):
it computes the version, tags it and publishes this file's section of
that version as the release notes. Add the section, headed exactly
`## vX.Y.Z` and closed by a line `---`, before running it.

## v0.15.0

**Date:** 2026-12-23
**Previous release:** v0.14.1

### Summary

Losses, failures and state changes are reported on a queue and a goroutine
of their own. Up to v0.14.1 they shared one with every frame, queue depth
and log record, so a busy bus, or a frame callback or log handler that
waited, could take their place, and the losses of both were one count. This
is review rule OBS-R03 of otfabric/engineering policy 1.11, which the
repository now follows. No exported identifier is changed or removed, and
nothing changes on the bus.

### Breaking

Behaviour changes in a minor release, as remediation of a resource-bounding
defect (otfabric/engineering ADR-0021, ADR-0022). No option restores the
shared queue, which would let ordinary traffic take the capacity of these
reports again.

- `canbus`: `Metrics.OnDrop`, `OnError` and `OnStateChange` run on a second goroutine of the bus. Before: every callback ran on one goroutine, one at a time, in the order of the events. Now: that holds for these three together and for the other callbacks together; a call of one group may overlap a call of the other, and there is no order between them (a bus-off may be reported before the error frame that caused it). Who notices: a `Metrics` whose callbacks of both groups use the same data without a lock.
- `isotp`: `Metrics.OnError` likewise runs apart from `OnMessageSent` and `OnMessageReceived`. The documentation already asked for methods safe for concurrent use.
- `canbus`, `isotp`: the losses of these reports are counted in `Stats().SecurityObservationsDropped`, no longer in `Stats().ObservationsDropped`. Who notices: an application that alarms on `ObservationsDropped`; it should watch both.
- `canbus`, `isotp`: `Close` may return up to 150 ms (bus) or 100 ms (`isotp.Conn`) after the close timeout, 50 ms more than before, as the second queue gets a grace of its own; and it still reports the state change to `StateClosed` when a frame callback blocks. Who notices: code that measures how long `Close` takes.
- `canbus`: `WithObservationQueueSize` sizes the queue of the ordinary observations only.

Migration: give a `Metrics` that shares data between the groups a mutex or atomics:

```go
type counts struct {
	canbus.NopMetrics
	frames, losses atomic.Uint64 // were plain integers
}

func (c *counts) OnFrameReceived(string, *canbus.Frame)          { c.frames.Add(1) }
func (c *counts) OnDrop(_ string, _ canbus.DropReason, n uint64) { c.losses.Add(n) }
```

Consumers in otfabric: go-canopen, canbusctl, canopenctl, canbus-interop and
canopen-interop implement neither `Metrics`; none needs a code change.

### Added

- `canbus.SecurityObservationQueueSize` (256) and `isotp.SecurityObservationQueueSize` (64).
- `isotp.Stats`: `MessagesDropped`, `FlowControlsNotSent` and `FlowControlsDropped`, which up to v0.14.1 were log entries only.
- `Stats.SecurityObservationsDropped` (`canbus`, `isotp`), and the log entry `canbus: security observations dropped`.

### Documentation

- OBSERVABILITY.md, "Security-event capacity": what is a security observation here, admission, saturation, delivery and shutdown.
- otfabric/engineering policy 1.10 to 1.11, checker v1.11.2.

### Tests

- `TestSecurityObservationsPastBlockedConsumer` (`canbus`, `isotp`), `TestSecurityObservationFlood`, `TestSecurityCallbackFailureOffLogger`, `TestSecurityCallbackFailureLogged`, `TestLossesCounted`.
- `TestCallbackClosesBus` expected the state change to `StateClosed` to be lost behind a blocked frame callback; it now expects it to be reported.

---

## v0.14.1

**Date:** 2026-12-12
**Previous release:** v0.14.0

No library code changes.

### Changed

- Built on go-serial v0.7.0 (was v0.5.0) (go-serial RELEASE.md, v0.6.0 and v0.7.0). This reaches the slcan transport. Both go-serial releases are additive, and slcan opens its port with go-serial's defaults (no flow control), so it behaves as before. On Linux, `Open` of the serial port also reads the driver's error counters once (`TIOCGICOUNT`), ignoring a port that keeps none.

---

## v0.14.0

**Date:** 2026-12-05
**Previous release:** v0.13.0

### Summary

Every library goroutine that runs application code now follows one rule:
recover, count, report, release. In v0.13.0 that held on the bus reader
only. A panic in an application `Transport`'s `Close`, in an slcan
device's `Read`, `Close` or closing write, or in the bus transport's
`Send` of an isotp flow control ended the process; it is now recovered
and reported where it happened. `Close` of a bus, an `isotp.Conn` and an
`slcan.Conn` gives each step after the first a grace of 50 ms, so a call
that returns at once is no longer counted as abandoned after an earlier
step spent the close timeout. A bus whose transport panicked reports
`StateDown`. Loss attribution on `WithXL` subscriptions is corrected, and
`Receive` returns a frame queued just before the subscription ended
instead of the end error.

`Subscription.Ready` and `Subscription.TryReceive` replace
`Subscription.Frames` in select loops: they keep the newest frames of a
full `DropOldest` queue and announce each loss on the frame that follows
it. `Frames` is deprecated; once it is called, a full `DropOldest` queue
is discarded whole, so the next frame read announces every frame lost.
The receive methods and `TryReceive` may be used from several goroutines.

These are the findings of the independent review of v0.13.0 under
otfabric/engineering ADR-0021 Decision 6; the repository's policy pin is
unchanged.

### Breaking

- `canbus`: a panic in an application `Transport`'s `Close`, which `Bus.Close` runs on a goroutine of its own, is recovered. Before (v0.12.0 and v0.13.0): the process ended. Now: `Close` returns an error naming the panic (`canbus: the transport's Close panicked: …`) and logs `canbus: close failed`; nothing is counted as abandoned. Who notices: an application with its own `Transport` whose `Close` panics.
- `canbus`: after a panic of the transport on the reader, `State()` is `StateDown`. Before: it kept its last value (for example `StateActive`) while `Done` was closed. Who notices: code that reads `State` after the bus ended.
- `canbus`, `isotp`, `slcan`: `Close` gives each step after the first at least a grace of 50 ms, also when an earlier step spent the whole close timeout: the bus's reader and observations after the transport's `Close`; the `isotp.Conn`'s observations after its receiving goroutine; the slcan device's `Close` and reader after the closing "C". Before: a later step got only what was left of the close timeout, often nothing, and a call that would have returned at once was counted as abandoned (`AbandonedTotal` 3 for one blocked closing write, where it is now 1). Now: `Close` may return up to 100 ms (bus, slcan) or 50 ms (isotp) after the close timeout. When the closing "C" spent `slcan.CloseTimeout`, a device `Close` that does not return within its grace is reported as "was not waited for beyond a grace of 50ms" instead of "did not return within 1s". Who notices: code that measures how long `Close` takes, or alerts on `AbandonedTotal`.
- `slcan`: a panic in the device's `Read`, or in a method of its read error, is recovered on the `Conn`'s reader, and a `runtime.Goexit` there has a defined cause. Before: a panic ended the process; after a `runtime.Goexit`, `Receive` reported `ErrInterfaceDown: slcan: <nil>`. Now: the reader stops and `Receive` reports `ErrInterfaceDown` naming the panic (`the device panicked in Read: …`) or the `runtime.Goexit`; a bus on the `Conn` counts failed receives and reports `StateDown`, as for a device that went away. Who notices: an application whose device (`io.ReadWriteCloser`) panics or calls `runtime.Goexit` in `Read`; canbusctl and canopenctl open slcan devices.
- `slcan`: a panic in the device's `Close` is recovered. Before (v0.12.0 and v0.13.0): the process ended. Now: `Conn.Close` returns an error naming it (`slcan: the device's Close panicked: …`), also when the device was already gone. Who notices: as above, for `Close`.
- `slcan`: a panic in the device's `SetWriteDeadline` or `Write` for the closing "C" is recovered and counted as a failed send (`Stats().TxErrors`). Before: in v0.13.0 the process ended; in v0.12.0 the panic reached `Close`'s caller. Now: `Close` closes the device and returns an error naming the panic (`slcan: the device's closing write panicked: …`) when it was still waiting for the write; a panic after `Close` stopped waiting is recovered, counted and ends the abandonment. Who notices: as above, for the device's write methods.
- `canbus`: `Subscription.Frames` is deprecated, and once it was called a full `DropOldest` queue is discarded whole. Before: the reader discarded only the oldest frame, and the frames discarded were announced on the next frame queued after them, which could be a later frame than the one that follows them: with a queue of 2 holding frames 1 and 2, frame 3 discarded frame 1 and was queued announcing it, so frame 2 was read without a loss announcement although frame 1 was lost just before it. Now: a full queue discards all its frames; every one is counted (`Subscription.Dropped`, `Stats().Dropped`, one `DropQueueFull` observation for the count), and the next frame queued, which is the next one read, announces all of them in `LostBefore`. Frames lost before `Frames` was first called are announced on the frame then at the head of the queue. After an overflow the channel holds fewer frames than `WithQueueSize`. The default policy stays `DropOldest`; `DropNewest` subscriptions are unchanged. Who notices: code that reads `Frames()` under `DropOldest` and keeps up with the bus only in bursts (it gets fewer, newer frames after an overflow, with the loss on the next one); go-canopen reads `Frames()` and moves to `Ready` and `TryReceive` in its next release. `staticcheck` reports the use of `Frames` (SA1019).
- `isotp`: a panic in the bus transport's `Send`, when the receiving goroutine sends a flow control, is recovered. Before: the process ended. Now: it is logged as `isotp: flow control not sent` with an error naming the panic, and reception goes on on a new goroutine after that send, as after a `runtime.Goexit` there. Who notices: an application whose bus transport's `Send` panics; canbusctl and canbus-interop use `isotp`.

Migration: an application that recovered a panic of its device's closing
write around `slcan.Conn.Close` (possible with v0.12.0) gets it as
`Close`'s error instead; one that read `Bus.State` to detect the end of
the bus should read `Done` and `Err` (unchanged) or accept `StateDown`.
No API is removed: gorelease against v0.13.0 reports no incompatible
change, and the additions `Subscription.Ready` and
`Subscription.TryReceive`.

A select loop on `Frames()`:

```go
for {
	select {
	case f := <-sub.Frames():
		handle(f)
	case <-sub.Done():
		return sub.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}
```

becomes, taking every frame queued after each value from `Ready`, and
what is still queued once the subscription ended:

```go
for {
	select {
	case <-sub.Ready():
		for f, ok := sub.TryReceive(); ok; f, ok = sub.TryReceive() {
			handle(f) // f.LostBefore: the frames lost just before f
		}
	case <-sub.Done():
		for f, ok := sub.TryReceive(); ok; f, ok = sub.TryReceive() {
			handle(f)
		}
		return sub.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}
```

A loop that must look at its other cases between frames (a timer, for
example) takes one frame per value instead: `Ready` has another value
while frames remain queued.

```go
case <-sub.Ready():
	if f, ok := sub.TryReceive(); ok {
		handle(f)
	}
```

A non-blocking read `select { case f := <-sub.Frames(): …; default: }`
becomes `if f, ok := sub.TryReceive(); ok { … }`.

Consumers in the organisation (go.mod files, searched read-only on
2026-12-05): canbusctl and go-canopen (moving to v0.13.0), canopenctl and
canopen-interop (v0.12.0), canbus-interop (its image builds from the
latest release). None implements a `Transport`, reads `Bus.State` or
`AbandonedTotal`. canbusctl and canbus-interop use `isotp` over the
library's own transports (SocketCAN, slcan), and canbusctl and
canopenctl open slcan devices (serial ports and network connections):
for them the changes take effect only if such a device panics.

### Added

- `canbus`: `Subscription.Ready` returns a channel that has a value when a frame may be queued, for select loops; `Subscription.TryReceive` takes the next frame without waiting, with its loss announcement, as `Receive` does (on a `WithXL` subscription it skips CAN XL frames).

### Fixed

- `canbus`: loss attribution on `WithXL` subscriptions. `Receive` skips CAN XL frames and `ReceiveXL` skips CAN and CAN FD frames; the losses announced on a skipped frame (`LostBefore`: a full queue's discards, or the transport's drops written into a frame of the other kind) were discarded with it, so the next frame returned reported no loss and only `Subscription.Dropped` showed it (since v0.12.0). The frame returned now carries them, and a receive that ends with an error keeps them for the next frame. On a `WithXL` subscription read with `Receive` or `ReceiveXL`, `LostBefore` counts the lost frames of both kinds.
- `canbus`: `Subscription.Receive`, `ReceiveAny` and `ReceiveXL` take the queue once more when they see the subscription ended. In v0.13.0, a frame the reader queued between a receive's look at the empty queue and the end of the subscription was not returned: the receive returned the end error first, although the documentation says the end error comes once the queue is empty.

### Changed

- `canbus`: a subscription's receive methods and `TryReceive` may be used from several goroutines; each frame goes to one of them. A take that leaves frames queued wakes another waiting receiver: in v0.13.0, with one receive per goroutine (then documented as one goroutine at a time), two frames queued together could wake only one of two waiting receivers.
- `isotp`: the receiving goroutine reads its subscription with `Ready` and `TryReceive` instead of `Frames`. Its subscription uses `DropNewest`, so reception is unchanged.
- LIMITATIONS.md no longer lists the slcan reader without a recover, and lists the `Frames` overflow behaviour instead of its delayed loss announcement.
- RELEASE.md v0.13.0, Summary: "loss accounting and reassembly are exact" now reads "corrected"; through `Subscription.Frames()` under `DropOldest` a loss was still announced on the next frame queued after it, which this release changes (Breaking).

### Tests

Each fails on v0.13.0 by logic (with the test seam `testHookEmptyTake` added for the end-of-queue test):

- C10: `TestC10TransportClosePanicRecovered`, `TestC10TransportPanicEndsBus` (now also `StateDown`) (`canbus`); `TestC10FlowControlSendPanicRecovered` (`isotp`); `TestC10DeviceReadPanicRecovered`, `TestC10DeviceReadGoexitCause`, `TestC10DeviceClosePanicRecovered`, `TestC10ClosingWritePanicRecovered`, `TestClosingWritePanicAfterAbandon`, `TestClosePanicsJoined`, `TestPolledCloseReportsPanicAfterReadError` (`slcan`). The panic tests run their scenario in a child process first (`internal/isolated`), then in the test's process.
- C11: `TestCloseWaitsForWriteDeadline` (now exactly `AbandonedTotal` 1), `TestCloseReportsStepNotWaitedFor` (`slcan`); `TestRun` (`internal/observe`: a panic in time and after the abandonment).
- Loss attribution: `TestSkippedFrameKeepsLossAnnouncement` and `TestSkippedLossKeptAcrossEndedReceive` (`Receive` and `ReceiveXL`); `TestReceiveTakesFrameQueuedBeforeEnd` (CAN and `WithXL`, with the reader's two steps run deterministically through the seam).
- Overflow, loss position, wake-ups, concurrent reception and shutdown (`canbus`): `TestTryReceiveAnnouncesLossOnTheFollowingFrame` (CAN and `WithXL`; consecutive overflows), `TestFramesFlushesFullQueue` (the deprecated `Frames`: consecutive overflows, every frame counted and announced on the next frame read), `TestReadyWakesWhileFramesAreQueued`, `TestWaitingReceiversEachWoken` (two waiting receivers, two frames, one wake-up), `TestTryReceiveAfterDone` (the frames queued at the end, with their loss announcement), `TestTryReceiveKeepsLossOfSkippedFrames` (`WithXL`). On v0.13.0 the `TryReceive` tests ran against `Ready` as the wake-up channel and `TryReceive` as a non-blocking read of `Frames()`, the v0.13.0 idiom. `TestConcurrentReceiveTakesEachFrameOnce` (`Receive` and `TryReceive` on four goroutines: each frame once, every loss announced) is a stress test for `-race`.
- `isotp`'s `TestReceiveTakesFramesQueuedAtTheEnd` covers the receiving goroutine's reads with `Ready` and `TryReceive` (frames queued when the bus ends, also on a resumed N_Cr expiry); it describes behaviour v0.13.0 had too.
- `TestRepeatedErrorStateReportedOnce` waits for the observed change from warning back to active. It waited for any change to active, which the first observation, from unknown to active at `NewBus`, already matched: it failed once on macOS in CI with only that change observed.
- `capture`: a `-race` build checks the first 5000 lines of each recorded vehicle log, not 20000: the package ran 67 s to over 120 s in CI's race job, against `go test -timeout=120s`, and timed out once (`TestVehicleCapturesFormats`). The whole corpus still runs without `-race`.
- `TestC11CloseBoundedWithStuckTransport` and `slcan`'s `TestC11CloseBoundedWithHeldDevice` expect the grace after a `Close` that spent the timeout.
- `slcan`'s `TestLongGarbageAndDrops` waits until the third frame is queued or dropped, not only counted: the reader counts a frame before it queues or drops it, so the test could read `Drops` 0 (seen once under `-race` on a loaded machine).

---

## v0.13.0

**Date:** 2026-12-05
**Previous release:** v0.12.0

### Summary

`Close` accounts for everything it stops waiting for, application code
the bus reader runs can no longer stop it silently or end the process,
and loss accounting and reassembly are corrected: under `DropOldest` the
receive methods announce discarded frames on the frame that follows them,
and an `isotp.Conn` ends a reception when frames of it were lost instead
of reassembling across the gap. Each `Abandoned` gauge has a cumulative `AbandonedTotal` beside
it. The methods of the error an application `Transport`'s `Receive`
returns now run inside the reader's record of transport calls: a
`runtime.Goexit` there is a failed receive after which the reader goes
on, and `Close` counts a call there that does not return. A panic in the
transport's `Receive`, `ReceiveAny` or `Drops`, or in its error's
methods, is recovered: the bus ends with an error instead of the
process. `slcan.Conn.Close` is bounded also when the device's
`SetWriteDeadline` does not return, and `isotp.Conn.Close` no longer
leaves its receiving goroutine in `FlowControlDelay`. `WithCloseTimeout`
accepts at most `MaxCloseTimeout` (1 minute).

Loss accounting: a subscription under `DropOldest` discards the head of
its queue, so the loss precedes the frame then at the head. In v0.12.0 it
was added to the frame being queued (the tail) instead: the frame after
the gap reported no loss, and a later frame reported it. `Receive`,
`ReceiveAny` and `ReceiveXL` now add it to the frame that follows the
gap. Reassembly: `isotp.Conn` ignored `LostBefore`; when a multiple of 16
consecutive frames was lost, the sequence numbers after the gap matched
again and `Receive` could return a message of the announced length with
wrong content.

These are the findings of the independent review of v0.12.0 under
otfabric/engineering ADR-0021 Decision 6; the repository's policy pin is
unchanged.

### Breaking

- `canbus`: a panic in an application `Transport`'s `Receive`, `ReceiveAny` or `Drops`, or in a method of the error `Receive` returned, is recovered on the reader. Before: the process ended. Now: the bus counts a failed receive (`Stats().RxFailure`, `OnError` for `receive`, a log entry) and ends: `Done` is closed, and `Err` and every subscription report an error naming the panic. Who notices: an application with its own `Transport` that panics there.
- `canbus`: the methods of the error a `Transport`'s `Receive` returns (`Is`, `Unwrap`, called by `errors.Is` for `ErrClosed` and `ErrInterfaceDown`) run inside the reader's record of transport calls. Before: a `runtime.Goexit` in one stopped the reader for good, with `Done` closed, `Err` nil and the subscriptions left open, and `Close` returned at its bound without counting a call there that did not return. Now: a `runtime.Goexit` there is a failed receive and the reader goes on on a new goroutine, as for one in `Receive`; `Close` counts the call as abandoned. Who notices: an application with its own `Transport` whose error type has such methods.
- `canbus`: `WithCloseTimeout` refuses a timeout above `MaxCloseTimeout` (1 minute) with `ErrInvalidOption`. Before: any positive duration was accepted. Who notices: code that passes more than a minute (none in the organisation).
- `slcan`: `Conn.Close` calls the device's `SetWriteDeadline` for the closing "C" on the goroutine that writes it, within the closing "C"'s 100 ms. Before: `Close` called it on its own goroutine before any bound, so a `SetWriteDeadline` that did not return held `Close` without bound. Now: `Close` returns, and the call is counted in `Stats().Abandoned` until it returns and in `Stats().AbandonedTotal`. Who notices: an application whose device's `SetWriteDeadline` blocks.
- `canbus`: under `DropOldest`, `Subscription.Receive`, `ReceiveAny` and `ReceiveXL` announce the frames the full queue discarded on the frame that follows them. Before: on the frame queued when they were discarded, so the frame right after the gap reported `LostBefore` 0 and a later one the loss. The total announced is unchanged. A frame read from `Frames()` carries them as before, on the next frame queued after them (a channel cannot change a queued frame); use the receive methods, or `DropNewest`, whose losses always precede the next frame queued, where the position matters. Who notices: a consumer under `DropOldest` that acts on the position of `LostBefore` (sequence or toggle checks, resynchronisation) and reads with the receive methods.
- `isotp`: a reception ends with an error wrapping `ErrSequence` when the frame received carries `LostBefore` (frames of `RxID` lost before it, in the connection's queue or in the transport), and the connection's subscription keeps its oldest frames when full (`DropNewest`) so that the loss is announced on the frame that follows it. Before: `LostBefore` was ignored, and after a multiple of 16 lost consecutive frames `Receive` returned a message of the announced length with wrong content as a success; the subscription discarded its oldest frames (`DropOldest`, the default since v0.12.0). A transport's drop count does not say which identifiers it lost, so a reception also ends when the transport lost frames of other identifiers meanwhile. Who notices: an application that receives segmented messages over a transport or queue that loses frames; canbusctl and canbus-interop use `isotp`.
- `isotp`: `Conn.Close` ends the receiving goroutine's `FlowControlDelay`, and no flow control is sent after `Close`. Before: the goroutine slept through each delay (up to 1 s, before each of `SendFlowWait` WAIT flow controls and the CTS) while `Close` returned at `CloseTimeout` without counting it, and it sent its flow controls after `Close`. Now: `Close` returns as soon as the goroutine has ended. Who notices: an application that sets `FlowControlDelay` (canbusctl, canbus-interop) and closes a connection during a transfer; such a `Close` now returns at once.

Migration:

```go
// Abandoned is a gauge: it falls back to 0 once the abandoned call
// returns. Alert on the total instead.
st := bus.Stats()
if st.AbandonedTotal > lastAbandonedTotal {
	log.Warn("close abandoned application code", "count", st.AbandonedTotal-lastAbandonedTotal)
}

// A Transport that may panic ends the bus, not the process: watch Done.
<-bus.Done()
if err := bus.Err(); err != nil && !errors.Is(err, canbus.ErrClosed) {
	// recreate the transport and the bus
}

// A close timeout above a minute: use canbus.MaxCloseTimeout or less.
bus, err := canbus.NewBus(t, canbus.WithCloseTimeout(canbus.MaxCloseTimeout))
```

Dependants in the otfabric organisation (go.mod search), with the
go-canbus version each requires: go-canopen (v0.12.0), canopenctl
(v0.12.0), canopen-interop (v0.12.0), canbusctl (v0.11.2) and
canbus-interop (v0.11.1). None of them sets `WithCloseTimeout`, reads
`Stats().Abandoned` of a bus, an `isotp.Conn` or an `slcan.Conn`, or has
its own `Transport` (they use `socketcan`, `slcan` and `virtual`). What
reaches them: canbusctl and canbus-interop use `isotp` (a reception now
ends on an announced loss, and with `FlowControlDelay` a `Close` during a
transfer returns sooner); go-canopen reads `LostBefore` mostly through
`Frames()`, whose frames are unchanged, and through `Receive`, where a
`DropOldest` loss now moves to the frame after the gap.

### Added

- `canbus`: `Stats.AbandonedTotal`, `MaxCloseTimeout`.
- `isotp`: `Stats.AbandonedTotal`.

### Tests

Each fails on v0.12.0 (with an inert `AbandonedTotal` field added where the test reads it) and passes now:

- C10: `TestC10TransportErrorGoexitRestartsReader`, `TestC10TransportPanicEndsBus` (`Receive`, the receive error's `Is`, and a call `Close` abandoned) (`canbus`).
- C11: `TestC11CloseCountsReaderInTransportError`, `TestC11AbandonedTotalKeptAfterReturn` (`canbus`); `TestC11CloseEndsFlowControlDelay`, `TestC11AbandonedTotalKeptAfterReturn` (`isotp`); `TestC11CloseBoundedWithBlockedWriteDeadline`, `TestCloseWaitsForWriteDeadline`, `TestC11CloseCountsReaderInReadError`, `TestC11AbandonedTotalKeptAfterReturn` (`slcan`).
- Loss accounting and reassembly: `TestDropOldestAnnouncesLossOnTheNextFrame` (`canbus`, CAN and `WithXL`), `TestReassemblyEndsOnAnnouncedLoss` (`isotp`: the gap in the middle of a message, and the last consecutive frame directly after the gap). `TestFramesAnnouncesLossOnTheNextFrameQueued` guards the `Frames()` behaviour (it passes on v0.12.0 too), `TestEvictEmpty` the queue's bookkeeping.
- C12 for `isotp`: `TestC12NothingConfiguredNoObservationGoroutine` (a guard; it passes on v0.12.0 too). `TestObservationOptions` covers `MaxCloseTimeout`; `TestCall` and `TestRun` the cumulative total of `internal/observe`.
- TESTING.md's C1 to C12 matrix has the `slcan` cells and the cells above.

---

## v0.12.0

**Date:** 2026-12-05
**Previous release:** v0.11.3

### Summary

No `Metrics`, logger or subscriber code runs on a protocol goroutine any
more, and no subscriber can hold up the bus; the bus reader still runs its
transport's code (its `Receive` and `Drops`, and the methods of the error
`Receive` returns). `Metrics`, `XLMetrics` and the logger of
a `Bus` and of an `isotp.Conn` run on an observation goroutine of their
own, behind a bounded queue that drops and counts. The bus reader never
waits for a subscriber: the `Block` policy is deprecated and discards
like `DropNewest`. A subscription announces the frames it lost on the
next frame it delivers (`Frame.LostBefore`), and keeps the newest frames
by default (`DropOldest`). `Close` of a `Bus`, an `isotp.Conn` and an
`slcan.Conn` is bounded and counts what it stopped waiting for (for
`slcan.Conn`, except the device's `SetWriteDeadline` for the closing "C":
bounded from v0.13.0).

Policy 1.8 review
(otfabric/engineering `audit/reviews/policy-1.8/go-canbus.md`): it closes
CANB-1, CANB-3, CANB-4 and CANB-5.

### Breaking

- `canbus`: `Metrics` and `XLMetrics` callbacks and the `WithLogger` handler run on the bus's observation goroutine, one at a time and in the order the bus observed the events, instead of synchronously on the reader or on the goroutine that called `Send`. Before: `OnFrameReceived` ran before the frame reached the subscriptions, and `OnFrameSent` before `Send` returned. Now: they may run after. An observation that does not fit the queue (`DefaultObservationQueueSize`, 1024; `WithObservationQueueSize`) is dropped and counted (`Stats().ObservationsDropped`, log entry `canbus: observations dropped`). With no `Metrics` and no logger there is no such goroutine.
- `canbus`: the `Block` overflow policy is deprecated and is `DropNewest`. Before: the reader waited until the subscriber took the frame, holding up every other subscription. Now: the frame is lost for that subscription, counted and announced (`LostBefore`). Size the queue (`WithQueueSize`) for the bursts the subscriber must absorb.
- `canbus`: the default overflow policy is `DropOldest`: a full queue discards its oldest frame and keeps the newest. Before: `DropNewest`. `WithOverflow(canbus.DropNewest)` keeps the old behaviour.
- `canbus`: `Frame.LostBefore` and `XLFrame.LostBefore` (new fields) carry the number of frames the subscription lost just before the frame: its own queue overflow and the transport's drops since its previous frame. Code that compares whole `Frame` values received from a subscription sees the field; it is ignored when sending.
- `canbus`: `Bus.Close` is bounded by the close timeout (`DefaultCloseTimeout`, 1 s; `WithCloseTimeout`). A transport `Receive` or `Close`, `Metrics` callback or log handler that has not returned by then is abandoned and counted in `Stats().Abandoned` until it returns; `Close` returns an error wrapping `ErrTimeout` when the transport's `Close` did not return. Before: `Close` waited without bound, and `Close` from a callback deadlocked. Now: it returns at the close timeout. `Close` delivers the observations queued before it within its bound.
- `isotp`: `Metrics` and `Config.Logger` run on the connection's observation goroutine (`ObservationQueueSize`, 256), including the send-side callbacks. Before: the receive-side callbacks ran on the connection's receiving goroutine, so one that waited held up reception and the flow controls of a transfer, and the send-side callbacks ran on the goroutine that called `Send`. `Conn.Close` is bounded by `CloseTimeout` (1 s); before, it waited for the receiving goroutine without bound, also when that goroutine waited in the bus transport's `Send` of a flow control. `Conn.Stats` reports `ObservationsDropped` and `Abandoned`. Who notices: an application that sets `isotp` `Metrics` or a `Logger` (none in the organisation), or whose bus transport's `Send` does not return during `Close`.
- `slcan`: `Conn.Close` is bounded by `CloseTimeout` (1 s): a device whose `Read` or `Close` does not return is abandoned and counted (`Stats().Abandoned`), and `Close` returns an error wrapping `canbus.ErrTimeout`. Before: `Close` waited for the reader's `Read` and for the device's `Close` without bound. Who notices: an application whose device ignores `Close` (an adapter that stopped answering, a stream wrapper whose `Read` does not end); canbusctl and canopenctl open slcan devices.
- `virtual`: `Config.Clock` is called on the goroutine that sends the frame, instead of on the bus's dispatcher. A `Clock` that waits holds up only that sender, and a `runtime.Goexit` in it ends only that sender's goroutine.

Migration:

```go
// A metrics exporter: unchanged; it no longer needs to be fast.
bus, err := canbus.NewBus(t, canbus.WithMetrics(m), canbus.WithLogger(l),
	canbus.WithCloseTimeout(2*time.Second))

// A consumer that must not miss frames silently: read the gap.
sub, _ := bus.Subscribe(canbus.WithQueueSize(4096)) // was WithOverflow(canbus.Block)
for f := range sub.Frames() {
	if f.LostBefore > 0 {
		resync(f.LostBefore) // frames were lost before f
	}
	handle(f)
}
```

Dependants in the otfabric organisation, with the go-canbus version each
then required: go-canopen (v0.11.1), canbusctl (v0.11.2), canopenctl
(v0.11.1), canbus-interop and canopen-interop. None of
them sets `WithMetrics`, `WithLogger`, `Block`, an `isotp` `Metrics` or
`Logger`, or `virtual.Config.Clock`, so only the overflow default and
`LostBefore` reach them; go-canopen reads its frames through `Frames()`
and `Receive`, where `LostBefore` is set.

### Added

- `canbus`: `WithObservationQueueSize`, `DefaultObservationQueueSize`, `WithCloseTimeout`, `DefaultCloseTimeout`, `Frame.LostBefore`, `XLFrame.LostBefore`, `Stats.ObservationsDropped`, `Stats.Abandoned`.
- `isotp`: `Conn.Stats`, `Stats`, `ObservationQueueSize`, `CloseTimeout`.
- `slcan`: `CloseTimeout`.

### Tests

- C1: `TestC01BlockedMetricsDoNotStallSubscriptions` (every `Metrics` callback), `TestC01BlockedLogHandlerDoesNotStallSubscriptions` (`Handle` and `Enabled`), `TestC01SlowSubscriberDoesNotHoldReader` (every overflow policy) (`canbus`); `TestC01BlockedMetricsDoNotStallReception`, `TestC01BlockedLogHandlerDoesNotStallReception`, `TestC01BusSendMetricsOffReceiver` (`isotp`); `TestClockRunsOnSender`, `TestClockGoexitEndsOnlyTheSender` (`virtual`). Each fails on v0.11.3.
- C4 and C11: `TestC04CloseFromCallback`, `TestC11CloseBoundedWithBlockedCallback`, `TestC11CloseBoundedWithStuckTransport` (`canbus`); `TestC04CloseFromMetrics`, `TestC11CloseBoundedWithBlockedMetrics`, `TestC11CloseBoundedWithStuckFlowControl` (`isotp`); `TestC11CloseBoundedWithHeldDevice` (`slcan`).
- C8, C12 and the gap: `TestC08ObservationQueueBounded`, `TestC12NothingConfiguredNoObservationGoroutine`, `TestTransportDropsAnnounced`, `TestXLSubscriptionKeepsNewest`, `TestBlockPolicyNeverWaits`, `TestObservationOptions`; `TestBusStress` checks that every lost frame is announced; `internal/observe` at 100 %.
- TESTING.md has the C1 to C12 matrix of otfabric/engineering `standards/concurrency.md`; OBSERVABILITY.md the new callback contract and counters.

---

## v0.11.3

**Date:** 2026-12-04
**Previous release:** v0.11.2

### Summary

Code the bus reader calls can no longer stop the bus silently or end the
process: a `runtime.Goexit` in a `Metrics` callback, in the logger's
handler or in an application `Transport` leaves the bus running, and a
logger handler that panics loses its entry instead of ending the process.
The same holds for the receiving goroutine of `isotp.Conn`. This restores
the documented behaviour ("the bus goes on as if the callback had
returned") and adds no exported identifier.

Policy 1.8 review (otfabric/engineering `audit/reviews/policy-1.8/go-canbus.md`):
this release closes CANB-2. CANB-1 (per-frame `Metrics` and logging on the
shared reader), CANB-3 (`Close` waits without bound for callbacks and
transports), CANB-4 (the `Block` overflow policy) and CANB-5 (the C matrix
in TESTING.md) stay open; the repository's policy pin is unchanged.

### Fixed

- `canbus`: a `Metrics` callback on the reader goroutine that called `runtime.Goexit` ended the reader: every subscription ended with `ErrClosed` although nobody closed the bus, and `Bus.Err` stayed nil. The reader now keeps its state in the `Bus` and marks each call into application code made before it makes it; when such a call ends the goroutine, a new reader goroutine goes on after it, so the frame still reaches every subscription and the next frames are read. The `Goexit` is logged like a panic, with the value `runtime.Goexit` and the stack.
- `canbus`: a handler of the `WithLogger` logger that panicked ended the process (on the reader goroutine, also while it reported a failed `Metrics` callback). The handler is now guarded: the entry is lost, the failure is reported once more through the handler (`canbus: log handler did not return normally`), and the bus goes on. A handler that calls `runtime.Goexit` on the reader loses the entry and the reader goes on as above.
- `canbus`: an application `Transport` whose `Receive` or `DropCounter.Drops` calls `runtime.Goexit` no longer ends the bus: it counts as a failed receive (`Stats().RxFailure`, `OnError` for `receive`, a log entry), and the reader goes on after its back-off.
- `isotp`: the same for `Conn`'s receiving goroutine: a `Metrics` callback or a `Config.Logger` handler that called `runtime.Goexit` stopped reception for good, and a handler that panicked ended the process. The flow controls a frame needs are sent through the bus, whose `Metrics` may end the goroutine too: each is marked sent before it is sent, so a reception goes on with the next flow control, N_Cr and the message.

### Changed

- `canbus`, `isotp`: on the goroutine that called `Send`, a `runtime.Goexit` in `OnFrameSent`, `OnXLFrameSent`, `OnMessageSent` or `OnError` for `send` is now logged; it still ends that goroutine, as in the caller's own code (documented on `Metrics`).
- `canbus`: the reader makes its `Metrics` and log calls for a frame after it has updated the counters and the state for that frame and, per subscription, after it has queued the frame; their order is unchanged, and `OnFrameReceived` is still made before the frame is delivered to the subscriptions.

### Tests

- C10 of otfabric/engineering `standards/concurrency.md`: `TestReaderCallbackGoexit`, `TestSendCallbackGoexit`, `TestLogHandlerFailure`, `TestLogHandlerEnabledFails`, `TestTransportGoexit`, `TestDropCounterGoexit` (`canbus`); `TestReceiveCallbackGoexit`, `TestFlowControlSendGoexit`, `TestReceiveOverflowGoexit`, `TestLoggerFailure` (`isotp`); `internal/logguard`. In `testing/synctest` bubbles: a reader goroutine left after `Close` fails them. Each fails on v0.11.2.
- C12: `TestReaderAllocations`: the reader receives, delivers to two subscriptions and reports a frame without allocating, with no `Metrics` and with guarded ones.
- The reader's other reports: `TestBusDropsLogged`, `TestRepeatedErrorStateReportedOnce` (`canbus`); `TestReceiveQueueFullLogged`, `TestFlowControlNotSentLogged`, `TestFlowControlsBeyondBufferLogged`, `TestEscapedFirstFrameTooLargeInterrupts`, `TestBusEndDeliversQueuedFrames`, `TestResumeFinishesExpiry` (`isotp`).

---

## v0.11.2

**Date:** 2026-11-29
**Previous release:** v0.11.1

### Fixed

- `dbc`: `Write` accepts the digit-led names `Parse` reads (digits glued to letters, as `0A` or `1st`, which some tools write for node names) in every name position, so a database parsed without errors writes and reads back. Before, `Write` refused them with `ErrName`. Text that reads as a number (`123`, `1e5`, `0x10`) is still refused. Found by the Nightly `FuzzParse`; the inputs are in `dbc/testdata/fuzz/FuzzParse`.

### Tests

- `isotp`: `TestQueuedConsecutiveFrameBeatsNCr` could hang in `Close` (the race job timed out once): its logger held every log call, also the `receive failed` record of `ErrClosed` the connection writes when it sees its subscription end before `Close`'s done. It now holds only the first call.

---

## v0.11.1

**Date:** 2026-11-16
**Previous release:** v0.11.0

No library code changes.

### Changed

- Built on go-serial v0.5.0 (was v0.4.1) (go-serial RELEASE.md, v0.5.0). This reaches the slcan transport. On Windows, `Close` ends a read or write in progress, and the port address must be a device name (`COM3`, `COM10`, `\\.\COM10`, a device interface name): another form is refused when the port is opened, and every port has a `COM` name. slcan already took both `serial.ErrTimeout` and `os.ErrDeadlineExceeded` as a time-out, so nothing else changes.

---

## v0.11.0

**Date:** 2026-11-15
**Previous release:** v0.10.1

### Summary

Kernel ISO-TP `Send` ends at its context deadline and `Close` returns
promptly while a peer stalls a kernel ISO-TP transfer, with WAIT flow
controls or with slow blocks. No exported identifier is added, removed or
changed.

### Breaking

- `socketcan`: **Behaviour change**: a kernel ISO-TP `Send` (`ISOTPConn`) whose context ends during a transfer closes the connection, because the kernel ends a transfer only when the socket is released; it returns the context's error, and later calls return `canbus.ErrClosed`. A caller that kept using the connection after a timed-out `Send` dials again. A `Send` whose context ends before it writes sends nothing and leaves the connection open.
- `socketcan`: **Behaviour change**: `ISOTPConn.Close` stops a transfer in progress; the `Send` of that transfer returns `canbus.ErrClosed`. To interrupt the kernel's wait for the transfer, `Close` sends SIGURG to the OS thread it closes the socket on, as Go's runtime does for preemption; a program that subscribes to SIGURG with os/signal sees these signals.
- `socketcan`: the two changes above need a kernel whose ISO-TP poll reports a transfer in progress (`isotp_poll`: Linux 6.3 and later, and the 5.10, 5.15 and 6.1 stable series once they received it), which `DialISOTP` looks up in `/proc/kallsyms`. On other kernels, mainline 6.1 for one, `Send` and `Close` behave as in v0.10.1.

### Fixed

- `socketcan`: kernel ISO-TP `Send` followed its context only before the write, and `Close` waited for the transfer to end, so a peer that kept a transfer open (a WAIT flow control every 800 ms, or blocks of one consecutive frame answered just before N_Bs) held `Send` and `Close` for as long as it liked. `Send` now writes without blocking and waits for the end of the transfer through the poller, under its context; `Close` returns within milliseconds.
- `socketcan`: a kernel ISO-TP `Send` that waits for another `Send` ends at its own context or at `Close`.
- `socketcan`: a kernel error (no flow control in time, overflow, …) was reported as `canbus.ErrClosed` when `Close` ran before `Send` or `Receive` returned it; it keeps its `isotp` error.

### Documentation

- The doc comments of `ISOTPConn.Send` and `Close`, LIMITATIONS.md, ARCHITECTURE.md, ERRORS.md, TESTING.md (rows L4 and L6 of `ISOTPConn`) and the API reference describe the new behaviour.

### Tests

- `socketcan` (vcan and can-isotp): `TestKernelISOTPSendDeadlineWaitStall` (a WAIT flow control every 800 ms; `Send` with a 2 s deadline returns `context.DeadlineExceeded` after about 2 s, `Close` returns at once, no consecutive frame follows), `TestKernelISOTPSendCancelSlowBlocks` (blocks of one consecutive frame answered after 900 ms; cancelling ends `Send`), `TestKernelISOTPCloseDuringStall` (`Close` from four goroutines during a stalled transfer returns within 200 ms; the transfer's `Send`, a `Send` waiting behind it and a later `Send` return `ErrClosed`; a `Send` behind the transfer ends at its own deadline), `TestKernelISOTPSendSequence` (consecutive transfers of 1 to 8000 bytes), `TestKernelISOTPWaitTxDone` (the `CAN_ISOTP_WAIT_TX_DONE` path of older kernels, on any kernel); `TestKernelISOTPFinishOrder`, `TestHasKernelSymbol` and `TestPollOut` (no interface needed). On a kernel without `isotp_poll` (the mainline 6.1 microVM) the three cancellation tests skip with that reason.

### Planned for v0.12.0

Additions to the API: an end of reception that stays on `isotp.Conn` (`Done`, `Err`) and a counter for the messages it drops; input bounds a caller can set; the range check of the generated `Set…Phys` methods aligned with `candb.Signal.RawFromPhysical` (a new `codegen.Version`).

---


## v0.10.1

**Date:** 2026-11-15
**Previous release:** v0.10.0

### Summary

Fixed bounds for message databases and capture files, the lifecycle
contracts of `Send`, `Close` and the metrics callbacks, and the tests and
documents that go with them. No exported identifier is added, removed or
changed; the behaviour changes below can turn inputs that were accepted
into errors.

### Behaviour changes

- `candb`, `kcd`, `arxml`, `codegen`: a message length no frame carries is an error diagnostic: more than 64 bytes, more than 8 without CAN FD, or negative. `kcd.Parse` and `arxml.Parse` return a `*ParseError` for a file with such a message, and `codegen.Generate` an error; it checks the lengths itself as well as through `Validate`. A CAN FD length between two frame lengths (13, say) stays a warning.
- `dbc`, `kcd`, `arxml`: input bounds. DBC source and KCD documents of at most 64 MiB, ARXML documents of at most 1 GiB, and at most 2^18 signals per database in DBC and KCD, as in ARXML. Beyond a bound, `Parse` returns a `*ParseError`: for the size with an empty database, for the signals with what was read so far. `dbc.ParseFile` reads through the same bound. The bounds are fixed.
- `dbc`: tokens are produced one at a time, so the memory of a parse follows the source and the database, not the number of tokens.
- `candb`: `Database.Validate` bounds its overlap check per database at 2^24 steps (one per pair of signals whose bit ranges meet, plus the multiplexer conditions built and compared). Where they end, the count of the pairs not listed says "at least", one warning says that the check ended, and the signals and messages after it are not checked for overlaps. Databases below the bound get the diagnostics they got.
- `dbc`: an INT or HEX attribute value that is not an integer of 64 bits (beyond the range, infinite) does not match its attribute: an error diagnostic for a value, a warning for a default. A FLOAT `GenSigStartValue` that does not round to an integer of 64 bits gives the signal no initial value, with a warning. The result is the same on every platform.
- `capture`, pcapng: timestamp resolutions (`if_tsresol`) down to 10^-19 s and 2^-63 s are read exactly; a finer one is a `*ParseError` for the packets of that interface. A section holds at most 65536 interface descriptions.
- `capture`, pcap: a record whose fraction is a second or more is a `*ParseError`.
- `capture`, BLF: a start time with a field outside its range, a day the month does not have or a year outside 1601..9999 is a `*ParseError`, as is a frame whose time lies after the year 9999.
- `capture`: `Replay` takes a gap between two records, or an interval of `Rate`, that no `time.Duration` holds as the longest wait there is, on every platform.
- `isotp`: a single frame in a CAN FD frame of more than 8 bytes is read in the escape form only, as the Linux kernel reads it; the short form there is ignored.
- `isotp`, `virtual`, `socketcan`: a `Send` that waits for another `Send` to finish ends with its context or with `Close`, and then sends nothing. `virtual.Port.Close` ends the port's `Send` that waits for room on the bus, and `virtual.Bus.SetFaults` does not wait for a `Send` in progress.
- `slcan`: `New` and `Open` check the configuration before they write or open anything. `Open` with a bit rate that has no command opens no port; when `New` returns an error it has closed the stream it owns.
- `canbus`, `isotp`: a `Metrics` callback that does not return normally is stopped where the library calls it and logged at error level with the value it ended with and the stack (`WithLogger`, `Config.Logger`); the bus or connection goes on as if the callback had returned.
- **slcan** is built on go-serial v0.4.1 (was v0.4.0): on Windows a serial write that times out returns an error together with the bytes written, on Linux, macOS and the BSDs a port path that is not a character device is refused when it is opened, and reads wait correctly on OpenBSD (go-serial RELEASE.md, v0.4.1).

### Documentation

- The callback contract of `canbus.Metrics` and `isotp.Metrics`: which goroutine calls which callback, what a callback may call, and that it closes the bus or connection with `go x.Close()` (the doc comments and OBSERVABILITY.md).
- "Close is safe to call more than once and from multiple goroutines" on every `Close`, and what a blocked call returns.
- SECURITY.md: every input bound in one table, with the test of each. LIMITATIONS.md, ERRORS.md, API.md and the API reference (`docs/api`) follow the changes above.
- ARCHITECTURE.md: `arxml`, `chaos`, CAN XL, pcapng, ASC, BLF and TRC; `kcd` also writes; the allocation statements name their benchmarks and the context they hold for (also in README.md, REQUIREMENTS.md and TESTING.md).
- TESTING.md: the lifecycle contract matrix (rows L1 to L16 for `Bus`, `Subscription`, `virtual`, `slcan`, `isotp.Conn`, `socketcan.Conn` and `ISOTPConn`). docs/FEATURE-STATUS.md, ROADMAP.md and PROGRESS.md name this release.

### Tests

- A table test at the boundaries for every bound and range above, and an allocation budget for the size bounds; `FuzzParse` of `arxml` and `kcd` now asserts that every message of a database that parsed decodes.
- Lifecycle contract tests in `testing/synctest` bubbles for `canbus.Bus`, `Subscription`, `virtual`, `isotp.Conn` and `slcan.Conn`: Close twice and from several goroutines, Close during a blocked read and during a write, a cancelled call, a callback that calls the bus and one that closes it, a failed constructor. The Close tests that waited a fixed time before `Close` wait for the blocked call instead.
- `socketcan`: `TestSendTurn` (no interface needed), `TestCloseConcurrently`, and the kernel's reading of single frame forms next to the userspace one (`e2e`).
- `FuzzParseLink` asserts what it parses. Benchmarks: `BenchmarkFrame*` in the root package, `BenchmarkMessageCodec`, SocketCAN with a context that can be cancelled and through a `Bus`; `BenchmarkExtractBE` keeps its result.

### CI

- `make fuzz` discovers the fuzz targets (`scripts/fuzz.sh`, `go test -list '^Fuzz'`); `make bench` runs the packages that have benchmarks.
- The Nightly workflow also runs every fuzz target for 5 minutes and the tests with `GOARCH=386`. The Interop workflow and the nightly chaos job require kernel ISO-TP unconditionally (`CANBUS_REQUIRE_ISOTP: "1"`), as the vcan job does.
- The Release workflow builds, vets and tests go-canopen and canbusctl against the release candidate (`consumers`).

### Planned for v0.11.0

Additions to the API, which a patch release does not make: an end of reception that stays on `isotp.Conn` (`Done`, `Err`) and a counter for the messages it drops; input bounds a caller can set; the range check of the generated `Set…Phys` methods aligned with `candb.Signal.RawFromPhysical` (a new `codegen.Version`).

---


## v0.10.0

**Date:** 2026-11-14
**Previous release:** v0.9.1

### Summary

Input bounds and output encoding across the database, capture and
transport packages: database strings can no longer change the structure of
generated Go, DBC or candump output; KCD and ARXML expansions are bounded;
parsing and validating databases is near-linear in their size; two DBC
inputs that panicked return diagnostics; ISO-TP senders use a flow control
only while waiting for one; slcan `Send` and `Close` no longer wait on a
byte-stream peer that stopped reading.

### Breaking

- `codegen.Version` is now `"2"` (was `"1"`): the generated code changed (names in error messages are quoted arguments; error texts are unchanged), and the constant names the generator in the provenance header. Consumer assessment: canbusctl prints it in `dbc generate --json` and its test checks only the `go-canbus codegen` prefix; go-canopen and canopenctl do not use go-canbus's generator. Code that compares the constant or golden headers sees the new value.
- Behaviour changes listed under Fixed (`dbc.Write` and `dbc.ErrName`, candump interface names, `socketcan.DialISOTP` options, ARXML triggering order and bounds) can turn inputs that were accepted into errors.

### Fixed

- `codegen`: database names, units, senders, multiplexer text and the `Source` option were written into generated comments and `fmt.Errorf` literals as they were. Comments now replace line terminators and control characters with spaces, and names in error messages are quoted Go string literals passed as arguments. Generated error texts are unchanged. Generator `Version` is now `2`.
- `codegen`: resolving many colliding enum constant, type and field names took quadratic time; names are now resolved with a per-name counter (output unchanged for databases without such collisions).
- `dbc`: `Write` wrote node, message, signal, sender, receiver, multiplexer, value-table and signal-group names as they were, so a name from a KCD/ARXML database could start new DBC statements. **Behaviour change**: `Write` now returns `dbc.ErrName` (and writes nothing) for a name that is not a DBC identifier, or a node or receiver name that is a DBC keyword.
- `dbc`: a negative `VFrameFormat`/`CANFD_BRS` value of an INT or HEX attribute, and an invalid duplicate `BO_` of a valid message combined with a mapped attribute default, panicked. Both now parse. **Behaviour change**: an invalid `BO_` repeating the identifier of a valid message is reported as a duplicate and no longer hides the valid message from later statements.
- `dbc`: parsing was quadratic in the number of messages, nodes, senders, signals, attribute statements and diagnostics; it is now near-linear.
- `candb`: `Validate` reported every overlapping signal pair and recomputed multiplexer conditions per pair. It now reports at most 64 overlapping pairs per message plus a summary, and computes conditions once per message.
- `kcd`: a LabelGroup ending at the int64 maximum or wider than 2^63 values never ended. Widths are computed without overflow; at most 2^20 LabelGroup values are expanded per database.
- `arxml`: TEXTTABLE scales with NaN, infinite or out-of-range limits never ended; they are now reported as unsupported. Frames, PDUs and COMPU-METHODs referenced many times were expanded again per reference; COMPU-METHODs are now computed once, a PDU mapped twice into one frame is an error and read once, and a database holds at most 2^18 signals and 2^21 value descriptions. Element text, nesting (now at most 256 levels) and ECU port collection are linear in the input. At most 1000 diagnostics are returned plus a summary. **Behaviour change**: frame triggerings are processed in document order, so "triggered twice" names the later triggering in the document.
- `capture`: the candump writer wrote interface names as they were, so a name from a JSON Lines or pcapng trace could add records. **Behaviour change**: interface names containing a space, control byte or DEL are `ErrUnrepresentable`.
- `capture`: the ASC reader accepted a date plus offset after the year 9999; it is now a `*ParseError`. The BLF reader copied an object split over many small containers once per container; its buffer now grows geometrically.
- `isotp`: a flow control that arrived while the sender was not waiting for one (mid-block, a duplicate, after `Send` returned) was queued and applied to the next block. It is now dropped (logged at Debug).
- `slcan`: `Send` checked its context only before writing, and `Close` wrote its closing `C` without a deadline, so a byte-stream peer that stopped reading blocked `Send`, `Close`, and `Bus` and `isotp.Conn` on top. `Send` now ends at its context on streams with write deadlines; `Close` gives the closing `C` at most 100 ms, skips it while a `Send` is writing, and closes the stream regardless.
- `socketcan`: **Behaviour change**: `DialISOTP` now rejects what its documentation said it rejects: `MaxWait` other than 0 or 10 and `TimeoutBs`/`TimeoutCr` other than 0 or 1 s (`ErrUnsupported`), and `MaxMessageSize` above the kernel's 1025 KiB (`ErrInvalidOption`). The documentation of kernel ISO-TP `Send` now states that N_Bs bounds each flow-control wait, not the transfer.
- `chaos`: corrupting a raw frame with a length above 64 (from `virtual.Bus.InjectRaw`) panicked.

### Added

- `dbc.ErrName`.

### Tests

Regression tests for each fix: escaped generated code checked with go/parser for every string field (`codegen`); identifier checks at every `dbc.Write` position; linear-growth tests for DBC, candb, KCD and ARXML parsing; LabelGroup and TEXTTABLE limit tables; ARXML nesting, fan-out and diagnostic bounds; candump interface names, ASC year range, BLF split-object allocation; stray, duplicated and late ISO-TP flow controls; slcan `Send`, `Close`, `Bus.Close` and `isotp.Conn.Close` against a stream peer that stops reading.

### Documentation

SECURITY.md, LIMITATIONS.md, ERRORS.md, API docs (`docs/api`), package docs of `arxml`, `kcd`, `slcan` and `socketcan`.

---


## v0.9.1

**Date:** 2026-11-12
**Previous release:** v0.9.0

### Summary

Dependency and interop pin update; no change to go-canbus's own code.
Interoperability against canbus-interop v0.7.0 (contract 1.4), amd64 and
arm64: 170 passed, 0 failed, 13 skipped, 132 known-difference records
(unchanged from v0.6.0).

### Dependencies

- go-serial v0.3.0 (used by the slcan transport): Go 1.26 minimum; data
  and stop bits outside their range and RS-485 RTS delays above
  `serial.MaxRS485Delay` are rejected instead of wrapping.
- canbus-interop v0.7.0 images, pinned by digest (contract 1.4 adds the
  version document's `independentEngine` field; no new scenario).
  `make interop-images` builds the same tag (`INTEROP_REF`, was `main`).

### Documentation

INTEROPERABILITY.md, docs/FEATURE-STATUS.md.

---

## v0.9.0

**Date:** 2026-11-08
**Previous release:** v0.8.0

### Summary

go-canbus is now tested against CAN logs recorded by others on twelve real
vehicles ([testdata/captures](testdata/captures/README.md); evidence class B),
committed byte for byte as published: ten passenger cars at their OBD-II port
(CANdid), the ten CAN domains of a 2020 electric vehicle with two workshop
testers and CaringCaribou on its diagnostic bus (CarDS), and a Renault Clio
(TU Eindhoven). 16 logs, 2.7 million frames, 131 MB, run offline in
`go test ./...`; `make captures-extended` checks the three recordings too
large to commit (14.7 million more frames, TU/e's Opel Astra included).
Wireshark 4.6.9 is the independent decoder. The recordings showed two
losses in the trace writers, both fixed. The ISO-TP connection reproduces
the frames of the 21 recorded tester–ECU pairs byte for byte; replaying
the recorded 515-byte response on a loaded CI runner exposed a spurious
N_Cr timeout, fixed.

### Fixed

- `capture`: the ASC, BLF and TRC writers wrote every interface that is not a bare number as channel 1, so a multi-bus recording (CarDS: `can0`..`can8`) collapsed into one channel. A name ending in a number now gets that number plus one (`can0` → 1, `can4` → 5), as python-can's writers number them; a bare number stays itself, any other name is 1. **Behaviour change**: frames of `can1`, `vcan2`, … are written on channels 2, 3, … instead of 1. A BLF channel above 65535 is now `ErrUnrepresentable` instead of channel 1.
- `capture`: the candump writer dropped the `R`/`T` direction token that `candump -L -x` writes and the reader accepts, so a log with tokens lost its `T` marks when written back. `CandumpWriter.SetDirection(true)` writes the token (`T` for `Frame.Echo`, else `R`); off by default, so plain output is unchanged.
- `isotp`: a consecutive frame already queued when N_Cr expired was ignored half the time (the receive goroutine's `select` picked the timer), giving `ErrTimeout` for a transfer whose frame arrived in time. Queued frames are now handled first; the timeout fires only if none continues the transfer.

### Added

- `capture`: `CandumpWriter.SetDirection`.
- `testdata/captures`: recordings of CANdid, CarDS and TU/e under clean names (`<tool-or-tester>_<vehicle>_<what-it-holds>.log`), `manifest.json` (sources, licences, original names, URLs and SHA-256, cuts, expected counts, a machine-readable coverage list), `SHA256SUMS`, Wireshark's ISO 15765 dissection of the CarDS diagnostic bus; `internal/corpus`; `internal/cmd/fetchcaptures` and `make captures-extended` for the whole recordings (HTTP range reads of CarDS's 3.6 GB archive).

### Tests

- `capture`: recorded lines decode to the manifest's counts and to what Wireshark's candump reader decodes; write-back is byte for byte; conversion through every format keeps each frame and gives each interface its own channel; the out-of-order first line of the CANdid logs through BLF and replay; truncated and corrupted recorded lines; recorded lines seed `FuzzReaders`; the extended corpus round trip.
- `capture`: four records of the Wireshark wiki's CANopen.pcap whose writer left 0x7F in the FD flags byte of classical frames: read as CAN FD, as tcpdump.org's LINKTYPE_CAN_SOCKETCAN definition and Wireshark 4.6.9 read them (pinned, not changed).
- `isotp`: `TestQueuedConsecutiveFrameBeatsNCr` holds the receive goroutine while a consecutive frame queues and N_Cr expires (fails without the fix).
- `isotp`: listen-only reassembly equals Wireshark's messages (incomplete first frames end in reception errors); as each recorded tester and ECU, requests, flow control, single, first and consecutive frames equal the recorded ones byte for byte; recorded frames seed `FuzzReceiver`.
- `internal/cmd/fetchcaptures`: tests against an `httptest` server (plain files, ZIPs, ZIPs of ZIPs read by range, every error path).
- `make test-captures` runs the recorded-traffic tests on the whole logs without `-race` (CI's vcan jobs, Wireshark required); a `-race` build checks the first 20,000 lines of each log.

### Security

SAST (gosec, opengrep at severity and confidence high): 0 open findings; the six new ones in the capture harness (path taint on the corpus and cache paths, a BLF channel conversion, cache directory permissions) were fixed in code (`os.Root` reads and writes, a lower bound on the BLF channel, 0750 directories).

### Known differences

pcap carries no interface names and pcap/pcapng no direction; BLF writes frames older than the first frame at its start time (258 CANdid frames); recorded ECUs send consecutive frames 8–20 ms apart where go-canbus uses the STmin asked for. Not in any recording, so verified against software peers only: remote and error frames, classical DLC 9..15, CAN XL, ISO-TP extended/mixed addressing, CAN FD ISO-TP, WAIT/OVERFLOW, multi-frame requests.

### Documentation

testdata/captures/README.md, docs/CAPTURE-COVERAGE.md; TESTING.md, INTEROPERABILITY.md, LIMITATIONS.md, docs/FEATURE-STATUS.md, API.md, README.md.

---

## v0.8.0

**Date:** 2026-11-04
**Previous release:** v0.7.2

## Summary

SAST review (gosec, opengrep at severity and confidence low): 96 findings,
91 fixed in code, 5 recorded as false positives (`unsafe` for three
syscalls the standard library has no AF_CAN form of; the seeded fault
generators of `virtual` and `chaos`). The review found 16 defects, most
where a value wrapped silently; they now return errors. Go 1.26 is the
minimum. Interoperability against canbus-interop v0.6.0: 170 passed,
0 failed, 13 skipped, 132 known-difference records (unchanged). Coverage
94.4 % (Linux with vcan).

### Changed

- **Go 1.26 is the minimum** (was 1.23); CI tests 1.26 and 1.27. `go fix` applied.
- Errors where values used to wrap or panic (no exported signature changes):
  - `dbc`: a message identifier above 32 bits in `CM_`, `VAL_`, `BA_`, `BO_TX_BU_`, `SIG_VALTYPE_`, `SG_MUL_VAL_` or `SIG_GROUP_` is a syntax error; it used to attach to message `id mod 2^32`.
  - `candb`: `Decode` and `Encode` return `ErrLayout` for a start bit beyond 2^24, a negative length, a length beyond the CAN XL payload or a CAN FD length over 64; they used to panic.
  - `capture`: new `ErrUnrepresentable`. Writers refuse frames their format cannot hold (pcap before 1970 or after 2106, pcapng interface names over 65535 bytes, BLF CAN FD channels over 255, timestamps outside each format's range); readers return `*ParseError` for timestamps beyond `time.Duration` or the year 9999.
  - `socketcan.DialISOTP`: `ForceTxSTmin` outside 0..127 ms is `ErrInvalidOption` (−1 ns became 4.29 s, 5 s became 705 ms).
  - `socketcan/link`: `SetMTU` refuses an MTU ≤ 0 or ≥ 2^32; `AddVCAN`/`AddVXCAN` refuse names that are empty or longer than 15 bytes; a malformed NLMSG_ERROR is a protocol error, not EPERM.
  - `arxml`: a selector code ≥ 2^63 or an INIT-VALUE outside int64 is dropped with a diagnostic.

### Fixed

- `isotp`: a first frame announcing up to 4 GiB made the receiver allocate it all at once; the buffer now starts at 64 KiB and grows as data arrives.
- `slcan`: the read loop panicked when a reader reported more bytes than its buffer.
- `capture` BLF: objects split across containers (python-can splits at 128 KiB) are joined instead of failing; nested containers are skipped instead of expanded; inflation is bounded by the announced size; an announced object is no longer allocated before it is read.
- `capture` pcapng: 32-bit builds panicked on captured lengths or interface indexes ≥ 2^31; the fraction of a timestamp overflowed at resolutions above about 10^10 ticks per second.
- `capture` candump and JSONL writers wrote timestamps their readers rejected.

### Security

- `unsafe` is confined to `socketcan/sys_linux.go` (bind, recvmsg, rt_sigprocmask); control messages are parsed with `encoding/binary`, still without allocation.
- New fuzz targets: candb round trip, bit insert/extract, KCD round trip, capture round trip over seven formats, ISO-TP sender flow control, slcan stream, netlink stream, control messages. New hostile-input tests for DBC, KCD, ARXML, candb, capture (truncation at every offset, memory bounds), ISO-TP and slcan peers, and kernel ISO-TP on vcan (`e2e/hostile_linux_test.go`).

### Dependencies

- canbus-interop v0.6.0 images (by digest); shared workflows v3.3.1; go-serial v0.2.1 (latest).

---

## v0.7.2

**Date:** 2026-10-31
**Previous release:** v0.7.1

### Fixed

- `dbc` read a message identifier with a leading zero as octal, so `BO_ 010` became message 8. Identifiers are decimal. **A DBC file that relied on the old reading now gets a different identifier.**
- Built on go-serial v0.2.1.

---

## v0.7.1

**Date:** 2026-10-30
**Previous release:** v0.7.0

### Dependencies

- `go-serial` → v0.2.0: on macOS and BSD the baud constant no longer ends up in `Cflag`, where it set parity and stop-bit flags on the port.

---

## v0.7.0

**Date:** 2026-10-29
**Previous release:** v0.6.0

## Summary

CAN XL beyond SocketCAN sockets: through a `canbus.Bus`, on the virtual
bus, in pcap and pcapng traces (checked against the kernel, libpcap and
Wireshark), in replay and recording, and through the chaos bridge.
Interoperability against canbus-interop v0.5.0 (contract 1.3), amd64 and
arm64: 170 passed, 0 failed, 13 skipped, 132 known-difference records
(unchanged). Coverage 93.3 % (Linux with vcan).

## Additions

- **CAN XL on a Bus**: `canbus.XLTransport` (`SendXL`, `ReceiveAny`),
  implemented by SocketCAN sockets and virtual bus ports; `Bus.SendXL`;
  subscriptions `WithXL` receive CAN, CAN FD and CAN XL frames in arrival
  order through one queue (`Subscription.ReceiveAny`; `Receive` and
  `ReceiveXL` skip the other kind); `XLMetrics`; `XLFrame.Clone`.
- **Kernel filter semantics for CAN XL**: `FilterSet.MatchXL`,
  `Filter.MatchXL`, `XLKernelID`. Linux's CAN_RAW_FILTER matches a CAN XL
  frame on VCID<<16 | priority as a standard data identifier: a filter for
  0x242 selects priority 0x242 of every VCID, an extended filter none.
  Found by probing Linux 7.0; `TestXLKernelFilterParity` installs each
  filter set on a socket and compares with `MatchXL` on every CI kernel.
- **Virtual bus**: `WithXL` and `WithVCIDFilter` ports (`SendXL`,
  `ReceiveXL`, `ReceiveAny`), `InjectXL`; faults apply to CAN XL frames
  (corruption anywhere in up to 2048 bytes).
- **pcap and pcapng**: CAN XL read and written in libpcap's Linux layout
  (priority/VCID word big-endian, length and acceptance field
  little-endian); a new `PCAPNGWriter` (an interface block per interface
  name, nanosecond timestamps). `NewWriter(w, FormatPCAPNG)` works. The
  pcap header's snap length is 2060.
- **Replay and recording**: `Replay` sends CAN XL frames through senders
  that carry it (`XLSender`; `ReplayStats.SkippedXL`,
  `ReplayOptions.OnXLFrame`); `RecordAll` records every kind in order.
- **Chaos bridge** forwards CAN XL between `XLTransport`s
  (`Stats.SkippedXL`).

## Verification

- Real captures from Linux 7.0 in `capture/testdata`: tcpdump 4.99.6 /
  libpcap 1.10.6 (pcap) and dumpcap 4.6.4 (pcapng, two interfaces) of CAN,
  CAN FD, remote and CAN XL frames up to 2048 bytes. Read exactly; the CAN
  XL packets `PCAPWriter` writes are byte-identical to libpcap's.
- Wireshark (tshark 4.6, CI and macOS): every frame kind written to pcap
  and pcapng is dissected into the frame written, interface names
  included; Wireshark and this package read the real captures alike.
- Live: as root, tcpdump captures CAN, CAN FD and CAN XL frames sent on
  `vcanxl0` (VCIDs where the kernel passes them); the capture is read back
  here and by tshark (CI kernels, Linux 7.0).
- Kernels (microVMs): 6.12 and 6.18 pass everything; 6.6 and Ubuntu's 6.8
  everything but the VCID cases (Linux ≥ 6.9); 6.1 has no CAN XL.
- Fuzzing: the reader fuzzer is seeded with the real captures and checks
  CAN XL frames too.

## Findings

- **Wireshark before 4.4 does not dissect CAN XL**: 4.2 (Ubuntu 24.04)
  shows CAN XL frames, libpcap's own captures included, as malformed CAN
  frames of length 128+. CI installs Wireshark from its PPA.
- **libpcap before 1.10.6 alters captures**: 1.10.4 (Ubuntu 24.04's
  tcpdump) writes CAN FD flags as 0 (BRS and ESI lost) and clears bit 2 of
  a CAN XL frame's SDT; reproduced against 1.10.6 on the same kernel.
  Files are read as captured (LIMITATIONS.md).
- A first design queued CAN XL frames apart and merged by timestamp; on
  Windows, whose clock gives many frames one timestamp, recordings came
  out reordered. Order now never depends on clocks.

---

## v0.6.0

**Date:** 2026-10-29
**Previous release:** v0.5.0

## Summary

Published as v0.6.0 by mistake: a release run meant for the CAN XL work
(v0.7.0) picked this commit. It was prepared as v0.5.1.

Dependency update: go-serial v0.1.8, which fixes two POSIX serial I/O bugs
that affect the slcan transport. No API changes.

## Changes

### Dependencies

- **go-serial v0.1.7 → v0.1.8.**
  - `Write` no longer loses data when the tty output buffer is full. It
    used to return a short count with a nil error (or `n == -1` with
    `EAGAIN`); it now blocks until every byte is written.
  - `Read` works when the port's file descriptor is 1024 or higher. It
    used to return a spurious `io.EOF` at once.

---

## v0.5.0

**Date:** 2026-10-28
**Previous release:** v0.4.0

## Summary

CAN XL on SocketCAN, in traces and against can-utils. Interoperability
against canbus-interop v0.5.0 (contract 1.3), amd64 and arm64: 170
passed, 0 failed, 13 skipped (the 4 capture/replay skips as before, and 9
CAN XL scenarios with stacks that have no CAN XL), 132 known-difference
records (unchanged).

## Additions

- **`canbus.XLFrame`**: a CAN XL frame (ISO 11898-1:2024) as Linux's
  struct canxl_frame lays it out — 11-bit priority, VCID, flags `XLSEC` and
  `XLRRS`, SDU type, acceptance field, 1..2048 data bytes — with
  `Validate`, `String` and `ParseXLFrame` in can-utils notation
  (`<vcid><prio>#<flags>:<sdt>:<af>#<data>`), and `IsXLText`.
  `Capabilities.XL`.
- **SocketCAN CAN XL sockets**: `socketcan.WithXL` (CAN_RAW_XL_FRAMES,
  which implies CAN FD; the interface needs a CAN XL MTU, 76..2060) and
  `WithVCIDFilter`; `Conn.SendXL`, `ReceiveXL` (CAN XL only) and
  `ReceiveAny` (CAN, CAN FD or CAN XL, in arrival order). `Receive` skips
  CAN XL frames, so a `canbus.Bus` on an XL socket keeps working. As cansend
  and candump do, the socket passes sent VCIDs through and receives every
  VCID (CAN_RAW_XL_VCID_OPTS, Linux ≥ 6.9; earlier kernels ignore VCIDs).
  Kernels without CAN XL (before 6.2) and interfaces without the MTU give
  `canbus.ErrUnsupported`.
- **CAN XL in traces**: candump logs (lines in can-utils notation) and JSON
  Lines (record type `"xlframe"`, schema updated) through the optional
  `capture.XLReader` (`ReadAny`) and `capture.XLWriter` (`WriteXL`); their
  `Read` skips CAN XL frames. `ParseCandumpXLLine`, `XLRecord`.
- Example `examples/canxl`.

## Verification

- On vcan with the CAN XL MTU (`vcanxl0`, required in CI and in the
  microVMs on kernels ≥ 6.2): 1..2048-byte frames with every flag, CAN, CAN
  FD and CAN XL frames received in order by `ReceiveAny`, `Receive` and a
  socket without `WithXL` seeing only CAN and CAN FD, echo, VCID
  pass-through and `WithVCIDFilter`, errors. MicroVM kernels: 6.12 and 6.18
  pass all; 6.6 and Ubuntu's 6.8 pass all but the VCID test, which needs
  6.9; 6.1 has no CAN XL (the tests skip there).
- Against can-utils v2025.01 (canbus-interop contract 1.3): go-canbus →
  candump and cansend → go-canbus with the six frames of `xl.jsonl`
  (priorities 0 and 0x7FF, SEC and RRS, SDT, AF, VCIDs 0x42 and 0xFF, 1 to
  2048 bytes); candump's capture log of go-canbus's frames read back by
  go-canbus's candump reader, with candump's text of every CAN XL frame
  equal to `XLFrame.String`. python-can, socketcan-rs and Scapy have no CAN
  XL (capability skips).
- `ParseXLFrame` fuzzed (parse, format, parse is stable). Coverage 92.9 %
  (Linux with vcan).

---

## v0.4.0

**Date:** 2026-10-28
**Previous release:** v0.3.0

## Summary

Adapter status over slcan, multiplexed PDUs in ARXML, and two fixes.
Interoperability against canbus-interop v0.4.0 (contract 1.2), amd64 and
arm64: 167 passed, 0 failed, 4 skipped (capture/replay operations
socketcan-rs and Scapy do not have), 132 known-difference records.

## Additions

- **slcan adapter status.** Adapters that report status send "e" records
  (bus errors: ACK, bit 0/1, CRC, form, stuff, RX/TX overrun) and "s"
  records (controller state and error counters). A `slcan.Conn` turns them
  into error frames byte for byte as the Linux slcan driver does
  (`slcan_bump_err`, `slcan_bump_state`, `can_change_state`), including
  that a state record repeating the current state yields nothing. New:
  `ParseErrorRecord`, `ParseStateRecord`, `StateFrame`, `Conn.State`
  (state and counters of the last record), `Conn.SetFilters` (applied in
  software; as with SocketCAN, no error frames until an ErrorMask selects
  them). A `canbus.Bus` on slcan now tracks warning, passive and bus-off.
- **ARXML MULTIPLEXED-I-PDUs**, read as cantools reads them: a multiplexer
  switch `<frame>_selector<n>` at the selector field (Intel or Motorola),
  each dynamic alternative's signals multiplexed by its
  SELECTOR-FIELD-CODE, static parts always present, the initial dynamic
  part as the switch's initial value; AUTOSAR 4.1+ (`DYNAMIC-PARTS`,
  `STATIC-PARTS`) and earlier 4.x layouts. Diagnostics for bad selectors,
  codes that do not fit, alternatives that are not I-SIGNAL-I-PDUs and
  nested multiplexing.

## Fixes

- go-serial v0.1.7: a failing read no longer returns a negative count, and
  an unplugged adapter reads `io.EOF` instead of empty reads forever
  (go-canbus guarded against both since v0.3.0).
- `Subscription.Received` counts a frame before queueing it: a consumer
  could hold the frame before the counter showed it (found by the race
  detector in CI).

## Verification

- slcan status against the Linux kernel's slcan driver (6.1, 6.6, 6.12,
  6.18 and Ubuntu's kernel in microVMs): 13 "e" and "s" records written to
  the driver; its error frames equal go-canbus's, and where it delivers
  nothing (an unchanged state) neither does go-canbus. Kernels before 6.18
  ignore records of four characters or fewer (such as `e1a`) and accept
  characters after a state record; go-canbus decodes the short records
  and, like 6.18, requires state records of exactly eight characters.
- Multiplexed ARXML against cantools 45.1.1 with canbus-interop's
  `multiplexed.arxml`: decode of every selector code and encode agree
  byte for byte. cantools rejects undescribed selector values (known
  difference, as for DBC); canmatrix 1.3.3 reads only the selector (known
  difference). The known-difference records rise from 78 to 132 for these
  two reasons; no other result changed.
- Coverage: `slcan` 98.4 %, `arxml` 95.1 %.

---

## v0.3.0

**Date:** 2026-10-28
**Previous release:** v0.2.2

## Summary

Serial-line CAN adapters on every operating system, and PEAK TRC traces.
Interoperability against canbus-interop v0.3.0 (contract 1.2): 163 passed,
0 failed, 4 skipped (capabilities the reference stacks lack).

## Additions

- Package `slcan`: a `canbus.Transport` for serial-line CAN (LAWICEL ASCII)
  adapters such as the CANable, CANtact, USBtin and LAWICEL CANUSB, without
  the Linux slcan driver: `slcan.Open(device, baud, cfg)` over a serial port
  (through [go-serial](https://github.com/otfabric/go-serial), pure Go, the
  module's one dependency) on Linux, macOS, Windows and the BSDs, or
  `slcan.New` over any byte stream (a pty, a TCP serial server). Bit rates
  (`S0`–`S9`), CAN FD data rates (`Y2`/`Y5`, CANable 2.0), listen-only, CAN
  FD records `d`/`D`/`b`/`B`, drop accounting; a lost device is
  `canbus.ErrInterfaceDown`. The record codec (`AppendFrame`, `ParseFrame`)
  is fuzzed. Example: `examples/slcan`.
- PEAK TRC traces in `capture`: versions 1.0, 1.1, 1.2, 1.3, 2.0 and 2.1
  read, 2.1 written, with classical, CAN FD (`FD`, `FB`, `FE`, `BI`), remote
  and error frames; detected by `NewReader`, chosen by `.trc`.

## Verification

- slcan against the Linux kernel's own slcan driver: the N_SLCAN line
  discipline on a pseudo-terminal creates an slcanN interface whose frames
  are exchanged both ways with a go-canbus Conn on the other end
  (`make test-admin`; required in the Kernels microVMs). Over real ptys
  with go-serial on Linux and macOS. Against python-can 4.6.1's slcan
  interface over TCP (interop, both directions, CAN FD, 2000-frame burst).
- TRC against python-can 4.6.1 both ways and on records of TRC 1.0, 1.1,
  1.3 and 2.0 read alike by both. Recorded known differences: python-can
  reads FE as bit-rate switched, skips ER records and does not write
  remote, CAN FD or error frames; TRC 1.2 has no independent reader.
- Coverage 92.8 % (Linux with vcan); `slcan` 97.7 %.

---

## v0.2.2

**Date:** 2026-10-28
**Previous release:** v0.2.1

## Summary

A Bus can now start reading at its first subscription, so no frame that
arrives between `NewBus` and `Subscribe` is lost. Found by canbusctl's
end-to-end tests in a slow microVM: `record` saw 21 of 60 frames.

## Additions

- `canbus.WithStartOnSubscribe()`: the bus's reader starts at the first
  `Subscribe` (or `Close`); until then frames wait in the transport (the
  socket's receive buffer). Without it the reader starts in `NewBus`, as
  before, and frames read before the first subscription reach nobody — now
  documented on `Bus`.
- The `monitor` and `capture-replay` examples and the README use it.

---

## v0.2.1

**Date:** 2026-10-28
**Previous release:** v0.2.0

## Summary

Two fixes reported by canbusctl v0.2.0: a socket deadline that fires a
moment before its context's deadline now ends calls the way the context
does.

## Fixes

- `chaos.Bridge.Run` returns nil when ctx ends, also when the transport's
  deadline fired first (it returned a deadline error) and when ctx ends
  during a send.
- `socketcan.ISOTPConn` reports such a deadline as `context.DeadlineExceeded`
  (or `canbus.ErrTimeout`), not as an `*OpError` "i/o timeout".

---

## v0.2.0

**Date:** 2026-10-28
**Previous release:** v0.1.0

## Summary

More formats in and out, and much deeper testing. Vector ASC and BLF traces,
AUTOSAR 4.x ARXML databases and KCD output join the codecs; a new `chaos`
package bridges two transports with seeded faults; chaos-monkey and
end-to-end suites run on every push, a nightly job runs 500 fault schedules,
and the Kernels workflow runs the SocketCAN and kernel ISO-TP tests in
microVMs with five kernels. They found and fixed two kernel ISO-TP bugs in
how go-canbus drives the kernel (see Fixes). Interop runs against
canbus-interop v0.2.0 (contract 1.1).

## Changes

- `capture`: Vector ASC and BLF readers and writers (checked both ways with python-can); `FormatFromPath`.
- `arxml`: AUTOSAR 4.x reader for CAN: clusters, frame triggerings (CAN FD, extended IDs, senders/receivers), frames with PDUs at byte offsets, I-PDUs, signals with signed and IEEE 754 base types, compu methods (LINEAR, TEXTTABLE, SCALE_LINEAR_AND_TEXTTABLE), units, limits; diagnostics for the rest.
- `kcd.Write`: KCD output, read back unchanged by canmatrix.
- `candb.PhysText`: exact physical input from decimal text (64-bit values).
- `isotp.Config.ListenOnly` (also kernel sockets) and `FlowControlDelay` (N_Br).
- `chaos`: fault-injecting bridge (drop, duplicate, delay, reorder, corrupt; filter; seeded).
- `virtual.FaultStats` has JSON tags.

## Fixes

- **Kernel ISO-TP send could resend a message** (`socketcan.DialISOTP`): with `CAN_ISOTP_WAIT_TX_DONE` the kernel waits inside `sendmsg` interruptibly; Go's preemption signal (SIGURG) aborted the transfer and the restarted syscall sent the message again. The write now runs on a locked thread with signals blocked.
- **Stalls against the kernel's ISO-TP sender on vcan**: the kernel drops a flow control that arrives before it has processed the echo of its own last frame of a block. Use `FlowControlDelay` (a few hundred µs) against kernel peers on virtual interfaces.
- The KCD writer no longer writes empty attributes (canmatrix rejected them).

## Testing

- Interop against canbus-interop v0.2.0: raw CAN with can-utils, python-can, socketcan-rs and Scapy; ISO-TP with the kernel and python-can-isotp; DBC, ARXML and KCD with cantools and canmatrix; ASC, BLF and candump with python-can.
- Chaos monkey: ISO-TP never delivers wrong data under drop/duplicate/delay and recovers; corruption and reordering never panic or hang; Bus operations under churn keep order and leak nothing; also kernel ISO-TP ↔ go-canbus through the chaos bridge.
- End-to-end: vehicle scenario (generated ECUs, gateway, recording into five formats, ISO-TP, replay) on the virtual bus and on vcan with the kernel; processes on vcan; generated code from DBC, KCD and ARXML compiled in a separate module.

---

## v0.1.0

**Date:** 2026-10-27
**Previous release:** none

## Summary

First release of go-canbus: a pure Go CAN library for classical CAN and
CAN FD frames, Linux SocketCAN, a deterministic virtual bus, ISO-TP, capture
and replay, and DBC/KCD databases with a signal codec and a Go code
generator. Tested against independent implementations from
canbus-interop.

## Changes

- `canbus`: frames, DLC, filters with Linux `CAN_RAW_FILTER` semantics, error frames, `Transport`, `Bus` with subscriptions, slog and metrics.
- `socketcan`: raw sockets (FD, kernel filters, loopback, receive-own, timestamps, drop accounting, cancellation; zero allocations) and kernel ISO-TP sockets.
- `socketcan/link`: rtnetlink administration.
- `virtual`: deterministic in-memory bus with fault injection.
- `isotp`: ISO 15765-2 in userspace.
- `capture`: candump, JSON Lines, pcap, pcapng; replay.
- `candb`, `dbc`, `kcd`, `codegen`: message databases, exact codec (64-bit raw values, `PhysText`), generator.

## Testing

- Interop against canbus-interop v0.1.0 (can-utils and kernel ISO-TP, python-can, socketcan-rs, Scapy, python-can-isotp, cantools, canmatrix): 120 scenarios pass on amd64 and arm64; known differences of the oracles in INTEROPERABILITY.md.
- Kernels workflow: the SocketCAN, netlink and kernel ISO-TP tests in microVMs with Ubuntu generic 6.8 and mainline 6.1, 6.6, 6.12, 6.18.
- Coverage ≥ 90 % on vcan; race detector; 11 fuzz targets.

---
