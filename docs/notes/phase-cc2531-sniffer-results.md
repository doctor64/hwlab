# Phase — CC2531 USB sniffer (TI Packet Sniffer firmware) results

Host: Linux. Hardware: TI CC2531 USB dongle (VID:PID `0451:16ae`, interface 0,
bulk IN `0x83`, 64-byte packets, no serial number) already flashed with TI's
SmartRF Packet Sniffer firmware. Policy: receive-only; **no firmware was
flashed, erased, replaced or upgraded** and no transmit command exists in the
plugin.

## Protocol probe

The USB protocol was exercised directly against the dongle and recorded in
`testdata/real-cc2531-sniffer/protocol.json` (MAC frames synthetic; control
trace, record layout, timestamps and status bytes from the device).

| Check | Result |
|---|---|
| USB descriptor and topology identity | PASS — `0451:16ae@1-12.6` |
| Identity control request (`0xc0/192`) | PASS — `31 25 31 05 05 00 01 00` |
| Power-on, ready polling (`0xc0/198`), configure, channel, start/stop | PASS — ready `0x04` after polling; radio stopped and interface released after every probe |
| Bulk record framing (type 0/type 1) | PASS — data records with RSSI/LQI/CRC status bytes, timestamp-MSB records |
| Real traffic capture | PASS — channel 11 and channel 23 frames observed, including data/ACK sequences and a bad-CRC frame |
| 137 s rollover capture | PASS — 1797 data records, 65 tick records, 32-bit timestamp wrap from `4291075526` to `12159682` at tick `0`; 20 post-wrap frames; 0 malformed records |

## Plugin validation

Via `hwlab` with the `cc2531` plugin and `--plugin cc2531`:

- **Capture:** a 3 s channel-11 run recorded 41 packet events and wrote
  `<session>/artifacts/sniffer/cc2531-ch11.pcapng`. Wireshark/tshark opened the
  pcapng as IEEE 802.15.4 TAP, showing channel 11, RSSI and LQI TLVs; one
  frame with the CRC-OK bit clear was retained and reported in warnings.
- **Decode:** a 2 s channel-11 capture with tshark enabled produced 18 packet
  events and 11 decoded timeline events; missing tshark is recorded as
  skipped metadata without failing capture.
- **Scan:** channel 11 reported likely active with RSSI/LQI statistics and
  channel 23 reported inactive; the radio was left stopped and the interface
  released.
- **Tests:** protocol parser/simulator/clock tests and plugin capture, scan,
  decode and CLI tests pass. `make test`, `make race` and `make check-cgo`
  pass.

## Not verified / limits

- Absolute timestamp accuracy against a reference clock; USB transit latency
  is unknown and reported as a clock limit.
- A hardware capture long enough to cross the 32-bit timer wrap through the
  plugin itself (the wrap was verified at protocol level and with the
  simulator/fixture).
- Killerbee-compatible Bumblebee firmware, capture format and injection
  (Phase 2); TI firmware is receive-only.
- macOS and Windows transports.
- Other CC2531 firmware or second dongle models.
- Hardware frame loss is not measured (`capture.lost_frames=not measured`).
