//go:build linux

package psp

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/faronov/hwlab/internal/testutil"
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
