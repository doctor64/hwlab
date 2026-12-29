package cc2531

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/faronov/hwlab/internal/usb"
	pluginv1 "github.com/faronov/hwlab/pkg/api/pluginv1"
)

func TestInfoScaffold(t *testing.T) {
	info := New().Info()
	if info.GetId() != "cc2531" {
		t.Fatalf("id = %q", info.GetId())
	}
	var gotCaps []string
	for _, c := range info.GetCapabilities() {
		gotCaps = append(gotCaps, c.GetId())
	}
	wantCaps := []string{
		pluginv1.CapPacketCapture,
		pluginv1.CapTimedCapture,
		pluginv1.CapArtifactExport,
		pluginv1.CapProtocolDecode,
	}
	if !slices.Equal(gotCaps, wantCaps) {
		t.Fatalf("capabilities = %v, want %v", gotCaps, wantCaps)
	}
	if slices.Contains(gotCaps, pluginv1.CapPacketInjection) {
		t.Fatal("Phase 1 TI firmware must not advertise PacketInjection")
	}

	gotMethods := map[string]bool{}
	for _, m := range info.GetMethods() {
		gotMethods[m.GetCapability()+"."+m.GetName()] = m.GetDanger() == pluginv1.Danger_DANGER_SAFE
	}
	for _, key := range []string{
		pluginv1.CapPacketCapture + ".scan",
		pluginv1.CapProtocolDecode + ".tshark_status",
		pluginv1.CapProtocolDecode + ".decode_pcap",
	} {
		if ok, present := gotMethods[key]; !present || !ok {
			t.Errorf("method %s missing or not safe: present=%v safe=%v", key, present, ok)
		}
	}
}

func writeSysFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeSysfs writes one USB device tree under root. endpoints maps endpoint
// directory suffix ("83") to its descriptor address/type/max-packet fields.
func fakeSysfs(t *testing.T, root, sysname string, attrs map[string]string, interface0 map[string]string, endpoints map[string][3]string) {
	t.Helper()
	dir := filepath.Join(root, "bus", "usb", "devices", sysname)
	for k, v := range attrs {
		writeSysFile(t, filepath.Join(dir, k), v)
	}
	if interface0 != nil {
		idir := filepath.Join(dir, sysname+":1.0")
		for k, v := range interface0 {
			writeSysFile(t, filepath.Join(idir, k), v)
		}
		for suffix, spec := range endpoints {
			ep := filepath.Join(idir, "ep_"+suffix)
			writeSysFile(t, filepath.Join(ep, "bEndpointAddress"), spec[0])
			writeSysFile(t, filepath.Join(ep, "type"), spec[1])
			writeSysFile(t, filepath.Join(ep, "wMaxPacketSize"), spec[2])
		}
	}
}

func tiDevice(t *testing.T, root string) {
	t.Helper()
	fakeSysfs(t, root, "1-4",
		map[string]string{
			"idVendor": "0451", "idProduct": "16ae", "bcdDevice": "5814",
			"busnum": "1", "devnum": "39", "manufacturer": "Texas Instruments",
			"product": "CC2531 USB Dongle", "bConfigurationValue": "1", "speed": "12",
		},
		map[string]string{
			"bInterfaceNumber": "00", "bInterfaceClass": "ff",
			"bInterfaceSubClass": "ff", "bInterfaceProtocol": "ff",
		},
		map[string][3]string{"83": {"83", "Bulk", "0040"}},
	)
}

func TestScanEntriesTI(t *testing.T) {
	root := t.TempDir()
	tiDevice(t, root)
	es := scanEntries(root)
	if len(es) != 1 {
		t.Fatalf("got %d entries, want 1", len(es))
	}
	e := es[0]
	if e.ID != "0451:16ae@1-4" || e.Firmware != FirmwareTI || e.Interface != 0 || e.BulkIn != 0x83 || e.MaxPacket != 64 {
		t.Fatalf("entry = %+v", e)
	}
	if e.Dev.VID != VID || e.Dev.PID != PID || e.Dev.Bus != 1 || e.Dev.Address != 39 || e.Dev.Serial != "" {
		t.Fatalf("device = %+v", e.Dev)
	}
}

func TestScanEntriesUsesDescriptorEndpoint(t *testing.T) {
	root := t.TempDir()
	fakeSysfs(t, root, "1-5",
		map[string]string{"idVendor": "0451", "idProduct": "16ae", "busnum": "1", "devnum": "40", "product": "CC2531 USB Dongle"},
		map[string]string{"bInterfaceNumber": "00", "bInterfaceClass": "ff"},
		map[string][3]string{"81": {"81", "Bulk", "0040"}},
	)
	es := scanEntries(root)
	if len(es) != 1 || es[0].BulkIn != 0x81 {
		t.Fatalf("entries = %+v", es)
	}
}

func TestScanEntriesIgnoresOtherDevicesAndLayouts(t *testing.T) {
	root := t.TempDir()
	// Unrelated VID/PID with a CC2531-like endpoint.
	fakeSysfs(t, root, "1-1",
		map[string]string{"idVendor": "0451", "idProduct": "16a2", "busnum": "1", "devnum": "1", "product": "CC Debugger"},
		map[string]string{"bInterfaceNumber": "00", "bInterfaceClass": "ff"},
		map[string][3]string{"83": {"83", "Bulk", "0040"}},
	)
	// CC2531 without a bulk IN endpoint.
	fakeSysfs(t, root, "1-2",
		map[string]string{"idVendor": "0451", "idProduct": "16ae", "busnum": "1", "devnum": "2"},
		map[string]string{"bInterfaceNumber": "00", "bInterfaceClass": "ff"},
		map[string][3]string{"83": {"83", "Interrupt", "0010"}},
	)
	// Bumblebee layout (bulk IN and OUT) is not TI Packet Sniffer firmware.
	fakeSysfs(t, root, "1-3",
		map[string]string{"idVendor": "0451", "idProduct": "16ae", "busnum": "1", "devnum": "3"},
		map[string]string{"bInterfaceNumber": "00", "bInterfaceClass": "ff"},
		map[string][3]string{"82": {"82", "Bulk", "0040"}, "03": {"03", "Bulk", "0040"}},
	)
	if es := scanEntries(root); len(es) != 0 {
		t.Fatalf("unexpected entries: %+v", es)
	}
}

func TestListDevicesIdentityAndCapabilities(t *testing.T) {
	root := t.TempDir()
	tiDevice(t, root)
	opened := false
	p := NewWith(func() []Entry { return scanEntries(root) }, func(Entry, int, usb.OpenOptions) (usb.Port, error) {
		opened = true
		return nil, nil
	})
	devs, err := p.ListDevices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if opened {
		t.Fatal("ListDevices opened the device")
	}
	if len(devs) != 1 {
		t.Fatalf("got %d devices, want 1", len(devs))
	}
	d := devs[0]
	if d.GetId() != "0451:16ae@1-4" || d.GetName() != "TI CC2531 packet sniffer" || d.GetTransport() != "usb" || d.GetSerial() != "" {
		t.Fatalf("device = %+v", d)
	}
	var gotCaps []string
	for _, c := range d.GetCapabilities() {
		gotCaps = append(gotCaps, c.GetId())
	}
	wantCaps := []string{pluginv1.CapPacketCapture, pluginv1.CapTimedCapture, pluginv1.CapArtifactExport}
	if !slices.Equal(gotCaps, wantCaps) {
		t.Fatalf("device capabilities = %v, want %v", gotCaps, wantCaps)
	}
	if slices.Contains(gotCaps, pluginv1.CapPacketInjection) {
		t.Fatal("TI firmware device must not advertise PacketInjection")
	}
	props := d.GetProperties()
	want := map[string]string{
		"vid": "0451", "pid": "16ae", "product": "CC2531 USB Dongle",
		"firmware": FirmwareTI, "receive_only": "true",
		"usb_bus": "1", "usb_address": "39", "sysname": "1-4",
		"interface": "0", "bulk_in": "0x83", "max_packet": "64",
	}
	for k, v := range want {
		if props[k] != v {
			t.Errorf("property %s = %q, want %q", k, props[k], v)
		}
	}
}
