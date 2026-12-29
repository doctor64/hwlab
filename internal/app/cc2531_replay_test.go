package app_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/faronov/hwlab/internal/app"
	"github.com/faronov/hwlab/internal/config"
	"github.com/faronov/hwlab/internal/experiment"
	"github.com/faronov/hwlab/internal/pcap"
	"github.com/faronov/hwlab/internal/replay"
	"github.com/faronov/hwlab/internal/testutil"
)

// The fixture is a real TI CC2531 + TI Packet Sniffer session (channel 11,
// 3 s, 41 packets including one with the CRC-OK bit clear): recorded packet
// times, lengths, RSSI/LQI/CRC status, device timestamps and capture-clock
// bounds are retained, while every MAC frame was replaced with synthetic bytes
// and the USB topology id with a fictional identifier. It must answer timeline
// queries, open its pcapng artifact and replay with no plugin or hardware.
func TestRealCC2531SessionReplaysWithoutHardware(t *testing.T) {
	ctx := context.Background()
	src := filepath.Join(testutil.ModuleRoot(t), "testdata", "real-cc2531-sniffer")
	if _, err := os.Stat(filepath.Join(src, "2026-12-26T194502Z-cc2531-live", "session.json")); err != nil {
		t.Skip("fixture missing")
	}
	a := app.New(config.Config{Home: t.TempDir(), SessionsDir: src}, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { a.Close(ctx) })

	check := func(a *app.App, ref string, replayed bool) {
		t.Helper()
		info, err := a.SessionInfo(ref)
		if err != nil {
			t.Fatal(err)
		}
		if len(info.Meta.Devices) != 1 || len(info.Meta.Captures) != 1 {
			t.Fatalf("devices=%d captures=%d", len(info.Meta.Devices), len(info.Meta.Captures))
		}
		d := info.Meta.Devices[0]
		if replayed {
			if d.Alias != "rf" || d.PluginID != replay.PluginID || d.DeviceID != "rf" {
				t.Fatalf("replayed device = %+v", d)
			}
		} else if d.Alias != "rf" || d.PluginID != "cc2531" || d.DeviceID != "0451:16ae@1-4" {
			t.Fatalf("device = %+v", d)
		}
		c := info.Meta.Captures[0]
		if c.Clock == nil || c.Clock.ResolutionNs != 31 || !c.Clock.ErrorMinBounded || c.Clock.ErrorMinNs != -1_600_000 || c.Clock.ErrorMaxBounded {
			t.Fatalf("recorded CC2531 clock bounds lost: %+v", c.Clock)
		}
		if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "CRC-OK bit clear") {
			t.Fatalf("warnings = %v", c.Warnings)
		}
		if len(info.Artifacts) != 1 || info.Artifacts[0] != "artifacts/rf/cc2531-ch11.pcapng" {
			t.Fatalf("artifacts = %v", info.Artifacts)
		}

		pk, err := a.QueryTimeline(app.TimelineQuery{Session: ref, Types: []string{"packet"}, Limit: 100})
		if err != nil || len(pk) != 41 {
			t.Fatalf("packets: %d err=%v", len(pk), err)
		}
		for i, e := range pk {
			if !replayed && e.DeviceID != "0451:16ae@1-4" {
				t.Fatalf("packet %d device = %q", i, e.DeviceID)
			}
			if i > 0 && e.TimestampNs < pk[i-1].TimestampNs {
				t.Fatalf("packet timestamps not monotone at %d", i)
			}
			hex := e.Data["hex"].(string)
			if len(hex) != 2*int(e.Data["len"].(float64)) {
				t.Fatalf("packet %d hex length %d vs len %v", i, len(hex), e.Data["len"])
			}
			seq := i + 1
			want := syntheticCC2531Frame(seq, int(e.Data["len"].(float64)))
			if hex != fmt.Sprintf("%x", want) {
				t.Fatalf("packet %d frame = %s, want synthetic %x", i, hex, want)
			}
		}
		if pk[0].TimestampNs != 123_234_512 || pk[40].TimestampNs != 2_732_229_439 {
			t.Errorf("recorded packet times changed: first=%d last=%d", pk[0].TimestampNs, pk[40].TimestampNs)
		}
		if pk[21].Data["attr.crc_ok"] != "false" || !strings.Contains(pk[21].Summary, "crc bad") {
			t.Errorf("bad-CRC frame lost its status: %+v", pk[21])
		}
		if pk[0].Data["attr.dev_ts_ticks"] != "1379131" || pk[0].Data["rssi_dbm"] != float64(-65) || pk[0].Data["lqi"] != float64(106) {
			t.Errorf("first packet metadata changed: %+v", pk[0].Data)
		}

		logs, err := a.QueryTimeline(app.TimelineQuery{Session: ref, Types: []string{"log"}, Limit: 10})
		if err != nil || len(logs) != 1 || !strings.Contains(logs[0].Summary, "CRC-OK bit clear") {
			t.Fatalf("log events: %+v err=%v", logs, err)
		}

		f, err := os.Open(filepath.Join(info.Dir, "artifacts", "rf", "cc2531-ch11.pcapng"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		ng, err := pcap.ReadNG(f)
		if err != nil || ng.LinkType != pcap.LinkIEEE802154TAP || len(ng.Packets) != 41 {
			t.Fatalf("pcapng: %+v err=%v", ng, err)
		}
		if ng.Received != 41 || !strings.Contains(ng.Comment, "channel=11") || !strings.Contains(ng.Comment, "firmware=ti-packet-sniffer") {
			t.Errorf("pcapng metadata: received=%d comment=%q", ng.Received, ng.Comment)
		}
		for i, p := range ng.Packets {
			if p.TsNs != pk[i].TimestampNs {
				t.Fatalf("pcapng packet %d ts %d != timeline %d", i, p.TsNs, pk[i].TimestampNs)
			}
			if len(p.Data) < 4 {
				t.Fatalf("pcapng packet %d short TAP header", i)
			}
			h := int(binary.LittleEndian.Uint16(p.Data[2:4]))
			if h < 4 || h > len(p.Data) {
				t.Fatalf("pcapng packet %d bad TAP header length %d", i, h)
			}
			want := syntheticCC2531Frame(i+1, len(p.Data)-h)
			if string(p.Data[h:]) != string(want) {
				t.Fatalf("pcapng packet %d frame is not synthetic", i)
			}
		}
	}
	check(a, "latest", false)

	if err := a.UseReplay("latest"); err != nil {
		t.Fatal(err)
	}
	a.Cfg.SessionsDir = t.TempDir()
	rr, err := a.RunExperiment(ctx, &experiment.Experiment{Name: "replay", Duration: experiment.Duration(4 * time.Second),
		Devices: []experiment.DeviceSpec{{Alias: "rf", Plugin: replay.PluginID, Device: "rf", Config: map[string]any{}}}}, false)
	if err != nil || rr.Status != "complete" {
		t.Fatalf("replay: %+v err=%v", rr, err)
	}
	check(a, rr.SessionID, true)
}

// The committed session must not carry the bench topology id or host paths.
func TestCC2531FixtureIsSanitized(t *testing.T) {
	root := filepath.Join(testutil.ModuleRoot(t), "testdata", "real-cc2531-sniffer", "2026-12-26T194502Z-cc2531-live")
	if _, err := os.Stat(filepath.Join(root, "session.json")); err != nil {
		t.Skip("fixture missing")
	}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if bytes.Contains(b, []byte("0451:16ae@1-12.6")) || bytes.Contains(b, []byte("/home/")) {
			t.Errorf("%s leaks the bench topology id or a home path", p)
		}
		if len(b) > 64<<10 {
			t.Errorf("%s is %d bytes: the session fixture must stay bounded", p, len(b))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func syntheticCC2531Frame(seq, n int) []byte {
	if n == 3 {
		return []byte{0x02, 0x00, byte(seq)}
	}
	prefix := []byte{0x41, 0x88, 0x01, 0xfe, 0xca, 0x01, 0x00, 0x02, 0x00}
	if n <= len(prefix) {
		return prefix[:n]
	}
	return append(prefix, make([]byte, n-len(prefix))...)
}
