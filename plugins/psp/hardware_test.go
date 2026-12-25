//go:build hardware

package psp

import (
	"context"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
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
