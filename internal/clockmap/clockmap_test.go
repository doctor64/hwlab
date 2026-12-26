package clockmap

import (
	"math"
	"testing"
)

func TestClockMapJitterAndMonotonic(t *testing.T) {
	c := NewClockMap()
	const trueOffset = 7_000_000_000 // device timer is 7 s behind session time
	var prev int64
	for i := 0; i < 5000; i++ {
		devUs := int64(1_000_000 + i*10_000)    // a frame every 10 ms
		jitter := int64((i * 7919) % 2_000_000) // up to 2 ms of host-side delay
		host := devUs*1000 + trueOffset + 300_000 + jitter
		ts := c.Map(devUs, host)
		if ts < prev {
			t.Fatalf("non-monotonic at %d: %d < %d", i, ts, prev)
		}
		prev = ts
	}
	s := c.Stats()
	if s.LatencyMinNs != 0 && s.LatencyMinNs > 1000 {
		t.Errorf("min latency %d", s.LatencyMinNs)
	}
	if s.LatencyMaxNs > 2_000_000 || s.LatencyMaxNs < 1_000_000 {
		t.Errorf("max latency = %d, want ~2ms", s.LatencyMaxNs)
	}
	// The mapping must land within the minimum transit time (0.3 ms) of the truth.
	if bias := s.OffsetNs - trueOffset; bias < 0 || bias > 300_000+10_000 {
		t.Errorf("offset bias = %d ns", bias)
	}
}

func TestClockMapTracksDrift(t *testing.T) {
	c := NewClockMap()
	const ppm = 40.0 // device timer runs 40 ppm slow
	for i := 0; i < 60*100; i++ {
		hostNs := int64(i) * 10_000_000
		devUs := int64(float64(hostNs)/(1+ppm*1e-6)) / 1000
		jitter := int64((i * 104729) % 500_000)
		c.Map(devUs, hostNs+jitter)
	}
	s := c.Stats()
	if math.Abs(s.DriftPPM-ppm) > 8 {
		t.Errorf("drift = %.1f ppm, want ~%.0f", s.DriftPPM, ppm)
	}
	if s.Windows < 55 {
		t.Errorf("windows = %d", s.Windows)
	}
}

func TestClockMapDetectsReboot(t *testing.T) {
	c := NewClockMap()
	c.Map(5_000_000, 10_000_000_000)
	c.Map(5_010_000, 10_010_000_000)
	ts := c.Map(100, 20_000_000_000) // device rebooted
	if c.Stats().Resets != 1 {
		t.Fatalf("resets = %d", c.Stats().Resets)
	}
	if ts < 10_010_000_000 {
		t.Errorf("timestamp went backwards after reboot: %d", ts)
	}
}

func TestClockMapNsPreservesSubMicrosecondTiming(t *testing.T) {
	c := NewClockMap()
	const offset = 5_000_000
	t0 := c.MapNs(1000, 1000+offset)
	t1 := c.MapNs(1250, 1250+offset)
	if t1-t0 != 250 {
		t.Fatalf("ns mapping lost resolution: delta = %d, want 250", t1-t0)
	}

	// Map must be exactly MapNs(devUs*1000).
	a, b := NewClockMap(), NewClockMap()
	for i := int64(0); i < 50; i++ {
		devUs := 1_000_000 + i*10_000
		host := devUs*1000 + 8_000_000 + (i*7919)%100_000
		if got, want := a.Map(devUs, host), b.MapNs(devUs*1000, host); got != want {
			t.Fatalf("sample %d: Map=%d, MapNs=%d", i, got, want)
		}
	}
}

func TestClockMapNsRebootThreshold(t *testing.T) {
	c := NewClockMap()
	c.MapNs(2_000_000_000, 10_000_000_000)
	// A sub-second backwards step is not a reboot.
	c.MapNs(1_500_000_000, 11_000_000_000)
	if c.Stats().Resets != 0 {
		t.Fatalf("sub-second step counted as reset: %d", c.Stats().Resets)
	}
	// A jump back by more than one second is a reboot.
	c.MapNs(100_000_000, 12_000_000_000)
	if c.Stats().Resets != 1 {
		t.Fatalf("resets = %d, want 1", c.Stats().Resets)
	}
}

// Messages can be minutes apart. The offset seen before a pause says nothing
// about the time after it, and used to stamp events before they happened.
func TestClockMapForgetsOldOffsets(t *testing.T) {
	for _, gapS := range []int64{1, 5, 9, 60, 600} {
		c := NewClockMap()
		const ppm, transit = 100e-6, 1_000_000
		for _, at := range []int64{0, gapS * 1e9} {
			dev := int64(float64(at)*(1-ppm)) / 1000
			if early := at - c.Map(dev, at+transit); early > c.EarlyNs(200) {
				t.Errorf("after %d s stamped %d ns early, the bound is %d", gapS, early, c.EarlyNs(200))
			}
		}
	}
}

func TestClockMapBatchNsPreservesDeviceDeltas(t *testing.T) {
	c := NewClockMap()
	const host = int64(10_000_000_000)
	dev := []int64{1_000_000_000, 1_100_000_000, 1_200_000_000}
	got := c.MapBatchNs(dev, host)
	if len(got) != 3 {
		t.Fatalf("got %d timestamps, want 3", len(got))
	}
	if got[1]-got[0] != 100_000_000 || got[2]-got[1] != 100_000_000 {
		t.Fatalf("batch timestamps lost device deltas: %v", got)
	}
	if got[2] != host {
		t.Fatalf("newest batch timestamp = %d, want host %d", got[2], host)
	}
	if st := c.Stats(); st.Samples != 3 || st.OffsetNs != host-1_200_000_000 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestClockMapBatchNsSingleMatchesMapNs(t *testing.T) {
	a, b := NewClockMap(), NewClockMap()
	const dev, host = int64(123_456_789), int64(9_000_000_000)
	gotBatch := a.MapBatchNs([]int64{dev}, host)
	gotSingle := b.MapNs(dev, host)
	if len(gotBatch) != 1 || gotBatch[0] != gotSingle || a.Stats() != b.Stats() {
		t.Fatalf("batch %v/%+v != single %d/%+v", gotBatch, a.Stats(), gotSingle, b.Stats())
	}
}
