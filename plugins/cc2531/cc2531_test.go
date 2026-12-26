package cc2531

import (
	"slices"
	"testing"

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
