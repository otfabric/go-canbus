# Observability

## Logging

`canbus.WithLogger(*slog.Logger)` and `isotp.Config.Logger`. Nil logs
nothing. The handler (`Enabled` included) runs only on the observation
goroutine of the bus or connection (see the callback contract below).
Entries are constant messages with fields:

| Message | Level | Fields |
|---------|-------|--------|
| `canbus: state changed` | info | interface, from, to |
| `canbus: receive failed` | warn | interface, error |
| `canbus: close failed` | error | interface, error (the panic of the transport's `Close`) |
| `canbus: frames lost` | warn | interface, reason, count |
| `canbus: observations dropped` | warn | interface, count (calls into `Metrics` and log entries the observation queue had no room for) |
| `isotp: send failed` / `receive failed` | debug | tx / rx, size, error |
| `isotp: receive queue full, message dropped` | warn | rx |
| `isotp: flow control not sent` | warn | error (also a panic of the bus transport's `Send`) |
| `isotp: unexpected flow control dropped` | debug | rx, status |
| `isotp: flow control frames dropped` | warn | rx |
| `canbus: callback did not return normally` / `isotp: callback did not return normally` | error | callback (`Metrics.OnFrameReceived`, ...), value (a panic's value, or `runtime.Goexit`), stack |
| `canbus: log handler did not return normally` / `isotp: log handler did not return normally` | error | callback (`slog.Handler.Handle`), value, stack; written through the handler whose `Handle` panicked, and lost when that panics too |

## Metrics

`canbus.Metrics` (embed `NopMetrics`), called on the observation
goroutine of the bus, one at a time, in the order the bus observed the
events:

| Callback | Meaning |
|----------|---------|
| `OnFrameSent(iface, f)` | frame handed to the transport (count, `len(f.Payload())` bytes) |
| `OnFrameReceived(iface, f)` | every received frame before subscription filtering |
| `OnDrop(iface, reason, n)` | `queue-full` (a subscription), `kernel-overflow` (SO_RXQ_OVFL), `fault` |
| `OnError(iface, op, err)` | failed send or receive |
| `OnQueue(iface, depth, capacity)` | after queuing for a subscription (utilization) |
| `OnStateChange(iface, from, to)` | `active`, `warning`, `passive`, `bus-off` (from error frames), `down`, `closed` |

`isotp.Metrics`: `OnMessageSent(size, duration)`,
`OnMessageReceived(size, duration)`, `OnError(op, err)`, on the
observation goroutine of the connection.

### Counters

| Counter | Meaning |
|---------|---------|
| `Frame.LostBefore`, `XLFrame.LostBefore` | set on the frames a subscription delivers: the frames lost between the frame it delivered before this one and this one, from its own full queue and from the transport (`DropCounter`: kernel overflow, injected faults; those may include frames the subscription's filters would not have selected, and may have arrived just before or after this frame). Under `DropOldest`, `Receive`, `ReceiveAny`, `ReceiveXL` and `TryReceive` announce the frames discarded on the frame that follows them; once the deprecated `Frames()` was called a full queue is discarded whole and the next frame queued, the next one read, announces every frame discarded (each counted in `Subscription.Dropped` and `Stats().Dropped`). Zero: no loss seen. Ignored when sending |
| `Subscription.Dropped()` | frames this subscription lost to a full queue |
| `Bus.Stats().Dropped` | frames lost: full subscription queues (all subscriptions), the transport's drops (kernel receive queue overflow, injected faults) |
| `Bus.Stats().ObservationsDropped` | calls into `Metrics` and log entries the observation queue had no room for, or that `Close` could not deliver within its bound |
| `Bus.Stats().Abandoned` | calls into application code (`Metrics`, the log handler, the transport's `Receive` or `Close`, a method of the error `Receive` returned) that `Close` stopped waiting for and that have not returned yet: a gauge |
| `Bus.Stats().AbandonedTotal` | every such call `Close` stopped waiting for, returned or not: a cumulative count that never decreases; `Abandoned` is at most `AbandonedTotal` |
| `isotp.Conn.Stats()` | `ObservationsDropped`, `Abandoned` and `AbandonedTotal`, as for the bus |
| `slcan.Conn.Stats()` | `Abandoned` and `AbandonedTotal` for the device calls (`Read`, the read error's methods, `SetWriteDeadline` and `Write` of the closing "C", `Close`) that `Close` stopped waiting for |

### The callback contract

| | `canbus.Metrics` (and `XLMetrics`), the bus's logger | `isotp.Metrics`, `Config.Logger` |
|---|---|---|
| Called on | the observation goroutine of the bus, never on the reader nor on the goroutine that calls `Send`; they queue an owned copy of what they observed and go on | the observation goroutine of the connection, never on its receiving goroutine nor on the goroutine that calls `Send` |
| Queue | `DefaultObservationQueueSize` (1024) observations, `WithObservationQueueSize`; one that does not fit is dropped and counted (`Stats().ObservationsDropped`, log entry `canbus: observations dropped`) | `isotp.ObservationQueueSize` (256); counted in `Conn.Stats()` |
| A callback that waits | holds up only the callbacks after it: subscriptions, the reader and `Send` go on | holds up only the callbacks after it: reception, flow controls and `Send` go on |
| May call | every method of the bus and of its subscriptions | every method of the connection |
| `Close` from a callback | waits for the callback itself: returns at the close timeout (`WithCloseTimeout`, default 1 s) with the callback counted in `Stats().Abandoned`; `go bus.Close()` avoids the wait | the same, at `isotp.CloseTimeout` |
| `Close` | delivers the observations queued before it within its bound; drops and counts the rest; no callback starts after it returned | the same |
| Nothing configured | no observation goroutine, nothing queued | the same |
| A callback that does not return normally | is logged at error level with the value it ended with and the stack (`WithLogger`). A panic is stopped where the bus calls it; after a `runtime.Goexit` the observation goroutine goes on on a new goroutine. Either way the next observation is delivered and the bus is not affected | the same, to `Config.Logger` |
| The logger's handler panics or calls `runtime.Goexit` | the entry is lost; a panic is reported once more through the handler; the observation goroutine goes on (on a new goroutine after a `Goexit`) | the same |
| An application `Transport`'s `Receive` or `Drops`, or a method of the error `Receive` returned, calls `runtime.Goexit` | a failed receive: counted in `Stats().RxFailure`, reported to `OnError` for `receive` and logged; the reader goes on on a new goroutine after its back-off | n/a |
| An application `Transport`'s `Receive` or `Drops`, or a method of the error `Receive` returned, panics | the reader recovers it: a failed receive (`Stats().RxFailure`, `OnError` for `receive`, logged), and the bus ends: `Done` is closed, `Err` and the subscriptions report an error naming the panic. A panic in a call `Close` abandoned only ends that reader | n/a |
| An application `Transport`'s `Close` panics | recovered on the goroutine that runs it: `Close` returns an error naming the panic and logs `canbus: close failed`; nothing is counted as abandoned | n/a |
| The bus transport's `Send` panics while the receiving goroutine sends a flow control | n/a | recovered: logged as `isotp: flow control not sent` (an error naming the panic); reception goes on on a new goroutine, after that send |
| An application `Transport`'s `Receive` or `Close`, or a method of the error `Receive` returned, that does not return | `Close` returns at the close timeout (an error wrapping `ErrTimeout` for the transport's `Close`), counted in `Stats().Abandoned` until it returns and in `Stats().AbandonedTotal`. The steps after the transport's `Close` (the reader, the observations) get at least a grace of 50 ms each, so a call that returns at once is not counted, and `Close` returns at most 100 ms after the close timeout | the observations get at least 50 ms after the receiving goroutine |

The tests: `TestC01BlockedMetricsDoNotStallSubscriptions`,
`TestC01BlockedLogHandlerDoesNotStallSubscriptions`,
`TestC01SlowSubscriberDoesNotHoldReader`, `TestTransportDropsAnnounced`,
`TestC08ObservationQueueBounded`, `TestC04CloseFromCallback`,
`TestC11CloseBoundedWithBlockedCallback`,
`TestC11CloseBoundedWithStuckTransport`,
`TestC12NothingConfiguredNoObservationGoroutine`, `TestCallbackCallsBus`,
`TestCallbackClosesBus`, `TestCallbackFailureLogged`,
`TestReaderCallbackGoexit`, `TestSendCallbackGoexit`,
`TestLogHandlerFailure`, `TestTransportGoexit`, `TestDropCounterGoexit`,
`TestC10TransportErrorGoexitRestartsReader`, `TestC10TransportPanicEndsBus`,
`TestC11CloseCountsReaderInTransportError`,
`TestC11AbandonedTotalKeptAfterReturn`, `TestC10TransportClosePanicRecovered`
(package `canbus`);
`TestC01BlockedMetricsDoNotStallReception`,
`TestC01BlockedLogHandlerDoesNotStallReception`,
`TestC01BusSendMetricsOffReceiver`, `TestC04CloseFromMetrics`,
`TestC11CloseBoundedWithBlockedMetrics`, `TestC11CloseEndsFlowControlDelay`,
`TestC11AbandonedTotalKeptAfterReturn`, `TestCallbackSendsReply`,
`TestCallbackClosesConn`, `TestCallbackFailureLogged`,
`TestReceiveCallbackGoexit`, `TestFlowControlSendGoexit`,
`TestLoggerFailure`, `TestC10FlowControlSendPanicRecovered` (package
`isotp`); `internal/observe`. slcan's device: `TestC10DeviceReadPanicRecovered`,
`TestC10DeviceReadGoexitCause`, `TestC10DeviceClosePanicRecovered`,
`TestC10ClosingWritePanicRecovered`, `TestClosingWritePanicAfterAbandon`,
`TestCloseReportsStepNotWaitedFor` (package `slcan`).
`NopMetrics` is called as it is, without the guard.

Counters without callbacks: `Bus.Stats()`, `Subscription.Received()` /
`Dropped()`, `socketcan.Conn.Stats()` / `Drops()`, `virtual.Bus.FaultStats()`,
and the kernel's view through `link.Get` (interface statistics, error
counters, CAN device statistics).
