//go:build hardware

package psp

import (
	"context"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/faronov/hwlab/plugins/psp/protocol"
)

// Run with:
//
//	HWLAB_PSP_HOSTS=psu=/dev/ttyUSB0 \
//	  go test -tags=hardware ./plugins/psp -run Hardware -v
//
// Needs a GW Instek PSP-2010 (or PSP-405/603) on a GTL-232A-type cable or a
// compatible RS-232 adapter with DTR wired to pin 4.
//
// Environment:
//
//	HWLAB_PSP_HOSTS        required; e.g. psu=/dev/ttyUSB0
//	HWLAB_PSP_DEVICE       device id when several are configured (default the only one)
//	HWLAB_PSP_MODEL        psp-2010 (default), psp-405 or psp-603
//	HWLAB_PSP_BAUD         override the 2400 default (e.g. 9600)
//	HWLAB_PSP_TEST_OUTPUT=1  allow TestHardwarePSPSafeCycle to change setpoints
//	                         and switch the output on/off
//	HWLAB_PSP_VOLTAGE_MV   safe-cycle voltage (default 5000, 5 V)
//	HWLAB_PSP_CURRENT_MA   safe-cycle current limit (default 100, 0.10 A)
//	HWLAB_PSP_POWER_W      safe-cycle power limit (default 1 W)
//	HWLAB_PSP_VOLTAGE_LIMIT_V  safe-cycle voltage limit (default 5 V)

func hwEnvInt(t *testing.T, key string, def int) int {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		t.Fatalf("%s=%q: want a non-negative integer", key, v)
	}
	return n
}

func hwDevice(t *testing.T) (*Plugin, string, map[string]any) {
	t.Helper()
	p := New()
	devs, err := p.ListDevices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) == 0 {
		t.Skip("no PSP configured: set HWLAB_PSP_HOSTS=psu=/dev/ttyUSB0")
	}
	var ids []string
	want := os.Getenv("HWLAB_PSP_DEVICE")
	id := ""
	for _, d := range devs {
		ids = append(ids, d.GetId())
		if want == "" && len(devs) == 1 {
			id = d.GetId()
		} else if want != "" && d.GetId() == want {
			id = d.GetId()
		}
	}
	if id == "" {
		t.Fatalf("%d PSP devices configured (%s); set HWLAB_PSP_DEVICE to one of them", len(devs), strings.Join(ids, ", "))
	}
	cfg := map[string]any{"off_on_close": true, "timeout_ms": 2000.0}
	if m := os.Getenv("HWLAB_PSP_MODEL"); m != "" {
		cfg["model"] = m
	}
	if b := os.Getenv("HWLAB_PSP_BAUD"); b != "" {
		n, err := strconv.Atoi(b)
		if err != nil || n < 1 {
			t.Fatalf("HWLAB_PSP_BAUD=%q: want a positive integer", b)
		}
		cfg["baud"] = n
	}
	return p, id, cfg
}

func hwStatus(t *testing.T, p *Plugin, id string) map[string]any {
	t.Helper()
	res, err := invoke(t, p, id, "status", nil)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	return res
}

func hwFloat(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("%s = %#v, want number in %#v", key, m[key], m)
	}
	return v
}

// TestHardwarePSPStatusOnly probes and reads status. It sends only L queries
// (apart from the remote-mode lock that any serial command causes) and never
// changes the output or setpoints.
func TestHardwarePSPStatusOnly(t *testing.T) {
	ctx := context.Background()
	p, id, cfg := hwDevice(t)
	cfg["off_on_close"] = false
	if err := p.OpenDevice(ctx, id, cfg); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := p.CloseDevice(ctx, id); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	st := hwStatus(t, p, id)
	t.Logf("status: %#v", st)
	raw, _ := st["raw"].(string)
	flags, _ := st["raw_flags"].(string)
	if raw == "" || flags == "" || !strings.HasPrefix(raw, "V") {
		t.Errorf("missing raw status fields: raw=%q raw_flags=%q", raw, flags)
	}
	if len(flags) != 6 {
		t.Errorf("raw_flags = %q, want 6 bits", flags)
	}
	for _, key := range []string{"voltage_v", "current_a", "power_w", "voltage_limit_v", "current_limit_a", "power_limit_w"} {
		if v := hwFloat(t, st, key); v < 0 {
			t.Errorf("%s = %v", key, v)
		}
	}
	t.Logf("raw response: %s (accepted by the parser with CR LF or CR CR LF terminator)", raw)
}

// TestHardwarePSPSafeCycle exercises setpoints, output on/off and off_on_close
// with low safe values. It requires explicit opt-in via
// HWLAB_PSP_TEST_OUTPUT=1. It also logs the effective coupled limits and the
// raw status flags before/after KOE and KOD to settle the manual's relay-bit
// contradiction.
func TestHardwarePSPSafeCycle(t *testing.T) {
	if os.Getenv("HWLAB_PSP_TEST_OUTPUT") != "1" {
		t.Skip("set HWLAB_PSP_TEST_OUTPUT=1 to change setpoints and switch the output")
	}
	ctx := context.Background()
	p, id, cfg := hwDevice(t)
	if err := p.OpenDevice(ctx, id, cfg); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := p.CloseDevice(ctx, id); err != nil {
			t.Errorf("close: %v", err)
		}
	}()

	initial := hwStatus(t, p, id)
	t.Logf("initial status: %#v", initial)
	if on, _ := initial["output_on"].(bool); on {
		t.Log("output initially on; switching off before configuring the safe cycle")
	}
	// Ensure a known off state first (KOD is idempotent).
	mustInvoke(t, p, id, "set_output", map[string]any{"on": false})

	mv := hwEnvInt(t, "HWLAB_PSP_VOLTAGE_MV", 5000)
	ma := hwEnvInt(t, "HWLAB_PSP_CURRENT_MA", 100)
	w := hwEnvInt(t, "HWLAB_PSP_POWER_W", 1)
	vLimit := hwEnvInt(t, "HWLAB_PSP_VOLTAGE_LIMIT_V", 5)

	t.Logf("setting safe values: %d mV, %d mA, %d W, voltage limit %d V", mv, ma, w, vLimit)
	mustInvoke(t, p, id, "set_voltage", map[string]any{"mv": float64(mv)})
	mustInvoke(t, p, id, "set_voltage_limit", map[string]any{"v": float64(vLimit)})
	mustInvoke(t, p, id, "set_power_limit", map[string]any{"w": float64(w)})
	resI := mustInvoke(t, p, id, "set_current_limit", map[string]any{"ma": float64(ma)})
	st := resI["status"].(map[string]any)
	t.Logf("status after setpoints (coupling observed): %#v", st)
	if got := hwFloat(t, st, "voltage_limit_v"); int(got) != vLimit {
		t.Errorf("voltage_limit_v = %v, want %d", got, vLimit)
	}
	if got := hwFloat(t, st, "current_limit_a"); math.Abs(got-float64(ma)/1000) > 0.0011 {
		t.Errorf("current_limit_a = %v, want %.3f after setting SI last", got, float64(ma)/1000)
	}

	before := hwStatus(t, p, id)
	t.Logf("before KOE: raw=%v raw_flags=%v voltage_v=%v", before["raw"], before["raw_flags"], before["voltage_v"])
	on := mustInvoke(t, p, id, "set_output", map[string]any{"on": true})
	onst := on["status"].(map[string]any)
	t.Logf("after KOE: %#v", onst)
	if onst["output_on"] != true {
		t.Errorf("output_on flag is not true after KOE (raw L=%v); hardware-verified L/F f1 convention is 0=off, 1=on",
			onst["raw"])
	}
	off := mustInvoke(t, p, id, "set_output", map[string]any{"on": false})
	offst := off["status"].(map[string]any)
	t.Logf("after KOD: %#v", offst)
	if offst["output_on"] != false {
		t.Errorf("output_on flag is not false after KOD (raw L=%v)", offst["raw"])
	}

	// off_on_close must switch the output off when the device closes.
	mustInvoke(t, p, id, "set_output", map[string]any{"on": true})
	if err := p.CloseDevice(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := p.OpenDevice(ctx, id, cfg); err != nil {
		t.Fatal(err)
	}
	after := hwStatus(t, p, id)
	t.Logf("after off_on_close close/reopen: %#v", after)
	if after["output_on"] != false {
		t.Errorf("off_on_close did not leave the output off: %#v", after)
	}
}

// hwRawDevice opens the configured port directly (not through the plugin) so
// deferred protocol commands and queries can be exercised without exposing
// them as PowerSource methods. It closes with off_on_close set.
func hwRawDevice(t *testing.T) (*device, protocol.Profile) {
	t.Helper()
	entries := parseHosts(os.Getenv(HostsEnv))
	if len(entries) == 0 {
		t.Skip("no PSP configured: set HWLAB_PSP_HOSTS=psu=/dev/ttyUSB0")
	}
	want := os.Getenv("HWLAB_PSP_DEVICE")
	var e Entry
	found := false
	for _, c := range entries {
		if want == "" && len(entries) == 1 || want != "" && c.ID == want {
			e, found = c, true
		}
	}
	if !found {
		t.Fatalf("%d PSP devices configured; set HWLAB_PSP_DEVICE to select one", len(entries))
	}
	cfg := map[string]any{"off_on_close": true, "timeout_ms": 2000.0}
	if m := os.Getenv("HWLAB_PSP_MODEL"); m != "" {
		cfg["model"] = m
	}
	if b := os.Getenv("HWLAB_PSP_BAUD"); b != "" {
		n, err := strconv.Atoi(b)
		if err != nil || n < 1 {
			t.Fatalf("HWLAB_PSP_BAUD=%q: want a positive integer", b)
		}
		cfg["baud"] = n
	}
	opts, err := parseOptions(defaultOptions(e), cfg)
	if err != nil {
		t.Fatal(err)
	}
	d, err := openDevice(defaultOpen, e, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return d, opts.profile
}

func hwSend(t *testing.T, d *device, cmd string, settle time.Duration) {
	t.Helper()
	d.mu.Lock()
	err := d.writeLocked(cmd)
	d.mu.Unlock()
	if err != nil {
		t.Fatalf("write %q: %v", cmd, err)
	}
	time.Sleep(settle)
}

func hwLine(t *testing.T, d *device, cmd string) string {
	t.Helper()
	d.mu.Lock()
	line, err := d.queryLocked(cmd)
	d.mu.Unlock()
	if err != nil {
		t.Fatalf("query %q: %v", cmd, err)
	}
	return line
}

func hwStatusRaw(t *testing.T, d *device) protocol.Status {
	t.Helper()
	st, err := protocol.ParseStatus(hwLine(t, d, protocol.CmdStatus()))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func hwExpectFloat(t *testing.T, label string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %v, want %v +/- %v", label, got, want, tol)
	}
}

// TestHardwarePSPDeferredCommands verifies the commands not exposed as
// PowerSource methods yet: SUM/SIM/SPM, offsets, step mode, increments and KO.
// It changes setpoints and briefly toggles the output, so it requires
// HWLAB_PSP_TEST_OUTPUT=1 and restores 5 V / 5 V limit / 100 mA / 1 W, off.
func TestHardwarePSPDeferredCommands(t *testing.T) {
	if os.Getenv("HWLAB_PSP_TEST_OUTPUT") != "1" {
		t.Skip("set HWLAB_PSP_TEST_OUTPUT=1 to exercise setpoints and output toggle")
	}
	d, prof := hwRawDevice(t)
	hwSend(t, d, protocol.OutputOff(), outputOffSettle)

	// ---- step mode KF / KN (flags update after a short settle) ----
	beforeFine := hwStatusRaw(t, d).FineStep
	hwSend(t, d, protocol.StepCoarse(), 700*time.Millisecond)
	if st := hwStatusRaw(t, d); st.FineStep {
		t.Errorf("KN: fine_step still true")
	}
	fFlags, err := protocol.ParseFlags(hwLine(t, d, protocol.QueryFlags()))
	if err != nil || fFlags.FineStep {
		t.Errorf("KN: F fine step = %v, %v", fFlags.FineStep, err)
	}
	hwSend(t, d, protocol.StepFine(), 700*time.Millisecond)
	if st := hwStatusRaw(t, d); !st.FineStep {
		t.Errorf("KF: fine_step still false")
	}
	fFlags, err = protocol.ParseFlags(hwLine(t, d, protocol.QueryFlags()))
	if err != nil || !fFlags.FineStep {
		t.Errorf("KF: F fine step = %v, %v", fFlags.FineStep, err)
	}
	hwSend(t, d, protocol.StepCoarse(), 700*time.Millisecond)
	if beforeFine {
		hwSend(t, d, protocol.StepFine(), 700*time.Millisecond)
	}
	t.Logf("step mode KF/KN verified (before fine=%v)", beforeFine)

	// ---- max commands SUM / SIM / SPM ----
	hwSend(t, d, protocol.SetVoltageLimitMax(), 300*time.Millisecond)
	st := hwStatusRaw(t, d)
	t.Logf("after SUM: %+v", st)
	if st.VoltageLimitV != prof.MaxVoltageLimitV {
		t.Errorf("SUM: voltage_limit_v = %d, want %d", st.VoltageLimitV, prof.MaxVoltageLimitV)
	}
	hwSend(t, d, protocol.SetCurrentLimitMax(), 300*time.Millisecond)
	st = hwStatusRaw(t, d)
	t.Logf("after SIM: %+v", st)
	hwExpectFloat(t, "SIM current_limit_a", st.CurrentLimitA, float64(prof.MaxCurrentMA)/1000, 0.02)
	hwSend(t, d, protocol.SetPowerLimitMax(), 300*time.Millisecond)
	st = hwStatusRaw(t, d)
	t.Logf("after SPM: %+v", st)
	if math.Abs(float64(st.PowerLimitW-prof.MaxPowerW)) > 2 {
		t.Errorf("SPM: power_limit_w = %d, want ~%d", st.PowerLimitW, prof.MaxPowerW)
	}

	restoreSafe := func() {
		hwSend(t, d, protocol.SetVoltageLimit(5), 200*time.Millisecond)
		hwSend(t, d, protocol.SetPowerLimit(1), 200*time.Millisecond)
		hwSend(t, d, protocol.SetCurrentLimit(100), 200*time.Millisecond)
		hwSend(t, d, protocol.SetVoltage(5000), 200*time.Millisecond)
	}
	restoreSafe()
	st = hwStatusRaw(t, d)
	t.Logf("restored safe after max commands: %+v", st)
	if st.VoltageLimitV != 5 || st.PowerLimitW != 1 {
		t.Errorf("restore safe: U=%d P=%d", st.VoltageLimitV, st.PowerLimitW)
	}
	hwExpectFloat(t, "restore safe current_limit_a", st.CurrentLimitA, 0.1, 0.001)

	// ---- percentage offsets SB+/SB-, SD+/SD- and B/D/Q queries ----
	b0, err := protocol.ParseOffsetPlus(hwLine(t, d, protocol.QueryOffsetPlus()))
	if err != nil {
		t.Fatal(err)
	}
	d0, err := protocol.ParseOffsetMinus(hwLine(t, d, protocol.QueryOffsetMinus()))
	if err != nil {
		t.Fatal(err)
	}
	q0, q1, err := protocol.ParseOffsetStatus(hwLine(t, d, protocol.QueryOffsetStatus()))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("offsets initial: +%%=%d -%%=%d Q(-%%=%v,+%%=%v)", b0, d0, q0, q1)
	queryB := func() int {
		v, err := protocol.ParseOffsetPlus(hwLine(t, d, protocol.QueryOffsetPlus()))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	queryD := func() int {
		v, err := protocol.ParseOffsetMinus(hwLine(t, d, protocol.QueryOffsetMinus()))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if b0 < 150 {
		hwSend(t, d, protocol.OffsetPlusUp(), 200*time.Millisecond)
		if got := queryB(); got != b0+1 {
			t.Errorf("SB+: B = %d, want %d", got, b0+1)
		}
		hwSend(t, d, protocol.OffsetPlusDown(), 200*time.Millisecond)
		if got := queryB(); got != b0 {
			t.Errorf("SB-: B = %d, want %d", got, b0)
		}
	} else {
		hwSend(t, d, protocol.OffsetPlusDown(), 200*time.Millisecond)
		if got := queryB(); got != b0-1 {
			t.Errorf("SB-: B = %d, want %d", got, b0-1)
		}
		hwSend(t, d, protocol.OffsetPlusUp(), 200*time.Millisecond)
		if got := queryB(); got != b0 {
			t.Errorf("SB+: B = %d, want %d", got, b0)
		}
	}
	if d0 < 100 {
		hwSend(t, d, protocol.OffsetMinusUp(), 200*time.Millisecond)
		if got := queryD(); got != d0+1 {
			t.Errorf("SD+: D = %d, want %d", got, d0+1)
		}
		hwSend(t, d, protocol.OffsetMinusDown(), 200*time.Millisecond)
		if got := queryD(); got != d0 {
			t.Errorf("SD-: D = %d, want %d", got, d0)
		}
	} else {
		hwSend(t, d, protocol.OffsetMinusDown(), 200*time.Millisecond)
		if got := queryD(); got != d0-1 {
			t.Errorf("SD-: D = %d, want %d", got, d0-1)
		}
		hwSend(t, d, protocol.OffsetMinusUp(), 200*time.Millisecond)
		if got := queryD(); got != d0 {
			t.Errorf("SD+: D = %d, want %d", got, d0)
		}
	}
	if _, _, err := protocol.ParseOffsetStatus(hwLine(t, d, protocol.QueryOffsetStatus())); err != nil {
		t.Errorf("Q after offset steps: %v", err)
	}
	t.Logf("offsets verified and restored (B=%d D=%d)", queryB(), queryD())

	// ---- increment commands (coarse, then fine) ----
	hwSend(t, d, protocol.StepCoarse(), 700*time.Millisecond)
	hwSend(t, d, protocol.SetVoltageLimit(10), 200*time.Millisecond)
	hwSend(t, d, protocol.SetVoltage(5000), 200*time.Millisecond)
	hwSend(t, d, protocol.SetCurrentLimit(1000), 200*time.Millisecond)
	st = hwStatusRaw(t, d)
	t.Logf("increment baseline: %+v", st)
	if st.VoltageLimitV != 10 {
		t.Errorf("baseline U = %d, want 10", st.VoltageLimitV)
	}
	hwExpectFloat(t, "baseline I", st.CurrentLimitA, 1.0, 0.001)

	hwSend(t, d, protocol.VoltageUp(), 200*time.Millisecond)
	v, err := protocol.ParseVoltage(hwLine(t, d, protocol.QueryVoltage()))
	if err != nil || math.Abs(v-6.0) > 0.001 {
		t.Errorf("SV+ V = %v, %v (want 6.00)", v, err)
	}
	hwSend(t, d, protocol.VoltageDown(), 200*time.Millisecond)
	v, err = protocol.ParseVoltage(hwLine(t, d, protocol.QueryVoltage()))
	if err != nil || math.Abs(v-5.0) > 0.001 {
		t.Errorf("SV- V = %v, %v (want 5.00)", v, err)
	}

	hwSend(t, d, protocol.VoltageLimitUp(), 200*time.Millisecond)
	u, err := protocol.ParseVoltageLimit(hwLine(t, d, protocol.QueryVoltageLimit()))
	if err != nil || u != 11 {
		t.Errorf("SU+ U = %d, %v (want 11)", u, err)
	}
	hwSend(t, d, protocol.VoltageLimitDown(), 200*time.Millisecond)
	u, err = protocol.ParseVoltageLimit(hwLine(t, d, protocol.QueryVoltageLimit()))
	if err != nil || u != 10 {
		t.Errorf("SU- U = %d, %v (want 10)", u, err)
	}

	hwSend(t, d, protocol.CurrentLimitUp(), 200*time.Millisecond)
	i, err := protocol.ParseCurrentLimit(hwLine(t, d, protocol.QueryCurrentLimit()))
	if err != nil || math.Abs(i-1.10) > 0.0011 {
		t.Errorf("SI+ I = %v, %v (want 1.10)", i, err)
	}
	st = hwStatusRaw(t, d)
	if st.PowerLimitW != 11 {
		t.Errorf("after SI+ power_limit_w = %d, want 11", st.PowerLimitW)
	}
	hwSend(t, d, protocol.CurrentLimitDown(), 200*time.Millisecond)
	i, err = protocol.ParseCurrentLimit(hwLine(t, d, protocol.QueryCurrentLimit()))
	if err != nil || math.Abs(i-1.0) > 0.0011 {
		t.Errorf("SI- I = %v, %v (want 1.00)", i, err)
	}

	hwSend(t, d, protocol.PowerLimitUp(), 200*time.Millisecond)
	st = hwStatusRaw(t, d)
	if st.PowerLimitW != 11 {
		t.Errorf("SP+ P = %d, want 11", st.PowerLimitW)
	}
	hwExpectFloat(t, "SP+ coupled I", st.CurrentLimitA, 1.10, 0.011)
	hwSend(t, d, protocol.PowerLimitDown(), 200*time.Millisecond)
	st = hwStatusRaw(t, d)
	if st.PowerLimitW != 10 {
		t.Errorf("SP- P = %d, want 10", st.PowerLimitW)
	}
	hwExpectFloat(t, "SP- coupled I", st.CurrentLimitA, 1.0, 0.011)

	// Fine mode: observed increments are 10 mV / 10 mA (the manual text says
	// 1 mV / 1 mA but its own examples and the unit show 10 mV / 10 mA).
	hwSend(t, d, protocol.StepFine(), 700*time.Millisecond)
	hwSend(t, d, protocol.VoltageUp(), 200*time.Millisecond)
	v, err = protocol.ParseVoltage(hwLine(t, d, protocol.QueryVoltage()))
	if err != nil || math.Abs(v-5.01) > 0.0011 {
		t.Errorf("fine SV+ V = %v, %v (want 5.01)", v, err)
	}
	hwSend(t, d, protocol.VoltageDown(), 200*time.Millisecond)
	v, err = protocol.ParseVoltage(hwLine(t, d, protocol.QueryVoltage()))
	if err != nil || math.Abs(v-5.0) > 0.0011 {
		t.Errorf("fine SV- V = %v, %v (want 5.00)", v, err)
	}
	hwSend(t, d, protocol.CurrentLimitUp(), 200*time.Millisecond)
	i, err = protocol.ParseCurrentLimit(hwLine(t, d, protocol.QueryCurrentLimit()))
	if err != nil || math.Abs(i-1.01) > 0.0011 {
		t.Errorf("fine SI+ I = %v, %v (want 1.01)", i, err)
	}
	hwSend(t, d, protocol.CurrentLimitDown(), 200*time.Millisecond)
	i, err = protocol.ParseCurrentLimit(hwLine(t, d, protocol.QueryCurrentLimit()))
	if err != nil || math.Abs(i-1.0) > 0.0011 {
		t.Errorf("fine SI- I = %v, %v (want 1.00)", i, err)
	}
	hwSend(t, d, protocol.StepCoarse(), 700*time.Millisecond)
	t.Log("increment commands SV+/-, SU+/-, SI+/-, SP+/- verified (coarse and fine)")

	// ---- KO toggle, safe settings, off again ----
	restoreSafe()
	if st := hwStatusRaw(t, d); st.OutputOn {
		t.Fatalf("KO precondition: output already on")
	}
	// Leave ~0.8 s after each KO before the next command: a second KO sent
	// ~0.5 s after the first was observed to be ignored.
	hwSend(t, d, protocol.OutputToggle(), 800*time.Millisecond)
	if st := hwStatusRaw(t, d); !st.OutputOn {
		t.Errorf("KO: output_on = false, want true")
	}
	hwSend(t, d, protocol.OutputToggle(), 800*time.Millisecond)
	if st := hwStatusRaw(t, d); st.OutputOn {
		t.Errorf("KO: output_on = true after second toggle, want false")
	}
	t.Log("KO toggle verified; restored safe settings and output off")
}

// TestHardwarePSPEEP sends EEP after configuring safe settings with the output
// off. It changes the unit's saved startup settings, so it is opt-in. NVRAM
// recall needs a power cycle of the supply and is not verified here.
func TestHardwarePSPEEP(t *testing.T) {
	if os.Getenv("HWLAB_PSP_TEST_EEP") != "1" {
		t.Skip("set HWLAB_PSP_TEST_EEP=1 to save safe settings to internal memory")
	}
	d, _ := hwRawDevice(t)
	hwSend(t, d, protocol.OutputOff(), outputOffSettle)
	hwSend(t, d, protocol.SetVoltageLimit(5), 200*time.Millisecond)
	hwSend(t, d, protocol.SetPowerLimit(1), 200*time.Millisecond)
	hwSend(t, d, protocol.SetCurrentLimit(100), 200*time.Millisecond)
	hwSend(t, d, protocol.SetVoltage(5000), 200*time.Millisecond)
	hwSend(t, d, protocol.SaveSettings(), 500*time.Millisecond)
	st := hwStatusRaw(t, d)
	t.Logf("after EEP: %+v", st)
	if st.OutputOn || st.VoltageLimitV != 5 || st.PowerLimitW != 1 {
		t.Errorf("unexpected state after EEP: %+v", st)
	}
	hwExpectFloat(t, "post-EEP current_limit_a", st.CurrentLimitA, 0.1, 0.001)
	t.Log("EEP accepted; two manual power cycles retained post-EEP live settings instead of the saved values, so recall is not demonstrated")
}
