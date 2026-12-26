package protocol

import (
	"fmt"

	"github.com/faronov/hwlab/internal/clockmap"
)

// CC2531 device-timer facts. The sniffer timestamp is a 32-bit counter in
// 1/32 µs ticks; one tick is 31.25 ns and the counter wraps every 2^32 ticks
// (134.217728 s). Type-1 tick records carry the timestamp MSB and mark wraps.
const (
	TicksPerSecond = 32_000_000
	TickPeriodNs   = 1000.0 / 32.0 // 31.25 ns
	TickWrapTicks  = uint64(1) << 32
	TickWrapNs     = int64(134_217_728_000)

	// Clock reporting strings shared by capture metadata.
	ClockSource          = "device timer (1/32 us ticks), mapped by minimum-offset estimator"
	ClockResolutionNs    = 31.25
	ClockResolutionIntNs = 31 // 31.25 ns rounded for integer ClockInfo fields
	ClockNote            = "relative timing between frames is device-timer accurate; absolute alignment is late by the unknown minimum USB transit latency"
)

// TicksToNs converts 1/32 µs device ticks to nanoseconds, rounding to the
// nearest nanosecond. Four ticks are exactly 125 ns; use this instead of
// converting to whole microseconds so sub-microsecond timing is not lost.
func TicksToNs(ticks uint64) int64 {
	q, r := ticks/4, ticks%4
	return int64(q*125 + (r*125+2)/4)
}

// Timer reconstructs the 64-bit device timer from the 32-bit timestamps on
// type-0 records and the MSB rollover records of type 1.
//
// Type-1 records carry the high byte of the 32-bit timer at periodic
// intervals; a decrease marks a wrap (observed as 0xFC -> 0x00 in the live
// capture). A 32-bit timestamp that jumps from near the top of the range to
// near zero before the type-1 marker arrives also extends the timer, without
// double-counting the later marker.
type Timer struct {
	wraps        uint64
	seenData     bool
	last         uint64 // last extended tick value
	seenTick     bool
	lastTick     uint8
	inferredWrap bool // the current wrap was already extended from data
}

// NewTimer returns a timer at wrap count zero.
func NewTimer() *Timer { return &Timer{} }

// Reset clears the reconstruction state for a new capture.
func (t *Timer) Reset() { *t = Timer{} }

// ObserveTick consumes a type-1 timestamp-MSB record.
func (t *Timer) ObserveTick(msb uint8) {
	if t.seenTick && msb < t.lastTick {
		if !t.inferredWrap {
			t.wraps++
		}
	}
	t.inferredWrap = false
	t.lastTick = msb
	t.seenTick = true
}

// Extend converts a type-0 raw 32-bit timestamp into extended ticks since the
// timer started. Results are non-decreasing when records arrive in order.
func (t *Timer) Extend(raw uint32) uint64 {
	ext := (t.wraps << 32) | uint64(raw)
	if t.seenData && ext < t.last && t.last-ext > uint64(1)<<31 {
		t.wraps++
		t.inferredWrap = true
		ext += TickWrapTicks
	}
	t.last = ext
	t.seenData = true
	return ext
}

// Wraps returns how many 32-bit timer wraps have been reconstructed.
func (t *Timer) Wraps() uint64 { return t.wraps }

// ClockMap maps the device timer onto the session timeline; see
// internal/clockmap. Device timestamps for this plugin are mapped with
// MapNs(TicksToNs(extendedTicks), hostNs).
type ClockMap = clockmap.ClockMap

// ClockStats describes a ClockMap's mapping quality.
type ClockStats = clockmap.ClockStats

// NewClockMap returns a ClockMap with one-second windows.
func NewClockMap() *ClockMap { return clockmap.NewClockMap() }

// ClockMetadata returns the clock-quality fields to store in capture/artifact
// metadata. The absolute offset is late by the unknown minimum USB transit
// latency, as stated in ClockNote; relative timing is device-timer accurate.
func ClockMetadata(s ClockStats) map[string]string {
	return map[string]string{
		"clock.source":          ClockSource,
		"clock.offset_ns":       fmt.Sprint(s.OffsetNs),
		"clock.latency_min_ns":  fmt.Sprint(s.LatencyMinNs),
		"clock.latency_mean_ns": fmt.Sprint(s.LatencyAvgNs),
		"clock.latency_max_ns":  fmt.Sprint(s.LatencyMaxNs),
		"clock.drift_ppm":       fmt.Sprintf("%.2f", s.DriftPPM),
		"clock.device_resets":   fmt.Sprint(s.Resets),
		"clock.resolution_ns":   fmt.Sprintf("%.2f", ClockResolutionNs),
		"clock.note":            ClockNote,
	}
}
