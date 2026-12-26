// Package cc2531 is the hwlab plugin for TI CC2531 USB dongles used as
// IEEE 802.15.4 sniffers.
//
// The plugin supports two firmware formats without flashing or replacing the
// firmware on the dongle: TI SmartRF Packet Sniffer firmware (receive-only;
// Phase 1) and Killerbee-compatible Bumblebee firmware (capture and injection;
// Phase 2). Firmware is selected from the USB descriptors before any
// firmware-specific command is sent.
//
// This file is the Phase 1 scaffold: discovery, capture and scan are filled in
// by the following implementation steps.
package cc2531

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/faronov/hwlab/internal/progarg"
	pluginv1 "github.com/faronov/hwlab/pkg/api/pluginv1"
)

// Plugin implements pluginsdk.Plugin.
type Plugin struct{}

// New returns the CC2531 plugin.
func New() *Plugin { return &Plugin{} }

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

// ListDevices implements pluginsdk.Plugin.
func (p *Plugin) ListDevices(context.Context) ([]*pluginv1.Device, error) {
	return nil, nil
}

// OpenDevice implements pluginsdk.Plugin.
func (p *Plugin) OpenDevice(context.Context, string, map[string]any) error {
	return status.Error(codes.Unimplemented, "cc2531 device opening is not implemented yet")
}

// CloseDevice implements pluginsdk.Plugin.
func (p *Plugin) CloseDevice(context.Context, string) error { return nil }

// Invoke implements pluginsdk.Plugin.
func (p *Plugin) Invoke(_ context.Context, req *pluginv1.InvokeRequest) (*pluginv1.InvokeResponse, error) {
	args := req.GetArgs().AsMap()
	if err := progarg.CheckCall(p.Info().GetMethods(), req.GetCapability(), req.GetMethod(), args); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return nil, status.Errorf(codes.Unimplemented, "cc2531 %s.%s is not implemented yet", req.GetCapability(), req.GetMethod())
}
