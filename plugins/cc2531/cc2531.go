// Package cc2531 is the hwlab plugin for TI CC2531 USB dongles used as
// IEEE 802.15.4 sniffers.
//
// The plugin supports two firmware formats without flashing or replacing the
// firmware on the dongle: TI SmartRF Packet Sniffer firmware (receive-only;
// Phase 1) and Killerbee-compatible Bumblebee firmware (capture and injection;
// Phase 2). Firmware is selected from the USB descriptors before any
// firmware-specific command is sent.
package cc2531

import (
	"context"
	"fmt"
	"maps"
	"math"
	"sort"
	"strconv"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/faronov/hwlab/internal/decode"
	"github.com/faronov/hwlab/internal/progarg"
	"github.com/faronov/hwlab/internal/usb"
	pluginv1 "github.com/faronov/hwlab/pkg/api/pluginv1"
	"github.com/faronov/hwlab/plugins/cc2531/protocol"
)

// USB identity of the CC2531 sniffer dongle. Both TI Packet Sniffer and
// Bumblebee firmware present the same VID/PID; the interface endpoints
// distinguish the firmware format.
const (
	VID = 0x0451
	PID = 0x16ae

	// FirmwareTI is the receive-only TI SmartRF Packet Sniffer firmware.
	FirmwareTI = "ti-packet-sniffer"
)

// Entry is one discovered CC2531 device and the descriptor facts needed to
// identify its firmware format.
type Entry struct {
	ID        string
	Dev       usb.Device
	Firmware  string
	Interface int
	BulkIn    uint8
	MaxPacket int
}

// Lister enumerates CC2531 devices.
type Lister func() []Entry

// Opener claims one interface of a device.
type Opener func(e Entry, iface int, opt usb.OpenOptions) (usb.Port, error)

// Plugin implements pluginsdk.Plugin.
type Plugin struct {
	list Lister
	open Opener
	dec  *decode.Tshark

	mu   sync.Mutex
	cfg  map[string]map[string]any
	busy map[string]bool
}

// New returns the plugin for the host's CC2531 dongles.
func New() *Plugin {
	return NewWith(func() []Entry { return scanEntries(usb.DefaultRoot) }, defaultOpen)
}

// NewWith injects enumeration and interface opening (tests).
func NewWith(l Lister, o Opener) *Plugin {
	return &Plugin{
		list: l, open: o, dec: &decode.Tshark{},
		cfg: map[string]map[string]any{}, busy: map[string]bool{},
	}
}

func defaultOpen(e Entry, iface int, opt usb.OpenOptions) (usb.Port, error) {
	return usb.Open(e.Dev, iface, opt)
}

func (p *Plugin) decoder() *decode.Tshark {
	if p.dec != nil {
		return p.dec
	}
	return &decode.Tshark{}
}

// DeviceID is the topology-based identity of the dongle. The TI sniffer
// firmware reports no USB serial number, so its USB port name is the stable
// identity (bus/address numbers change on re-enumeration).
func DeviceID(d usb.Device) string {
	return fmt.Sprintf("%04x:%04x@%s", d.VID, d.PID, d.SysName)
}

func nameEntries(es []Entry) []Entry {
	for i := range es {
		if es[i].ID == "" {
			es[i].ID = DeviceID(es[i].Dev)
		}
	}
	sort.Slice(es, func(i, j int) bool { return es[i].ID < es[j].ID })
	return es
}

// scanEntries discovers TI-firmware dongles below a sysfs root (Linux) or the
// IORegistry (macOS when root is usb.DefaultRoot). It never opens the device.
func scanEntries(root string) []Entry {
	var es []Entry
	for _, d := range usb.Scan(root, func(vid, pid uint16) bool { return vid == VID && pid == PID }) {
		if e, ok := entryFromDevice(d); ok {
			es = append(es, e)
		}
	}
	return nameEntries(es)
}

// entryFromDevice recognizes the TI Packet Sniffer descriptor: interface 0
// with a bulk IN endpoint and no bulk OUT endpoint. Bumblebee firmware has a
// bulk OUT endpoint as well and is handled by its own backend in Phase 2;
// unknown layouts are left alone.
func entryFromDevice(d usb.Device) (Entry, bool) {
	if d.VID != VID || d.PID != PID {
		return Entry{}, false
	}
	ifc, ok := d.Iface(0)
	if !ok {
		return Entry{}, false
	}
	in, out, maxPacket := ifc.BulkEndpoints()
	if in == 0 || out != 0 {
		return Entry{}, false
	}
	return Entry{
		Dev: d, Firmware: FirmwareTI, Interface: 0,
		BulkIn: in, MaxPacket: maxPacket,
	}, true
}

func caps(ids ...string) []*pluginv1.Capability {
	out := make([]*pluginv1.Capability, len(ids))
	for i, id := range ids {
		out[i] = &pluginv1.Capability{Id: id, Version: 1}
	}
	return out
}

func spec(capName, name, desc, schema string) *pluginv1.MethodSpec {
	return &pluginv1.MethodSpec{
		Capability: capName, Name: name, Danger: pluginv1.Danger_DANGER_SAFE,
		Description: desc, ArgsSchemaJson: schema,
	}
}

func deviceCaps() []*pluginv1.Capability {
	return caps(pluginv1.CapPacketCapture, pluginv1.CapTimedCapture, pluginv1.CapArtifactExport)
}

// Info implements pluginsdk.Plugin.
func (p *Plugin) Info() *pluginv1.PluginInfo {
	return &pluginv1.PluginInfo{
		Id: "cc2531", Name: "TI CC2531 IEEE 802.15.4 sniffer", Vendor: "hwlab", Version: "0.1.0",
		Capabilities: caps(
			pluginv1.CapPacketCapture,
			pluginv1.CapTimedCapture,
			pluginv1.CapArtifactExport,
			pluginv1.CapProtocolDecode,
		),
		Methods: []*pluginv1.MethodSpec{
			spec(pluginv1.CapPacketCapture, "scan",
				"listen on each channel for dwell_ms and report packet counts and RSSI; args: channels (e.g. \"11-26\" or \"15,20\"), dwell_ms, min_packets",
				`{"type":"object","properties":{"channels":{"type":"string"},"dwell_ms":{"type":"number"},"min_packets":{"type":"number"}}}`),
			spec(pluginv1.CapProtocolDecode, "tshark_status",
				"report whether tshark is available for decoding", ""),
			spec(pluginv1.CapProtocolDecode, "decode_pcap",
				"decode a pcap/pcapng artifact with tshark; args: path, limit",
				`{"type":"object","required":["path"],"properties":{"path":{"type":"string"},"limit":{"type":"number"}}}`),
		},
	}
}

// ListDevices implements pluginsdk.Plugin. Discovery only reads descriptors
// and never opens the device or sends a firmware command.
func (p *Plugin) ListDevices(context.Context) ([]*pluginv1.Device, error) {
	var out []*pluginv1.Device
	for _, e := range p.list() {
		out = append(out, &pluginv1.Device{
			Id:           e.ID,
			Name:         "TI CC2531 packet sniffer",
			Serial:       e.Dev.Serial,
			Transport:    "usb",
			Capabilities: deviceCaps(),
			Properties: map[string]string{
				"vid":          fmt.Sprintf("%04x", e.Dev.VID),
				"pid":          fmt.Sprintf("%04x", e.Dev.PID),
				"product":      e.Dev.Product,
				"firmware":     e.Firmware,
				"receive_only": "true",
				"usb_bus":      strconv.Itoa(e.Dev.Bus),
				"usb_address":  strconv.Itoa(e.Dev.Address),
				"sysname":      e.Dev.SysName,
				"interface":    strconv.Itoa(e.Interface),
				"bulk_in":      fmt.Sprintf("0x%02x", e.BulkIn),
			},
		})
	}
	return out, nil
}

// ValidateChannel checks an IEEE 802.15.4 2.4 GHz channel number from plugin
// configuration.
func ValidateChannel(v any) (int, error) {
	bad := fmt.Errorf("channel must be an integer in [%d,%d]", protocol.MinChannel, protocol.MaxChannel)
	var ch int
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x != math.Trunc(x) || x < float64(protocol.MinChannel) || x > float64(protocol.MaxChannel) {
			return 0, bad
		}
		ch = int(x)
	case int:
		ch = x
	case int32:
		ch = int(x)
	case int64:
		if x < int64(protocol.MinChannel) || x > int64(protocol.MaxChannel) {
			return 0, fmt.Errorf("channel %d out of range [%d,%d]", x, protocol.MinChannel, protocol.MaxChannel)
		}
		ch = int(x)
	default:
		return 0, bad
	}
	if ch < protocol.MinChannel || ch > protocol.MaxChannel {
		return 0, fmt.Errorf("channel %d out of range [%d,%d]", ch, protocol.MinChannel, protocol.MaxChannel)
	}
	return ch, nil
}

func validateConfig(cfg map[string]any) (int, bool, error) {
	ch := 0
	if v, ok := cfg["channel"]; ok {
		var err error
		if ch, err = ValidateChannel(v); err != nil {
			return 0, false, err
		}
	}
	wantDec := true
	if v, ok := cfg["decode"]; ok {
		b, ok := v.(bool)
		if !ok {
			return 0, false, fmt.Errorf("decode must be a boolean")
		}
		wantDec = b
	}
	return ch, wantDec, nil
}

// OpenDevice implements pluginsdk.Plugin; it validates configuration only and
// never touches the device.
func (p *Plugin) OpenDevice(_ context.Context, id string, cfg map[string]any) error {
	if _, _, err := validateConfig(cfg); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cfg[id] = maps.Clone(cfg)
	return nil
}

// CloseDevice implements pluginsdk.Plugin; it clears configuration without
// sending anything to the device.
func (p *Plugin) CloseDevice(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.cfg, id)
	return nil
}

func (p *Plugin) acquire(id string) (func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy[id] {
		return nil, status.Errorf(codes.FailedPrecondition, "%q is already in use by another capture or scan", id)
	}
	p.busy[id] = true
	return func() {
		p.mu.Lock()
		delete(p.busy, id)
		p.mu.Unlock()
	}, nil
}

func (p *Plugin) resolve(id string) (Entry, error) {
	if p.list != nil {
		for _, e := range p.list() {
			if e.ID == id {
				if e.Firmware != FirmwareTI {
					return Entry{}, status.Errorf(codes.FailedPrecondition, "CC2531 %q reports firmware %q; TI Packet Sniffer firmware is required for capture", id, e.Firmware)
				}
				return e, nil
			}
		}
	}
	return Entry{}, status.Errorf(codes.NotFound, "CC2531 sniffer %q is not connected; check `hwlab devices`", id)
}

// Invoke implements pluginsdk.Plugin.
func (p *Plugin) Invoke(ctx context.Context, req *pluginv1.InvokeRequest) (*pluginv1.InvokeResponse, error) {
	args := req.GetArgs().AsMap()
	if err := progarg.CheckCall(p.Info().GetMethods(), req.GetCapability(), req.GetMethod(), args); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	var res map[string]any
	var err error
	switch req.GetCapability() + "." + req.GetMethod() {
	case pluginv1.CapPacketCapture + ".scan":
		res, err = p.scan(ctx, req.GetDeviceId(), args)
	case pluginv1.CapProtocolDecode + ".tshark_status":
		res = map[string]any{}
		if path, aerr := p.decoder().Available(); aerr != nil {
			res["available"] = false
			res["hint"] = aerr.Error()
		} else {
			res["available"] = true
			res["path"] = path
		}
	case pluginv1.CapProtocolDecode + ".decode_pcap":
		res, err = p.decodePcap(ctx, args)
	default:
		return nil, status.Errorf(codes.Unimplemented, "cc2531 %s.%s is not implemented yet", req.GetCapability(), req.GetMethod())
	}
	if err != nil {
		return nil, err
	}
	st, err := structpb.NewStruct(res)
	if err != nil {
		return nil, err
	}
	return &pluginv1.InvokeResponse{Result: st}, nil
}
