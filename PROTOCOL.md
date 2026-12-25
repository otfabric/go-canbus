# CAN protocol introduction

For readers who do not know CAN yet. It explains the words and the shape of
the protocol that the other documents of `go-canbus` assume. It does not
replace ISO 11898.

## What it is

CAN, the Controller Area Network, connects small controllers over one pair of
wires. Bosch developed it for cars in the 1980s; today it is in vehicles,
machines, lifts, medical devices and batteries. ISO 11898-1 defines the
frames, ISO 11898-2 the usual electrical layer.

There are three generations on the same idea: classical CAN with up to 8
octets of data in a frame, **CAN FD** with up to 64 and a faster data phase,
and **CAN XL** with up to 2048.

CAN moves frames and says nothing about their meaning. That is added on top:
by a database file (DBC) in a car, or by a protocol such as CANopen or J1939.

`go-canbus` sends and receives frames through several kinds of adapter,
carries longer messages with ISO-TP, and decodes signals with a database;
[LIMITATIONS.md](LIMITATIONS.md) lists what it does not do.

## Roles and data model

There is no master and there are no addresses. Every node hears every frame.
A frame has an **identifier** that says what the data is ("engine speed"),
not who should read it, and each receiver filters the identifiers it wants.

The identifier is also the priority. When two nodes start at the same moment,
the frame with the lower identifier wins and continues undisturbed, and the
other node tries again. This is **arbitration**.

Identifiers have 11 bits (standard) or 29 bits (extended). A **signal** is a
few bits of the data with a scale and a unit: octets 0 and 1 of frame `0x123`
times 0.25 could be the engine speed in revolutions per minute.

## On the wire

```text
two wires, CAN_H and CAN_L, with 120 Ω at each end
  └─ CAN frame     identifier, length, data, checksum
       └─ ISO-TP, optional     messages longer than one frame
            └─ signals (DBC), CANopen, J1939, diagnostics (UDS)
```

| Layer | Role | Package |
|---|---|---|
| Frame | identifier, data, error frames, filters | `canbus` (module root) |
| Adapter | Linux SocketCAN, serial adapters, a simulated bus | `socketcan`, `slcan`, `virtual` |
| ISO-TP | long messages, ISO 15765-2 | `isotp` |
| Database | messages and signals, from DBC, KCD or ARXML | `candb`, `dbc`, `kcd`, `arxml` |
| Traces | recording and replay | `capture` |

All nodes of a bus use the same bit rate, for example 125, 250 or 500 kbit/s.
A node set to another rate disturbs the bus.

## A typical exchange

Most CAN traffic is not a conversation: a node sends its frame every 10 or
100 ms and whoever is interested listens. A diagnostic request with a long
answer shows more, with ISO-TP:

```mermaid
sequenceDiagram
    participant T as Tester
    participant E as Control unit
    T->>E: 0x7E0 single frame: read the vehicle number
    E-->>T: 0x7E8 first frame: 20 octets follow
    T->>E: 0x7E0 flow control: continue
    E-->>T: 0x7E8 consecutive frame 1
    E-->>T: 0x7E8 consecutive frame 2
```

Every frame is also acknowledged at the electrical level: a sender that
nobody hears sees an error and repeats the frame.

## Terms

| Term | Meaning |
|---|---|
| Arbitration | the bitwise contest for the bus; the lowest identifier wins |
| Standard, extended | a frame with an 11-bit or a 29-bit identifier |
| DLC | data length code: the field that gives the number of data octets |
| BRS | bit rate switch: the CAN FD flag for the faster data phase |
| Error frame | what a node sends when it sees a broken frame; the sender repeats it |
| Bus-off | a node with too many errors has removed itself from the bus |
| Remote frame | a request for a frame, without data; rare, and not in CAN FD |
| DBC | the common file format that names messages and signals |
| ISO-TP | the transport protocol for messages longer than one frame |

## Security

CAN has no authentication and no encryption. Any node can send any
identifier, and can block the bus by sending the highest priority all the
time. Checksums find accidents, not attacks. Protection has to come from
keeping the bus closed, from a gateway in front of it, or from the protocol
above. [SECURITY.md](SECURITY.md) describes what this library checks.

## What to read next

- [README.md](README.md): install and a first program
- [examples/README.md](examples/README.md): runnable examples
- [LIMITATIONS.md](LIMITATIONS.md): what is not implemented
- ISO 11898-1 and ISO 15765-2, sold by ISO; the
  [Linux SocketCAN documentation](https://docs.kernel.org/networking/can.html)
  is free and a good second step
