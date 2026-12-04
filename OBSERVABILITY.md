# Observability

## Logging

`canbus.WithLogger(*slog.Logger)` and `isotp.Config.Logger`. Nil logs
nothing. Entries are constant messages with fields:

| Message | Level | Fields |
|---------|-------|--------|
| `canbus: state changed` | info | interface, from, to |
| `canbus: receive failed` | warn | interface, error |
| `canbus: frames lost` | warn | interface, reason, count |
| `isotp: send failed` / `receive failed` | debug | tx / rx, size, error |
| `isotp: receive queue full, message dropped` | warn | rx |
| `isotp: flow control not sent` | warn | error |
| `isotp: unexpected flow control dropped` | debug | rx, status |
| `isotp: flow control frames dropped` | warn | rx |
| `canbus: callback did not return normally` / `isotp: callback did not return normally` | error | callback (`Metrics.OnFrameReceived`, ...), value (a panic's value, or `runtime.Goexit`), stack |
| `canbus: log handler did not return normally` / `isotp: log handler did not return normally` | error | callback (`slog.Handler.Handle`), value, stack; written through the handler whose `Handle` panicked, and lost when that panics too |

## Metrics

`canbus.Metrics` (embed `NopMetrics`), called synchronously and
concurrently; must not block:

| Callback | Meaning |
|----------|---------|
| `OnFrameSent(iface, f)` | frame handed to the transport (count, `len(f.Payload())` bytes) |
| `OnFrameReceived(iface, f)` | every received frame before subscription filtering |
| `OnDrop(iface, reason, n)` | `queue-full` (a subscription), `kernel-overflow` (SO_RXQ_OVFL), `fault` |
| `OnError(iface, op, err)` | failed send or receive |
| `OnQueue(iface, depth, capacity)` | after queuing for a subscription (utilization) |
| `OnStateChange(iface, from, to)` | `active`, `warning`, `passive`, `bus-off` (from error frames), `down`, `closed` |

`isotp.Metrics`: `OnMessageSent(size, duration)`,
`OnMessageReceived(size, duration)`, `OnError(op, err)`.

### The callback contract

| | `canbus.Metrics` (and `XLMetrics`) | `isotp.Metrics` |
|---|---|---|
| Called on the reader goroutine, in order | `OnFrameReceived`, `OnXLFrameReceived`, `OnDrop`, `OnQueue`, `OnError` for `receive`, the `OnStateChange` that follows a frame or a receive error | `OnMessageReceived`, `OnError` for `receive` |
| Called on the goroutine of the caller | `OnFrameSent`, `OnXLFrameSent`, `OnError` for `send` (the goroutine that called `Send`); the `OnStateChange` of `NewBus` and of `Close` | `OnMessageSent`, `OnError` for `send`, after the transfer |
| A callback that waits | holds up every subscription of the bus (the reader delivers after it) | holds up reception, and the flow controls of a transfer in progress |
| May call | the other methods of the bus and its subscriptions: `Stats`, `State`, `Err`, `Subscribe`, `Send`, a subscription's `Close` | on the reader goroutine: `Send` of a message that fits a single frame |
| Must not call | `Bus.Close`: it waits for the reader goroutine, which waits for the callback | on the reader goroutine: `Conn.Close` (the same), `Send` of a longer message (its flow control is read by that goroutine), `Receive` without a deadline |
| Closing from a callback | `go bus.Close()`: that `Close` completes once the callback has returned | `go conn.Close()`, likewise |
| A callback that does not return normally | is logged at error level with the value it ended with and the stack (`WithLogger`). A panic is stopped where the bus calls it; the bus goes on as if it had returned: the frame is delivered, `Send` returns its result. A `runtime.Goexit` on the reader goroutine: the bus goes on on a new reader goroutine, after the callback, as if it had returned (the frame reaches every subscription, no subscription ends, `Err` stays nil); on the goroutine of `Send` it ends that goroutine, as in the caller's own code, after the frame was sent | the same, to `Config.Logger`; also when the bus's `Metrics` end the receiving goroutine while it sends a flow control |
| The logger's handler panics or calls `runtime.Goexit` | the entry is lost; a panic is reported once more through the handler; the bus goes on (on a new reader goroutine after a `Goexit`) | the same |
| An application `Transport`'s `Receive` or `Drops` calls `runtime.Goexit` | a failed receive: counted in `Stats().RxFailure`, reported to `OnError` for `receive` and logged; the reader goes on on a new goroutine after its back-off | n/a |

The tests: `TestCallbackCallsBus`, `TestCallbackClosesBus`,
`TestCallbackFailureLogged`, `TestReaderCallbackGoexit`,
`TestSendCallbackGoexit`, `TestLogHandlerFailure`,
`TestTransportGoexit`, `TestDropCounterGoexit` (package `canbus`),
`TestCallbackSendsReply`, `TestCallbackClosesConn`,
`TestCallbackFailureLogged`, `TestReceiveCallbackGoexit`,
`TestFlowControlSendGoexit`, `TestLoggerFailure` (package `isotp`).
`NopMetrics` is called as it is, without the guard.

Counters without callbacks: `Bus.Stats()`, `Subscription.Received()` /
`Dropped()`, `socketcan.Conn.Stats()` / `Drops()`, `virtual.Bus.FaultStats()`,
and the kernel's view through `link.Get` (interface statistics, error
counters, CAN device statistics).
