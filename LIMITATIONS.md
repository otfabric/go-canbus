# Limitations

Grouped into gaps and follow-ups, with what is not verified:
[ROADMAP.md](ROADMAP.md).

## Standards and conformance

- ISO 11898-1 and ISO 15765-2 are not public. The implementation follows
  public material and independent implementations; there is **no ISO or
  CiA conformance claim** and no certification.
- DBC has no public specification. Constructs are supported as Vector
  tools, cantools and canmatrix treat them; differences are listed in
  INTEROPERABILITY.md.

## Not implemented

- CAN XL on slcan, ISO-TP and in the message databases (DBC, KCD, ARXML):
  they carry classical and CAN FD frames only. Of the trace formats,
  candump logs, JSON Lines, pcap and pcapng carry CAN XL; ASC, BLF and TRC
  do not. SocketCAN, the virtual bus, `canbus.Bus`, replay and the chaos
  bridge carry it. VCID pass-through and filters need Linux ≥ 6.9; earlier
  kernels (6.2..6.8) ignore VCIDs.
- A `canbus.Subscription` opened `WithXL` has no `Frames()` channel (its
  queue holds every kind): read it with `ReceiveAny`. `TryReceive` skips
  CAN XL frames, as `Receive` does; there is no non-blocking `ReceiveAny`.
- pcap and pcapng do not keep the echo mark (`Echo`); pcap keeps no
  interface name. Wireshark dissects CAN XL from 4.4 on: 4.2 (Ubuntu
  24.04's) shows CAN XL frames, libpcap's own captures included, as
  malformed CAN frames. libpcap before 1.10.6 alters CAN FD and CAN XL
  captures on Linux: 1.10.4 (Ubuntu 24.04's tcpdump) writes the CAN FD
  flags as 0 (BRS and ESI lost) and clears bit 2 of a CAN XL frame's SDT
  type. Such files read as captured; the bits are not recoverable.
- Hardware adapters other than SocketCAN and slcan (PEAK PCAN-Basic,
  Kvaser CANlib, Vector XL; gs_usb is covered by SocketCAN on Linux).
  Implement `canbus.Transport` to add one.
- slcan: error frames come only from adapters that send "e" and "s"
  records (decoded as the Linux slcan driver does); there is no error
  state indicator, echo of sent frames or adapter timestamps (frames are stamped on arrival; a
  LAWICEL "Z1" timestamp is ignored), and no confirmation that a frame was
  sent on the bus. A classical DLC 9..15 is sent as 8. Acknowledgements
  ("\r", "\a", "z", "Z") are not matched to commands: a bell from the
  adapter is not reported. Filters are applied in software. The Linux
  kernel's slcan driver exchanges classical frames only, so CAN FD records
  are checked against python-can.
- SocketCAN on macOS and Windows (there is none). Interface commands
  return `ErrUnsupported`.
- ARXML beyond the CAN subset of AUTOSAR 4.x listed in the `arxml`
  package: no AUTOSAR 3.x, container, secured or diagnostic PDUs, nested
  multiplexing, signal groups, end-to-end protection, other bus types; they
  are reported as diagnostics. Multiplexed PDUs are read as cantools reads
  them (selector `<frame>_selector<n>`); their SEGMENT-POSITIONS are not
  applied. A PDU at a byte offset in its frame is placed at
  that offset (AUTOSAR); cantools 45.1.1 and canmatrix 1.3.3 place it at 0.
- ASC and BLF carry no Linux error class: error frames read from them are
  protocol errors. python-can reads a classical frame's DLC 9..15 in ASC as
  a length and a 0-byte CAN FD frame as remote; go-canbus follows Vector's
  meaning.
- TRC: error frames keep only a protocol violation (bit, form, stuff,
  other), its direction and the error counters; other Linux error classes
  are lost. Status, error-counter and event records (ST, EC, EV, ...) are
  skipped. TRC 1.2 has no independent reader to check against (python-can
  reads 1.0, 1.1, 1.3, 2.0 and 2.1). python-can 4.6.1 reads FE records
  (CAN FD with ESI) as bit-rate switched, skips ER records and does not
  write remote, CAN FD or error frames.
- DBC: environment variables, signal types, relation attributes,
  categories and filters are skipped with a warning diagnostic. Value
  descriptions of environment variables likewise. A FLOAT
  `GenSigStartValue` that does not round to an integer of 64 bits (also
  not a number or infinite) gives no initial value, with a warning; an INT
  or HEX attribute value that is not an integer of 64 bits does not match
  its attribute.
- DBC input bounds: source of at most 64 MiB and at most 2^18 signals per
  database; beyond either, `Parse` returns a `*ParseError` (at the signal
  bound with what was read so far).
- KCD: remote frame definitions are noted, not modelled; LabelGroups
  wider than 256 values are not expanded, and at most 2^20 LabelGroup
  values are expanded per database (further groups are ignored with a
  warning). Input bounds: a document of at most 64 MiB and at most 2^18
  signals per database, as for DBC.
- The input bounds are fixed: a caller cannot raise or lower them (it can
  bound the reader it passes). SECURITY.md lists them in one table.
- ARXML input bounds: a document of at most 1 GiB; elements nested deeper
  than 256 levels end the
  parse with an error; at most 2^18 signals and 2^21 value descriptions
  per database (a frame triggered several times counts its signals each
  time), beyond which the rest of the file is not read and Parse returns a
  `*ParseError`; a PDU mapped twice into one frame is an error and read
  once; TEXTTABLE limits must be finite, within ±2^53 and span at most 256
  values; START-POSITION and PDU offsets lie in 0..2^24. At most 1000
  diagnostics are returned, followed by one summary diagnostic with the
  number left out (and the worst severity among them).
- DBC/KCD/ARXML validation reports at most 64 overlapping signal pairs per
  message, followed by one summary warning with the remaining count. The
  overlap check of a database takes at most 2^24 steps (one per pair of
  signals whose bit ranges meet, plus the multiplexer conditions built and
  compared): where they end, the count says "at least", one warning says
  that the check ended, and the signals and messages after it are not
  checked for overlaps. Databases of vehicles take a small part of that.
- A message length no frame carries (more than 64 bytes, more than 8
  without CAN FD, or negative) is an error diagnostic: KCD and ARXML files
  with such a message return a `*ParseError`, and `codegen.Generate` an
  error. A CAN FD length between two frame lengths (13, say) stays a
  warning.
- ISO-TP: a single frame in a CAN FD frame of more than 8 bytes is read
  in the escape form only (first nibble 0, length in the next byte); the
  short form there is ignored, as by the Linux kernel.
- ISO-TP: a message that does not fit the receive queue of an
  `isotp.Conn` (`QueueSize`, default 16) is dropped with a Warn log entry
  and counted (`Stats().MessagesDropped`); it is not reported to `Metrics`.
  After the bus under a Conn has ended,
  `Receive` returns `ErrClosed` once and then waits for its context.
- `Close` of a bus or connection called from one of its own `Metrics`
  callbacks or log handlers returns only at the close timeout (default
  1 s), with the callback counted as abandoned: start it with
  `go x.Close()`. OBSERVABILITY.md has the contract.
- Observations (`Metrics` calls, log entries) that do not fit the
  queue of their kind are dropped and counted
  (`Stats().ObservationsDropped`, `Stats().SecurityObservationsDropped`),
  not delivered late. There is no order between the two kinds: a state
  change may be reported before the error frame that caused it.
- `Subscription.Frames()` is deprecated. Once it was called, a full
  `DropOldest` queue is discarded whole, not only its oldest frame: a
  frame already in the channel cannot be changed to announce a loss
  before it, so the next frame queued, the next one read, announces every
  frame discarded (each counted in `Dropped`). The queue then keeps fewer
  frames than `WithQueueSize` after an overflow. `Ready` with `TryReceive`
  keeps the newest frames and announces each loss on the frame that
  follows it.
- ISO-TP: a reception ends with `ErrSequence` on any announced loss,
  also one of the transport's drops that concerned other identifiers (the
  count does not say which).
- pcapng: at most 65536 interface descriptions per section. A timestamp
  resolution (`if_tsresol`) finer than 64 bits hold (beyond 10^-19 s or
  2^-63 s) is a `*ParseError` for the packets of that interface.
- ISO-TP: functional addressing helpers, N_As/N_Ar confirmation timing
  (frames are handed to the transport immediately), and half-duplex mode
  of the kernel. Kernel sockets use the kernel's fixed 1 s timeouts and
  cannot send WAIT flow controls; `socketcan.DialISOTP` rejects other
  `MaxWait` (0 or 10 only), `TimeoutBs` or `TimeoutCr` (0 or 1 s only)
  values with `ErrUnsupported`, and a `MaxMessageSize` above the kernel's
  1025 KiB with `ErrInvalidOption`.
- Kernel ISO-TP `Send` (`socketcan.ISOTPConn`): the kernel's N_Bs of 1 s
  bounds each wait for a flow control, not the transfer: a peer that keeps
  answering with WAIT flow controls (the kernel sender applies no WAIT
  limit) or with slow blocks extends the transfer for as long as it does
  so. `Send` ends at its context, but the kernel can abort a transfer only
  by releasing the socket: a `Send` whose context ends during the transfer
  closes the connection, and the caller dials again. `Close` interrupts
  the kernel's wait for the transfer with SIGURG to the closing thread
  (net/can/isotp.c, `isotp_release`); a program that subscribes to SIGURG
  through os/signal sees these signals. There is no WAIT limit or total
  transfer bound besides the context: a `Send` with a context that never
  ends lasts as long as the peer keeps the transfer open. Use the
  userspace `isotp.Conn` when a transfer must be bounded by `MaxWait` or
  must end without closing the connection.
- This needs a kernel whose ISO-TP sockets report a transfer in progress
  to poll (`isotp_poll` in net/can/isotp.c: Linux 6.3 and later, and the
  5.10, 5.15 and 6.1 stable series once they received it). `DialISOTP`
  looks the function up in `/proc/kallsyms`. On a kernel without it, or
  where `/proc/kallsyms` cannot be read, `Send` waits for the transfer
  inside the write (`CAN_ISOTP_WAIT_TX_DONE`, as in v0.10.1): the context
  is checked before the write only, and `Close` waits for the transfer.
  CI tests both: mainline 6.1 has no `isotp_poll`.
- Linux 6.3 to 6.5 (mainline, no longer maintained) refuse a non-blocking
  ISO-TP write while the socket is polled (`wq_has_sleeper` in
  `isotp_sendmsg`), so kernel ISO-TP `Send` does not work there.
- slcan: on a byte stream without write deadlines (`SetWriteDeadline`), a
  write blocked on a peer that stopped reading ends only at `Close`. With
  write deadlines (`net.Conn`, ptys), `Send` ends at its context. `Close`
  never waits on the peer: the closing `C` gets at most 100 ms and is
  skipped while a `Send` is writing; the stream is then closed.
- Higher layers: CANopen, J1939, UDS, NMEA 2000, ISOBUS, DroneCAN/Cyphal.

## Behaviour to know

- Physical values are float64: raw values beyond 2^53 lose precision in
  `Physical`; the raw API (`Value.Raw`, `Signed`, `RawString`,
  generated fields) is exact.
- `Bus` subscriptions drop the oldest queued frame on overflow by
  default, keeping the newest (or the newest, `DropNewest`); no policy holds up the reader or another
  subscription. A subscriber learns of its losses in-band
  (`Frame.LostBefore`) and from `Subscription.Dropped`.
- The virtual bus models delivery only: no arbitration, timing,
  acknowledgement, error confinement or retransmission. A corrupted frame
  arrives corrupted; a real bus would reject it by CRC.
- vcan is a perfect medium: tests on it prove interoperability of frame
  encoding and protocol logic, not electrical or timing behaviour.
- ISO-TP cannot tell a consecutive frame of an earlier transfer from one
  of the current transfer: a gateway that reorders frames can corrupt a
  message undetected (see TESTING.md, chaos monkey). A single CAN bus keeps
  each sender's order.
- Kernel drop counts arrive with the next queued frame (SO_RXQ_OVFL).
- A userspace ISO-TP receiver that advertises STmin 0 must absorb a whole
  block at bus speed. On a slow host its socket's receive queue can
  overflow (seen with Ubuntu's 6.8 kernel in a 2-vCPU microVM): open the
  socket with `socketcan.WithReceiveBuffer(1 << 20)` or advertise a non-zero
  STmin. The receiver reports the loss as `ErrSequence`, never as data.
- A CAN identifier names a message, not a device; nothing identifies
  physical nodes.
- Kernel ISO-TP (Linux 7.0, seen on vcan): a flow control with a reserved
  flow status ends the transfer and `Send` returns nil, though nothing was
  delivered; a first frame announcing 0xFFFFFFFF bytes is ignored without
  an OVERFLOW flow control (65536 bytes gets OVERFLOW). The userspace
  `isotp.Conn` reports both (`ErrProtocol`, `ErrTooLarge`). Pinned by
  `e2e/hostile_linux_test.go`.

## Recorded vehicle traffic

go-canbus is tested against CAN logs recorded on twelve real vehicles by
others (testdata/captures; class B evidence, the publishers' word for the
vehicles). That shows go-canbus reads, writes and converts what real buses
carried, and that its ISO-TP connection reproduces real testers' and ECUs'
frames; it is not a test against a live vehicle and not a conformance
claim. The recordings hold no remote frames, error frames, classical DLC
9..15, CAN XL, ISO-TP extended or mixed addressing, CAN FD ISO-TP, WAIT or
OVERFLOW flow control or multi-frame requests: those are verified against
software peers only (INTEROPERABILITY.md).

- BLF stores object times as unsigned offsets from the file's start, which
  the writer takes from the first frame: a frame recorded before the first
  frame (every CANdid log starts with one frame 12–23 ms early) is written
  at the start time.
- pcap and pcapng: a record whose FD flags byte has 0x04 set is CAN FD,
  as tcpdump.org defines `LINKTYPE_CAN_SOCKETCAN` and Wireshark reads it.
  Captures whose writer left garbage there (the Wireshark wiki's
  CANopen.pcap, 2014: 0x7F in classical CANopen frames) read as CAN FD.
- ASC, BLF and TRC hold channel numbers, not interface names: `can0` is
  written as channel 1, `can4` as 5, a bare number as itself, any other
  name as 1, and the readers name channels `"1"`, `"2"`, ….

## Needs real hardware to validate

Bit rates and sample points, CAN FD data phase and transceiver delay
compensation, error counters and bus-off recovery (`restart-ms`), ESI set
by an error-passive transmitter, arbitration and timing under load.
