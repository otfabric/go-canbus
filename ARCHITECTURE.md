# Architecture

go-canbus is a pure Go (no cgo) CAN library. It is layered so that each layer
can be used, tested and replaced on its own, and so that higher-level
protocols (CANopen, J1939, UDS, ...) can be added later as separate modules
without changes to the core.

```
 ┌──────────────────────────────────────────────────────────────────────────┐
 │ applications: canbusctl, generated code, go-canopen, future go-j1939     │
 ├───────────────────────┬──────────────────────┬───────────────────────────┤
 │ candb  (message model,│ isotp (ISO 15765-2,  │ capture (candump, JSONL,  │
 │  signal codec)        │  userspace)          │  pcap, pcapng, ASC, BLF,  │
 │ dbc / kcd (read and   │ socketcan.ISOTP      │  TRC; replay)             │
 │  write), arxml (read) │  (kernel CAN_ISOTP)  │ chaos (fault bridge       │
 │ codegen (Go output)   │                      │  between two transports)  │
 ├───────────────────────┴──────────────────────┴───────────────────────────┤
 │ canbus: Frame, XLFrame (CAN XL), ID, Flags, DLC, Filter, ErrorInfo,      │
 │         Bus (fan-out), Transport and XLTransport interfaces, errors,     │
 │         slog logging, Metrics                                            │
 ├──────────────────────────────┬───────────────────────────────────────────┤
 │ socketcan (linux): CAN_RAW,  │ virtual: deterministic in-memory bus with │
 │  CAN FD, CAN XL, kernel      │  fault injection, CAN XL ports            │
 │  filters, timestamps,        │ slcan: serial-line CAN adapters (any OS,  │
 │  overflow; link (netlink     │  serial port, pty or TCP)                 │
 │  admin, separate)            │                                           │
 └──────────────────────────────┴───────────────────────────────────────────┘
```

## Layers kept apart

| Concern | Where | Not here |
|---------|-------|----------|
| Physical interface, bit rate, controller state | `socketcan/link` (explicit administrative API) | Opening a bus never reconfigures an interface |
| Classical CAN / CAN FD data-link frames | `canbus.Frame` | Signals, transport segmentation |
| CAN XL data-link frames | `canbus.XLFrame`, `XLTransport`, `Bus.SendXL`, subscriptions `WithXL` | slcan, ISO-TP, the message databases, ASC/BLF/TRC (LIMITATIONS.md) |
| ISO-TP segmentation (ISO 15765-2) | `isotp`, `socketcan.DialISOTP` | UDS services |
| Message/signal layout | `candb` (IR), `dbc`, `kcd`, `arxml`, `codegen` | DBC is a database format, not a protocol |
| Application protocols | future modules | CANopen, J1939, UDS, NMEA 2000 are out of scope |

A CAN identifier names a message, not a device. Nothing in this module
claims to identify a physical node from traffic.

## Package `canbus`

### Frame

```go
type Frame struct {
    ID        ID        // 11 or 29 bit identifier, without flag bits
    Flags     Flags     // Extended, Remote, FD, BRS, ESI, Error
    Len       uint8     // payload length in bytes (0..8 classical, 0..64 FD)
    Len8DLC   uint8     // classical frames: raw DLC 9..15 when Len is 8, else 0
    Data      [64]byte  // payload; bytes beyond Len are zero
    Timestamp time.Time // receive time (kernel or transport), zero if unknown
    Interface string    // interface the frame was received on, if known
    Echo      bool      // the frame is this socket's own transmission (recv own)
}
```

The fixed array keeps a frame a plain value: copying one, as a transport
does into its caller's frame and a Bus into each subscription's queue,
does not allocate (`BenchmarkFrameCopy`, `BenchmarkFramePayload` in the
root package; a `[]byte` payload variant allocated on every receive and
was rejected). What a whole send and receive costs depends on the
transport and on the context: the virtual bus allocates its list of ports
for every delivered frame (`BenchmarkFrameVirtualPort`, `BenchmarkFrameBus`),
and for SocketCAN see [below](#package-socketcan-linux). Methods: `Payload()`, `DLC()`, `Validate()`,
`IsExtended()`, ...; constructors `NewStandard`, `NewExtended`, `NewFD`,
`NewRemote`. `DLCToLen` / `LenToDLC` implement the CAN FD discrete mapping
(0–8, 12, 16, 20, 24, 32, 48, 64).

Error frames (`FlagError`) carry the Linux error class in `ID` and detail
bytes in `Data`; `ParseError(f)` turns them into an `ErrorInfo`. They are a
local controller report, never transmitted.

### Transport and Bus

```go
type Transport interface {
    Send(ctx context.Context, f *Frame) error
    Receive(ctx context.Context, f *Frame) error
    Close() error
}
```

A Transport is one endpoint: a SocketCAN socket, an slcan adapter or a
virtual port. Implementations are safe for concurrent `Send` callers (they
take turns; one that waits for its turn ends with its context or with
`Close`) and one `Receive` caller at a time; `Close` unblocks both with
`ErrClosed` and is safe to call more than once and from several
goroutines. Optional interfaces: `XLTransport` (CAN XL frames),
`Filterer` (kernel filters), `Statser` (counters), `Capabilities()`.

`Bus` wraps one Transport for many users: a single reader goroutine fans
received frames out to `Subscription`s, each with its own software filter
set and bounded queue (overflow policy: drop oldest, so the queue keeps
the newest frames (default), or drop newest; `Block` is deprecated and
drops the newest). The reader never
waits for a subscriber: a frame that does not fit is lost for that
subscription, counted, and announced on the frame that follows it
(`Frame.LostBefore`). Under drop oldest the reader discards the head of
the queue, which the queued frames cannot record: it keeps the count, and
the receive methods and `TryReceive` add it to the frame they take next,
under a mutex that orders the reader's queueing and discards with the
take. `Ready()` has a value when a frame may be queued; a take that
leaves frames queued gives it another, so every waiting receiver is woken
while frames remain. A consumer of the deprecated `Frames()` channel
reads the queue without that mutex: once it was called, a full queue is
discarded whole, so the next frame queued, the next one read, announces
the loss. `Bus.Send` is safe for concurrent use. Subscriptions may be added
and closed at any time; closing the Bus closes all subscriptions and the
Transport. Ownership: the Bus owns its Transport after `NewBus`.

### Filters

`Filter{ID, Mask, Format, Remote, Invert}` with `FilterSet{Filters, Join}`
has exactly the semantics of Linux `CAN_RAW_FILTER` (OR of filters, or AND
with `CAN_RAW_JOIN_FILTERS`; `CAN_INV_FILTER` per filter). The software
matcher computes the kernel's `(can_id & mask) == (id & mask)` on the same
flag-encoded values, so a filter means the same in software and kernel.
Error frames are selected separately (`ErrorMask`), as in the kernel.

### Errors, logging, metrics

Sentinels (`ErrClosed`, `ErrTimeout`, `ErrInvalidFrame`, `ErrUnsupported`,
`ErrQueueFull`, `ErrInvalidOption`, `ErrInterfaceDown`, `ErrBufferOverflow`)
are wrapped with detail; `*FrameError` and `*OpError` carry structure. Test
with `errors.Is` / `errors.As`.

Logging uses `*slog.Logger` (nil = silent). `Metrics` is a callback
interface (frames/bytes sent and received, drops by reason, queue depth,
errors, state changes; `isotp.Metrics` for ISO-TP messages); embed
`NopMetrics`. No protocol goroutine runs `Metrics` or the logger: the
reader and `Send` queue an owned copy of each observation for the bus's
observation goroutine (`internal/observe`), a bounded queue that drops
and counts what does not fit. A callback that waits holds up only the
callbacks after it on its goroutine. Losses, failures and state changes
(`OnDrop`, `OnError`, `OnStateChange`; `isotp`: `OnError`) go through a
second such lane, with a queue, goroutine and loss counter of its own that
never calls the logger, so frames and slow consumers cannot take their
place (OBSERVABILITY.md, Security-event capacity).
A callback may call the bus; one that does not
return normally is logged and the observation goroutine goes on, on a
new goroutine after a `runtime.Goexit`; the logger's handler is guarded
against panics (`internal/logguard`). The reader runs application code
of one kind: an application `Transport`'s — its `Receive`, `ReceiveAny`
and `Drops`, and the methods of the error `Receive` returns, which the
reader inspects with `errors.Is`. It records the reader as inside that
code from before the call until the error is classified: after a
`runtime.Goexit` there a new reader goroutine goes on (a failed receive);
after a panic the reader recovers it, counts a failed receive, moves
the state to `StateDown` and ends the bus with an error naming the
panic. `Close` runs the transport's `Close` on a goroutine of its own
(`observe.Run`), which recovers a panic there and returns it as `Close`'s
error. Every library goroutine that runs application code follows one
rule: recover, count, report, release (also slcan's reader and closing
write, and the isotp receiving goroutine's flow controls). `Close` is
bounded (`WithCloseTimeout`, at most `MaxCloseTimeout`), and each step
after the transport's `Close` gets at least a grace of 50 ms
(`observe.Grace`): a transport call, callback or log handler that has
not returned by then is abandoned and counted, in `Stats().Abandoned`
until it returns and in `Stats().AbandonedTotal` for good. `isotp.Conn` has its own observation
goroutine and bounded `Close`
([OBSERVABILITY.md](OBSERVABILITY.md#the-callback-contract)).

## Package `socketcan` (Linux)

`Open(ifname, opts...)` creates a `CAN_RAW` socket bound to the interface:
optional CAN FD (`CAN_RAW_FD_FRAMES`), kernel filters, error mask,
loopback and receive-own (`CAN_RAW_LOOPBACK`, `CAN_RAW_RECV_OWN_MSGS`),
`SO_TIMESTAMPNS` timestamps and `SO_RXQ_OVFL` drop counter. The descriptor
is non-blocking and registered with the Go runtime poller through
`os.NewFile`/`syscall.RawConn`, so `Receive` and `Send` block in the poller
and are cancelled by context or `Close` without a reader goroutine. Uses only
`syscall`; no cgo, no third-party module. On other systems the package
compiles and `Open` returns `ErrUnsupported`. With a context that cannot be
cancelled (`context.Background`) a send and a receive do not allocate
(`BenchmarkSendReceive`); with one that can, each call registers the
cancellation (a channel and a `context.AfterFunc`), and the reader of a
`canbus.Bus` receives with such a context (`BenchmarkSendReceiveCancellable`,
`BenchmarkBusSendReceive`). CAN XL sockets (`WithXL`, Linux 6.2 or later)
carry `canbus.XLFrame`s through the same socket.

`socketcan.DialISOTP` opens a kernel `CAN_ISOTP` socket (Linux ≥ 5.10) with
the same `isotp.Config` as the userspace implementation. `Send` writes
without blocking (the kernel returns once the first frame is out) and
waits through the poller for the end of the transfer: the kernel clears
POLLOUT while a transfer is in progress (`isotp_poll`). It then reads the
transfer's error with `SO_ERROR`. The kernel aborts a transfer only when
the socket is released, and `isotp_release` waits for the transfer
interruptibly. `DialISOTP` therefore keeps a second descriptor of the
socket: closing the `os.File` ends the calls in the poller without
releasing the socket, and `Close` then closes the second descriptor on a
locked OS thread, sending SIGURG to that thread every 20 ms (the first
after 5 ms) until the close returns. A `Send` whose context ends during a
transfer calls `Close`. Kernels whose ISO-TP poll does not report a
transfer in progress (no `isotp_poll` in `/proc/kallsyms`, such as
mainline 6.1) get `CAN_ISOTP_WAIT_TX_DONE` instead: `Send` writes on a
locked OS thread with all signals blocked, and the kernel returns from the
write when the transfer is done (LIMITATIONS.md).

`socketcan/link` reads and changes interface configuration through
rtnetlink: list CAN interfaces, state, bit timing, FD data bit timing,
control mode, error counters; set up/down, bit rate, FD, restart-ms;
create/delete `vcan`/`vxcan`. It is a separate administrative API and needs
`CAP_NET_ADMIN` for changes.

## Package `virtual`

A deterministic in-memory bus for tests and simulation. `virtual.New(cfg)`
returns a Bus; `Open()` returns ports (Transports). All frames go through
one ordered delivery queue, so every port sees the same global order.
Semantics follow SocketCAN: loopback to other ports on by default,
receive-own off by default, non-FD ports neither send nor receive FD
frames. Per-port queue size and overflow policy. Fault injection with a
seeded PRNG: drop, duplicate, delay, corrupt, error frames, port close; plus
scripted `Inject`. It models frame delivery only: no arbitration, bit
timing, error confinement or electrical behaviour.

## Package `isotp`

ISO 15765-2 in userspace on top of a `canbus.Bus`: normal, normal-fixed
(29-bit), extended and mixed addressing; SF/FF/CF/FC; block size, STmin
(including 100–900 µs values), FC wait with WFTmax, overflow; sequence
wrap-around; N_As/N_Bs/N_Cr timeouts; padding; classical and CAN FD
(TX_DL 8–64, SF escape, FF escape for > 4095 bytes). Bounded by
`MaxMessageSize`. One goroutine per connection drives the state machine.

## Package `capture`

Streaming readers/writers: candump log (`(ts) iface ID#DATA`, `##F` FD,
`R` remote, error frames), JSON Lines (lossless, schema
`schemas/capture-v1.schema.json`), pcap and pcapng with
`LINKTYPE_CAN_SOCKETCAN` (CAN XL included), Vector ASC and BLF, and PEAK
TRC (1.0 to 2.1 read, 2.1 written). `NewReader` detects the format. Every
reader bounds what one record can make it hold (SECURITY.md has the
table). `Replay` sends a capture with original, scaled or maximum timing,
filters, frame/duration limits and rate limiting.

The ASC, BLF and TRC writers turn interface names into the channel numbers
those formats hold with one rule (`vectorChannel`): a number stays itself, a
SocketCAN-style name ending in a number N becomes N+1, anything else 1.

Recorded vehicle traffic in `testdata/captures` is reached through
`internal/corpus` (manifest, SHA256SUMS, the extended cache);
`internal/cmd/fetchcaptures` downloads the extended corpus. Neither is part
of the public API.

## Package `chaos`

`chaos.Bridge` forwards frames between two transports and injects faults
on the way (drop, duplicate, delay, corrupt, reorder), from a seed: the
kernel's ISO-TP on one vcan interface can be tested against go-canbus's on
another through it. It runs for the life of its context.

## Packages `candb`, `dbc`, `kcd`, `arxml`, `codegen`

`candb` is the format-independent message model (database, nodes,
messages, signals, value tables, multiplexing incl. extended, attributes,
comments) plus the signal codec. Raw values are carried as exact 64-bit
integers; physical values are derived from them. Big-endian (Motorola)
signals use the DBC start-bit convention. `dbc` parses and writes DBC with
diagnostics for anything it cannot represent; `kcd` parses and writes KCD;
`arxml` reads the CAN part of AUTOSAR 4.x system descriptions (clusters,
frames, I-PDUs, multiplexed I-PDUs, signals, compu methods). The three
parsers bound their input (size, signals and what a parser expands) and
`candb.Database.Validate` bounds its overlap check; SECURITY.md lists the
bounds. `codegen` turns a `candb.Database` into deterministic, gofmt-clean
Go with typed structs, enums, constants and encode/decode functions,
importing only the small `candb/bits` runtime.
