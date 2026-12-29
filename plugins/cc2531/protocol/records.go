package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Bulk-stream record framing and 802.15.4 frame limits.
const (
	RecordHeaderSize = 3
	RecordData       = 0
	RecordTick       = 1

	// A WPAN length includes the two status bytes that replace the FCS.
	MinWPANLen  = 5
	MaxWPANLen  = 127
	MinFrameLen = MinWPANLen - 2
	MaxFrameLen = MaxWPANLen - 2

	dataHeaderSize   = 4 + 1 // u32 device timestamp + u8 wpan_len
	maxDataPayload   = dataHeaderSize + MaxWPANLen
	maxTickPayload   = 1
	MaxRecordPayload = maxDataPayload
)

// ErrRecordLength marks an impossible record header length. There is no
// resynchronization point in the record stream, so the parser stops and clears
// its buffer instead of guessing where the next record begins.
var ErrRecordLength = errors.New("cc2531: invalid record length")

// Frame is one FCS-free 802.15.4 MAC frame decoded from a type-0 record.
type Frame struct {
	Data           []byte // MAC frame without FCS (status bytes stripped)
	TimestampTicks uint32 // raw 32-bit device timer, 1/32 us ticks
	RSSIRaw        int8   // signed raw RSSI in dB relative to -73 dBm
	RSSI           int    // RSSI in dBm (RSSIRaw - 73)
	LQI            uint8  // status byte 2 bits 0..6
	CRCOK          bool   // status byte 2 bit 7
}

// Record is one parsed bulk record. Frame is set for Data records; Tick is
// set for Tick records.
type Record struct {
	Type  uint8
	Frame Frame
	Tick  uint8
}

// ParserStats counts parsed and rejected stream items.
type ParserStats struct {
	Frames    uint64 // valid type-0 records emitted
	Ticks     uint64 // valid type-1 records emitted
	BadCRC    uint64 // emitted frames with the CRC-OK bit clear
	Malformed uint64 // known records with invalid lengths/fields
	Unknown   uint64 // records of an unknown type (skipped)
}

// Parser incrementally parses the TI sniffer bulk stream. It tolerates records
// split across reads and multiple records in one read.
type Parser struct {
	buf   []byte
	stats ParserStats
}

// NewParser returns an empty stream parser.
func NewParser() *Parser { return &Parser{} }

// Stats returns a snapshot of the parser counters.
func (p *Parser) Stats() ParserStats { return p.stats }

// Reset discards any partial record and clears the counters.
func (p *Parser) Reset() {
	p.buf = nil
	p.stats = ParserStats{}
}

// Feed appends bytes and calls emit for every complete record. Partial trailing
// records are kept for the next Feed. Malformed known records and unknown
// types are counted and skipped when their header length is valid; an invalid
// header length clears the parser and returns ErrRecordLength.
func (p *Parser) Feed(b []byte, emit func(Record)) error {
	if len(b) > 0 {
		p.buf = append(p.buf, b...)
	}
	off := 0
	for len(p.buf)-off >= RecordHeaderSize {
		typ := p.buf[off]
		plen := int(binary.LittleEndian.Uint16(p.buf[off+1 : off+3]))
		if plen > MaxRecordPayload {
			p.buf = p.buf[:0]
			p.stats.Malformed++
			return fmt.Errorf("%w: type %d payload length %d (max %d)", ErrRecordLength, typ, plen, MaxRecordPayload)
		}
		total := RecordHeaderSize + plen
		if len(p.buf)-off < total {
			break // wait for the rest of this record
		}
		payload := p.buf[off+RecordHeaderSize : off+total]
		switch typ {
		case RecordData:
			p.parseData(payload, emit)
		case RecordTick:
			p.parseTick(payload, emit)
		default:
			p.stats.Unknown++
		}
		off += total
	}
	if off > 0 {
		n := copy(p.buf, p.buf[off:])
		p.buf = p.buf[:n]
	}
	return nil
}

func (p *Parser) parseData(payload []byte, emit func(Record)) {
	// Need timestamp (4), wpan_len (1), at least the minimum WPAN frame (5).
	if len(payload) < dataHeaderSize+MinWPANLen {
		p.stats.Malformed++
		return
	}
	wpanLen := int(payload[4])
	if wpanLen < MinWPANLen || wpanLen > MaxWPANLen || len(payload) != dataHeaderSize+wpanLen {
		p.stats.Malformed++
		return
	}
	wire := payload[dataHeaderSize:]
	status1 := wire[wpanLen-2]
	status2 := wire[wpanLen-1]
	rssiRaw := int8(status1)
	frame := Frame{
		Data:           append([]byte(nil), wire[:wpanLen-2]...),
		TimestampTicks: binary.LittleEndian.Uint32(payload[:4]),
		RSSIRaw:        rssiRaw,
		RSSI:           int(rssiRaw) - 73,
		LQI:            status2 & 0x7f,
		CRCOK:          status2&0x80 != 0,
	}
	p.stats.Frames++
	if !frame.CRCOK {
		p.stats.BadCRC++
	}
	if emit != nil {
		emit(Record{Type: RecordData, Frame: frame})
	}
}

func (p *Parser) parseTick(payload []byte, emit func(Record)) {
	if len(payload) != maxTickPayload {
		p.stats.Malformed++
		return
	}
	p.stats.Ticks++
	if emit != nil {
		emit(Record{Type: RecordTick, Tick: payload[0]})
	}
}
