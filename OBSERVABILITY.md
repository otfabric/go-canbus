# Observability

## Logging

`canbus.WithLogger(*slog.Logger)` and `isotp.Config.Logger`. Nil logs
nothing. The handler (`Enabled` included) runs only on the observation
goroutine of the bus or connection, never on the security one (see the callback contract below).
Entries are constant messages with fields:

| Message | Level | Fields |
|---------|-------|--------|
| `canbus: state changed` | info | interface, from, to |
| `canbus: receive failed` | warn | interface, error |
| `canbus: close failed` | error | interface, error (the panic of the transport's `Close`) |
| `canbus: frames lost` | warn | interface, reason, count |
| `canbus: observations dropped` | warn | interface, count (calls into `Metrics` and log entries the observation queue had no room for) |
| `canbus: security observations dropped` | warn | interface, count (calls into `OnDrop`, `OnError` and `OnStateChange` their queue had no room for) |
| `isotp: send failed` / `receive failed` | debug | tx / rx, size, error |
| `isotp: receive queue full, message dropped` | warn | rx |
| `isotp: flow control not sent` | warn | error (also a panic of the bus transport's `Send`) |
| `isotp: unexpected flow control dropped` | debug | rx, status |
| `isotp: flow control frames dropped` | warn | rx |
| `canbus: callback did not return normally` / `isotp: callback did not return normally` | error | callback (`Metrics.OnFrameReceived`, ...), value (a panic's value, or `runtime.Goexit`), stack |
| `canbus: log handler did not return normally` / `isotp: log handler did not return normally` | error | callback (`slog.Handler.Handle`), value, stack; written through the handler whose `Handle` panicked, and lost when that panics too |

## Metrics

`canbus.Metrics` (embed `NopMetrics`), called on two goroutines of the bus:
`OnDrop`, `OnError` and `OnStateChange`, the security observations, on one,
the others on the observation goroutine, with the log records. Each makes
its calls one at a time, in the order the bus observed the events; there is
no order between the two, and their calls may overlap
([Security-event capacity](#security-event-capacity)):

| Callback | Meaning |
|----------|---------|
| `OnFrameSent(iface, f)` | frame handed to the transport (count, `len(f.Payload())` bytes) |
| `OnFrameReceived(iface, f)` | every received frame before subscription filtering |
| `OnDrop(iface, reason, n)` | `queue-full` (a subscription), `kernel-overflow` (SO_RXQ_OVFL), `fault` |
| `OnError(iface, op, err)` | failed send or receive |
| `OnQueue(iface, depth, capacity)` | after queuing for a subscription (utilization) |
| `OnStateChange(iface, from, to)` | `active`, `warning`, `passive`, `bus-off` (from error frames), `down`, `closed` |

`isotp.Metrics`: `OnMessageSent(size, duration)`,
`OnMessageReceived(size, duration)` on the observation goroutine of the
connection, `OnError(op, err)` on its security observation goroutine.

### Counters

| Counter | Meaning |
|---------|---------|
| `Frame.LostBefore`, `XLFrame.LostBefore` | set on the frames a subscription delivers: the frames lost between the frame it delivered before this one and this one, from its own full queue and from the transport (`DropCounter`: kernel overflow, injected faults; those may include frames the subscription's filters would not have selected, and may have arrived just before or after this frame). Under `DropOldest`, `Receive`, `ReceiveAny`, `ReceiveXL` and `TryReceive` announce the frames discarded on the frame that follows them; once the deprecated `Frames()` was called a full queue is discarded whole and the next frame queued, the next one read, announces every frame discarded (each counted in `Subscription.Dropped` and `Stats().Dropped`). Zero: no loss seen. Ignored when sending |
| `Subscription.Dropped()` | frames this subscription lost to a full queue |
| `Bus.Stats().Dropped` | frames lost: full subscription queues (all subscriptions), the transport's drops (kernel receive queue overflow, injected faults) |
| `Bus.Stats().SecurityObservationsDropped` | calls into `OnDrop`, `OnError` and `OnStateChange` their own queue had no room for, or that `Close` could not deliver within its bound |
| `Bus.Stats().ObservationsDropped` | the other calls into `Metrics` and log entries the observation queue had no room for, or that `Close` could not deliver within its bound |
| `Bus.Stats().Abandoned` | calls into application code (`Metrics`, the log handler, the transport's `Receive` or `Close`, a method of the error `Receive` returned) that `Close` stopped waiting for and that have not returned yet: a gauge |
| `Bus.Stats().AbandonedTotal` | every such call `Close` stopped waiting for, returned or not: a cumulative count that never decreases; `Abandoned` is at most `AbandonedTotal` |
| `isotp.Conn.Stats()` | `ObservationsDropped`, `SecurityObservationsDropped` (`OnError`), `MessagesDropped`, `FlowControlsNotSent`, `FlowControlsDropped`, `Abandoned` and `AbandonedTotal`, as for the bus |
| `slcan.Conn.Stats()` | `Abandoned` and `AbandonedTotal` for the device calls (`Read`, the read error's methods, `SetWriteDeadline` and `Write` of the closing "C", `Close`) that `Close` stopped waiting for |

### The callback contract

| | `canbus.Metrics` (and `XLMetrics`), the bus's logger | `isotp.Metrics`, `Config.Logger` |
|---|---|---|
| Called on | the observation goroutine of the bus, or its security observation goroutine for `OnDrop`, `OnError` and `OnStateChange`, never on the reader nor on the goroutine that calls `Send`; they queue an owned copy of what they observed and go on | the observation goroutine of the connection, or its security observation goroutine for `OnError`, never on its receiving goroutine nor on the goroutine that calls `Send` |
| Queue | `DefaultObservationQueueSize` (1024) observations, `WithObservationQueueSize`; one that does not fit is dropped and counted (`Stats().ObservationsDropped`, log entry `canbus: observations dropped`). Security observations: `SecurityObservationQueueSize` (256), counted apart | `isotp.ObservationQueueSize` (256); security observations: `isotp.SecurityObservationQueueSize` (64); counted apart in `Conn.Stats()` |
| A callback that waits | holds up only the callbacks after it on its goroutine: the other goroutine's callbacks, subscriptions, the reader and `Send` go on | holds up only the callbacks after it on its goroutine: the other goroutine's callbacks, reception, flow controls and `Send` go on |
| May call | every method of the bus and of its subscriptions | every method of the connection |
| `Close` from a callback | waits for the callback itself: returns at the close timeout (`WithCloseTimeout`, default 1 s) with the callback counted in `Stats().Abandoned`; `go bus.Close()` avoids the wait | the same, at `isotp.CloseTimeout` |
| `Close` | delivers the observations queued before it within its bound; drops and counts the rest; no callback starts after it returned | the same |
| Nothing configured | neither goroutine, nothing queued. With a logger only: no security observation goroutine | the same |
| A callback that does not return normally | is logged at error level with the value it ended with and the stack (`WithLogger`). A panic is stopped where the bus calls it; after a `runtime.Goexit` the observation goroutine goes on on a new goroutine. Either way the next observation is delivered and the bus is not affected | the same, to `Config.Logger` |
| The logger's handler panics or calls `runtime.Goexit` | the entry is lost; a panic is reported once more through the handler; the observation goroutine goes on (on a new goroutine after a `Goexit`) | the same |
| An application `Transport`'s `Receive` or `Drops`, or a method of the error `Receive` returned, calls `runtime.Goexit` | a failed receive: counted in `Stats().RxFailure`, reported to `OnError` for `receive` and logged; the reader goes on on a new goroutine after its back-off | n/a |
| An application `Transport`'s `Receive` or `Drops`, or a method of the error `Receive` returned, panics | the reader recovers it: a failed receive (`Stats().RxFailure`, `OnError` for `receive`, logged), and the bus ends: `Done` is closed, `Err` and the subscriptions report an error naming the panic. A panic in a call `Close` abandoned only ends that reader | n/a |
| An application `Transport`'s `Close` panics | recovered on the goroutine that runs it: `Close` returns an error naming the panic and logs `canbus: close failed`; nothing is counted as abandoned | n/a |
| The bus transport's `Send` panics while the receiving goroutine sends a flow control | n/a | recovered: logged as `isotp: flow control not sent` (an error naming the panic); reception goes on on a new goroutine, after that send |
| An application `Transport`'s `Receive` or `Close`, or a method of the error `Receive` returned, that does not return | `Close` returns at the close timeout (an error wrapping `ErrTimeout` for the transport's `Close`), counted in `Stats().Abandoned` until it returns and in `Stats().AbandonedTotal`. The steps after the transport's `Close` (the reader, the security observations, the other observations) get at least a grace of 50 ms each, so a call that returns at once is not counted, and `Close` returns at most 150 ms after the close timeout | the security observations and the others get at least 50 ms each after the receiving goroutine |

### Security-event capacity

Review rule OBS-R03 of otfabric/engineering policy 1.11: ordinary
observations cannot take the capacity of security-relevant ones. CAN has no
peers, authentication or access decisions, so the facts here are losses
(limits reached), failed sends and receives (for `isotp` also input that
breaks a message's sequence) and state changes (bus-off, interface down).

| | Security observations | Ordinary observations |
|---|---|---|
| What | `canbus.Metrics`: `OnDrop`, `OnError`, `OnStateChange`; `isotp.Metrics`: `OnError` | frames, queue depths, messages, every log record |
| Admission | a queue of their own: 256 per bus, 64 per `isotp.Conn`, fixed | 1024 per bus (`WithObservationQueueSize`), 256 per `isotp.Conn` |
| Saturation | dropped, counted in `Stats().SecurityObservationsDropped`; the reader and `Send` never wait | dropped, counted in `Stats().ObservationsDropped` |
| Delivery | a goroutine of their own, in order; it never calls the logger: a callback that fails there is logged by the other goroutine | the observation goroutine, in order |
| Shutdown | delivered first, within `Close`'s bound; the rest is dropped and counted | delivered after them, within the bound |

A flood of losses (a subscriber that does not read on a busy bus) can fill
the security queue: the counters `Stats().Dropped`, `TxErrors` and
`RxFailure`, and `State()`, do not go through a queue and stay exact.
Losses (`OnDrop`, one per frame at worst) leave a quarter of the queue to
failures and state changes. ISO-TP messages lost to a full
`Config.QueueSize`, flow controls not sent and flow controls dropped are
logged and counted in `isotp.Conn.Stats()` (`MessagesDropped`,
`FlowControlsNotSent`, `FlowControlsDropped`), through no queue; `Metrics`
does not report them. Tests:
`TestSecurityObservationsPastBlockedConsumer`,
`TestSecurityObservationFlood`, `TestSecurityCallbackFailureOffLogger`
(`canbus`); `TestSecurityObservationsPastBlockedConsumer`,
`TestSecurityCallbackFailureLogged`, `TestLossesCounted` (`isotp`).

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
