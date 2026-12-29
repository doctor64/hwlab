package pcap

import (
	"bytes"
	"encoding/binary"
	"os"
	"strings"
	"testing"
)

// Recorded timing/radio metadata comes from a real 10 s capture. MAC frames
// are synthetic so the fixture contains no original network identities.
func TestReadRealCaptureFixture(t *testing.T) {
	f, err := os.Open("../../testdata/real/nrf802154-ch15-10s.pcapng")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	ng, err := ReadNG(f)
	if err != nil {
		t.Fatal(err)
	}
	if ng.LinkType != LinkIEEE802154TAP {
		t.Errorf("link type = %d", ng.LinkType)
	}
	if len(ng.Packets) != 335 {
		t.Fatalf("packets = %d, want 335", len(ng.Packets))
	}
	for i := 1; i < len(ng.Packets); i++ {
		if ng.Packets[i].TsNs < ng.Packets[i-1].TsNs {
			t.Fatalf("timestamps not monotone at %d", i)
		}
	}

	if !strings.Contains(ng.Comment, "clock.") {
		t.Errorf("ISB comment lacks clock metadata: %q", ng.Comment)
	}
}

func TestRadioFixturesContainOnlySyntheticMACFrames(t *testing.T) {
	for _, path := range []string{
		"../../testdata/real/nrf802154-ch15-10s.pcapng",
		"../../testdata/real-session/2026-10-06T183751Z-zigbee-power/artifacts/radio/nrf802154-ch15.pcapng",
	} {
		t.Run(path, func(t *testing.T) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(raw, []byte("NRFFIXTURE000001")) {
				t.Fatal("radio interface must use the documented fictional identifier")
			}
			capture, err := ReadNG(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			for i, packet := range capture.Packets {
				frame := packet.Data
				if capture.LinkType == LinkIEEE802154TAP {
					if len(frame) < 4 {
						t.Fatalf("packet %d: short TAP header", i)
					}
					header := int(binary.LittleEndian.Uint16(frame[2:4]))
					if header < 4 || header > len(frame) {
						t.Fatalf("packet %d: invalid TAP size %d", i, header)
					}
					frame = frame[header:]
				}
				expected := []byte{0x02, 0x00, 0x01}
				if len(frame) >= 9 {
					expected = []byte{0x41, 0x88, 0x01, 0xfe, 0xca, 0x01, 0x00, 0x02, 0x00}
				}
				if len(frame) < len(expected) || !bytes.Equal(frame[:len(expected)], expected) ||
					!bytes.Equal(frame[len(expected):], make([]byte, len(frame)-len(expected))) {
					t.Fatalf("packet %d: non-synthetic MAC bytes in privacy-safe fixture", i)
				}
			}
		})
	}
}

// Recorded timing, TAP metadata and lengths of a real CC2531 capture; every
// MAC frame is synthetic so the fixture contains no original network identities.
func TestCC2531FixtureContainsOnlySyntheticMACFrames(t *testing.T) {
	path := "../../testdata/real-cc2531-sniffer/2026-12-26T194502Z-cc2531-live/artifacts/rf/cc2531-ch11.pcapng"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("0451:16ae@1-4")) {
		t.Fatal("interface must use the documented fictional topology id")
	}
	if bytes.Contains(raw, []byte("0451:16ae@1-12.6")) {
		t.Fatal("pcapng leaks the bench topology id")
	}
	capture, err := ReadNG(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if capture.LinkType != LinkIEEE802154TAP || len(capture.Packets) != 41 || capture.Received != 41 {
		t.Fatalf("capture: link=%d packets=%d received=%d", capture.LinkType, len(capture.Packets), capture.Received)
	}
	if capture.Packets[0].TsNs != 123_234_512 || capture.Packets[40].TsNs != 2_732_229_439 {
		t.Errorf("recorded timestamps changed: first=%d last=%d", capture.Packets[0].TsNs, capture.Packets[40].TsNs)
	}
	for i, packet := range capture.Packets {
		if i > 0 && packet.TsNs < capture.Packets[i-1].TsNs {
			t.Fatalf("timestamps not monotone at %d", i)
		}
		frame := packet.Data
		if len(frame) < 4 {
			t.Fatalf("packet %d: short TAP header", i)
		}
		header := int(binary.LittleEndian.Uint16(frame[2:4]))
		if header < 4 || header > len(frame) {
			t.Fatalf("packet %d: invalid TAP size %d", i, header)
		}
		frame = frame[header:]
		var want []byte
		if len(frame) == 3 {
			want = []byte{0x02, 0x00, byte(i + 1)}
		} else {
			prefix := []byte{0x41, 0x88, 0x01, 0xfe, 0xca, 0x01, 0x00, 0x02, 0x00}
			if len(frame) < len(prefix) {
				t.Fatalf("packet %d: unexpected frame length %d", i, len(frame))
			}
			want = append(prefix, make([]byte, len(frame)-len(prefix))...)
		}
		if !bytes.Equal(frame, want) {
			t.Fatalf("packet %d: non-synthetic MAC bytes in privacy-safe fixture", i)
		}
	}
}
