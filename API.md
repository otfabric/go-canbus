# API

The public API by package. GoDoc ([pkg.go.dev](https://pkg.go.dev/github.com/otfabric/go-canbus))
has every symbol; this is the map.

## canbus

| Symbol | Purpose |
|--------|---------|
| `Frame`, `ID`, `Flags` (`FlagExtended`, `FlagRemote`, `FlagFD`, `FlagBRS`, `FlagESI`, `FlagError`) | One frame as a value; `Payload`, `SetPayload`, `DLC`, `Validate`, `String` (cansend notation) |
| `XLFrame`, `XLFlags` (`XLSEC`, `XLRRS`), `ParseXLFrame`, `IsXLText`, `MaxXLPriority`, `MinXLLen`, `MaxXLLen` | One CAN XL frame (priority, VCID, flags, SDT, acceptance field, 1..2048 bytes); `Validate`, `String` (can-utils notation `<vcid><prio>#<flags>:<sdt>:<af>#<data>`) |
| `NewStandard`, `NewExtended`, `NewFD`, `NewRemote` | Validated constructors |
| `DLCToLen`, `LenToDLC`, `ValidFDLen`, `RoundUpFDLen`, `PadFD` | Data length codes |
| `Filter`, `FilterSet`, `ExactStandard`, `ExactExtended`, `ParseFilter`, `KernelID` | Identifier filters with `CAN_RAW_FILTER` semantics; `Filter.Kernel()` gives the kernel's `can_filter` |
| `ErrorInfo`, `ParseError`, `NewErrorFrame`, `ErrorClass`, `ControllerStatus`, `ProtocolViolation` | Error frames |
| `Transport` (+ optional `Filterer`, `Statser`, `DropCounter`, `Namer`, `Capabilitier`) | The transport contract |
| `XLTransport` (`SendXL`, `ReceiveAny`), `XLKernelID`, `Filter.MatchXL`, `FilterSet.MatchXL`, `XLFrame.Clone` | CAN XL transports; filters select CAN XL frames as Linux's CAN_RAW_FILTER does (on VCID<<16 \| priority, as a standard identifier) |
| `Bus`, `NewBus`, `WithLogger`, `WithMetrics`, `WithInterfaceName`, `WithStartOnSubscribe`, `WithObservationQueueSize` (`DefaultObservationQueueSize`), `SecurityObservationQueueSize`, `WithCloseTimeout` (`DefaultCloseTimeout`, `MaxCloseTimeout`) | One transport shared by many users; `Metrics` and the logger run on two observation goroutines of their own, and `Close` is bounded |
| `Subscription`, `WithFilters`, `WithQueueSize`, `WithOverflow` (`DropOldest`, the default; `DropNewest`; `Block`, deprecated, is `DropNewest`), `WithoutEcho`, `Frame.LostBefore`, `XLFrame.LostBefore`, `Subscription.Dropped` | Filtered, bounded receive queues; the reader never waits for one, and a frame announces the frames lost before it |
| `Subscription.Ready`, `Subscription.TryReceive`; `Subscription.Frames` (deprecated) | Non-blocking reception for select loops: `Ready` wakes, `TryReceive` takes a frame with its loss announcement; `Frames` discards a full `DropOldest` queue whole |
| `Bus.SendXL`, `WithXL`, `Subscription.ReceiveAny`, `ReceiveXL` | CAN XL through a bus on an `XLTransport`; a `WithXL` subscription has one queue of every kind in arrival order |
| `Metrics`, `NopMetrics`, `XLMetrics`, `DropReason`, `State`, `Stats` (`ObservationsDropped`, `SecurityObservationsDropped`, `Abandoned`, `AbandonedTotal` among its counters) | Observability |
| Errors | see [ERRORS.md](ERRORS.md) |

Concurrency: `Bus.Send` from any goroutine; a subscription's receive
methods and `TryReceive` from several goroutines, each frame going to one
of them; `Subscribe`/`Close` any time. A `Transport`
allows concurrent `Send` and one `Receive` at a time. `Close` unblocks
everything with `ErrClosed`, is safe to call more than once and from
multiple goroutines, and a `Send` that waits for another `Send` to finish
(`isotp.Conn`, `virtual`, `socketcan`, `slcan`) ends with its context or
with `Close`. What a `Metrics` callback may call, and that it starts a
`Close` with `go`, is in [OBSERVABILITY.md](OBSERVABILITY.md); the
contract tests are listed in [TESTING.md](TESTING.md).

## socketcan (Linux)

`Open(ifname, ...Option) (*Conn, error)` with `WithFD`, `WithXL`, `WithVCIDFilter`, `WithFilters`,
`WithoutLoopback`, `WithRecvOwn`, `WithoutTimestamps`,
`WithReceiveBuffer`, `WithSendBuffer`. `Conn` implements `Transport`,
`Filterer` (`SetFilters`), `Statser`, `DropCounter`, `Namer`,
`Capabilitier`. `"any"` binds to every CAN interface (receive only).
With `WithXL` (Linux ≥ 6.2, interface MTU 76..2060): `SendXL`,
`ReceiveXL` (CAN XL only), `ReceiveAny` (CAN, CAN FD or CAN XL);
`Receive` skips CAN XL frames.
`DialISOTP(ifname, isotp.Config) (*ISOTPConn, error)`: kernel ISO-TP.
`Supported()` reports the platform.

## socketcan/link (Linux)

`List`, `Get` → `Interface` (kind, state, MTU, bit timing, data bit
timing, clock, control modes, restart-ms, error counters, statistics);
`SetUp`, `SetDown`, `SetMTU`, `Configure(Config{Bitrate, SamplePoint,
DataBitrate, DataSamplePoint, Set, Clear, RestartMs})`, `Restart`,
`AddVCAN`, `AddVXCAN`, `Delete`.

## slcan

| Identifier | Purpose |
|------------|---------|
| `Open(device, baud, Config)` | A serial adapter through go-serial (115200 baud by default; USB adapters ignore it) |
| `New(io.ReadWriteCloser, Config)` | slcan over any byte stream: a pseudo-terminal, a TCP connection to a serial server. `New` and `Open` check the configuration before they write or open anything; when `New` returns an error it has closed the stream, and a failed `Open` leaves no port open |
| `Config` (`Bitrate`, `DataBitrate`, `ListenOnly`, `NoCommands`, `Name`, `QueueSize`), `Bitrates`, `DataBitrates` | Setup: "C", "S0".."S9", "Y2"/"Y5", then "O" or "L"; `NoCommands` for peers that are not adapters |
| `Conn` | `canbus.Transport` with `Name`, `Capabilities`, `Stats`, `Drops`, `SetFilters` (software; error frames only with an `ErrorMask`, as in SocketCAN) and `State` (controller state and error counters of the last "s" record); a lost device is `canbus.ErrInterfaceDown`. `Close` is bounded by `CloseTimeout`; `Stats().Abandoned` and `AbandonedTotal` count the device calls it stopped waiting for |
| `AppendFrame`, `ParseFrame` | The record codec ("t", "T", "r", "R", "d", "D", "b", "B") |
| `ParseErrorRecord`, `ParseStateRecord`, `StateFrame` | Adapter status: "e" (bus errors) and "s" (controller state, error counters) records, decoded into the error frames the Linux slcan driver delivers |

## virtual

`New(Config{Name, Seed, QueueSize, Clock})` → `*Bus` with `Open(...PortOption)`
(`WithFD`, `WithXL`, `WithVCIDFilter`, `WithRecvOwn`, `WithoutLoopback`,
`WithQueueSize`, `WithBlocking`, `WithFilters`), `SetFaults(Faults{Drop,
Duplicate, Delay, DelayBy, Corrupt, DropNext})`, `FaultStats`, `SetUp`,
`Inject`, `InjectXL`, `InjectRaw`, `InjectError`, `Close`. Ports opened
`WithXL` are `canbus.XLTransport`s (`SendXL`, `ReceiveXL`, `ReceiveAny`).

## isotp

`Dial(*canbus.Bus, Config) (*Conn, error)`; `Conn.Send`, `Receive`,
`Close`; `Endpoint` (also implemented by `socketcan.ISOTPConn`). `Config`:
`TxID`, `RxID`, `ExtendedIDs`, `Addressing` (`Normal`, `Extended`,
`Mixed`), `TxAddress`, `RxAddress`, `FD`, `TxDL`, `BRS`, `BlockSize`,
`STmin`, `ForceTxSTmin`, `Padding`, `PadByte`, `TimeoutBs`, `TimeoutCr`,
`MaxWait`, `MaxMessageSize`, `SendFlowWait`, `QueueSize`, `Logger`,
`Metrics`. `EncodeSTmin`, `DecodeSTmin`. `Conn.Stats` (`Stats`:
`ObservationsDropped`, `SecurityObservationsDropped`, `Abandoned`,
`AbandonedTotal`, `MessagesDropped`, `FlowControlsNotSent`,
`FlowControlsDropped`), `ObservationQueueSize`, `SecurityObservationQueueSize`,
`CloseTimeout`.

## capture

`Reader`, `Writer`, `NewReader` (format detection), `NewWriter`;
`NewCandumpReader`/`Writer` (`CandumpWriter.SetDirection` writes the
`R`/`T` token of `candump -L -x`), `ParseCandumpLine`, `ParseFrame`,
`FormatFrame`; `NewJSONLReader`/`Writer`, `Record`, `ToRecord`;
`NewPCAPReader`/`Writer`, `NewPCAPNGReader`/`Writer`; `NewASCReader`/`Writer`,
`NewBLFReader`/`Writer`, `NewTRCReader`/`Writer` (their writers number
channels from the interface: `"3"` stays 3, `can0` is 1, `can4` is 5, any
other name 1); `FormatFromPath`; `Replay(ctx, Reader,
Sender, ReplayOptions) (ReplayStats, error)`; `RecordFrames`. CAN XL:
`XLReader` (`ReadAny`) and `XLWriter` (`WriteXL`), implemented by the
candump, JSON Lines, pcap and pcapng readers and writers
(`ParseCandumpXLLine`, `XLRecord`, `ToXLRecord`; JSON Lines record type
`"xlframe"`); `Replay` sends CAN XL frames through an `XLSender`
(`ReplayStats.SkippedXL`, `ReplayOptions.OnXLFrame`); `RecordAll`.

## candb, dbc, kcd, codegen

`candb.Database`, `Message`, `Signal`, `ValueDescription`, `ValueTable`,
`AttributeDefinition`, `Attribute`, `MuxRange`; `Message.Decode`,
`Encode`, `EncodeWith(EncodeOptions{Lax, FillMissing})`, `Frame`;
`Signal.Extract`, `Insert`, `Value`, `Decode`, `RawFromInt`,
`RawFromUint`, `RawFromPhysical`, `RawString`; inputs `Phys`, `Raw`,
`RawInt`, `Label`; `Database.DecodeFrame`, `Validate` → `[]Diagnostic`.
`candb/bits`: the bit-field runtime of generated code.

`dbc.Parse`, `ParseBytes`, `ParseFile`, `Write`; `kcd.Parse`,
`ParseFile`, `Write` (returns diagnostics for what KCD cannot carry);
`arxml.Parse`, `ParseFile`. Parsers return `(db, diagnostics, err)`, `err`
a `*ParseError` when any diagnostic is an error. `candb.PhysText` encodes a
physical value given as decimal text (exact for 64-bit identity signals).

`codegen.Generate(db, Options{Package, Source, SourceSHA256})`,
`GenerateJSON`. Generated packages expose per message `<Msg>ID`,
`<Msg>Length`, `type <Msg> struct`, `Encode`, `Decode`, `Frame`,
`<Sig>Phys`, `Set<Sig>Phys`, enums `<Msg><Sig>` with `String`, and
`New`, `Decode`, `Message`, `ErrRange`, `ErrLength`, `ErrUnknownMessage`.

## chaos

`New(Config{Seed, Drop, Duplicate, Delay, DelayBy, Reorder, Corrupt,
Filter})` → `*Bridge`; `Run(ctx, src, dst)` forwards one direction,
`Both(ctx, x, y)` both, CAN XL frames too between `canbus.XLTransport`s;
`Stats()` (`SkippedXL`).
