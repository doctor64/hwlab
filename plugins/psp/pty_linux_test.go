//go:build linux

package psp

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/faronov/hwlab/internal/app"
	"github.com/faronov/hwlab/internal/config"
	"github.com/faronov/hwlab/internal/experiment"
	"github.com/faronov/hwlab/internal/policy"
	"github.com/faronov/hwlab/internal/testutil"
	"github.com/faronov/hwlab/internal/timeline"
	pluginv1 "github.com/faronov/hwlab/pkg/api/pluginv1"
)

// openPTY returns the master side of a pseudo terminal and the path of its
// slave. A pty is a real kernel tty, so the real serial opener and termios
// code run without hardware.
func openPTY(t *testing.T) (*os.File, string) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pty support: %v", err)
	}
	t.Cleanup(func() { testutil.CheckError(t, m.Close()) })
	rc, err := m.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var path string
	var ioerr error
	if err := rc.Control(func(fd uintptr) {
		if ioerr = unix.IoctlSetPointerInt(int(fd), unix.TIOCSPTLCK, 0); ioerr != nil {
			return
		}
		var n int
		if n, ioerr = unix.IoctlGetInt(int(fd), unix.TIOCGPTN); ioerr == nil {
			path = fmt.Sprintf("/dev/pts/%d", n)
		}
	}); err != nil || ioerr != nil {
		t.Skipf("pty setup: %v %v", err, ioerr)
	}
	return m, path
}

// serveFake answers the PSP commands written to the pty master side.
func serveFake(t *testing.T, master *os.File, f *fakePSP) {
	t.Helper()
	_ = f.SetDTR(true)
	go func() {
		buf := make([]byte, 256)
		for {
			n, err := master.Read(buf)
			if err != nil {
				return
			}
			if n == 0 {
				continue
			}
			_, _ = f.Write(buf[:n])
			f.mu.Lock()
			out := append([]byte(nil), f.tx...)
			f.tx = f.tx[:0]
			f.mu.Unlock()
			if len(out) > 0 {
				_, _ = master.Write(out)
			}
		}
	}()
}

func waitOutput(t *testing.T, f *fakePSP, want bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		got := f.outputOn
		f.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("output_on = %v, want %v", got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPluginOverPTY(t *testing.T) {
	master, slave := openPTY(t)
	f := newFakePSP()
	serveFake(t, master, f)
	t.Setenv(HostsEnv, "psu="+slave)

	p := New()
	ctx := context.Background()
	// A pty does not carry a usable DTR, so the test opens with dtr:false;
	// real hardware keeps the default true.
	if err := p.OpenDevice(ctx, "psu", map[string]any{"dtr": false, "off_on_close": true, "timeout_ms": 1000.0}); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, p, "psu", "set_voltage", map[string]any{"mv": 1200.0})
	mustInvoke(t, p, "psu", "set_current_limit", map[string]any{"ma": 250.0})
	res := mustInvoke(t, p, "psu", "set_output", map[string]any{"on": true})
	st := res["status"].(map[string]any)
	if st["output_on"] != true || st["voltage_v"] != 1.2 {
		t.Errorf("status after output on: %#v", st)
	}
	if err := p.CloseDevice(ctx, "psu"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	v, i := f.voltageMV, f.currentMA
	f.mu.Unlock()
	if v != 1200 || i != 250 {
		t.Errorf("device setpoints after close: v=%d i=%d", v, i)
	}
	waitOutput(t, f, false)
}

func testControlExperiment() *experiment.Experiment {
	return &experiment.Experiment{
		Name:     "psp-pty-control",
		Duration: experiment.Duration(400 * time.Millisecond),
		Devices: []experiment.DeviceSpec{{
			Alias: "psu", Plugin: "psp", Device: "psu",
			Requires: []string{pluginv1.CapPowerSource},
			Config:   map[string]any{"dtr": false, "off_on_close": true, "timeout_ms": 1000.0},
		}},
		Steps: []experiment.Step{
			{Name: "v", At: experiment.Duration(30 * time.Millisecond), Device: "psu", Call: "PowerSource.set_voltage", Args: map[string]any{"mv": 3300.0}},
			{Name: "i", At: experiment.Duration(60 * time.Millisecond), Device: "psu", Call: "PowerSource.set_current_limit", Args: map[string]any{"ma": 1500.0}},
			{Name: "on", At: experiment.Duration(90 * time.Millisecond), Device: "psu", Call: "PowerSource.set_output", Args: map[string]any{"on": true}},
		},
	}
}

// TestControlDeviceThroughCore runs the built plugin binary over a pty inside
// a hwlab experiment: the three dangerous steps become invoke events on the
// timeline, and off_on_close switches the output off when the run ends.
func TestControlDeviceThroughCore(t *testing.T) {
	ctx := context.Background()
	master, slave := openPTY(t)
	f := newFakePSP()
	serveFake(t, master, f)
	t.Setenv(HostsEnv, "psu="+slave)

	cfg := config.Config{Home: t.TempDir(), PluginPaths: []string{testutil.BuildPlugin(t, "psp")}}
	cfg.SessionsDir = filepath.Join(cfg.Home, "sessions")
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	a := app.New(cfg, log)
	t.Cleanup(func() { a.Close(ctx) })

	// Dangerous steps are refused before anything runs without confirmation.
	if _, err := a.RunExperiment(ctx, testControlExperiment(), false); !policy.IsConfirmationRequired(err) {
		t.Fatalf("unconfirmed run: want confirmation-required, got %v", err)
	}
	f.mu.Lock()
	commands := f.commandCount
	f.mu.Unlock()
	if commands != 0 {
		t.Fatalf("unconfirmed run sent %d commands", commands)
	}

	res, err := a.RunExperiment(ctx, testControlExperiment(), true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "complete" || res.Error != "" || len(res.Warnings) != 0 {
		t.Fatalf("run: %+v", res)
	}
	evs, err := a.QueryTimeline(app.TimelineQuery{Session: res.SessionID, Types: []string{timeline.TypeInvoke}})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 3 {
		t.Fatalf("want 3 invoke events, got %d: %+v", len(evs), evs)
	}
	for _, e := range evs {
		if e.Data["ok"] != true {
			t.Errorf("step failed: %+v", e)
		}
	}
	if evs[0].Data["step"] != "v" || evs[1].Data["step"] != "i" || evs[2].Data["step"] != "on" {
		t.Errorf("step order: %+v", evs)
	}
	if got := evs[0].Data["result"].(map[string]any)["mv"]; got != 3300.0 {
		t.Errorf("set_voltage result = %v: %+v", got, evs[0].Data)
	}
	if got := evs[2].Data["result"].(map[string]any)["on"]; got != true {
		t.Errorf("set_output result = %v: %+v", got, evs[2].Data)
	}

	// Replay serves the recorded invoke events without the plugin or pty.
	b := app.New(config.Config{Home: cfg.Home, SessionsDir: cfg.SessionsDir},
		slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { b.Close(ctx) })
	if err := b.UseReplay(res.SessionID); err != nil {
		t.Fatal(err)
	}
	replayed, err := b.QueryTimeline(app.TimelineQuery{Session: res.SessionID, Types: []string{timeline.TypeInvoke}})
	if err != nil || len(replayed) != 3 {
		t.Fatalf("replayed invoke events: %d, %v", len(replayed), err)
	}
	for i := range replayed {
		if replayed[i].Data["step"] != evs[i].Data["step"] || replayed[i].TimestampNs != evs[i].TimestampNs {
			t.Errorf("replayed event %d differs: %+v vs %+v", i, replayed[i], evs[i])
		}
	}
	if strings.TrimSpace(res.SessionID) == "" {
		t.Error("missing session id")
	}

	f.mu.Lock()
	v, i := f.voltageMV, f.currentMA
	f.mu.Unlock()
	if v != 3300 || i != 1500 {
		t.Errorf("device setpoints v=%d i=%d", v, i)
	}
	waitOutput(t, f, false)
}
