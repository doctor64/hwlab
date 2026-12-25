package psp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/faronov/hwlab/pkg/api/pluginv1"
	"github.com/faronov/hwlab/pkg/pluginsdk"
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
		return nil, err
	}
	return resp.GetResult().AsMap(), nil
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
	if len(info.GetDangerousConfigKeys()) != 0 {
		t.Errorf("dangerous config keys = %v", info.GetDangerousConfigKeys())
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
	got := parseHosts(" psu=/dev/ttyUSB0, bench=/dev/ttyUSB1@9600 , bad=, =x, noeq, x=/dev/tty2@nope, y=/dev/tty3@0")
	if len(got) != 3 {
		t.Fatalf("entries = %+v", got)
	}
	if got[0].ID != "psu" || got[0].Path != "/dev/ttyUSB0" || got[0].Baud != 2400 || got[0].Source != "env" {
		t.Errorf("entry 0 = %+v", got[0])
	}
	if got[1].ID != "bench" || got[1].Path != "/dev/ttyUSB1" || got[1].Baud != 9600 {
		t.Errorf("entry 1 = %+v", got[1])
	}
	// "@" without a numeric suffix is part of the path.
	if got[2].ID != "x" || got[2].Path != "/dev/tty2@nope" || got[2].Baud != 2400 {
		t.Errorf("entry 2 = %+v", got[2])
	}
}

func TestParseOptions(t *testing.T) {
	base := defaultOptions(Entry{ID: "psu", Path: "/dev/ttyUSB0", Baud: 2400, Source: "env"})
	o, err := parseOptions(base, map[string]any{
		"model": "PSP-603", "baud": 9600.0, "timeout_ms": 500.0, "port": "/dev/tty9", "dtr": false, "off_on_close": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.model != "PSP-603" || o.profile.MaxCurrentMA != 3500 || o.profile.SetVoltageStepMV != 20 ||
		o.baud != 9600 || o.timeout != 500*time.Millisecond || o.path != "/dev/tty9" || o.dtr || !o.offOnClose {
		t.Errorf("options = %+v", o)
	}
	if o2, err := parseOptions(base, map[string]any{"path": "/dev/tty8", "port": "/dev/tty8"}); err != nil || o2.path != "/dev/tty8" {
		t.Errorf("same path/port: %+v %v", o2, err)
	}
	bad := []map[string]any{
		{"model": "psp-999"}, {"model": 3.0}, {"baud": 0.0}, {"baud": 1.5}, {"timeout_ms": 0.0},
		{"timeout_ms": 60001.0}, {"path": ""}, {"path": "/dev/a", "port": "/dev/b"}, {"dtr": "yes"},
		{"off_on_close": 1.0}, {"typo": true},
	}
	for _, cfg := range bad {
		if _, err := parseOptions(base, cfg); err == nil {
			t.Errorf("parseOptions(%v) accepted", cfg)
		}
	}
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
	if res["voltage_v"] != 0.0 || res["power_limit_w"] != 200.0 || res["output_on"] != false {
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
	if st["voltage_v"] != 0.0 {
		t.Errorf("voltage readback with output off = %v", st["voltage_v"])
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
	if f.outputOn || f.voltageMV != 0 || f.currentMA != 10000 || f.powerW != 200 || f.voltageLimit != 20 {
		t.Errorf("state changed after rejected args: %+v", f)
	}
}

func TestModelLimitsAndResolutions(t *testing.T) {
	f := newFakePSP()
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
}

func (s *scriptedPort) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, errors.New("closed")
	}
	for _, b := range p {
		if b != '\r' {
			s.buf = append(s.buf, b)
			continue
		}
		cmd := string(s.buf)
		s.buf = s.buf[:0]
		s.writes = append(s.writes, cmd)
		if s.reply != nil {
			if r := s.reply(cmd); r != "" {
				s.tx = append(s.tx, r...)
			}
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
		n := copy(p, s.tx)
		s.tx = s.tx[n:]
		s.mu.Unlock()
		return n, nil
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
	s.closed = true
	return nil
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
	s.dtr = on
	return nil
}
func (s *scriptedPort) ResetInput() error {
	s.mu.Lock()
	defer s.mu.Unlock()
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
	const statusReply = "V05.00A0.000W000.0U20I10.00P200F101100\r\n"
	sp := &scriptedPort{reply: func(cmd string) string {
		if cmd == "L" {
			return statusReply
		}
		return ""
	}}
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
		"L", // probe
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
