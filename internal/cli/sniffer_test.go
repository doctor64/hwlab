package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/faronov/hwlab/internal/testutil"
)

func TestSnifferPluginFlagDefaultsAndHelp(t *testing.T) {
	root, _ := newRoot(io.Discard, io.Discard)
	sn, _, err := root.Find([]string{"sniffer"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"capture", "scan"} {
		cmd := findSubcommand(t, sn, name)
		f := cmd.Flags().Lookup("plugin")
		if f == nil {
			t.Fatalf("%s has no --plugin flag", name)
		}
		if f.DefValue != "nrf802154" {
			t.Errorf("%s --plugin default = %q, want nrf802154", name, f.DefValue)
		}
		if !strings.Contains(f.Usage, "cc2531") {
			t.Errorf("%s --plugin help = %q", name, f.Usage)
		}
		if !strings.Contains(cmd.Long, "--plugin") {
			t.Errorf("%s help does not mention --plugin", name)
		}
	}
	if !strings.Contains(sn.Short, "CC2531") {
		t.Errorf("sniffer short help = %q", sn.Short)
	}
}

func findSubcommand(t *testing.T, parent *cobra.Command, name string) *cobra.Command {
	t.Helper()
	for _, c := range parent.Commands() {
		if c.Name() == name {
			return c
		}
	}
	t.Fatalf("subcommand %q not found", name)
	return nil
}

func TestSnifferCaptureUsesSelectedPlugin(t *testing.T) {
	plugins := testutil.BuildFakePlugin(t)
	home := t.TempDir()
	t.Setenv("HWLAB_HOME", home)
	var out, errs bytes.Buffer
	code := Execute([]string{
		"--home", home, "--plugin-path", plugins,
		"sniffer", "capture", "--plugin", "fake", "--device", "radio0",
		"--channel", "15", "--duration", "30ms", "--no-decode",
	}, &out, &errs)
	if code != 0 {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, out.String(), errs.String())
	}
	if !strings.Contains(out.String(), "status:    complete") {
		t.Fatalf("capture output: %s\n%s", out.String(), errs.String())
	}
	matches, err := filepath.Glob(filepath.Join(home, "sessions", "*", "session.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("sessions = %v, err = %v", matches, err)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Devices []struct {
			PluginID string         `json:"plugin_id"`
			Config   map[string]any `json:"config"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	if len(meta.Devices) != 1 || meta.Devices[0].PluginID != "fake" || meta.Devices[0].Config["channel"] != 15.0 {
		t.Fatalf("session devices = %+v", meta.Devices)
	}
}

func TestSnifferScanUsesSelectedPlugin(t *testing.T) {
	plugins := testutil.BuildFakePlugin(t)
	home := t.TempDir()
	t.Setenv("HWLAB_HOME", home)
	var out, errs bytes.Buffer
	code := Execute([]string{
		"--home", home, "--plugin-path", plugins,
		"sniffer", "scan", "--plugin", "fake", "--device", "radio0",
		"--channels", "15", "--dwell", "10ms",
	}, &out, &errs)
	if code == 0 {
		t.Fatalf("scan with fake plugin unexpectedly succeeded: %s", out.String())
	}
	if !strings.Contains(errs.String(), `plugin "fake"`) || !strings.Contains(errs.String(), "PacketCapture.scan") {
		t.Fatalf("scan error did not identify selected plugin: %s", errs.String())
	}
}
