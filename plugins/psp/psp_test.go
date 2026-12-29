package psp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/faronov/hwlab/pkg/api/pluginv1"
	"github.com/faronov/hwlab/pkg/pluginsdk"
	"github.com/faronov/hwlab/plugins/psp/protocol"
	"github.com/faronov/hwlab/plugins/uart"
)

func newTestPlugin(f *fakePSP) *Plugin {
	entry := Entry{ID: "psu", Source: "fake", Fake: true, Baud: 2400}
	return NewWith(
		func() ([]Entry, error) { return []Entry{entry}, nil },
		func(Entry, string, int) (Port, error) { return f, nil },
	)
}

func invoke(t *testing.T, p *Plugin, dev, method string, args map[string]any) (map[string]any, error) {
	t.Helper()
	req := &pluginv1.InvokeRequest{DeviceId: dev, Capability: pluginv1.CapPowerSource, Method: method}
	if args != nil {
		st, err := structpb.NewStruct(args)
		if err != nil {
			t.Fatal(err)
		}
		req.Args = st
	}
	resp, err := p.Invoke(context.Background(), req)
	if err != nil {
		checkResultUnknownFirst(t, err)
		return nil, err
	}
	return resp.GetResult().AsMap(), nil
}

// checkResultUnknownFirst fails when an error carries the unknown-outcome
// marker anywhere but at the start of its status message: the core
// recognises it only there.
func checkResultUnknownFirst(t *testing.T, err error) {
	t.Helper()
	if msg := status.Convert(err).Message(); strings.Contains(msg, ResultUnknown) && !strings.HasPrefix(msg, ResultUnknown) {
		t.Errorf("%s is not at the start of the status message: %q", ResultUnknown, msg)
	}
}

func mustInvoke(t *testing.T, p *Plugin, dev, method string, args map[string]any) map[string]any {
	t.Helper()
	res, err := invoke(t, p, dev, method, args)
	if err != nil {
		t.Fatalf("%s(%v): %v", method, args, err)
	}
	return res
}

func TestInfo(t *testing.T) {
	info := New().Info()
	if info.GetId() != "psp" {
		t.Fatalf("id = %q", info.GetId())
	}
	if len(info.GetCapabilities()) != 1 || info.GetCapabilities()[0].GetId() != pluginv1.CapPowerSource {
		t.Fatalf("capabilities = %+v", info.GetCapabilities())
	}
	if got := info.GetDangerousConfigKeys(); !reflect.DeepEqual(got, []string{"dtr", "off_on_close"}) {
		t.Errorf("dangerous config keys = %v", got)
	}
	seen := map[string]*pluginv1.MethodSpec{}
	for _, m := range info.GetMethods() {
		if m.GetCapability() != pluginv1.CapPowerSource {
			t.Errorf("method %s on capability %s", m.GetName(), m.GetCapability())
		}
		if !json.Valid([]byte(m.GetArgsSchemaJson())) {
			t.Errorf("%s: invalid args schema JSON %q", m.GetName(), m.GetArgsSchemaJson())
		}
		seen[m.GetName()] = m
	}
	for _, name := range []string{"status", "set_voltage", "set_voltage_limit", "set_current_limit", "set_power_limit", "set_output"} {
		if seen[name] == nil {
			t.Errorf("missing method %s", name)
		}
	}
	if seen["status"].GetDanger() != pluginv1.Danger_DANGER_SAFE {
		t.Errorf("status danger = %v", seen["status"].GetDanger())
	}
	for _, name := range []string{"set_voltage", "set_voltage_limit", "set_current_limit", "set_power_limit", "set_output"} {
		if seen[name].GetDanger() != pluginv1.Danger_DANGER_CONFIRM {
			t.Errorf("%s danger = %v, want CONFIRM", name, seen[name].GetDanger())
		}
	}
}

func TestParseHosts(t *testing.T) {
	got, err := parseHosts(" psu=/dev/ttyUSB0, bench=/dev/ttyUSB1@9600 , x=/dev/tty2@nope")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("entries = %+v", got)
	}
	if got[0].ID != "psu" || got[0].Path != "/dev/ttyUSB0" || got[0].Baud != 2400 || got[0].Model != "" || got[0].Source != "env" {
		t.Errorf("entry 0 = %+v", got[0])
	}
	if got[1].ID != "bench" || got[1].Path != "/dev/ttyUSB1" || got[1].Baud != 9600 {
		t.Errorf("entry 1 = %+v", got[1])
	}
	// "@" without a numeric suffix is part of the path.
	if got[2].ID != "x" || got[2].Path != "/dev/tty2@nope" || got[2].Baud != 2400 {
		t.Errorf("entry 2 = %+v", got[2])
	}

	// The model is a bare token after the entry.
	got, err = parseHosts("psu=/dev/ttyUSB0@2400,psp-603, aux=/dev/ttyUSB1,PSP-405, def=/dev/ttyUSB2")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("model entries = %+v", got)
	}
	if got[0].ID != "psu" || got[0].Path != "/dev/ttyUSB0" || got[0].Baud != 2400 || got[0].Model != "psp-603" {
		t.Errorf("model entry 0 = %+v", got[0])
	}
	if got[1].ID != "aux" || got[1].Path != "/dev/ttyUSB1" || got[1].Baud != 2400 || got[1].Model != "psp-405" {
		t.Errorf("model entry 1 = %+v", got[1])
	}
	if got[2].ID != "def" || got[2].Path != "/dev/ttyUSB2" || got[2].Model != "" {
		t.Errorf("default entry = %+v", got[2])
	}
	if _, err := parseHosts("psu=/dev/ttyUSB0@2400,psp-999"); err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Errorf("unknown model err = %v", err)
	}

	// Colons belong to the port path: udev by-path names contain several.
	const byPath = "/dev/serial/by-path/pci-0000:00:14.0-usb-0:2:1.0-port0"
	got, err = parseHosts("psu=" + byPath + ", lab=" + byPath + "x@9600,psp-603")
	if err != nil {
		t.Fatalf("by-path entries: %v", err)
	}
	if len(got) != 2 || got[0].Path != byPath || got[0].Baud != 2400 || got[0].Model != "" ||
		got[1].Path != byPath+"x" || got[1].Baud != 9600 || got[1].Model != "psp-603" {
		t.Errorf("by-path entries = %+v", got)
	}

	// Malformed entries are reported instead of silently disappearing.
	got, err = parseHosts("psu=/dev/ttyUSB0, bad=, =x, noeq, x=/dev/tty2, y=/dev/tty3@0, z=/dev/tty4@20000000")
	if err == nil {
		t.Fatal("malformed entries were silently skipped")
	}
	for _, want := range []string{"bad=", "=x", "noeq", "/dev/tty3@0", "/dev/tty4@20000000"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if n := len(got); n != 2 {
		t.Errorf("valid entries retained = %d (%+v), want 2", n, got)
	}
}

func TestParseOptions(t *testing.T) {
	base := defaultOptions(Entry{ID: "psu", Path: "/dev/ttyUSB0", Baud: 2400, Source: "env"})
	o, err := parseOptions(base, map[string]any{
		"model": "PSP-603", "baud": 9600.0, "timeout_ms": 500.0, "port": "/dev/ttyUSB0", "dtr": false, "off_on_close": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.model != "PSP-603" || o.profile.MaxCurrentMA != 3500 || o.profile.SetVoltageStepMV != 20 ||
		o.baud != 9600 || o.timeout != 500*time.Millisecond || o.path != "/dev/ttyUSB0" || o.dtr || !o.offOnClose {
		t.Errorf("options = %+v", o)
	}
	if o2, err := parseOptions(base, map[string]any{"path": "/dev/ttyUSB0", "port": "/dev/ttyUSB0"}); err != nil || o2.path != "/dev/ttyUSB0" {
		t.Errorf("same path/port: %+v %v", o2, err)
	}
	dir := t.TempDir()
	realPort := filepath.Join(dir, "ttyUSB0")
	if err := os.WriteFile(realPort, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "ttyAlias")
	if err := os.Symlink(realPort, alias); err != nil {
		t.Fatal(err)
	}
	aliasBase := defaultOptions(Entry{ID: "psu", Path: realPort, Baud: 2400, Source: "env"})
	if o3, err := parseOptions(aliasBase, map[string]any{"port": alias}); err != nil || o3.path != alias {
		t.Errorf("same port via symlink: %+v %v", o3, err)
	}
	fake := defaultOptions(Entry{ID: FakeID, Source: "fake", Fake: true, Baud: 2400})
	if _, err := parseOptions(fake, map[string]any{"path": "/dev/ttyUSB0"}); err == nil {
		t.Error("fake entry accepted a serial path override")
	}
	modelBase := defaultOptions(Entry{ID: "psu", Path: "/dev/ttyUSB0", Baud: 2400, Model: "psp-603", Source: "env"})
	if o4, err := parseOptions(modelBase, nil); err != nil || o4.model != "PSP-603" || o4.profile.MaxVoltageMV != 60000 {
		t.Errorf("entry model not used by default: %+v %v", o4, err)
	}
	bad := []map[string]any{
		{"model": "psp-999"}, {"model": 3.0}, {"baud": 0.0}, {"baud": 1.5}, {"timeout_ms": 0.0},
		{"timeout_ms": 60001.0}, {"path": ""}, {"path": "/dev/a", "port": "/dev/b"}, {"dtr": "yes"},
		{"off_on_close": 1.0}, {"typo": true}, {"path": "/dev/ttyUSB1"}, {"port": "/dev/ttyUSB1"},
	}
	for _, cfg := range bad {
		if _, err := parseOptions(base, cfg); err == nil {
			t.Errorf("parseOptions(%v) accepted", cfg)
		}
	}
}

func TestDuplicatePortsRefused(t *testing.T) {
	if _, err := parseHosts("a=/dev/ttyUSB0,b=/dev/ttyUSB0"); err == nil || !strings.Contains(err.Error(), "both use port") {
		t.Errorf("parseHosts duplicate err = %v", err)
	}
	dir := t.TempDir()
	port := filepath.Join(dir, "ttyUSB0")
	alias := filepath.Join(dir, "ttyAlias")
	if err := os.WriteFile(port, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(port, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := parseHosts("a=" + port + ",b=" + alias); err == nil || !strings.Contains(err.Error(), "both use port") {
		t.Errorf("parseHosts symlink duplicate err = %v", err)
	}

	entries := []Entry{
		{ID: "a", Path: "/dev/psp-a", Baud: 2400, Source: "env"},
		{ID: "b", Path: "/dev/psp-a", Baud: 2400, Source: "env"},
	}
	opened := false
	p := NewWith(
		func() ([]Entry, error) { return entries, nil },
		func(Entry, string, int) (Port, error) { opened = true; return newFakePSP(), nil },
	)
	ctx := context.Background()
	if _, err := p.ListDevices(ctx); err == nil || !strings.Contains(err.Error(), "both use port") {
		t.Errorf("ListDevices duplicate err = %v", err)
	}
	if err := p.OpenDevice(ctx, "a", nil); status.Code(err) != codes.FailedPrecondition || opened {
		t.Errorf("OpenDevice duplicate err = %v opened=%v", err, opened)
	}
	if _, err := invoke(t, p, "a", "status", nil); status.Code(err) != codes.FailedPrecondition || opened {
		t.Errorf("transient invoke duplicate err = %v opened=%v", err, opened)
	}
}

func TestConfigPortMustMatchSelectedEntry(t *testing.T) {
	entries := []Entry{
		{ID: "a", Path: "/dev/psp-a", Baud: 2400, Source: "env"},
		{ID: "b", Path: "/dev/psp-b", Baud: 2400, Source: "env"},
	}
	openedPath := ""
	p := NewWith(
		func() ([]Entry, error) { return entries, nil },
		func(_ Entry, path string, _ int) (Port, error) {
			openedPath = path
			return newFakePSP(), nil
		},
	)
	ctx := context.Background()
	for _, cfg := range []map[string]any{{"path": "/dev/psp-b"}, {"port": "/dev/psp-b"}} {
		err := p.OpenDevice(ctx, "a", cfg)
		if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "does not match") {
			t.Errorf("OpenDevice(a, %v) err = %v, want InvalidArgument mismatch", cfg, err)
		}
		if openedPath != "" {
			t.Errorf("mismatched config opened %q", openedPath)
		}
	}
	if err := p.OpenDevice(ctx, "a", map[string]any{"port": "/dev/psp-a"}); err != nil {
		t.Fatalf("matching port: %v", err)
	}
	if openedPath != "/dev/psp-a" {
		t.Errorf("opened path = %q, want /dev/psp-a", openedPath)
	}
	_ = p.CloseDevice(ctx, "a")
}

func TestPrepareConfig(t *testing.T) {
	entry := Entry{ID: "psu", Path: "/dev/ttyUSB0", Baud: 2400, Source: "env"}
	touched := false
	p := NewWith(
		func() ([]Entry, error) { return []Entry{entry}, nil },
		func(Entry, string, int) (Port, error) {
			touched = true
			return nil, errors.New("PrepareConfig must not open the port")
		},
	)
	ctx := context.Background()
	pc, err := p.PrepareConfig(ctx, "psu", map[string]any{
		"model": "psp-603", "baud": 9600.0, "dtr": false, "off_on_close": true,
	}, pluginv1.ConfigUse_CONFIG_USE_CONTROL)
	if err != nil {
		t.Fatal(err)
	}
	if touched {
		t.Fatal("PrepareConfig opened the port")
	}
	wantCfg := map[string]any{
		"model": "psp-603", "baud": 9600.0, "timeout_ms": 2000.0,
		"dtr": false, "off_on_close": true, "port": "/dev/ttyUSB0",
	}
	if !reflect.DeepEqual(pc.Config, wantCfg) {
		t.Errorf("effective config = %#v, want %#v", pc.Config, wantCfg)
	}
	if len(pc.Dangers) != 2 || pc.Dangers[0].GetKey() != "dtr" || pc.Dangers[1].GetKey() != "off_on_close" ||
		!strings.Contains(pc.Dangers[0].GetDescription(), "deasserts DTR") ||
		!strings.Contains(pc.Dangers[1].GetDescription(), "KOD") {
		t.Errorf("dangers = %+v", pc.Dangers)
	}
	again, err := p.PrepareConfig(ctx, "psu", pc.Config, pluginv1.ConfigUse_CONFIG_USE_CONTROL)
	if err != nil || !reflect.DeepEqual(again.Config, pc.Config) || len(again.Dangers) != len(pc.Dangers) ||
		again.Dangers[0].GetDescription() != pc.Dangers[0].GetDescription() ||
		again.Dangers[1].GetDescription() != pc.Dangers[1].GetDescription() {
		t.Errorf("reprepare = %+v, %v; want same as %+v", again, err, pc)
	}

	defaults, err := p.PrepareConfig(ctx, "psu", nil, pluginv1.ConfigUse_CONFIG_USE_CONTROL)
	if err != nil {
		t.Fatal(err)
	}
	if defaults.Config["model"] != "psp-2010" || defaults.Config["baud"] != 2400.0 ||
		defaults.Config["dtr"] != true || defaults.Config["off_on_close"] != false {
		t.Errorf("default effective config = %#v", defaults.Config)
	}
	if len(defaults.Dangers) != 0 {
		t.Errorf("default dangers = %+v, want none", defaults.Dangers)
	}
	defaultAgain, err := p.PrepareConfig(ctx, "psu", defaults.Config, pluginv1.ConfigUse_CONFIG_USE_CONTROL)
	if err != nil || !reflect.DeepEqual(defaultAgain.Config, defaults.Config) || len(defaultAgain.Dangers) != 0 {
		t.Errorf("default reprepare = %+v, %v", defaultAgain, err)
	}

	// PTY and synthetic entries have no DTR ioctl/hardware, so deasserting
	// DTR adds no danger description there (the declared key still applies if
	// set explicitly).
	ptyEntry := Entry{ID: "pty", Path: "/dev/pts/42", Baud: 2400, Source: "env"}
	pp := NewWith(func() ([]Entry, error) { return []Entry{ptyEntry}, nil }, p.open)
	if ptyPC, err := pp.PrepareConfig(ctx, "pty", map[string]any{"dtr": false}, pluginv1.ConfigUse_CONFIG_USE_CONTROL); err != nil || len(ptyPC.Dangers) != 0 {
		t.Errorf("pty dtr:false dangers = %+v, %v; want none", ptyPC, err)
	}
	fakeEntry := Entry{ID: FakeID, Model: "psp-2010", Source: "fake", Fake: true, Baud: 2400}
	pf := NewWith(func() ([]Entry, error) { return []Entry{fakeEntry}, nil }, p.open)
	if fakePC, err := pf.PrepareConfig(ctx, FakeID, map[string]any{"dtr": false}, pluginv1.ConfigUse_CONFIG_USE_CONTROL); err != nil || len(fakePC.Dangers) != 0 {
		t.Errorf("fake dtr:false dangers = %+v, %v; want none", fakePC, err)
	}

	for _, cfg := range []map[string]any{
		{"model": "psp-999"}, {"dtr": "no"}, {"off_on_close": 1.0}, {"port": "/dev/ttyUSB1"}, {"extra": true},
	} {
		if _, err := p.PrepareConfig(ctx, "psu", cfg, pluginv1.ConfigUse_CONFIG_USE_CONTROL); status.Code(err) != codes.InvalidArgument {
			t.Errorf("PrepareConfig(%v) err = %v, want InvalidArgument", cfg, err)
		}
	}
	if _, err := p.PrepareConfig(ctx, "missing", nil, pluginv1.ConfigUse_CONFIG_USE_CONTROL); status.Code(err) != codes.NotFound {
		t.Errorf("PrepareConfig(missing) err = %v, want NotFound", err)
	}
}

func TestDTRAppliedDuringOpen(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	oldOpen := openSerial
	t.Cleanup(func() { openSerial = oldOpen })
	var modes []*bool
	var ports []*scriptedPort
	openSerial = func(path string, mode uart.Mode) (Port, error) {
		var dtr *bool
		if mode.DTR != nil {
			v := *mode.DTR
			dtr = &v
		}
		modes = append(modes, dtr)
		sp := &scriptedPort{
			dtr:        dtr != nil && *dtr,
			setDTRFail: errors.New("SetDTR must not be called after open"),
			reply: func(cmd string) string {
				if cmd == "L" {
					return good
				}
				return ""
			},
		}
		ports = append(ports, sp)
		return sp, nil
	}
	entry := Entry{ID: "psu", Path: "/dev/ttyUSB0", Baud: 2400, Source: "env"}
	p := NewWith(func() ([]Entry, error) { return []Entry{entry}, nil }, defaultOpen)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", map[string]any{"dtr": false}); err != nil {
		t.Fatalf("open dtr:false: %v", err)
	}
	if len(modes) != 1 || modes[0] == nil || *modes[0] || ports[0].dtr {
		t.Errorf("open dtr:false modes=%v port.dtr=%v, want DTR false during open", modes, ports[0].dtr)
	}
	if err := p.CloseDevice(ctx, "psu"); err != nil {
		t.Fatal(err)
	}
	if err := p.OpenDevice(ctx, "psu", nil); err != nil {
		t.Fatalf("open default dtr: %v", err)
	}
	if len(modes) != 2 || modes[1] == nil || !*modes[1] || !ports[1].dtr {
		t.Errorf("open default modes=%v port.dtr=%v, want DTR true during open", modes, ports[1].dtr)
	}
	if err := p.CloseDevice(ctx, "psu"); err != nil {
		t.Fatal(err)
	}

	ptyEntry := Entry{ID: "pty", Path: "/dev/pts/42", Baud: 2400, Source: "env"}
	pp := NewWith(func() ([]Entry, error) { return []Entry{ptyEntry}, nil }, defaultOpen)
	if err := pp.OpenDevice(ctx, "pty", map[string]any{"dtr": false}); err != nil {
		t.Fatalf("open pty: %v", err)
	}
	if len(modes) != 3 || modes[2] != nil {
		t.Errorf("pty open mode DTR = %v, want unset (PTYs have no modem lines)", modes[2])
	}
	_ = pp.CloseDevice(ctx, "pty")
}

func TestOpenProbeAndDTR(t *testing.T) {
	f := newFakePSP()
	p := newTestPlugin(f)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", nil); err != nil {
		t.Fatal(err)
	}
	if !f.dtr {
		t.Error("DTR was not asserted")
	}
	if f.commandCount == 0 {
		t.Error("no probe command sent")
	}
	devs, err := p.ListDevices(ctx)
	if err != nil || len(devs) != 1 || devs[0].GetId() != "psu" || !pluginv1.HasCapability(devs[0].GetCapabilities(), pluginv1.CapPowerSource) {
		t.Fatalf("devices = %+v, %v", devs, err)
	}
	if err := p.CloseDevice(ctx, "psu"); err != nil {
		t.Fatal(err)
	}
	if err := p.CloseDevice(ctx, "psu"); err != nil {
		t.Errorf("second close: %v", err)
	}
}

func TestDeviceStatusAndSetpoints(t *testing.T) {
	f := newFakePSP()
	p := newTestPlugin(f)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.CloseDevice(ctx, "psu") }()

	res := mustInvoke(t, p, "psu", "status", nil)
	if res["voltage_v"] != 0.0 || res["power_limit_w"] != 199.0 || res["current_limit_a"] != 9.99 || res["output_on"] != false {
		t.Errorf("status = %#v", res)
	}
	if s, _ := res["raw"].(string); !strings.HasPrefix(s, "V00.00") || !strings.Contains(s, "F") {
		t.Errorf("raw reply = %q", s)
	}
	if _, ok := res["raw_flags"]; !ok {
		t.Errorf("status lacks raw_flags: %#v", res)
	}

	res = mustInvoke(t, p, "psu", "set_voltage", map[string]any{"mv": 3300.0})
	if res["mv"] != 3300.0 || f.voltageMV != 3300 {
		t.Errorf("set_voltage result = %#v, state %d", res, f.voltageMV)
	}
	st := res["status"].(map[string]any)
	if st["voltage_v"] != 3.3 {
		t.Errorf("voltage readback with output off = %v, want 3.3 (clamped setpoint)", st["voltage_v"])
	}

	res = mustInvoke(t, p, "psu", "set_voltage_limit", map[string]any{"v": 12.0})
	if f.voltageLimit != 12 || res["v"] != 12.0 {
		t.Errorf("set_voltage_limit = %#v, state %d", res, f.voltageLimit)
	}

	res = mustInvoke(t, p, "psu", "set_current_limit", map[string]any{"ma": 1500.0})
	if f.currentMA != 1500 || res["ma"] != 1500.0 {
		t.Errorf("set_current_limit = %#v, state %d", res, f.currentMA)
	}
	st = res["status"].(map[string]any)
	if st["current_limit_a"] != 1.5 {
		t.Errorf("current limit readback = %v", st["current_limit_a"])
	}

	res = mustInvoke(t, p, "psu", "set_power_limit", map[string]any{"w": 50.0})
	if f.powerW != 50 || res["w"] != 50.0 {
		t.Errorf("set_power_limit = %#v, state %d", res, f.powerW)
	}

	res = mustInvoke(t, p, "psu", "set_output", map[string]any{"on": true})
	if !f.outputOn || res["on"] != true {
		t.Errorf("set_output on = %#v, state %v", res, f.outputOn)
	}
	st = res["status"].(map[string]any)
	if st["output_on"] != true || st["voltage_v"] != 3.3 {
		t.Errorf("status after output on = %#v", st)
	}

	res = mustInvoke(t, p, "psu", "set_output", map[string]any{"on": false})
	if f.outputOn || res["on"] != false {
		t.Errorf("set_output off = %#v, state %v", res, f.outputOn)
	}
}

func TestValidationErrors(t *testing.T) {
	f := newFakePSP()
	p := newTestPlugin(f)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.CloseDevice(ctx, "psu") }()

	cases := []struct {
		method string
		args   map[string]any
		code   codes.Code
	}{
		{"set_voltage", nil, codes.InvalidArgument},
		{"set_voltage", map[string]any{"mv": 3300.5}, codes.InvalidArgument},
		{"set_voltage", map[string]any{"mv": -10.0}, codes.InvalidArgument},
		{"set_voltage", map[string]any{"mv": 20010.0}, codes.InvalidArgument},
		{"set_voltage", map[string]any{"mv": 3305.0}, codes.InvalidArgument},
		{"set_voltage_limit", map[string]any{"v": 21.0}, codes.InvalidArgument},
		{"set_current_limit", map[string]any{"ma": 10010.0}, codes.InvalidArgument},
		{"set_current_limit", map[string]any{"ma": 1005.0}, codes.InvalidArgument},
		{"set_power_limit", map[string]any{"w": 201.0}, codes.InvalidArgument},
		{"set_power_limit", map[string]any{"w": 50.5}, codes.InvalidArgument},
		{"set_output", map[string]any{"on": "yes"}, codes.InvalidArgument},
		{"set_output", nil, codes.InvalidArgument},
		{"set_nothing", nil, codes.Unimplemented},
	}
	for _, c := range cases {
		_, err := invoke(t, p, "psu", c.method, c.args)
		if status.Code(err) != c.code {
			t.Errorf("%s(%v): code %v, err %v; want %v", c.method, c.args, status.Code(err), err, c.code)
		}
	}
	// Nothing above may have reached the output.
	if f.outputOn || f.voltageMV != 0 || f.currentMA != 9990 || f.powerW != 199 || f.voltageLimit != 20 {
		t.Errorf("state changed after rejected args: %+v", f)
	}
}

func TestModelLimitsAndResolutions(t *testing.T) {
	f := newFakePSP()
	prof, ok := protocol.ProfileFor("psp-603")
	if !ok {
		t.Fatal("missing psp-603 profile")
	}
	f.profile = prof
	f.voltageLimit = prof.MaxVoltageLimitV
	f.currentMA = fakeMaxCurrentMA(prof)
	f.powerW = f.clampPowerTarget(prof.MaxPowerW)
	p := newTestPlugin(f)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", map[string]any{"model": "psp-603"}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.CloseDevice(ctx, "psu") }()
	if _, err := invoke(t, p, "psu", "set_current_limit", map[string]any{"ma": 3510.0}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("psp-603 accepted 3.51 A: %v", err)
	}
	if _, err := invoke(t, p, "psu", "set_current_limit", map[string]any{"ma": 3500.0}); err != nil {
		t.Errorf("psp-603 rejected 3.50 A: %v", err)
	}
	// PSP-603 output voltage resolution is 20 mV: 10 mV must be rejected.
	if _, err := invoke(t, p, "psu", "set_voltage", map[string]any{"mv": 5010.0}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("psp-603 accepted 5010 mV (off 20 mV grid): %v", err)
	}
	if _, err := invoke(t, p, "psu", "set_voltage", map[string]any{"mv": 5020.0}); err != nil {
		t.Errorf("psp-603 rejected 5020 mV: %v", err)
	}
	if _, err := invoke(t, p, "psu", "set_voltage", map[string]any{"mv": 60000.0}); err != nil {
		t.Errorf("psp-603 rejected 60 V: %v", err)
	}
	if _, err := invoke(t, p, "psu", "set_voltage", map[string]any{"mv": 60020.0}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("psp-603 accepted 60020 mV: %v", err)
	}
}

func TestEntryModelUsedForDirectInvokes(t *testing.T) {
	prof, ok := protocol.ProfileFor("psp-603")
	if !ok {
		t.Fatal("missing psp-603 profile")
	}
	entry := Entry{ID: "psu", Path: "/dev/fake", Baud: 2400, Model: "psp-603", Source: "env"}
	p := NewWith(
		func() ([]Entry, error) { return []Entry{entry}, nil },
		func(Entry, string, int) (Port, error) {
			f := newFakePSP()
			f.profile = prof
			f.voltageLimit = prof.MaxVoltageLimitV
			f.currentMA = fakeMaxCurrentMA(prof)
			f.powerW = f.clampPowerTarget(prof.MaxPowerW)
			return f, nil
		},
	)
	// Direct invokes (the CLI/MCP path) must take the model from the entry.
	if _, err := invoke(t, p, "psu", "set_voltage", map[string]any{"mv": 60020.0}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("psp-603 entry accepted 60020 mV: %v", err)
	}
	if _, err := invoke(t, p, "psu", "set_voltage", map[string]any{"mv": 60000.0}); err != nil {
		t.Errorf("psp-603 entry rejected 60 V: %v", err)
	}
	if _, err := invoke(t, p, "psu", "set_current_limit", map[string]any{"ma": 3510.0}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("psp-603 entry accepted 3.51 A: %v", err)
	}
	if _, err := invoke(t, p, "psu", "set_current_limit", map[string]any{"ma": 3500.0}); err != nil {
		t.Errorf("psp-603 entry rejected 3.50 A: %v", err)
	}
}

func TestEntryModelUnknownRefused(t *testing.T) {
	entry := Entry{ID: "psu", Path: "/dev/psp", Baud: 2400, Model: "psp-999", Source: "env"}
	p := NewWith(func() ([]Entry, error) { return []Entry{entry}, nil }, func(Entry, string, int) (Port, error) {
		t.Fatal("unknown model opened a port")
		return nil, nil
	})
	if _, err := p.ListDevices(context.Background()); err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Errorf("ListDevices unknown model err = %v", err)
	}
	if err := p.OpenDevice(context.Background(), "psu", nil); err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Errorf("OpenDevice unknown model err = %v", err)
	}
}

func TestSetVoltageConfirmsReadback(t *testing.T) {
	// While output is on, set_voltage is allowed but only reports success
	// when V readback matches the requested setpoint.
	f := newFakePSP()
	p := newTestPlugin(f)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", nil); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, p, "psu", "set_output", map[string]any{"on": true})
	res := mustInvoke(t, p, "psu", "set_voltage", map[string]any{"mv": 3300.0})
	st := res["status"].(map[string]any)
	if st["output_on"] != true || st["voltage_v"] != 3.3 {
		t.Errorf("set_voltage while on status = %#v, want output_on=true voltage_v=3.3", st)
	}
	f.mu.Lock()
	v, on := f.voltageMV, f.outputOn
	f.mu.Unlock()
	if v != 3300 || !on {
		t.Errorf("state after set_voltage while on: voltage=%d on=%v, want 3300/true", v, on)
	}
	mustInvoke(t, p, "psu", "set_output", map[string]any{"on": false})
	_ = p.CloseDevice(ctx, "psu")

	// A dropped SV while output is on leaves the old output readback, which
	// must end as not confirmed rather than success at the old voltage.
	spOn := &scriptedPort{reply: func(cmd string) string {
		if cmd == "L" {
			return "V12.00A0.000W000.0U20I0.50P006F100010\r\n"
		}
		return ""
	}}
	pOn := pluginWithPort(spOn)
	if err := pOn.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	_, err := invoke(t, pOn, "psu", "set_voltage", map[string]any{"mv": 3300.0})
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "not confirmed") {
		t.Errorf("dropped SV while on err = %v, want Unavailable not confirmed", err)
	}
	_ = pOn.CloseDevice(ctx, "psu")

	// A setpoint above the voltage limit would be clamped in off-state
	// readback, so it cannot be confirmed; refuse it before sending SV.
	f2 := newFakePSP()
	p2 := newTestPlugin(f2)
	if err := p2.OpenDevice(ctx, "psu", nil); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, p2, "psu", "set_voltage_limit", map[string]any{"v": 5.0})
	_, err = invoke(t, p2, "psu", "set_voltage", map[string]any{"mv": 6000.0})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "not confirmed") {
		t.Errorf("set_voltage above limit err = %v, want FailedPrecondition not confirmed", err)
	}
	f2.mu.Lock()
	v2 := f2.voltageMV
	f2.mu.Unlock()
	if v2 != 0 {
		t.Errorf("voltage after refused above-limit set_voltage = %d, want 0", v2)
	}
	_ = p2.CloseDevice(ctx, "psu")

	// A dropped SV leaves off-state readback stale: retries must end in a
	// not-confirmed error, never success on the old value.
	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd == "L" {
			return "V03.30A0.000W000.0U20I0.10P002F000010\r\n"
		}
		return ""
	}}
	p3 := pluginWithPort(sp)
	if err := p3.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	_, err = invoke(t, p3, "psu", "set_voltage", map[string]any{"mv": 5000.0})
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "not confirmed") {
		t.Errorf("dropped SV err = %v, want Unavailable not confirmed", err)
	}
	_ = p3.CloseDevice(ctx, "psu")
}

func TestSetVoltageAtLimitWithOutputOff(t *testing.T) {
	ctx := context.Background()

	// Old setpoint 12 V under a 5 V limit reads back 5.00 with the output
	// off, exactly as 5 V would: set_voltage 5000 cannot be confirmed and
	// must be refused before SV is sent.
	f := newFakePSP()
	p := newTestPlugin(f)
	if err := p.OpenDevice(ctx, "psu", nil); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, p, "psu", "set_voltage", map[string]any{"mv": 12000.0})
	mustInvoke(t, p, "psu", "set_voltage_limit", map[string]any{"v": 5.0})
	_, err := invoke(t, p, "psu", "set_voltage", map[string]any{"mv": 5000.0})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "not confirmed") {
		t.Errorf("set_voltage at limit with readback at limit err = %v, want FailedPrecondition not confirmed", err)
	}
	f.mu.Lock()
	v := f.voltageMV
	f.mu.Unlock()
	if v != 12000 {
		t.Errorf("setpoint after refused set_voltage = %d mV, want 12000 (no SV sent)", v)
	}
	// The documented way out: set the voltage under a higher limit, then
	// lower the limit.
	mustInvoke(t, p, "psu", "set_voltage_limit", map[string]any{"v": 6.0})
	mustInvoke(t, p, "psu", "set_voltage", map[string]any{"mv": 5000.0})
	mustInvoke(t, p, "psu", "set_voltage_limit", map[string]any{"v": 5.0})
	f.mu.Lock()
	v = f.voltageMV
	f.mu.Unlock()
	if v != 5000 {
		t.Errorf("setpoint after raise/set/lower = %d mV, want 5000", v)
	}
	_ = p.CloseDevice(ctx, "psu")

	// A scripted supply at V05.00 U05 must not see SV at all.
	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd == "L" {
			return "V05.00A0.000W000.0U05I0.10P001F000010\r\n"
		}
		return ""
	}}
	ps := pluginWithPort(sp)
	if err := ps.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke(t, ps, "psu", "set_voltage", map[string]any{"mv": 5000.0}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("scripted set_voltage at limit err = %v, want FailedPrecondition", err)
	}
	sp.mu.Lock()
	writes := append([]string(nil), sp.writes...)
	sp.mu.Unlock()
	for _, w := range writes {
		if strings.HasPrefix(w, "SV") {
			t.Errorf("writes = %v: SV sent although the setpoint could not be confirmed", writes)
		}
	}
	_ = ps.CloseDevice(ctx, "psu")

	// When the readback is below the limit, a change to the limit is
	// visible, so the request is sent and confirmed as before.
	f2 := newFakePSP()
	p2 := newTestPlugin(f2)
	if err := p2.OpenDevice(ctx, "psu", nil); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, p2, "psu", "set_voltage_limit", map[string]any{"v": 5.0})
	mustInvoke(t, p2, "psu", "set_voltage", map[string]any{"mv": 3300.0})
	res := mustInvoke(t, p2, "psu", "set_voltage", map[string]any{"mv": 5000.0})
	if st := res["status"].(map[string]any); st["voltage_v"] != 5.0 {
		t.Errorf("set_voltage to limit from 3.3 V status = %#v, want voltage_v=5", st)
	}

	// With the output on, V is the actual output, not a clamped setpoint,
	// so a request at the limit is still allowed.
	mustInvoke(t, p2, "psu", "set_voltage", map[string]any{"mv": 3300.0})
	mustInvoke(t, p2, "psu", "set_output", map[string]any{"on": true})
	mustInvoke(t, p2, "psu", "set_voltage", map[string]any{"mv": 5000.0})
	mustInvoke(t, p2, "psu", "set_voltage", map[string]any{"mv": 5000.0})
	mustInvoke(t, p2, "psu", "set_output", map[string]any{"on": false})
	_ = p2.CloseDevice(ctx, "psu")
}

func TestBlockedWriteIsBounded(t *testing.T) {
	// The serial driver's Write cannot be interrupted, so a write that never
	// returns must not hold the caller (or the 3 s rollback) beyond the
	// exchange timeout, must count as possibly sent, and must leave the port
	// unused afterwards.
	block := func(t *testing.T, cmd string) (func(p []byte) <-chan struct{}, func()) {
		gate := make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(gate) }) }
		t.Cleanup(release)
		return func(p []byte) <-chan struct{} {
			if string(p) == cmd+"\r" {
				return gate
			}
			return nil
		}, release
	}
	const offStatus = "V05.00A0.000W000.0U20I0.10P002F000010\r\n"
	ctx := context.Background()

	t.Run("KOE blocks", func(t *testing.T) {
		gate, _ := block(t, "KOE")
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd == "L" {
				return offStatus
			}
			return ""
		}, writeGate: gate}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 100.0}); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err := invoke(t, p, "psu", "set_output", map[string]any{"on": true})
		if took := time.Since(start); took > time.Second {
			t.Errorf("set_output with a blocked KOE took %s, want about the 100 ms timeout", took)
		}
		if err == nil || !strings.HasPrefix(status.Convert(err).Message(), ResultUnknown) ||
			!strings.Contains(err.Error(), "not written within") || !strings.Contains(err.Error(), "MAY STILL BE ON") {
			t.Errorf("err = %v, want result unknown, not written within, MAY STILL BE ON", err)
		}
		// Nothing more goes to the port: a status call is refused at once.
		_, err = invoke(t, p, "psu", "status", nil)
		if err == nil || strings.Contains(status.Convert(err).Message(), ResultUnknown) || !strings.Contains(err.Error(), "close and reopen") {
			t.Errorf("status after blocked write err = %v, want a plain refusal to reuse the port", err)
		}
		sp.mu.Lock()
		writes := append([]string(nil), sp.writes...)
		sp.mu.Unlock()
		if strings.Join(writes, "|") != "B|L" {
			t.Errorf("writes = %v, want only the open's B and L (KOE still blocked)", writes)
		}
		_ = p.CloseDevice(ctx, "psu")
	})

	t.Run("rollback KOD blocks", func(t *testing.T) {
		gate, _ := block(t, "KOD")
		ls := 0
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd == "L" {
				if ls++; ls == 1 {
					return offStatus // probe
				}
			}
			return "" // the L after KOE is lost
		}, writeGate: gate, quietB: true}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 100.0}); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err := invoke(t, p, "psu", "set_output", map[string]any{"on": true})
		if took := time.Since(start); took > outputRollbackTimeout {
			t.Errorf("failed power-on with a blocked KOD took %s, want under the %s rollback", took, outputRollbackTimeout)
		}
		if err == nil || !strings.Contains(err.Error(), "MAY STILL BE ON") || !strings.Contains(err.Error(), "not written within") {
			t.Errorf("err = %v, want MAY STILL BE ON from the blocked KOD", err)
		}
		_ = p.CloseDevice(ctx, "psu")
	})

	t.Run("released write after timeout", func(t *testing.T) {
		// When the blocked write returns later, the port stays refused for
		// this device: its bytes may have reached the supply out of order.
		// The write closes the port itself; the session's close leaves it.
		gate, release := block(t, "SU 12")
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd == "L" {
				return offStatus
			}
			return ""
		}, writeGate: gate}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 100.0}); err != nil {
			t.Fatal(err)
		}
		_, err := invoke(t, p, "psu", "set_voltage_limit", map[string]any{"v": 12.0})
		if err == nil || !strings.HasPrefix(status.Convert(err).Message(), ResultUnknown) {
			t.Errorf("set_voltage_limit with a blocked SU err = %v, want result unknown", err)
		}
		release()
		waitWritesReturned(t, p, "psu")
		if _, err := invoke(t, p, "psu", "status", nil); err == nil || !strings.Contains(err.Error(), "close and reopen") {
			t.Errorf("status after the late write err = %v, want refusal", err)
		}
		if err := p.CloseDevice(ctx, "psu"); err != nil {
			t.Fatal(err)
		}
		if n := closeCount(sp); n != 1 {
			t.Errorf("port closed %d times, want once, by the returned write", n)
		}
		sp.mu.Lock()
		sp.closed = false // the opener hands out the same scripted port again
		sp.mu.Unlock()
		if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 100.0}); err != nil {
			t.Fatalf("reopen after a blocked write: %v", err)
		}
		if _, err := invoke(t, p, "psu", "status", nil); err != nil {
			t.Errorf("status after reopen: %v", err)
		}
		_ = p.CloseDevice(ctx, "psu")
	})

	t.Run("reopen refused until the write returns", func(t *testing.T) {
		// A write given up on owns the port until it returns: the closed
		// session does not close it, and no new session (explicit or a
		// transient invoke lease) opens the supply in the meantime.
		gate, release := block(t, "KOE")
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd == "L" {
				return offStatus
			}
			return ""
		}, writeGate: gate}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 100.0}); err != nil {
			t.Fatal(err)
		}
		if _, err := invoke(t, p, "psu", "set_output", map[string]any{"on": true}); err == nil {
			t.Fatal("set_output with a blocked KOE succeeded")
		}
		if err := p.CloseDevice(ctx, "psu"); err != nil {
			t.Errorf("close err = %v", err)
		}
		if n := closeCount(sp); n != 0 {
			t.Errorf("port closed %d times while its write was blocked, want 0", n)
		}
		sp.mu.Lock()
		before := len(sp.writes)
		sp.mu.Unlock()
		err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 100.0})
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "has not returned") {
			t.Errorf("reopen while the write is blocked err = %v, want Unavailable, has not returned", err)
		}
		if _, err := invoke(t, p, "psu", "status", nil); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "has not returned") {
			t.Errorf("transient status while the write is blocked err = %v, want Unavailable, has not returned", err)
		}
		sp.mu.Lock()
		after := len(sp.writes)
		sp.mu.Unlock()
		if after != before {
			t.Errorf("refused opens wrote %d commands, want none", after-before)
		}
		release()
		waitWritesReturned(t, p, "psu")
		if n := closeCount(sp); n != 1 {
			t.Errorf("port closed %d times after the write returned, want once, by the write", n)
		}
		sp.mu.Lock()
		sp.closed = false
		sp.mu.Unlock()
		if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 100.0}); err != nil {
			t.Fatalf("reopen after the write returned: %v", err)
		}
		_ = p.CloseDevice(ctx, "psu")
	})

	t.Run("open whose probe write blocks", func(t *testing.T) {
		// The probe resynchronises with B first. When that write blocks, the
		// failed open leaves the port to it, and the supply stays refused.
		gate, release := block(t, "B")
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd == "L" {
				return offStatus
			}
			return ""
		}, writeGate: gate}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 100.0}); err == nil {
			t.Fatal("open with a blocked probe write succeeded")
		}
		if n := closeCount(sp); n != 0 {
			t.Errorf("port closed %d times while the probe write was blocked, want 0", n)
		}
		if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 100.0}); !strings.Contains(fmt.Sprint(err), "has not returned") {
			t.Errorf("second open err = %v, want has not returned", err)
		}
		release()
		waitWritesReturned(t, p, "psu")
		if n := closeCount(sp); n != 1 {
			t.Errorf("port closed %d times after the probe write returned, want once", n)
		}
		sp.mu.Lock()
		sp.closed = false
		sp.mu.Unlock()
		if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 100.0}); err != nil {
			t.Fatalf("open after the probe write returned: %v", err)
		}
		_ = p.CloseDevice(ctx, "psu")
	})
}

// waitWritesReturned waits until no write given up on is pending for id.
func waitWritesReturned(t *testing.T, p *Plugin, id string) {
	t.Helper()
	w := p.writeTracker(id)
	deadline := time.Now().Add(2 * time.Second)
	for w.hanging.Load() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("abandoned write did not return")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestUnknownCapabilityAndDevice(t *testing.T) {
	f := newFakePSP()
	p := newTestPlugin(f)
	_, err := p.Invoke(context.Background(), &pluginv1.InvokeRequest{
		DeviceId: "psu", Capability: pluginv1.CapSerialTransport, Method: "status",
	})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("bad capability: %v", err)
	}
	if _, err := invoke(t, p, "nope", "status", nil); status.Code(err) != codes.NotFound {
		t.Errorf("unknown device: %v", err)
	}
}

func TestOffOnCloseAndTransientOutputPersistence(t *testing.T) {
	// Opening with off_on_close switches the output off on close.
	f := newFakePSP()
	p := newTestPlugin(f)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", map[string]any{"off_on_close": true}); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, p, "psu", "set_output", map[string]any{"on": true})
	if !f.outputOn {
		t.Fatal("output not on")
	}
	if err := p.CloseDevice(ctx, "psu"); err != nil {
		t.Fatal(err)
	}
	if f.outputOn {
		t.Error("off_on_close did not switch the output off")
	}

	// A transient invoke (no prior OpenDevice) leaves the output as requested.
	g := newFakePSP()
	q := newTestPlugin(g)
	if _, err := invoke(t, q, "psu", "set_output", map[string]any{"on": true}); err != nil {
		t.Fatal(err)
	}
	if !g.outputOn {
		t.Error("transient invoke switched the output off")
	}
	if !g.closed {
		t.Error("transient invoke left the port open")
	}

	// A plain open/close also leaves the output alone.
	h := newFakePSP()
	r := newTestPlugin(h)
	if err := r.OpenDevice(ctx, "psu", nil); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, r, "psu", "set_output", map[string]any{"on": true})
	if err := r.CloseDevice(ctx, "psu"); err != nil {
		t.Fatal(err)
	}
	if !h.outputOn {
		t.Error("default close switched the output off")
	}
}

func TestStartCaptureUnsupported(t *testing.T) {
	p := New()
	_, _, err := p.StartCapture(context.Background(), pluginsdk.CaptureRequest{DeviceID: "psu"}, pluginsdk.NewTestSink(1))
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("StartCapture: %v", err)
	}
}

// scriptedPort is a minimal Port for wire-format, malformed and timeout tests.
type scriptedPort struct {
	mu      sync.Mutex
	reply   func(cmd string) string // full reply, including terminator; "" = silence
	buf     []byte
	tx      []byte
	writes  []string
	dtr     bool
	timeout time.Duration
	closed  bool

	maxRead       int   // if >0, Read returns at most this many bytes
	maxWrite      int   // if >0, Write accepts at most this many bytes per call
	closeCount    int   // Close calls
	afterDrainErr error // Read error once tx is empty
	setDTRFail    error // SetDTR error
	resetFail     error // ResetInput error
	writeFail     error // Write error
	readFail      error // Read error while tx is empty (before timeout)
	closeFail     error // Close error
	afterWrite    func(cmd string)
	// writeFailOn can fail one command after consuming n bytes, for partial
	// and zero-byte write tests.
	writeFailOn func(cmd string) (int, error)
	// Every open resynchronises with B before its probe L, so a B that the
	// reply function leaves silent gets "B100". quietB limits that default
	// to the first B (the open's resync), for tests about an unanswered
	// resync query later on.
	quietB bool
	bs     int // B commands written
	// writeGate, when it returns a channel for a write, blocks that Write
	// (outside the lock) until the channel is closed, like a serial write
	// that never returns.
	writeGate func(p []byte) <-chan struct{}
}

func (s *scriptedPort) Write(p []byte) (int, error) {
	if s.writeGate != nil {
		if gate := s.writeGate(p); gate != nil {
			<-gate
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, errors.New("closed")
	}
	if s.writeFail != nil {
		return 0, s.writeFail
	}
	if s.maxWrite > 0 && len(p) > s.maxWrite {
		p = p[:s.maxWrite]
	}
	for _, b := range p {
		if b != '\r' {
			s.buf = append(s.buf, b)
			continue
		}
		cmd := string(s.buf)
		s.buf = s.buf[:0]
		if s.writeFailOn != nil {
			if n, err := s.writeFailOn(cmd); err != nil {
				return n, err
			}
		}
		s.writes = append(s.writes, cmd)
		r := ""
		if s.reply != nil {
			r = s.reply(cmd)
		}
		if cmd == "B" {
			s.bs++
			if r == "" && (!s.quietB || s.bs == 1) {
				r = "B100\r\n"
			}
		}
		s.tx = append(s.tx, r...)
		if s.afterWrite != nil {
			s.afterWrite(cmd)
		}
	}
	return len(p), nil
}

func (s *scriptedPort) Read(p []byte) (int, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, errors.New("closed")
	}
	if len(s.tx) > 0 {
		max := len(p)
		if s.maxRead > 0 && max > s.maxRead {
			max = s.maxRead
		}
		n := copy(p[:max], s.tx)
		s.tx = s.tx[n:]
		s.mu.Unlock()
		return n, nil
	}
	if s.afterDrainErr != nil {
		err := s.afterDrainErr
		s.mu.Unlock()
		return 0, err
	}
	if s.readFail != nil {
		err := s.readFail
		s.mu.Unlock()
		return 0, err
	}
	d := s.timeout
	s.mu.Unlock()
	if d > 0 {
		time.Sleep(d)
	}
	return 0, nil
}

func (s *scriptedPort) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeCount++
	s.closed = true
	return s.closeFail
}
func (s *scriptedPort) SetReadTimeout(d time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timeout = d
	return nil
}
func (s *scriptedPort) SetDTR(on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.setDTRFail != nil {
		return s.setDTRFail
	}
	s.dtr = on
	return nil
}
func (s *scriptedPort) ResetInput() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resetFail != nil {
		return s.resetFail
	}
	s.tx = nil
	return nil
}

func pluginWithPort(sp *scriptedPort) *Plugin {
	entry := Entry{ID: "psu", Source: "fake", Fake: true, Baud: 2400}
	return NewWith(
		func() ([]Entry, error) { return []Entry{entry}, nil },
		func(Entry, string, int) (Port, error) { return sp, nil },
	)
}

func TestCommandsWritten(t *testing.T) {
	outputOn := false
	voltage, voltageLimit, current, power := 5.0, 20.0, 10.0, 200
	sp := &scriptedPort{
		reply: func(cmd string) string {
			if cmd != "L" {
				return ""
			}
			flags := "000010"
			if outputOn {
				flags = "100010"
			}
			v := voltage
			if v > voltageLimit {
				v = voltageLimit
			}
			return fmt.Sprintf("V%05.2fA0.000W000.0U%02dI%.2fP%03dF%s\r\n",
				v, int(voltageLimit), current, power, flags)
		},
		afterWrite: func(cmd string) {
			switch cmd {
			case "KOE":
				outputOn = true
				return
			case "KOD":
				outputOn = false
				return
			}
			fs := strings.Fields(cmd)
			if len(fs) != 2 {
				return
			}
			v, err := strconv.ParseFloat(fs[1], 64)
			if err != nil {
				return
			}
			switch fs[0] {
			case "SV":
				voltage = v
			case "SU":
				voltageLimit = v
			case "SI":
				current = v
			case "SP":
				power = int(math.Round(v))
			}
		},
	}
	p := pluginWithPort(sp)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, p, "psu", "set_voltage", map[string]any{"mv": 3300.0})
	mustInvoke(t, p, "psu", "set_voltage_limit", map[string]any{"v": 12.0})
	mustInvoke(t, p, "psu", "set_current_limit", map[string]any{"ma": 1100.0})
	mustInvoke(t, p, "psu", "set_power_limit", map[string]any{"w": 50.0})
	mustInvoke(t, p, "psu", "set_output", map[string]any{"on": true})
	mustInvoke(t, p, "psu", "set_output", map[string]any{"on": false})
	_ = p.CloseDevice(ctx, "psu")

	sp.mu.Lock()
	got := append([]string(nil), sp.writes...)
	sp.mu.Unlock()
	want := []string{
		"B", "L", // open: resync, probe
		"L", // set_voltage preflight (output off, setpoint <= voltage limit)
		"SV 03.30", "L",
		"SU 12", "L",
		"SI 1.10", "L",
		"SP 050", "L",
		"KOE", "L",
		"KOD", "L",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("writes = %q, want %q", got, want)
	}
	if !sp.dtr {
		t.Error("DTR was not asserted")
	}
}

func TestTerminatorVariantsAndMalformedReply(t *testing.T) {
	statusBodies := []string{
		"V05.00A0.000W000.0U20I10.00P200F001000", // A format, leading zero
		"V5.00A0.000W000.0U20I10.00P200F001000",  // non-A
	}
	terms := []string{"\r\n", "\r\r\n"}
	for _, body := range statusBodies {
		for _, term := range terms {
			line := body + term
			sp := &scriptedPort{reply: func(cmd string) string {
				if cmd == "L" {
					return line
				}
				return ""
			}}
			p := pluginWithPort(sp)
			if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
				t.Fatalf("%q: %v", line, err)
			}
			res, err := invoke(t, p, "psu", "status", nil)
			if err != nil {
				t.Fatalf("%q status: %v", line, err)
			}
			if res["voltage_v"] != 5.0 {
				t.Errorf("%q: voltage_v = %v", line, res["voltage_v"])
			}
			_ = p.CloseDevice(context.Background(), "psu")
		}
	}

	for name, reply := range map[string]string{
		"missing terminator": statusBodies[0] + "\n",
		"garbage":            "HELLO\r\n",
		"short flags":        "V01.00A0.000W000.0U20I10.00P200F00100\r\n",
		"wrong prefix":       "X01.00A0.000W000.0U20I10.00P200F001000\r\n",
	} {
		sp := &scriptedPort{reply: func(string) string { return reply }}
		p := pluginWithPort(sp)
		err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 50.0})
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "probe") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestProbeTimeout(t *testing.T) {
	sp := &scriptedPort{reply: func(string) string { return "" }}
	p := pluginWithPort(sp)
	start := time.Now()
	err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 30.0})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("timeout open err = %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("timeout took %s", d)
	}
}

func TestConcurrentStatus(t *testing.T) {
	f := newFakePSP()
	p := newTestPlugin(f)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.CloseDevice(ctx, "psu") }()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := &pluginv1.InvokeRequest{DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status"}
			_, err := p.Invoke(context.Background(), req)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent status: %v", err)
		}
	}
}

func TestMethodSchemasMatchContract(t *testing.T) {
	wantRequired := map[string][]string{
		"status":            {},
		"set_voltage":       {"mv"},
		"set_voltage_limit": {"v"},
		"set_current_limit": {"ma"},
		"set_power_limit":   {"w"},
		"set_output":        {"on"},
	}
	for _, m := range New().Info().GetMethods() {
		var schema struct {
			Type                 string         `json:"type"`
			Properties           map[string]any `json:"properties"`
			Required             []string       `json:"required"`
			AdditionalProperties bool           `json:"additionalProperties"`
		}
		if err := json.Unmarshal([]byte(m.GetArgsSchemaJson()), &schema); err != nil {
			t.Fatalf("%s schema: %v", m.GetName(), err)
		}
		if schema.Type != "object" || schema.AdditionalProperties {
			t.Errorf("%s schema type=%q additionalProperties=%v; want object/false", m.GetName(), schema.Type, schema.AdditionalProperties)
		}
		want := wantRequired[m.GetName()]
		if strings.Join(schema.Required, ",") != strings.Join(want, ",") {
			t.Errorf("%s required=%v, want %v", m.GetName(), schema.Required, want)
		}
		for _, k := range want {
			if schema.Properties[k] == nil {
				t.Errorf("%s schema lacks property %q", m.GetName(), k)
			}
		}
	}
}

func TestNewReadsEnvHostsAndFake(t *testing.T) {
	t.Setenv(HostsEnv, "a=/dev/ttyUSB0@2400,psp-603,b=/dev/ttyUSB1@9600,psp-405")
	t.Setenv(FakeEnv, "1")
	devs, err := New().ListDevices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*pluginv1.Device{}
	for _, d := range devs {
		got[d.GetId()] = d
	}
	if len(got) != 3 {
		t.Fatalf("devices = %+v", devs)
	}
	if got["a"] == nil || got["a"].GetProperties()["baud"] != "2400" || got["a"].GetProperties()["model"] != "psp-603" || got["a"].GetTransport() != "serial" {
		t.Errorf("a = %+v", got["a"])
	}
	if got["b"] == nil || got["b"].GetProperties()["baud"] != "9600" || got["b"].GetProperties()["model"] != "psp-405" {
		t.Errorf("b = %+v", got["b"])
	}
	if got[FakeID] == nil || got[FakeID].GetProperties()["synthetic"] != "true" || got[FakeID].GetProperties()["model"] != "psp-2010" || got[FakeID].GetTransport() != "fake" {
		t.Errorf("fake = %+v", got[FakeID])
	}
}

func TestProbeFailureCleansUpPort(t *testing.T) {
	for name, tc := range map[string]struct {
		setup   func(*scriptedPort)
		timeout float64
		writes  int
	}{
		"dtr error": {
			setup: func(sp *scriptedPort) { sp.setDTRFail = errors.New("no dtr") }, timeout: 100, writes: 0,
		},
		// The open resynchronises once; a malformed L reply is consumed in
		// full, so the link stays in step and later attempts send only L,
		// while every timed-out L leaves it out of step and costs another B.
		"malformed reply": {
			setup: func(sp *scriptedPort) {
				sp.reply = func(cmd string) string {
					if cmd == "B" {
						return ""
					}
					return "GARBAGE\r\n"
				}
			},
			timeout: 100, writes: 1 + probeAttempts,
		},
		"timeout": {
			setup:   func(sp *scriptedPort) { sp.reply = func(string) string { return "" } },
			timeout: 10, writes: 2 * probeAttempts,
		},
	} {
		t.Run(name, func(t *testing.T) {
			sp := &scriptedPort{}
			tc.setup(sp)
			p := pluginWithPort(sp)
			err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": tc.timeout})
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("OpenDevice err = %v", err)
			}
			sp.mu.Lock()
			closes, writes := sp.closeCount, len(sp.writes)
			sp.mu.Unlock()
			if closes != 1 {
				t.Errorf("Close calls = %d, want 1", closes)
			}
			if writes != tc.writes {
				t.Errorf("writes = %d, want %d", writes, tc.writes)
			}
		})
	}
}

func TestCloseDeviceError(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd == "L" {
			return good
		}
		return ""
	}}
	p := pluginWithPort(sp)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	sp.mu.Lock()
	sp.closeFail = errors.New("close boom")
	sp.mu.Unlock()
	if err := p.CloseDevice(ctx, "psu"); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "close boom") {
		t.Errorf("CloseDevice err = %v", err)
	}
	sp.mu.Lock()
	closes := sp.closeCount
	sp.mu.Unlock()
	if closes != 1 {
		t.Errorf("Close calls = %d", closes)
	}
	if err := p.CloseDevice(ctx, "psu"); err != nil {
		t.Errorf("second close after failed close: %v", err)
	}
}

func TestOpenRefusesExistingDevice(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	mk := func() *scriptedPort {
		return &scriptedPort{reply: func(cmd string) string {
			if cmd == "L" {
				return good
			}
			return ""
		}}
	}
	ports := []*scriptedPort{mk(), mk()}
	next := 0
	entry := Entry{ID: "psu", Source: "fake", Fake: true, Baud: 2400}
	p := NewWith(
		func() ([]Entry, error) { return []Entry{entry}, nil },
		func(Entry, string, int) (Port, error) {
			port := ports[next]
			next++
			return port, nil
		},
	)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "already open") {
		t.Fatalf("second open err = %v, want FailedPrecondition already open", err)
	}
	if next != 1 {
		t.Errorf("opener calls = %d, want 1 (second open must not open another port)", next)
	}
	ports[0].mu.Lock()
	closed0, closeCalls0 := ports[0].closed, ports[0].closeCount
	ports[0].mu.Unlock()
	if closed0 || closeCalls0 != 0 {
		t.Errorf("existing device closed=%v calls=%d, want still open", closed0, closeCalls0)
	}
	if _, err := invoke(t, p, "psu", "status", nil); err != nil {
		t.Fatalf("status on existing device: %v", err)
	}
	ports[0].mu.Lock()
	writes0 := append([]string(nil), ports[0].writes...)
	ports[0].mu.Unlock()
	if len(writes0) < 2 || writes0[len(writes0)-1] != "L" {
		t.Errorf("existing port writes = %v", writes0)
	}
	if err := p.CloseDevice(ctx, "psu"); err != nil {
		t.Fatal(err)
	}
	if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatalf("open after close: %v", err)
	}
	if next != 2 {
		t.Errorf("opener calls after reopen = %d, want 2", next)
	}
	if err := p.CloseDevice(ctx, "psu"); err != nil {
		t.Fatal(err)
	}
	if err := p.CloseDevice(ctx, "missing"); err != nil {
		t.Errorf("close unknown: %v", err)
	}
}

func TestUnknownOutcomeMarkerOnlyAfterSent(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I0.10P002F000010\r\n"
	open := func(t *testing.T, sp *scriptedPort) *Plugin {
		t.Helper()
		p := pluginWithPort(sp)
		if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.CloseDevice(context.Background(), "psu") })
		return p
	}

	t.Run("lost reply after SV", func(t *testing.T) {
		calls := 0
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd != "L" {
				return ""
			}
			calls++
			if calls <= 2 {
				return good // probe and set_voltage preflight
			}
			return "" // SV was sent, then the verification reply is lost
		}}
		p := open(t, sp)
		_, err := invoke(t, p, "psu", "set_voltage", map[string]any{"mv": 3300.0})
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), ResultUnknown) ||
			!strings.Contains(err.Error(), "command was sent, result unknown") {
			t.Errorf("lost reply after SV err = %v, want Unavailable with %s and sent/result unknown", err, ResultUnknown)
		}
	})

	t.Run("failed before any bytes sent", func(t *testing.T) {
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd == "L" {
				return good
			}
			return ""
		}, writeFailOn: func(cmd string) (int, error) {
			if strings.HasPrefix(cmd, "SV ") {
				return 0, errors.New("write boom")
			}
			return 0, nil
		}}
		p := open(t, sp)
		_, err := invoke(t, p, "psu", "set_voltage", map[string]any{"mv": 3300.0})
		if status.Code(err) != codes.Unavailable || strings.Contains(err.Error(), ResultUnknown) ||
			!strings.Contains(err.Error(), "write boom") {
			t.Errorf("zero-byte write err = %v, want plain Unavailable without %s", err, ResultUnknown)
		}
	})

	t.Run("partial write is unknown", func(t *testing.T) {
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd == "L" {
				return good
			}
			return ""
		}, writeFailOn: func(cmd string) (int, error) {
			if strings.HasPrefix(cmd, "SV ") {
				return 1, errors.New("partial write boom")
			}
			return 0, nil
		}}
		p := open(t, sp)
		_, err := invoke(t, p, "psu", "set_voltage", map[string]any{"mv": 3300.0})
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), ResultUnknown) ||
			!strings.Contains(err.Error(), "1 of 9 bytes") {
			t.Errorf("partial write err = %v, want Unavailable with %s and byte count", err, ResultUnknown)
		}
	})

	t.Run("preflight timeout before SV", func(t *testing.T) {
		calls := 0
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd != "L" {
				return ""
			}
			calls++
			if calls == 1 {
				return good // probe
			}
			return "" // preflight status times out before SV
		}}
		p := open(t, sp)
		_, err := invoke(t, p, "psu", "set_voltage", map[string]any{"mv": 3300.0})
		if status.Code(err) != codes.Unavailable || strings.Contains(err.Error(), ResultUnknown) {
			t.Errorf("preflight timeout err = %v, want plain Unavailable without %s", err, ResultUnknown)
		}
		sp.mu.Lock()
		writes := append([]string(nil), sp.writes...)
		sp.mu.Unlock()
		if strings.Join(writes, "|") != "B|L|L" {
			t.Errorf("writes = %v, want open resync, probe and preflight L only", writes)
		}
	})

	t.Run("lost reply after KOE", func(t *testing.T) {
		calls := 0
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd != "L" {
				return ""
			}
			calls++
			if calls == 1 {
				return good // probe
			}
			return "" // KOE was sent, then L is lost
		}}
		p := open(t, sp)
		_, err := invoke(t, p, "psu", "set_output", map[string]any{"on": true})
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), ResultUnknown) {
			t.Errorf("lost reply after KOE err = %v, want Unavailable with %s", err, ResultUnknown)
		}
	})

	t.Run("safe status timeout is not marked", func(t *testing.T) {
		calls := 0
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd != "L" {
				return ""
			}
			calls++
			if calls == 1 {
				return good // probe
			}
			return "" // read-only status times out
		}}
		p := open(t, sp)
		_, err := invoke(t, p, "psu", "status", nil)
		if status.Code(err) != codes.Unavailable || strings.Contains(err.Error(), ResultUnknown) {
			t.Errorf("status timeout err = %v, want plain Unavailable without %s", err, ResultUnknown)
		}
	})
}

func TestFailedResyncQueryIsNotASentCommand(t *testing.T) {
	// The link is out of step after a lost status reply, and the read-only
	// resync query B then fails after part of it was written. The command
	// that was about to go out was never attempted, so the caller must get a
	// plain retryable error, not an unknown outcome, and no KOE rollback.
	const good = "V05.00A0.000W000.0U20I0.10P002F000010\r\n"
	for _, tc := range []struct {
		method string
		args   map[string]any
	}{
		{"set_output", map[string]any{"on": true}},
		{"set_voltage_limit", map[string]any{"v": 10.0}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			calls, bs := 0, 0
			sp := &scriptedPort{reply: func(cmd string) string {
				if cmd != "L" {
					return ""
				}
				calls++
				if calls == 1 {
					return good // probe
				}
				return "" // the status reply is lost: link out of step
			}, writeFailOn: func(cmd string) (int, error) {
				if cmd == "B" {
					if bs++; bs > 1 { // the open's resync goes through
						return 1, errors.New("partial write boom")
					}
				}
				return 0, nil
			}}
			p := pluginWithPort(sp)
			if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0}); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.CloseDevice(context.Background(), "psu") }()
			if _, err := invoke(t, p, "psu", "status", nil); err == nil {
				t.Fatal("status with a lost reply succeeded")
			}
			_, err := invoke(t, p, "psu", tc.method, tc.args)
			if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "out of step") ||
				strings.Contains(err.Error(), ResultUnknown) || strings.Contains(err.Error(), "MAY STILL BE ON") ||
				strings.Contains(err.Error(), "switched off") {
				t.Errorf("%s err = %v, want plain Unavailable out of step without %s or rollback", tc.method, err, ResultUnknown)
			}
			sp.mu.Lock()
			writes := append([]string(nil), sp.writes...)
			sp.mu.Unlock()
			if strings.Join(writes, "|") != "B|L|L" {
				t.Errorf("writes = %v, want only open resync, probe and lost L: no command after the failed resync", writes)
			}
		})
	}
}

func TestInvokePortErrorsAndRecovery(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	sp := &scriptedPort{reply: func(cmd string) string {
		switch cmd {
		case "L":
			return good
		case "B":
			return "B100\r\n"
		}
		return ""
	}}
	p := pluginWithPort(sp)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 50.0}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.CloseDevice(ctx, "psu") }()

	set := func(write, reset, read error, reply func(string) string) {
		sp.mu.Lock()
		sp.writeFail, sp.resetFail, sp.readFail, sp.reply = write, reset, read, reply
		sp.mu.Unlock()
	}
	goodReply := func(cmd string) string {
		switch cmd {
		case "L":
			return good
		case "B":
			return "B100\r\n"
		}
		return ""
	}
	set(errors.New("write boom"), nil, nil, goodReply)
	if _, err := invoke(t, p, "psu", "status", nil); status.Code(err) != codes.Unavailable {
		t.Errorf("write error: %v", err)
	}
	set(nil, errors.New("reset boom"), nil, goodReply)
	if _, err := invoke(t, p, "psu", "status", nil); status.Code(err) != codes.Unavailable {
		t.Errorf("reset error: %v", err)
	}
	set(nil, nil, errors.New("read boom"), nil)
	if _, err := invoke(t, p, "psu", "status", nil); status.Code(err) != codes.Unavailable {
		t.Errorf("read error: %v", err)
	}
	set(nil, nil, nil, goodReply)
	if _, err := invoke(t, p, "psu", "status", nil); err != nil {
		t.Errorf("recovery after port errors: %v", err)
	}
}

func TestTransportFramingRobustness(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010"
	for _, term := range []string{"\r\n", "\r\r\n"} {
		t.Run("byte split "+strings.ReplaceAll(term, "\r", "CR"), func(t *testing.T) {
			sp := &scriptedPort{maxRead: 1, reply: func(cmd string) string {
				if cmd == "L" {
					return good + term
				}
				return ""
			}}
			p := pluginWithPort(sp)
			if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 500.0}); err != nil {
				t.Fatal(err)
			}
			if res := mustInvoke(t, p, "psu", "status", nil); res["voltage_v"] != 5.0 {
				t.Errorf("status = %#v", res)
			}
			_ = p.CloseDevice(context.Background(), "psu")
		})
	}

	t.Run("partial line timeout", func(t *testing.T) {
		calls := 0
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd != "L" {
				return ""
			}
			calls++
			if calls == 1 {
				return good + "\r\n"
			}
			return "V05.00" // no newline: query must time out
		}}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 30.0}); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if _, err := invoke(t, p, "psu", "status", nil); status.Code(err) != codes.Unavailable {
			t.Errorf("partial line err = %v", err)
		}
		if d := time.Since(start); d > 500*time.Millisecond {
			t.Errorf("partial line wait %s", d)
		}
		_ = p.CloseDevice(context.Background(), "psu")
	})

	t.Run("oversized reply", func(t *testing.T) {
		calls := 0
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd != "L" {
				return ""
			}
			calls++
			if calls == 1 {
				return good + "\r\n"
			}
			return strings.Repeat("V", 300) // no newline, exceeds maxReplyBytes
		}}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
			t.Fatal(err)
		}
		if _, err := invoke(t, p, "psu", "status", nil); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "exceeds") {
			t.Errorf("oversized reply err = %v", err)
		}
		_ = p.CloseDevice(context.Background(), "psu")
	})

	t.Run("eof mid-line then recovery", func(t *testing.T) {
		calls := 0
		modeGood := true
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd == "B" {
				return "B100\r\n"
			}
			if cmd != "L" {
				return ""
			}
			calls++
			if calls == 1 || modeGood {
				return good + "\r\n"
			}
			return "V05.0"
		}}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 100.0}); err != nil {
			t.Fatal(err)
		}
		modeGood = false
		sp.mu.Lock()
		sp.afterDrainErr = io.EOF
		sp.mu.Unlock()
		if _, err := invoke(t, p, "psu", "status", nil); status.Code(err) != codes.Unavailable {
			t.Errorf("eof mid-line err = %v", err)
		}
		modeGood = true
		sp.mu.Lock()
		sp.afterDrainErr = nil
		sp.mu.Unlock()
		if _, err := invoke(t, p, "psu", "status", nil); err != nil {
			t.Errorf("recovery after EOF: %v", err)
		}
		_ = p.CloseDevice(context.Background(), "psu")
	})

	t.Run("coalesced and trailing lines", func(t *testing.T) {
		calls := 0
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd != "L" {
				return ""
			}
			calls++
			if calls == 1 {
				return good + "\r\n"
			}
			return good + "\r\n" + "EXTRA\r\n" + good + "\r\n"
		}}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 100.0}); err != nil {
			t.Fatal(err)
		}
		if _, err := invoke(t, p, "psu", "status", nil); err != nil {
			t.Errorf("first coalesced status: %v", err)
		}
		if _, err := invoke(t, p, "psu", "status", nil); err != nil {
			t.Errorf("second coalesced status after flush: %v", err)
		}
		_ = p.CloseDevice(context.Background(), "psu")
	})
}

func TestAbandonedExchangeResync(t *testing.T) {
	const (
		oldStatus = "V05.00A0.000W000.0U20I0.10P002F000010\r\n"
		newStatus = "V03.30A0.000W000.0U20I0.10P001F000010\r\n"
	)

	for name, late := range map[string]string{
		"full late L":         oldStatus,
		"partial late L tail": "A0.000W000.0U20I0.10P002F000010\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			sp := &scriptedPort{reply: func(cmd string) string {
				switch cmd {
				case "B":
					return late + "B100\r\n" // stale L arrives before the B reply
				case "L":
					calls++
					switch calls {
					case 1:
						return oldStatus // probe
					case 2:
						return "" // timed out status
					default:
						return newStatus
					}
				}
				return ""
			}}
			p := pluginWithPort(sp)
			if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 30.0}); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.CloseDevice(context.Background(), "psu") }()
			if _, err := invoke(t, p, "psu", "status", nil); status.Code(err) != codes.Unavailable {
				t.Fatalf("timed-out status err = %v", err)
			}
			res := mustInvoke(t, p, "psu", "status", nil)
			if res["voltage_v"] != 3.3 {
				t.Errorf("status after resync = %#v, want fresh 3.3 V, not stale 5.0 V", res)
			}
			sp.mu.Lock()
			writes := append([]string(nil), sp.writes...)
			sp.mu.Unlock()
			if strings.Join(writes, "|") != "B|L|L|B|L" {
				t.Errorf("writes = %v, want open resync, probe L, timed-out L, resync B, fresh L", writes)
			}
		})
	}

	t.Run("failed resync refuses before next command", func(t *testing.T) {
		calls := 0
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd == "L" {
				calls++
				if calls == 1 {
					return oldStatus
				}
			}
			return "" // no B resync reply after the open's, and no further L
		}, quietB: true}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 30.0}); err != nil {
			t.Fatal(err)
		}
		if _, err := invoke(t, p, "psu", "status", nil); status.Code(err) != codes.Unavailable {
			t.Fatalf("timed-out status err = %v", err)
		}
		_, err := invoke(t, p, "psu", "status", nil)
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "out of step") {
			t.Errorf("status with failed resync err = %v, want Unavailable out of step", err)
		}
		sp.mu.Lock()
		writes := append([]string(nil), sp.writes...)
		sp.mu.Unlock()
		if strings.Join(writes, "|") != "B|L|L|B" {
			t.Errorf("writes = %v, want open resync, probe L, timed-out L, resync B only (no next L)", writes)
		}
		_ = p.CloseDevice(context.Background(), "psu")
	})

	t.Run("alternate resync query recovers after B fails", func(t *testing.T) {
		calls := 0
		sp := &scriptedPort{reply: func(cmd string) string {
			switch cmd {
			case "Q":
				return "Q0000000\r\n"
			case "L":
				calls++
				switch calls {
				case 1:
					return oldStatus
				case 2:
					return ""
				default:
					return newStatus
				}
			}
			return ""
		}, quietB: true}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 30.0}); err != nil {
			t.Fatal(err)
		}
		if _, err := invoke(t, p, "psu", "status", nil); status.Code(err) != codes.Unavailable {
			t.Fatalf("timed-out status err = %v", err)
		}
		if _, err := invoke(t, p, "psu", "status", nil); status.Code(err) != codes.Unavailable {
			t.Fatalf("failed B resync err = %v", err)
		}
		res := mustInvoke(t, p, "psu", "status", nil)
		if res["voltage_v"] != 3.3 {
			t.Errorf("status after Q resync = %#v, want fresh 3.3 V", res)
		}
		sp.mu.Lock()
		writes := append([]string(nil), sp.writes...)
		sp.mu.Unlock()
		if strings.Join(writes, "|") != "B|L|L|B|Q|L" {
			t.Errorf("writes = %v, want open resync, probe L, timed-out L, failed B, Q resync, fresh L", writes)
		}
		_ = p.CloseDevice(context.Background(), "psu")
	})
}

func TestConcurrentMixedInvokes(t *testing.T) {
	f := newFakePSP()
	p := newTestPlugin(f)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.CloseDevice(ctx, "psu") }()

	req := func(method string, args map[string]any) *pluginv1.InvokeRequest {
		r := &pluginv1.InvokeRequest{DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: method}
		if args != nil {
			st, err := structpb.NewStruct(args)
			if err != nil {
				t.Fatal(err)
			}
			r.Args = st
		}
		return r
	}
	requests := []*pluginv1.InvokeRequest{
		req("status", nil),
		req("set_voltage", map[string]any{"mv": 3300.0}),
		req("set_voltage", map[string]any{"mv": 3400.0}),
		req("set_current_limit", map[string]any{"ma": 100.0}),
		req("set_current_limit", map[string]any{"ma": 200.0}),
		req("set_power_limit", map[string]any{"w": 1.0}),
		req("set_voltage_limit", map[string]any{"v": 10.0}),
		req("status", nil),
	}
	errs := make(chan error, len(requests)*3)
	var wg sync.WaitGroup
	for _, r := range requests {
		wg.Add(1)
		go func(r *pluginv1.InvokeRequest) {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				if _, err := p.Invoke(ctx, r); err != nil {
					errs <- err
				}
			}
		}(r)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent invoke: %v", err)
	}
	res := mustInvoke(t, p, "psu", "status", nil)
	if got := res["current_limit_a"]; got != 0.05 && got != 0.1 && got != 0.2 {
		t.Errorf("current_limit_a = %v after concurrent setters", got)
	}
	if got := res["voltage_limit_v"]; got != 10.0 {
		t.Errorf("voltage_limit_v = %v, want 10", got)
	}
}

func TestExtraArgsRejected(t *testing.T) {
	f := newFakePSP()
	p := newTestPlugin(f)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.CloseDevice(ctx, "psu") }()

	cases := []struct {
		method string
		args   map[string]any
	}{
		{"status", map[string]any{"extra": 1.0}},
		{"set_voltage", map[string]any{"mv": 3300.0, "extra": true}},
		{"set_voltage_limit", map[string]any{"v": 5.0, "mv": 5000.0}},
		{"set_current_limit", map[string]any{"ma": 100.0, "extra": "x"}},
		{"set_power_limit", map[string]any{"w": 1.0, "extra": nil}},
		{"set_output", map[string]any{"on": true, "extra": 1.0}},
	}
	for _, c := range cases {
		_, err := invoke(t, p, "psu", c.method, c.args)
		if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "unknown argument") {
			t.Errorf("%s(%v): err = %v", c.method, c.args, err)
		}
	}
	if f.voltageMV != 0 || f.outputOn {
		t.Errorf("extra-arg call changed device state: %+v", f)
	}
}

func TestArgumentBoundariesAllModels(t *testing.T) {
	models := []struct {
		name      string
		maxMV     int
		stepMV    int
		maxMA     int
		maxVLimit int
	}{
		{"psp-2010", 20000, 10, 9990, 20},
		{"psp-405", 40000, 10, 5000, 40},
		{"psp-603", 60000, 20, 3500, 60},
	}
	nonInt := []any{nil, "3300", true, 3300.5, math.Inf(1), 1e15}
	for _, m := range models {
		t.Run(m.name, func(t *testing.T) {
			prof, ok := protocol.ProfileFor(m.name)
			if !ok {
				t.Fatalf("no profile for %s", m.name)
			}
			f := newFakePSP()
			f.profile = prof
			f.voltageLimit = prof.MaxVoltageLimitV
			f.currentMA = fakeMaxCurrentMA(prof)
			f.powerW = f.clampPowerTarget(prof.MaxPowerW)
			p := newTestPlugin(f)
			ctx := context.Background()
			if err := p.OpenDevice(ctx, "psu", map[string]any{"model": m.name}); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.CloseDevice(ctx, "psu") }()

			// Valid min/max values are accepted.
			for _, c := range []struct {
				method string
				args   map[string]any
			}{
				{"set_voltage", map[string]any{"mv": 0.0}},
				{"set_voltage", map[string]any{"mv": float64(m.maxMV)}},
				{"set_voltage_limit", map[string]any{"v": 0.0}},
				{"set_voltage_limit", map[string]any{"v": float64(m.maxVLimit)}},
				{"set_current_limit", map[string]any{"ma": 0.0}},
				{"set_current_limit", map[string]any{"ma": float64(m.maxMA)}},
				{"set_power_limit", map[string]any{"w": 0.0}},
				{"set_power_limit", map[string]any{"w": 200.0}},
			} {
				if _, err := invoke(t, p, "psu", c.method, c.args); err != nil {
					t.Errorf("valid %s(%v): %v", c.method, c.args, err)
				}
			}

			bad := []struct {
				method string
				key    string
				values []any
			}{
				{"set_voltage", "mv", []any{
					-m.stepMV, m.maxMV + m.stepMV, m.maxMV + 1, m.maxMV - 1 + 0, 3300.5, -1,
				}},
				{"set_voltage_limit", "v", []any{-1, m.maxVLimit + 1, 5.5}},
				{"set_current_limit", "ma", []any{-10, m.maxMA + 10, m.maxMA + 1, 1105.0, 5}},
				{"set_power_limit", "w", []any{-1, 201, 50.5}},
			}
			// For step-1 also ensure a value strictly off the step grid.
			if m.stepMV > 1 {
				bad[0].values = append(bad[0].values, m.stepMV/2)
			}
			for _, b := range bad {
				for _, v := range b.values {
					if _, err := invoke(t, p, "psu", b.method, map[string]any{b.key: v}); status.Code(err) != codes.InvalidArgument {
						t.Errorf("%s(%s=%v): err = %v, want InvalidArgument", b.method, b.key, v, err)
					}
				}
				for _, v := range nonInt {
					if _, err := invoke(t, p, "psu", b.method, map[string]any{b.key: v}); status.Code(err) != codes.InvalidArgument {
						t.Errorf("%s(%s=%v): err = %v, want InvalidArgument", b.method, b.key, v, err)
					}
				}
			}
		})
	}
}

func TestSetterResultsExposeRequestedAndEffective(t *testing.T) {
	f := newFakePSP()
	p := newTestPlugin(f)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.CloseDevice(ctx, "psu") }()

	for _, tc := range []struct {
		method, key, effKey string
		args                map[string]any
		wantReq, wantEff    any
	}{
		{"set_voltage", "mv", "voltage_v", map[string]any{"mv": 3300.0}, 3300.0, 3.3},
		{"set_voltage_limit", "v", "voltage_limit_v", map[string]any{"v": 12.0}, 12.0, 12.0},
		{"set_current_limit", "ma", "current_limit_a", map[string]any{"ma": 1500.0}, 1500.0, 1.5},
		{"set_power_limit", "w", "power_limit_w", map[string]any{"w": 50.0}, 50.0, 50.0},
	} {
		res := mustInvoke(t, p, "psu", tc.method, tc.args)
		if res[tc.key] != tc.wantReq {
			t.Errorf("%s top-level %s = %v, want %v", tc.method, tc.key, res[tc.key], tc.wantReq)
		}
		req, _ := res["requested"].(map[string]any)
		if req == nil || req[tc.key] != tc.wantReq {
			t.Errorf("%s requested = %#v, want %s=%v", tc.method, res["requested"], tc.key, tc.wantReq)
		}
		eff, _ := res["effective"].(map[string]any)
		if eff == nil || eff[tc.effKey] != tc.wantEff {
			t.Errorf("%s effective = %#v, want %s=%v", tc.method, res["effective"], tc.effKey, tc.wantEff)
		}
		if res["status"] == nil {
			t.Errorf("%s missing status", tc.method)
		}
	}

	on := mustInvoke(t, p, "psu", "set_output", map[string]any{"on": true})
	if on["on"] != true || on["effective"].(map[string]any)["output_on"] != true ||
		on["requested"].(map[string]any)["on"] != true {
		t.Errorf("set_output on result = %#v", on)
	}
	off := mustInvoke(t, p, "psu", "set_output", map[string]any{"on": false})
	if off["on"] != false || off["effective"].(map[string]any)["output_on"] != false {
		t.Errorf("set_output off result = %#v", off)
	}
}

func TestSetterEffectiveReflectsClampedStatus(t *testing.T) {
	// The device reports P199 when asked for SP 200 W; the result must expose
	// both the requested 200 and the effective 199 rather than only 200.
	const clamped = "V05.00A0.000W000.0U20I9.95P199F000010\r\n"
	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd == "L" {
			return clamped
		}
		return ""
	}}
	p := pluginWithPort(sp)
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	res := mustInvoke(t, p, "psu", "set_power_limit", map[string]any{"w": 200.0})
	if res["w"] != 200.0 || res["requested"].(map[string]any)["w"] != 200.0 {
		t.Errorf("requested fields = %#v", res)
	}
	if got := res["effective"].(map[string]any)["power_limit_w"]; got != 199.0 {
		t.Errorf("effective power_limit_w = %v, want 199", got)
	}
	if got := res["status"].(map[string]any)["power_limit_w"]; got != 199.0 {
		t.Errorf("status power_limit_w = %v, want 199", got)
	}
	_ = p.CloseDevice(context.Background(), "psu")
}

func TestSetOutputVerifiesStateAndRetries(t *testing.T) {
	mkStatus := func(on bool, term string) string {
		flags := "000010"
		if on {
			flags = "100010"
		}
		return "V05.00A0.000W000.0U20I10.00P200F" + flags + term
	}
	// First L after the probe reports off; after KOE, the first status
	// query still reports off, the retry reports on.
	calls := 0
	sp := &scriptedPort{
		reply: func(cmd string) string {
			if cmd != "L" {
				return ""
			}
			calls++
			switch calls {
			case 1:
				return mkStatus(false, "\r\n") // probe
			case 2:
				return mkStatus(false, "\r\n") // first verification query (stale)
			default:
				return mkStatus(true, "\r\n")
			}
		},
	}
	p := pluginWithPort(sp)
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	res, err := invoke(t, p, "psu", "set_output", map[string]any{"on": true})
	if err != nil {
		t.Fatalf("set_output on after retry: %v", err)
	}
	if res["effective"].(map[string]any)["output_on"] != true {
		t.Errorf("effective output_on = %#v", res["effective"])
	}
	sp.mu.Lock()
	n := len(sp.writes)
	sp.mu.Unlock()
	if n < 3 || sp.writes[n-1] != "L" {
		t.Errorf("writes = %v", sp.writes)
	}
	_ = p.CloseDevice(context.Background(), "psu")

	// A unit that never reports the requested state must fail the call
	// instead of returning success on the stale status.
	sp2 := &scriptedPort{reply: func(cmd string) string {
		if cmd == "L" {
			return mkStatus(false, "\r\n")
		}
		return ""
	}}
	p2 := pluginWithPort(sp2)
	if err := p2.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	_, err = invoke(t, p2, "psu", "set_output", map[string]any{"on": true})
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "did not switch on") {
		t.Errorf("set_output verification failure = %v", err)
	}
	_ = p2.CloseDevice(context.Background(), "psu")
}

func TestFailedPowerOnRollsBackOutput(t *testing.T) {
	statusLine := func(on bool) string {
		flags := "000010"
		if on {
			flags = "100010"
		}
		return "V05.00A0.000W000.0U20I0.10P002F" + flags + "\r\n"
	}

	t.Run("KOD confirms off after lost KOE reply", func(t *testing.T) {
		lostNextL := false
		sp := &scriptedPort{reply: func(cmd string) string {
			switch cmd {
			case "KOE":
				lostNextL = true
				return ""
			case "B":
				return "B100\r\n"
			case "L":
				if lostNextL {
					lostNextL = false
					return "" // status after KOE is lost
				}
				return statusLine(false)
			}
			return ""
		}}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.CloseDevice(context.Background(), "psu") }()
		_, err := invoke(t, p, "psu", "set_output", map[string]any{"on": true})
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), ResultUnknown) ||
			!strings.Contains(err.Error(), "the output was switched off") || strings.Contains(err.Error(), "MAY STILL BE ON") {
			t.Errorf("rollback success err = %v", err)
		}
		sp.mu.Lock()
		writes := append([]string(nil), sp.writes...)
		sp.mu.Unlock()
		if strings.Join(writes, "|") != "B|L|KOE|L|KOD|B|L" {
			t.Errorf("writes = %v, want open resync, probe, KOE, lost L, rollback KOD, resync B, off L", writes)
		}
	})

	t.Run("rollback ignores caller cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd == "L" {
				return statusLine(false)
			}
			return ""
		}, afterWrite: func(cmd string) {
			if cmd == "KOE" {
				cancel()
			}
		}}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.CloseDevice(context.Background(), "psu") }()
		_, err := p.Invoke(ctx, &pluginv1.InvokeRequest{
			DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "set_output",
			Args: mustStruct(t, map[string]any{"on": true}),
		})
		checkResultUnknownFirst(t, err)
		if status.Code(err) != codes.Canceled || !strings.Contains(err.Error(), "the output was switched off") ||
			!strings.Contains(err.Error(), ResultUnknown) {
			t.Errorf("canceled rollback err = %v", err)
		}
		sp.mu.Lock()
		writes := append([]string(nil), sp.writes...)
		sp.mu.Unlock()
		if strings.Join(writes, "|") != "B|L|KOE|KOD|L" {
			t.Errorf("writes = %v, want open resync, probe, KOE, background KOD, off L", writes)
		}
	})

	t.Run("rollback failure says MAY STILL BE ON", func(t *testing.T) {
		calls := 0
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd == "B" {
				return "B100\r\n"
			}
			if cmd != "L" {
				return ""
			}
			calls++
			if calls == 1 {
				return statusLine(false) // probe
			}
			return "" // every confirmation L is lost
		}}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.CloseDevice(context.Background(), "psu") }()
		_, err := invoke(t, p, "psu", "set_output", map[string]any{"on": true})
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), ResultUnknown) ||
			!strings.Contains(err.Error(), "MAY STILL BE ON") {
			t.Errorf("failed rollback err = %v, want Unavailable with %s and MAY STILL BE ON", err, ResultUnknown)
		}
		sp.mu.Lock()
		writes := append([]string(nil), sp.writes...)
		sp.mu.Unlock()
		if len(writes) < 7 || writes[2] != "KOE" || writes[4] != "KOD" || writes[5] != "B" {
			t.Errorf("writes = %v, want KOE, lost L, rollback KOD, then resync B", writes)
		}
	})

	t.Run("silent supply after KOE still gets KOD", func(t *testing.T) {
		// After KOE nothing answers, not even the resync query: KOD must
		// still reach the wire before any resync is attempted.
		silent := false
		sp := &scriptedPort{reply: func(cmd string) string {
			if silent {
				return ""
			}
			if cmd == "KOE" {
				silent = true
				return ""
			}
			if cmd == "L" {
				return statusLine(false) // probe
			}
			return ""
		}, quietB: true}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.CloseDevice(context.Background(), "psu") }()
		_, err := invoke(t, p, "psu", "set_output", map[string]any{"on": true})
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), ResultUnknown) ||
			!strings.Contains(err.Error(), "MAY STILL BE ON") {
			t.Errorf("silent rollback err = %v, want Unavailable with %s and MAY STILL BE ON", err, ResultUnknown)
		}
		sp.mu.Lock()
		writes := append([]string(nil), sp.writes...)
		sp.mu.Unlock()
		if len(writes) < 5 || strings.Join(writes[:5], "|") != "B|L|KOE|L|KOD" {
			t.Errorf("writes = %v, want open resync, probe, KOE, lost L, then rollback KOD before any resync", writes)
		}
	})

	t.Run("KOE zero-byte failure does not roll back", func(t *testing.T) {
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd == "L" {
				return statusLine(false)
			}
			return ""
		}, writeFailOn: func(cmd string) (int, error) {
			if cmd == "KOE" {
				return 0, errors.New("write boom")
			}
			return 0, nil
		}}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.CloseDevice(context.Background(), "psu") }()
		_, err := invoke(t, p, "psu", "set_output", map[string]any{"on": true})
		if status.Code(err) != codes.Unavailable || strings.Contains(err.Error(), ResultUnknown) ||
			strings.Contains(err.Error(), "MAY STILL BE ON") {
			t.Errorf("zero-byte KOE err = %v, want plain Unavailable", err)
		}
		sp.mu.Lock()
		writes := append([]string(nil), sp.writes...)
		sp.mu.Unlock()
		if strings.Join(writes, "|") != "B|L" {
			t.Errorf("writes = %v, want only the open resync and probe L", writes)
		}
	})

	t.Run("partial KOE write triggers rollback", func(t *testing.T) {
		sp := &scriptedPort{reply: func(cmd string) string {
			if cmd == "L" {
				return statusLine(false)
			}
			return ""
		}, writeFailOn: func(cmd string) (int, error) {
			if cmd == "KOE" {
				return 1, errors.New("partial write boom")
			}
			return 0, nil
		}}
		p := pluginWithPort(sp)
		if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.CloseDevice(context.Background(), "psu") }()
		_, err := invoke(t, p, "psu", "set_output", map[string]any{"on": true})
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), ResultUnknown) ||
			!strings.Contains(err.Error(), "the output was switched off") {
			t.Errorf("partial KOE err = %v, want rolled-back unknown outcome", err)
		}
		sp.mu.Lock()
		writes := append([]string(nil), sp.writes...)
		sp.mu.Unlock()
		if strings.Join(writes, "|") != "B|L|KOD|L" {
			t.Errorf("writes = %v, want open resync, probe, rollback KOD, off L", writes)
		}
	})
}

func TestSetOutputClearsResidualOffBeforeRetryKOE(t *testing.T) {
	// Real hardware leaves ~0.01 A current readback after a first KOD even
	// though output_on is false; KOE is ignored until a second KOD clears it.
	status := func(on bool, current string) string {
		flags := "000010"
		if on {
			flags = "100010"
		}
		return "V05.00A" + current + "W000.0U20I10.00P200F" + flags + "\r\n"
	}
	calls := 0
	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd != "L" {
			return ""
		}
		calls++
		switch calls {
		case 1:
			return status(false, "0.000") // probe
		case 2:
			return status(false, "0.010") // after KOE: ignored, residual current
		case 3:
			return status(false, "0.000") // after clearing KOD
		default:
			return status(true, "0.000") // KOE accepted
		}
	}}
	p := pluginWithPort(sp)
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	res, err := invoke(t, p, "psu", "set_output", map[string]any{"on": true})
	if err != nil {
		t.Fatalf("set_output on with residual current: %v", err)
	}
	if res["effective"].(map[string]any)["output_on"] != true {
		t.Errorf("effective output_on = %#v", res["effective"])
	}
	sp.mu.Lock()
	writes := append([]string(nil), sp.writes...)
	sp.mu.Unlock()
	want := []string{"B", "L", "KOE", "L", "KOD", "L", "KOE", "L"}
	if strings.Join(writes, "|") != strings.Join(want, "|") {
		t.Errorf("writes = %v, want %v", writes, want)
	}
	_ = p.CloseDevice(context.Background(), "psu")
}

func TestOffOnCloseVerifiesOutputOffAndClearsResidual(t *testing.T) {
	status := func(on bool, current string) string {
		flags := "000010"
		if on {
			flags = "100010"
		}
		return "V05.00A" + current + "W000.0U20I10.00P200F" + flags + "\r\n"
	}
	var mu sync.Mutex
	outputOn := true
	current := "0.000"
	sp := &scriptedPort{
		reply: func(cmd string) string {
			if cmd != "L" {
				return ""
			}
			mu.Lock()
			defer mu.Unlock()
			return status(outputOn, current)
		},
		afterWrite: func(cmd string) {
			mu.Lock()
			defer mu.Unlock()
			switch cmd {
			case "KOD":
				if outputOn {
					outputOn = false
					current = "0.010" // first KOD leaves residual current readback
				} else if current != "0.000" {
					current = "0.000" // second KOD clears it
				}
			}
		},
	}
	p := pluginWithPort(sp)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0, "off_on_close": true}); err != nil {
		t.Fatal(err)
	}
	if err := p.CloseDevice(ctx, "psu"); err != nil {
		t.Fatalf("off_on_close with residual current: %v", err)
	}
	sp.mu.Lock()
	writes := append([]string(nil), sp.writes...)
	closes := sp.closeCount
	sp.mu.Unlock()
	want := []string{"B", "L", "KOD", "L", "KOD", "L"}
	if strings.Join(writes, "|") != strings.Join(want, "|") {
		t.Errorf("writes = %v, want %v", writes, want)
	}
	if closes != 1 {
		t.Errorf("close count = %d, want 1", closes)
	}
}

func TestOffOnCloseReportsUnconfirmedOff(t *testing.T) {
	calls := 0
	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd != "L" {
			return ""
		}
		calls++
		if calls == 1 {
			return "V05.00A0.000W000.0U20I10.00P200F100010\r\n" // probe
		}
		return "BAD\r\n"
	}}
	p := pluginWithPort(sp)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0, "off_on_close": true}); err != nil {
		t.Fatal(err)
	}
	err := p.CloseDevice(ctx, "psu")
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "MAY STILL BE ON") || !strings.Contains(err.Error(), "off_on_close") {
		t.Errorf("CloseDevice err = %v", err)
	}
	sp.mu.Lock()
	writes := append([]string(nil), sp.writes...)
	closes := sp.closeCount
	sp.mu.Unlock()
	if len(writes) < 2 || writes[len(writes)-2] != "KOD" {
		t.Errorf("writes = %v, want a KOD before the status query", writes)
	}
	if closes != 1 {
		t.Errorf("close count = %d, want 1", closes)
	}
}

func TestOffOnCloseSendsKODOnOutOfStepLink(t *testing.T) {
	// A status reply is lost, so the link is out of step, and from then on
	// the supply is silent. off_on_close must still put KOD on the wire
	// instead of failing on the resync query first.
	silent := false
	sp := &scriptedPort{reply: func(cmd string) string {
		if silent || cmd != "L" {
			return ""
		}
		return "V05.00A0.000W000.0U20I10.00P200F100010\r\n"
	}, quietB: true}
	p := pluginWithPort(sp)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 40.0, "off_on_close": true}); err != nil {
		t.Fatal(err)
	}
	silent = true
	if _, err := invoke(t, p, "psu", "status", nil); err == nil {
		t.Fatal("status with a lost reply succeeded")
	}
	err := p.CloseDevice(ctx, "psu")
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "MAY STILL BE ON") || !strings.Contains(err.Error(), "off_on_close") {
		t.Errorf("CloseDevice err = %v, want unconfirmed off_on_close", err)
	}
	sp.mu.Lock()
	writes := append([]string(nil), sp.writes...)
	closes := sp.closeCount
	sp.mu.Unlock()
	if len(writes) < 4 || strings.Join(writes[:4], "|") != "B|L|L|KOD" {
		t.Errorf("writes = %v, want open resync, probe, lost L, then KOD before any resync", writes)
	}
	if closes != 1 {
		t.Errorf("close count = %d, want 1", closes)
	}
}

func TestOpenDeviceSetsExplicitDTRLevel(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	mkPort := func(initialDTR bool) *scriptedPort {
		return &scriptedPort{dtr: initialDTR, reply: func(cmd string) string {
			if cmd == "L" {
				return good
			}
			return ""
		}}
	}
	ctx := context.Background()

	// dtr:false explicitly deasserts DTR.
	sp := mkPort(true)
	p := pluginWithPort(sp)
	if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0, "dtr": false}); err != nil {
		t.Fatalf("open with dtr:false: %v", err)
	}
	sp.mu.Lock()
	dtr := sp.dtr
	sp.mu.Unlock()
	if dtr {
		t.Error("dtr:false did not deassert DTR")
	}
	_ = p.CloseDevice(ctx, "psu")

	// Default dtr:true asserts DTR.
	sp2 := mkPort(false)
	p2 := pluginWithPort(sp2)
	if err := p2.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	sp2.mu.Lock()
	dtr = sp2.dtr
	sp2.mu.Unlock()
	if !dtr {
		t.Error("default open did not assert DTR")
	}
	_ = p2.CloseDevice(ctx, "psu")

	// SetDTR failure is reported distinctly for deassertion too.
	sp3 := mkPort(true)
	sp3.setDTRFail = errors.New("no modem control")
	p3 := pluginWithPort(sp3)
	err := p3.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0, "dtr": false})
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "deassert DTR") {
		t.Errorf("dtr:false SetDTR error = %v", err)
	}
	sp3.mu.Lock()
	closes := sp3.closeCount
	sp3.mu.Unlock()
	if closes != 1 {
		t.Errorf("close calls = %d, want 1", closes)
	}
}

func TestOpenDeviceDTRFalseWithDTRGatedFakeFailsProbe(t *testing.T) {
	f := newFakePSP()
	p := newTestPlugin(f)
	err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 10.0, "dtr": false})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("dtr:false probe on DTR-gated device err = %v", err)
	}
	f.mu.Lock()
	dtr := f.dtr
	f.mu.Unlock()
	if dtr {
		t.Error("fake DTR should have been deasserted")
	}
}

type trackedPort struct {
	*scriptedPort
	once    sync.Once
	onClose func()
}

func (t *trackedPort) Close() error {
	err := t.scriptedPort.Close()
	t.once.Do(t.onClose)
	return err
}

func TestConcurrentTransientInvokesSerialize(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	var mu sync.Mutex
	active, maxActive, opens := 0, 0, 0
	entry := Entry{ID: "psu", Path: "/dev/fake", Baud: 2400, Source: "env"}
	p := NewWith(
		func() ([]Entry, error) { return []Entry{entry}, nil },
		func(Entry, string, int) (Port, error) {
			mu.Lock()
			active++
			opens++
			if active > maxActive {
				maxActive = active
			}
			mu.Unlock()
			time.Sleep(60 * time.Millisecond) // widen the race window
			sp := &scriptedPort{reply: func(cmd string) string {
				if cmd == "L" {
					return good
				}
				return ""
			}}
			return &trackedPort{scriptedPort: sp, onClose: func() {
				mu.Lock()
				active--
				mu.Unlock()
			}}, nil
		},
	)

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := p.Invoke(context.Background(), &pluginv1.InvokeRequest{
				DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status",
			})
			if err == nil && resp.GetResult() == nil {
				err = errors.New("empty result")
			}
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("transient invoke: %v", err)
		}
	}
	mu.Lock()
	gotActive, gotMax, gotOpens := active, maxActive, opens
	mu.Unlock()
	if gotMax != 1 {
		t.Errorf("max concurrently open ports = %d, want 1", gotMax)
	}
	if gotOpens != 2 {
		t.Errorf("transient opens = %d, want 2 (one per serialized invoke)", gotOpens)
	}
	if gotActive != 0 {
		t.Errorf("active ports after invokes = %d, want 0", gotActive)
	}
}

func TestSecondOpenDoesNotCloseOpenDevice(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	var ports []*scriptedPort
	entry := Entry{ID: "psu", Path: "/dev/fake", Baud: 2400, Source: "env"}
	p := NewWith(
		func() ([]Entry, error) { return []Entry{entry}, nil },
		func(Entry, string, int) (Port, error) {
			sp := &scriptedPort{reply: func(cmd string) string {
				if cmd == "L" {
					return good
				}
				return ""
			}}
			ports = append(ports, sp)
			return sp, nil
		},
	)
	ctx := context.Background()
	if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0, "off_on_close": true}); err != nil {
		t.Fatal(err)
	}
	err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("second open err = %v, want FailedPrecondition", err)
	}
	if len(ports) != 1 {
		t.Fatalf("ports opened = %d, want 1", len(ports))
	}
	old := ports[0]
	old.mu.Lock()
	oldClosed := old.closed
	oldWrites := append([]string(nil), old.writes...)
	old.mu.Unlock()
	if oldClosed {
		t.Error("second open closed the first device")
	}
	if strings.Join(oldWrites, "|") != "B|L" {
		t.Errorf("old device writes = %v, want only open resync and probe L (no replacement close/KOD)", oldWrites)
	}
	if _, err := invoke(t, p, "psu", "status", nil); err != nil {
		t.Fatalf("status on original device: %v", err)
	}
	if err := p.CloseDevice(ctx, "psu"); err != nil {
		t.Fatal(err)
	}
	old.mu.Lock()
	oldClosed = old.closed
	oldWrites = append([]string(nil), old.writes...)
	old.mu.Unlock()
	if !oldClosed {
		t.Error("device was not closed by CloseDevice")
	}
	if len(oldWrites) < 2 || oldWrites[len(oldWrites)-2] != "KOD" {
		t.Errorf("writes = %v, want off_on_close KOD on CloseDevice", oldWrites)
	}
	if err := p.OpenDevice(ctx, "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatalf("reopen after close: %v", err)
	}
	if len(ports) != 2 {
		t.Fatalf("ports opened after close = %d, want 2", len(ports))
	}
	newPort := ports[1]
	newPort.mu.Lock()
	newWrites := append([]string(nil), newPort.writes...)
	newPort.mu.Unlock()
	if strings.Join(newWrites, "|") != "B|L" {
		t.Errorf("new device writes = %v, want only open resync and probe L", newWrites)
	}
	if err := p.CloseDevice(ctx, "psu"); err != nil {
		t.Fatal(err)
	}
}

func TestWriteAllShortWrites(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	sp := &scriptedPort{maxWrite: 1, reply: func(cmd string) string {
		if cmd == "L" {
			return good
		}
		return ""
	}}
	p := pluginWithPort(sp)
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatalf("open with one-byte writes: %v", err)
	}
	res := mustInvoke(t, p, "psu", "status", nil)
	if res["voltage_v"] != 5.0 {
		t.Errorf("status after short writes = %#v", res)
	}
	sp.mu.Lock()
	writes := append([]string(nil), sp.writes...)
	sp.mu.Unlock()
	if strings.Join(writes, "|") != "B|L|L" {
		t.Errorf("writes = %v, want open resync, probe and status L reassembled across short writes", writes)
	}
	_ = p.CloseDevice(context.Background(), "psu")
}

func TestWaitingOnLockHonorsContext(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	calls := 0
	started := make(chan struct{})
	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd != "L" {
			return ""
		}
		calls++
		if calls == 2 {
			close(started)
		}
		if calls == 1 {
			return good // probe
		}
		return "" // the first invoke waits until its timeout
	}}
	entry := Entry{ID: "psu", Path: "/dev/fake", Baud: 2400, Source: "env"}
	opened := 0
	p := NewWith(
		func() ([]Entry, error) { return []Entry{entry}, nil },
		func(Entry, string, int) (Port, error) {
			opened++
			return sp, nil
		},
	)
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 600.0}); err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := p.Invoke(context.Background(), &pluginv1.InvokeRequest{
			DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status",
		})
		firstDone <- err
	}()
	<-started

	start := time.Now()
	ctxTimeout, cancelTimeout := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelTimeout()
	_, err := p.Invoke(ctxTimeout, &pluginv1.InvokeRequest{
		DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status",
	})
	if status.Code(err) != codes.DeadlineExceeded || time.Since(start) > 250*time.Millisecond {
		t.Errorf("waiting invoke timeout err = %v after %s, want prompt DeadlineExceeded", err, time.Since(start))
	}

	ctxCancel, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	start = time.Now()
	_, err = p.Invoke(ctxCancel, &pluginv1.InvokeRequest{
		DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status",
	})
	if status.Code(err) != codes.Canceled || time.Since(start) > 250*time.Millisecond {
		t.Errorf("waiting invoke cancel err = %v after %s, want prompt Canceled", err, time.Since(start))
	}

	openCtx, cancelOpen := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelOpen()
	start = time.Now()
	err = p.OpenDevice(openCtx, "psu", nil)
	if status.Code(err) != codes.DeadlineExceeded || time.Since(start) > 250*time.Millisecond {
		t.Errorf("waiting OpenDevice timeout err = %v after %s, want prompt DeadlineExceeded", err, time.Since(start))
	}
	if opened != 1 {
		t.Errorf("opener calls = %d, want 1 (canceled wait must not open)", opened)
	}

	if err := <-firstDone; err == nil {
		t.Error("first invoke unexpectedly succeeded")
	}
	sp.mu.Lock()
	writes := append([]string(nil), sp.writes...)
	sp.mu.Unlock()
	if strings.Join(writes, "|") != "B|L|L" {
		t.Errorf("writes = %v, want only open resync, probe and first invoke L", writes)
	}
	_ = p.CloseDevice(context.Background(), "psu")
}

func TestDeviceLockWaitHonorsContext(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd == "L" {
			return good
		}
		return ""
	}}
	d := &device{port: sp, timeout: time.Second}
	d.mu.Lock()
	defer d.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := d.statusCtx(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 250*time.Millisecond {
		t.Errorf("device lock wait err = %v after %s, want prompt DeadlineExceeded", err, time.Since(start))
	}
	sp.mu.Lock()
	writes := len(sp.writes)
	sp.mu.Unlock()
	if writes != 0 {
		t.Errorf("writes while waiting for device lock = %d, want 0", writes)
	}
}

func TestCloseWaitingOnLockHonorsContextAndStillCloses(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd == "L" {
			return good
		}
		return ""
	}}
	p := pluginWithPort(sp)
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	l := p.idLock("psu")
	l.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := p.CloseDevice(ctx, "psu")
	if status.Code(err) != codes.DeadlineExceeded || time.Since(start) > 250*time.Millisecond {
		t.Errorf("close wait err = %v after %s, want prompt DeadlineExceeded", err, time.Since(start))
	}
	l.Unlock()
	deadline := time.Now().Add(time.Second)
	for {
		sp.mu.Lock()
		closed := sp.closed
		sp.mu.Unlock()
		if closed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("device was not closed after the lock was released")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// backgroundClosePlugin opens a new scripted port on every open. The first
// port's off_on_close cannot confirm the output off, so closing it reports
// MAY STILL BE ON; later ports are healthy.
func backgroundClosePlugin(t *testing.T) (*Plugin, func() []*scriptedPort) {
	t.Helper()
	const good = "V05.00A0.000W000.0U20I10.00P200F100010\r\n"
	var mu sync.Mutex
	var ports []*scriptedPort
	entry := Entry{ID: "psu", Source: "fake", Fake: true, Baud: 2400}
	p := NewWith(
		func() ([]Entry, error) { return []Entry{entry}, nil },
		func(Entry, string, int) (Port, error) {
			mu.Lock()
			defer mu.Unlock()
			first := len(ports) == 0
			calls := 0
			sp := &scriptedPort{reply: func(cmd string) string {
				if cmd != "L" {
					return ""
				}
				calls++
				if first && calls > 1 {
					return "BAD\r\n" // off_on_close cannot confirm off
				}
				return good
			}}
			ports = append(ports, sp)
			return sp, nil
		},
	)
	return p, func() []*scriptedPort {
		mu.Lock()
		defer mu.Unlock()
		return append([]*scriptedPort(nil), ports...)
	}
}

// startTimedOutClose opens the device with off_on_close and lets a close give
// up while the id lock is held, so the close continues in the background.
// The returned function releases the lock.
func startTimedOutClose(t *testing.T, p *Plugin) func() {
	t.Helper()
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0, "off_on_close": true}); err != nil {
		t.Fatal(err)
	}
	l := p.idLock("psu")
	l.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := p.CloseDevice(ctx, "psu"); status.Code(err) != codes.DeadlineExceeded {
		l.Unlock()
		t.Fatalf("close waiting on the lock err = %v, want DeadlineExceeded", err)
	}
	return l.Unlock
}

func closeCount(sp *scriptedPort) int {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.closeCount
}

func TestNextCloseWaitsForBackgroundCloseAndReturnsItsError(t *testing.T) {
	p, ports := backgroundClosePlugin(t)
	unlock := startTimedOutClose(t, p)
	done := make(chan error, 1)
	go func() { done <- p.CloseDevice(context.Background(), "psu") }()
	select {
	case err := <-done:
		unlock()
		t.Fatalf("second close returned %v before the background close ran", err)
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	var err error
	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("second close did not return after the lock was released")
	}
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "MAY STILL BE ON") {
		t.Errorf("second close err = %v, want the background close's MAY STILL BE ON", err)
	}
	if n := closeCount(ports()[0]); n != 1 {
		t.Errorf("first port closed %d times, want 1", n)
	}
	// The result is handed out once; the id is free again.
	if err := p.CloseDevice(context.Background(), "psu"); err != nil {
		t.Errorf("third close err = %v, want nil", err)
	}
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0}); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := ports(); len(got) != 2 || closeCount(got[1]) != 0 || p.device("psu") == nil {
		t.Fatalf("the new session was closed or not opened (ports %d)", len(got))
	}
	if err := p.CloseDevice(context.Background(), "psu"); err != nil {
		t.Errorf("close of the new session err = %v", err)
	}
	if n := closeCount(ports()[1]); n != 1 {
		t.Errorf("second port closed %d times, want 1", n)
	}
}

func TestOpenWaitsForBackgroundCloseAndReturnsItsError(t *testing.T) {
	p, ports := backgroundClosePlugin(t)
	unlock := startTimedOutClose(t, p)
	done := make(chan error, 1)
	go func() { done <- p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0}) }()
	select {
	case err := <-done:
		unlock()
		t.Fatalf("open returned %v before the background close ran", err)
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	var err error
	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("open did not return after the lock was released")
	}
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "MAY STILL BE ON") ||
		!strings.Contains(err.Error(), "not opened") {
		t.Errorf("open err = %v, want the background close's MAY STILL BE ON and not opened", err)
	}
	if got := ports(); len(got) != 1 || closeCount(got[0]) != 1 || p.device("psu") != nil {
		t.Fatalf("after the background close: ports %d, device open %v", len(got), p.device("psu") != nil)
	}
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0}); err != nil {
		t.Fatalf("open after collecting the background error: %v", err)
	}
	if err := p.CloseDevice(context.Background(), "psu"); err != nil {
		t.Errorf("close err = %v", err)
	}
}

// closeRegisteredInGap runs call and holds it after its first check for a
// pending close, before it takes the id lock. Meanwhile a close gives up on
// the lock, continues in the background and finishes. call then goes on and
// its result is returned.
func closeRegisteredInGap(t *testing.T, p *Plugin, call func() error) error {
	t.Helper()
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0, "off_on_close": true}); err != nil {
		t.Fatal(err)
	}
	inGap, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	p.gapHook = func() {
		// Hold only call; the close below passes through.
		if held.CompareAndSwap(false, true) {
			close(inGap)
			<-release
		}
	}
	done := make(chan error, 1)
	go func() { done <- call() }()
	<-inGap
	l := p.idLock("psu")
	l.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := p.CloseDevice(ctx, "psu"); status.Code(err) != codes.DeadlineExceeded {
		l.Unlock()
		close(release)
		t.Fatalf("close waiting on the lock err = %v, want DeadlineExceeded", err)
	}
	p.mu.Lock()
	pc := p.closing["psu"]
	p.mu.Unlock()
	l.Unlock()
	if pc == nil {
		close(release)
		t.Fatal("the timed-out close is not pending")
	}
	select {
	case <-pc.done:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("the background close did not finish")
	}
	close(release)
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("call did not return")
		return nil
	}
}

func TestOpenRechecksBackgroundCloseUnderLock(t *testing.T) {
	p, ports := backgroundClosePlugin(t)
	err := closeRegisteredInGap(t, p, func() error {
		return p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0})
	})
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "MAY STILL BE ON") ||
		!strings.Contains(err.Error(), "not opened") {
		t.Fatalf("open err = %v, want the background close's MAY STILL BE ON and not opened", err)
	}
	if got := ports(); len(got) != 1 || closeCount(got[0]) != 1 || p.device("psu") != nil {
		t.Fatalf("after the open: ports %d, device open %v", len(got), p.device("psu") != nil)
	}
	// Nothing is left pending: a new session opens, and closing it closes it.
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0}); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := p.CloseDevice(context.Background(), "psu"); err != nil {
		t.Errorf("close of the new session err = %v, want nil", err)
	}
	if got := ports(); len(got) != 2 || closeCount(got[1]) != 1 || p.device("psu") != nil {
		t.Fatalf("the new session was not closed (ports %d)", len(got))
	}
}

func TestCloseRechecksBackgroundCloseUnderLock(t *testing.T) {
	p, ports := backgroundClosePlugin(t)
	err := closeRegisteredInGap(t, p, func() error {
		return p.CloseDevice(context.Background(), "psu")
	})
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "MAY STILL BE ON") {
		t.Fatalf("close err = %v, want the background close's MAY STILL BE ON", err)
	}
	if n := closeCount(ports()[0]); n != 1 {
		t.Errorf("first port closed %d times, want 1", n)
	}
	// The old result is not left for the next open.
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 40.0}); err != nil {
		t.Fatalf("open after the close: %v", err)
	}
	if err := p.CloseDevice(context.Background(), "psu"); err != nil {
		t.Errorf("close of the new session err = %v, want nil", err)
	}
	if got := ports(); len(got) != 2 || closeCount(got[1]) != 1 {
		t.Fatalf("the new session was not closed (ports %d)", len(got))
	}
}

func TestWaitForBackgroundCloseHonorsContext(t *testing.T) {
	p, ports := backgroundClosePlugin(t)
	unlock := startTimedOutClose(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := p.OpenDevice(ctx, "psu", nil); status.Code(err) != codes.DeadlineExceeded {
		t.Errorf("open waiting for the background close err = %v, want DeadlineExceeded", err)
	}
	unlock()
	// The result stays pending for the next caller.
	if err := p.CloseDevice(context.Background(), "psu"); !strings.Contains(fmt.Sprint(err), "MAY STILL BE ON") {
		t.Errorf("close after the timed-out open err = %v, want MAY STILL BE ON", err)
	}
	if n := closeCount(ports()[0]); n != 1 {
		t.Errorf("port closed %d times, want 1", n)
	}
}

func TestInvokeCanceledContextChecksBeforeOpenAndWrites(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	opened := 0
	entry := Entry{ID: "psu", Path: "/dev/fake", Baud: 2400, Source: "env"}
	p := NewWith(
		func() ([]Entry, error) { return []Entry{entry}, nil },
		func(Entry, string, int) (Port, error) {
			opened++
			return &scriptedPort{reply: func(cmd string) string {
				if cmd == "L" {
					return good
				}
				return ""
			}}, nil
		},
	)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := p.Invoke(ctx, &pluginv1.InvokeRequest{DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status"})
	if status.Code(err) != codes.Canceled {
		t.Fatalf("canceled invoke err = %v, want Canceled", err)
	}
	if opened != 0 {
		t.Errorf("opener called %d times for canceled invoke, want 0", opened)
	}

	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd == "L" {
			return good
		}
		return ""
	}}
	p2 := pluginWithPort(sp)
	if err := p2.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	sp.mu.Lock()
	before := len(sp.writes)
	sp.mu.Unlock()
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	_, err = p2.Invoke(ctx2, &pluginv1.InvokeRequest{DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status"})
	if status.Code(err) != codes.Canceled {
		t.Errorf("canceled invoke on open device err = %v, want Canceled", err)
	}
	sp.mu.Lock()
	after := len(sp.writes)
	sp.mu.Unlock()
	if after != before {
		t.Errorf("canceled invoke wrote %d commands, want 0", after-before)
	}
	_ = p2.CloseDevice(context.Background(), "psu")
}

func TestInvokeDeadlineInterruptsSlowRead(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	var calls int
	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd == "B" {
			return "B100\r\n"
		}
		if cmd != "L" {
			return ""
		}
		calls++
		if calls == 1 {
			return good
		}
		return "" // silent: simulate a stalled reply
	}}
	p := pluginWithPort(sp)
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 2000.0}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.Invoke(ctx, &pluginv1.InvokeRequest{DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status"})
	if status.Code(err) != codes.DeadlineExceeded {
		t.Errorf("deadline invoke err = %v, want DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 800*time.Millisecond {
		t.Errorf("deadline took %s, want ~120ms not full 2s timeout", d)
	}
	// The cancellation must not leave the device mutex/port wedged.
	sp.mu.Lock()
	calls = 0
	sp.mu.Unlock()
	if _, err := p.Invoke(context.Background(), &pluginv1.InvokeRequest{DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status"}); err != nil {
		t.Errorf("status after deadline abort: %v", err)
	}
	_ = p.CloseDevice(context.Background(), "psu")
}

func TestInvokeCancelInterruptsSlowRead(t *testing.T) {
	const good = "V05.00A0.000W000.0U20I10.00P200F000010\r\n"
	var calls int
	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd == "B" {
			return "B100\r\n"
		}
		if cmd != "L" {
			return ""
		}
		calls++
		if calls == 1 {
			return good
		}
		return ""
	}}
	p := pluginWithPort(sp)
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 2000.0}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := p.Invoke(ctx, &pluginv1.InvokeRequest{DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status"})
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if status.Code(err) != codes.Canceled {
			t.Errorf("canceled slow read err = %v, want Canceled", err)
		}
		if d := time.Since(start); d > 800*time.Millisecond {
			t.Errorf("cancel took %s, want prompt interruption", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled invoke did not return promptly")
	}
	sp.mu.Lock()
	calls = 0
	sp.mu.Unlock()
	if _, err := p.Invoke(context.Background(), &pluginv1.InvokeRequest{DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status"}); err != nil {
		t.Errorf("status after cancel abort: %v", err)
	}
	_ = p.CloseDevice(context.Background(), "psu")
}

func TestNextSessionResyncsAfterAbandonedExchange(t *testing.T) {
	// Every transient invoke opens a new session on the same serial link.
	// When an earlier session abandoned an exchange, its late L reply can
	// still arrive, so the next session must resynchronise before its first
	// L instead of starting as if the link were clean.
	const (
		oldStatus = "V12.00A0.000W000.0U20I0.10P002F000010\r\n"
		newStatus = "V03.30A0.000W000.0U20I0.10P001F000010\r\n"
	)
	setup := func(t *testing.T, lose func(l int) bool) (*Plugin, *scriptedPort, *int) {
		t.Helper()
		ls := 0
		staleDue := false
		sp := &scriptedPort{}
		sp.reply = func(cmd string) string {
			stale := ""
			if staleDue {
				staleDue = false
				stale = oldStatus // the abandoned L reply arrives late
			}
			switch cmd {
			case "B":
				return stale + "B100\r\n"
			case "L":
				ls++
				if lose(ls) {
					staleDue = true
					return ""
				}
				if ls == 1 {
					return stale + oldStatus
				}
				return stale + newStatus
			}
			return stale
		}
		entry := Entry{ID: "psu", Path: "/dev/fake", Baud: 2400, Source: "env"}
		p := NewWith(
			func() ([]Entry, error) { return []Entry{entry}, nil },
			func(Entry, string, int) (Port, error) {
				sp.mu.Lock()
				sp.closed = false
				sp.mu.Unlock()
				return sp, nil
			},
		)
		return p, sp, &ls
	}
	statusCall := func(p *Plugin, timeout time.Duration) (*pluginv1.InvokeResponse, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		return p.Invoke(ctx, &pluginv1.InvokeRequest{DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status"})
	}
	writesFrom := func(sp *scriptedPort, n int) []string {
		sp.mu.Lock()
		defer sp.mu.Unlock()
		return append([]string(nil), sp.writes[n:]...)
	}
	checkFresh := func(t *testing.T, resp *pluginv1.InvokeResponse, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("next session status: %v", err)
		}
		if v := resp.GetResult().AsMap()["voltage_v"]; v != 3.3 {
			t.Errorf("next session voltage_v = %v, want 3.3 (the stale 12 V reply was used)", v)
		}
	}

	t.Run("after a transient status lost its reply", func(t *testing.T) {
		p, sp, _ := setup(t, func(l int) bool { return l == 2 }) // the status L, after the probe
		if _, err := statusCall(p, 150*time.Millisecond); status.Code(err) != codes.DeadlineExceeded {
			t.Fatalf("first status err = %v, want DeadlineExceeded", err)
		}
		n := len(writesFrom(sp, 0))
		resp, err := statusCall(p, 5*time.Second)
		checkFresh(t, resp, err)
		if got := strings.Join(writesFrom(sp, n), "|"); got != "B|L|L" {
			t.Errorf("next session writes = %s, want resync B before the probe L", got)
		}
	})

	t.Run("after an open whose probe lost its reply", func(t *testing.T) {
		p, sp, _ := setup(t, func(l int) bool { return l == 1 }) // the probe L
		if _, err := statusCall(p, 100*time.Millisecond); status.Code(err) != codes.DeadlineExceeded {
			t.Fatalf("first status err = %v, want DeadlineExceeded", err)
		}
		n := len(writesFrom(sp, 0))
		resp, err := statusCall(p, 5*time.Second)
		checkFresh(t, resp, err)
		if got := writesFrom(sp, n); len(got) == 0 || got[0] != "B" {
			t.Errorf("next session writes = %v, want resync B first", got)
		}
	})

	t.Run("every session resynchronises, a clean link too", func(t *testing.T) {
		p, sp, _ := setup(t, func(int) bool { return false })
		for i := 0; i < 2; i++ {
			if _, err := statusCall(p, 5*time.Second); err != nil {
				t.Fatal(err)
			}
		}
		if got := strings.Join(writesFrom(sp, 0), "|"); got != "B|L|L|B|L|L" {
			t.Errorf("writes = %s, want resync B, probe L and status L per session", got)
		}
	})
}

func TestTransientLeaseHonorsContextDeadline(t *testing.T) {
	opened := 0
	var sp *scriptedPort
	entry := Entry{ID: "psu", Path: "/dev/fake", Baud: 2400, Source: "env"}
	p := NewWith(
		func() ([]Entry, error) { return []Entry{entry}, nil },
		func(Entry, string, int) (Port, error) {
			opened++
			sp = &scriptedPort{reply: func(string) string { return "" }}
			return sp, nil
		},
	)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.Invoke(ctx, &pluginv1.InvokeRequest{DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status"})
	if status.Code(err) != codes.DeadlineExceeded {
		t.Errorf("lease probe deadline err = %v, want DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 800*time.Millisecond {
		t.Errorf("lease probe deadline took %s, want ~100ms not full 2s timeout", d)
	}
	if opened != 1 {
		t.Errorf("opened = %d, want 1", opened)
	}
	if sp == nil {
		t.Fatal("no port created")
	}
	sp.mu.Lock()
	closes, closed := sp.closeCount, sp.closed
	sp.mu.Unlock()
	if closes != 1 || !closed {
		t.Errorf("timed-out probe port closes=%d closed=%v, want 1/true", closes, closed)
	}
}

func TestSetOutputHonorsContextCancelDuringSettle(t *testing.T) {
	f := newFakePSP()
	p := newTestPlugin(f)
	if err := p.OpenDevice(context.Background(), "psu", nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.Invoke(ctx, &pluginv1.InvokeRequest{
		DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "set_output",
		Args: mustStruct(t, map[string]any{"on": false}),
	})
	if status.Code(err) != codes.DeadlineExceeded {
		t.Errorf("set_output cancel err = %v, want DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 400*time.Millisecond {
		t.Errorf("set_output cancel took %s, want prompt (~80ms)", d)
	}
	if _, err := p.Invoke(context.Background(), &pluginv1.InvokeRequest{DeviceId: "psu", Capability: pluginv1.CapPowerSource, Method: "status"}); err != nil {
		t.Errorf("status after canceled set_output: %v", err)
	}
	_ = p.CloseDevice(context.Background(), "psu")
}

func TestDeviceConvenienceHelpers(t *testing.T) {
	f := newFakePSP()
	e := Entry{ID: "psu", Source: "fake", Fake: true, Baud: 2400}
	opts := defaultOptions(e)
	d, err := openDevice(func(Entry, string, int) (Port, error) { return f, nil }, e, opts)
	if err != nil {
		t.Fatalf("openDevice: %v", err)
	}
	t.Cleanup(func() {
		if err := d.close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	st, err := d.setOutputCtx(context.Background(), true)
	if err != nil {
		t.Fatalf("setOutputCtx(true): %v", err)
	}
	if !st.OutputOn {
		t.Error("setOutputCtx(true) status output_on = false")
	}
	st, err = d.setOutputCtx(context.Background(), false)
	if err != nil {
		t.Fatalf("setOutputCtx(false): %v", err)
	}
	if st.OutputOn {
		t.Error("setOutputCtx(false) status output_on = true")
	}
}

func TestFakePersistsAcrossCalls(t *testing.T) {
	t.Setenv(HostsEnv, "")
	t.Setenv(FakeEnv, "1")
	p := New()
	res := mustInvoke(t, p, FakeID, "status", nil)
	if res["output_on"] != false || res["voltage_v"] != 0.0 {
		t.Fatalf("initial fake status = %#v", res)
	}
	mustInvoke(t, p, FakeID, "set_voltage", map[string]any{"mv": 3300.0})
	mustInvoke(t, p, FakeID, "set_current_limit", map[string]any{"ma": 250.0})
	mustInvoke(t, p, FakeID, "set_output", map[string]any{"on": true})
	res = mustInvoke(t, p, FakeID, "status", nil)
	if res["output_on"] != true || res["voltage_v"] != 3.3 || res["current_limit_a"] != 0.25 {
		t.Errorf("fake status after transient calls = %#v", res)
	}
	mustInvoke(t, p, FakeID, "set_output", map[string]any{"on": false})
}

func mustStruct(t *testing.T, m map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(m)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func fakeDevice(t *testing.T) (*fakePSP, *device) {
	t.Helper()
	f := newFakePSP()
	if err := f.SetDTR(true); err != nil {
		t.Fatal(err)
	}
	return f, &device{port: f, timeout: time.Second}
}

func fakeSend(t *testing.T, d *device, cmd string) {
	t.Helper()
	if err := d.writeLocked(cmd + "\r"); err != nil {
		t.Fatalf("write %q: %v", cmd, err)
	}
}

func fakeStatus(t *testing.T, d *device) protocol.Status {
	t.Helper()
	st, err := d.status()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func fakeQuery(t *testing.T, d *device, cmd string) string {
	t.Helper()
	line, err := d.queryLocked(cmd + "\r")
	if err != nil {
		t.Fatalf("query %q: %v", cmd, err)
	}
	return line
}

// TestFakePSPHardwareFidelity covers the hardware quirks the synthetic device
// models so unit tests do not rely on unphysical defaults.
func TestFakePSPHardwareFidelity(t *testing.T) {
	// A-format terminator CR CR LF.
	_, rawDev := fakeDevice(t)
	if err := rawDev.writeLocked("L\r"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 128)
	n, err := rawDev.port.Read(buf)
	if err != nil || n == 0 {
		t.Fatalf("read raw L: %d %v", n, err)
	}
	if raw := string(buf[:n]); !strings.HasSuffix(raw, "\r\r\n") || !strings.HasPrefix(raw, "V00.00") {
		t.Errorf("raw L = %q, want A-format CR CR LF and leading-zero V00.00", raw)
	}

	// Initial limits and V readback while output off.
	_, d := fakeDevice(t)
	st := fakeStatus(t, d)
	if st.VoltageV != 0 || st.VoltageLimitV != 20 || st.CurrentLimitA != 9.99 || st.PowerLimitW != 199 || st.OutputOn {
		t.Fatalf("initial status = %+v", st)
	}
	fakeSend(t, d, "SV 5.00")
	if st = fakeStatus(t, d); st.VoltageV != 5 {
		t.Errorf("V readback while output off = %v, want 5.00", st.VoltageV)
	}
	fakeSend(t, d, "SU 05")
	fakeSend(t, d, "SV 20.00")
	if st = fakeStatus(t, d); st.VoltageV != 5 || st.VoltageLimitV != 5 {
		t.Errorf("SV clamped by U: V=%v U=%d", st.VoltageV, st.VoltageLimitV)
	}

	// SI rounding and clamping, and coupling to P.
	fakeSend(t, d, "SI 1.105")
	st = fakeStatus(t, d)
	if st.CurrentLimitA != 1.11 || st.PowerLimitW != 6 {
		t.Errorf("SI 1.105 -> I=%v P=%d, want 1.11/6", st.CurrentLimitA, st.PowerLimitW)
	}
	fakeSend(t, d, "SI 0.005")
	st = fakeStatus(t, d)
	if st.CurrentLimitA != 0.01 || st.PowerLimitW != 0 {
		t.Errorf("SI 0.005 -> I=%v P=%d, want 0.01/0", st.CurrentLimitA, st.PowerLimitW)
	}
	fakeSend(t, d, "SI 10.00")
	st = fakeStatus(t, d)
	if st.CurrentLimitA != 9.99 || st.PowerLimitW != 50 {
		t.Errorf("SI 10.00 at U5 -> I=%v P=%d, want 9.99/50", st.CurrentLimitA, st.PowerLimitW)
	}

	// Coupling matrix sequence observed on hardware.
	_, d = fakeDevice(t)
	fakeSend(t, d, "SU 10")
	fakeSend(t, d, "SI 5.00")
	st = fakeStatus(t, d)
	if st.VoltageLimitV != 10 || st.CurrentLimitA != 5 || st.PowerLimitW != 50 {
		t.Errorf("U10 SI5 -> %+v", st)
	}
	fakeSend(t, d, "SP 10")
	st = fakeStatus(t, d)
	if st.CurrentLimitA != 1 || st.PowerLimitW != 10 {
		t.Errorf("SP10 at U10 -> I=%v P=%d", st.CurrentLimitA, st.PowerLimitW)
	}
	fakeSend(t, d, "SU 5")
	st = fakeStatus(t, d)
	if st.VoltageLimitV != 5 || st.PowerLimitW != 5 {
		t.Errorf("SU5 with I1 -> U=%d P=%d", st.VoltageLimitV, st.PowerLimitW)
	}
	fakeSend(t, d, "SP 1")
	st = fakeStatus(t, d)
	if st.CurrentLimitA != 0.2 || st.PowerLimitW != 1 {
		t.Errorf("SP1 at U5 -> I=%v P=%d", st.CurrentLimitA, st.PowerLimitW)
	}

	// SUM/SIM/SPM/SP boundaries.
	_, d = fakeDevice(t)
	fakeSend(t, d, "SIM")
	st = fakeStatus(t, d)
	if st.CurrentLimitA != 9.99 || st.PowerLimitW != 199 {
		t.Errorf("SIM -> I=%v P=%d, want 9.99/199", st.CurrentLimitA, st.PowerLimitW)
	}
	fakeSend(t, d, "SPM")
	st = fakeStatus(t, d)
	if st.PowerLimitW != 199 || st.CurrentLimitA != 9.95 {
		t.Errorf("SPM -> I=%v P=%d, want 9.95/199", st.CurrentLimitA, st.PowerLimitW)
	}
	fakeSend(t, d, "SP 200")
	st = fakeStatus(t, d)
	if st.PowerLimitW != 199 || st.CurrentLimitA != 9.95 {
		t.Errorf("SP 200 -> I=%v P=%d, want 9.95/199", st.CurrentLimitA, st.PowerLimitW)
	}
	fakeSend(t, d, "SI 10.00")
	st = fakeStatus(t, d)
	if st.CurrentLimitA != 9.99 || st.PowerLimitW != 200 {
		t.Errorf("SI 10.00 at U20 -> I=%v P=%d, want 9.99/200", st.CurrentLimitA, st.PowerLimitW)
	}
	fakeSend(t, d, "SUM")
	st = fakeStatus(t, d)
	if st.VoltageLimitV != 20 {
		t.Errorf("SUM U=%d, want 20", st.VoltageLimitV)
	}

	// Increment commands (coarse/fine), offsets and queries.
	_, d = fakeDevice(t)
	fakeSend(t, d, "SV 5.00")
	fakeSend(t, d, "SV+")
	if st = fakeStatus(t, d); st.VoltageV != 6 {
		t.Errorf("coarse SV+ V=%v, want 6", st.VoltageV)
	}
	fakeSend(t, d, "SV-")
	fakeSend(t, d, "KF")
	fakeSend(t, d, "SV+")
	if st = fakeStatus(t, d); st.VoltageV != 5.01 {
		t.Errorf("fine SV+ V=%v, want 5.01", st.VoltageV)
	}
	fakeSend(t, d, "SV-")
	fakeSend(t, d, "KN")
	fakeSend(t, d, "SU 10")
	fakeSend(t, d, "SI 1.00")
	fakeSend(t, d, "SI+")
	if st = fakeStatus(t, d); st.CurrentLimitA != 1.10 || st.PowerLimitW != 11 {
		t.Errorf("coarse SI+ I=%v P=%d, want 1.10/11", st.CurrentLimitA, st.PowerLimitW)
	}
	fakeSend(t, d, "SI-")
	fakeSend(t, d, "KF")
	fakeSend(t, d, "SI+")
	if st = fakeStatus(t, d); st.CurrentLimitA != 1.01 {
		t.Errorf("fine SI+ I=%v, want 1.01", st.CurrentLimitA)
	}
	fakeSend(t, d, "SI-")
	fakeSend(t, d, "KN")
	fakeSend(t, d, "SP 10")
	fakeSend(t, d, "SP+")
	if st = fakeStatus(t, d); st.PowerLimitW != 11 || st.CurrentLimitA != 1.10 {
		t.Errorf("SP+ -> I=%v P=%d, want 1.10/11", st.CurrentLimitA, st.PowerLimitW)
	}
	fakeSend(t, d, "SP-")
	if got := fakeQuery(t, d, "B"); got != "B100" {
		t.Errorf("B = %q, want B100", got)
	}
	if got := fakeQuery(t, d, "D"); got != "D50" {
		t.Errorf("D = %q, want D50", got)
	}
	if got := fakeQuery(t, d, "Q"); got != "Q0000000" {
		t.Errorf("Q = %q, want Q0000000", got)
	}
	fakeSend(t, d, "SB+")
	if got := fakeQuery(t, d, "B"); got != "B101" {
		t.Errorf("SB+ -> B=%q, want B101", got)
	}
	fakeSend(t, d, "SB-")
	fakeSend(t, d, "SD+")
	if got := fakeQuery(t, d, "D"); got != "D51" {
		t.Errorf("SD+ -> D=%q, want D51", got)
	}
	fakeSend(t, d, "SD-")
	if got := fakeQuery(t, d, "B"); got != "B100" {
		t.Errorf("B restored = %q", got)
	}
	if got := fakeQuery(t, d, "D"); got != "D50" {
		t.Errorf("D restored = %q", got)
	}
	if got := fakeQuery(t, d, "P"); got != "P10" {
		t.Errorf("P query = %q, want P10 (unpadded)", got)
	}
}

func TestSetpointVerificationRetriesAndFails(t *testing.T) {
	mkStatus := func(u int) string {
		return fmt.Sprintf("V05.00A0.000W000.0U%02dI9.99P199F000010\r\n", u)
	}
	// First status after SU 12 is stale (U20); polling within the bounded
	// window picks up U12 without resending the command.
	calls := 0
	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd != "L" {
			return ""
		}
		calls++
		if calls <= 2 {
			return mkStatus(20)
		}
		return mkStatus(12)
	}}
	p := pluginWithPort(sp)
	if err := p.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	res, err := invoke(t, p, "psu", "set_voltage_limit", map[string]any{"v": 12.0})
	if err != nil {
		t.Fatalf("set_voltage_limit with delayed status: %v", err)
	}
	if res["effective"].(map[string]any)["voltage_limit_v"] != 12.0 {
		t.Errorf("effective = %#v", res["effective"])
	}
	sp.mu.Lock()
	writes := append([]string(nil), sp.writes...)
	sp.mu.Unlock()
	if strings.Join(writes, "|") != "B|L|SU 12|L|L" {
		t.Errorf("writes = %v, want open resync, probe, SU 12, stale L, fresh L", writes)
	}
	_ = p.CloseDevice(context.Background(), "psu")

	// A status that never reflects the requested setting must fail with a
	// "status not updated" error rather than returning the old value.
	stale := &scriptedPort{reply: func(cmd string) string {
		if cmd == "L" {
			return mkStatus(20)
		}
		return ""
	}}
	p2 := pluginWithPort(stale)
	if err := p2.OpenDevice(context.Background(), "psu", map[string]any{"timeout_ms": 200.0}); err != nil {
		t.Fatal(err)
	}
	_, err = invoke(t, p2, "psu", "set_voltage_limit", map[string]any{"v": 12.0})
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "setpoint status not updated") ||
		!strings.Contains(err.Error(), ResultUnknown) {
		t.Errorf("stale status err = %v, want Unavailable with setpoint status not updated and %s", err, ResultUnknown)
	}
	_ = p2.CloseDevice(context.Background(), "psu")
}

func TestNewInvalidHostsEnvReportsSkippedEntries(t *testing.T) {
	t.Setenv(HostsEnv, "psu=/dev/ttyUSB0,broken,y=/dev/ttyUSB1@0")
	t.Setenv(FakeEnv, "0")
	_, err := New().ListDevices(context.Background())
	if err == nil || !strings.Contains(err.Error(), "invalid entries") ||
		!strings.Contains(err.Error(), "broken") || !strings.Contains(err.Error(), "/dev/ttyUSB1@0") {
		t.Errorf("ListDevices with invalid hosts err = %v", err)
	}
}
