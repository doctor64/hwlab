// Package protocol implements the USB protocol of the TI CC2531 USB dongle
// running TI's SmartRF Packet Sniffer firmware (VID:PID 0451:16ae).
//
// # Device shape (observed on real hardware, 2026-12-26)
//
//   - Device: Texas Instruments CC2531 USB Dongle, bcdDevice 0x5814, no USB
//     serial number. The stable hwlab id is therefore topology-based
//     (0451:16ae@<sysname>).
//   - Interface 0 is vendor-specific (class/subclass/protocol 0xff).
//   - One bulk IN endpoint: 0x83, max packet size 64. There is no bulk OUT.
//
// # Control sequence (live-verified)
//
// All vendor requests use bmRequestType 0x40 (host-to-device) or 0xc0
// (device-to-host):
//
//	init:    IN  0xc0/192 (length 256) -> 8 bytes; observed
//	                                       31 25 31 05 05 00 01 00
//	power:   OUT 0x40/197 wIndex=4, no data
//	ready:   IN  0xc0/198 (length 1) until 0x04; 0x00 while not ready
//	config:  OUT 0x40/201 wIndex=0, no data
//	channel: OUT 0x40/210 wIndex=0, one byte channel (11..26)
//	select:  OUT 0x40/210 wIndex=1, one byte 0x00
//	start:   OUT 0x40/208 wIndex=0, no data
//	stop:    OUT 0x40/209 wIndex=0, no data
//	poweroff: OUT 0x40/197 wIndex=0, no data
//
// Ready polling took 23 polls at roughly 10 ms spacing in the reference run.
// The identity response is reported verbatim until its fields are confirmed;
// its first two bytes are the CC2531 part id (0x2531, little endian).
//
// # Bulk stream record format (live-verified)
//
// Each record starts with a 3-byte header:
//
//	type u8 | payload_length u16 little-endian
//
// Total record size is 3 + payload_length. Records were delivered one per
// bulk transfer in the reference run, but the parser must reassemble split
// and coalesced records from a byte stream.
//
// Type 0 is a captured frame:
//
//	u32 device_timestamp_ticks (little-endian)
//	u8  wpan_len
//	wpan_len bytes: MAC frame with its two FCS bytes replaced by status bytes
//
// wpan_len includes the two status bytes, so the FCS-free MAC frame is
// frame[:wpan_len-2]. Status byte 1 is the signed RSSI raw value in dB
// relative to -73 dBm (RSSI dBm = int8(raw) - 73). Status byte 2 has bit 7
// set when the radio reported CRC OK; bits 0..6 are the LQI/correlation value.
// Frames with CRC OK clear are still delivered by the firmware and must be
// counted/marked rather than assumed valid.
//
// Type 1 is a timestamp-MSB record carrying one byte. Observed values
// incremented by 4 about every 2.097 s (0x04, 0x08, ...), with 0xFC followed
// by 0x00 at 134.21 s. Type 1 with value 0 marks a rollover of the 32-bit
// device timestamp: in the reference run the last timestamp before rollover
// was 4291075526 and the first after it was 12159682. The full device timer is
// therefore 32-bit timestamp ticks extended by a 2^32 rollover count, in units
// of 1/32 us (31.25 ns). It wraps every 134.217728 s and must be extended
// before mapping to session time.
//
// The sanitized live protocol fixture is
// testdata/real-cc2531-sniffer/protocol.json. Its MAC frames are synthetic;
// control replies, record layout, timestamps, tick rollover and status bytes
// come from the device. The recorded session fixture under
// testdata/real-cc2531-sniffer/2026-12-26T194502Z-cc2531-live/ backs offline
// timeline and pcapng replay with synthetic MAC frames and a fictional
// topology id.
package protocol
