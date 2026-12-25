package psp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/faronov/hwlab/plugins/psp/protocol"
	"github.com/faronov/hwlab/plugins/uart"
)

const (
	// DefaultBaud is the documented RS-232 setting of the PSP series.
	DefaultBaud = 2400
	// DefaultTimeout covers a 2400 baud reply (an L line is ~50 bytes, about
	// 0.21 s on the wire) plus device processing.
	DefaultTimeout = 2 * time.Second
	// outputOffSettle is how long a real PSP-2010 takes to reflect KOD in the
	// net status flag (observed 0.3-0.4 s).
	outputOffSettle = 500 * time.Millisecond
	// maxReplyBytes bounds a response line; valid replies are < 64 bytes.
	maxReplyBytes = 256
	// probeAttempts bounds retries of the read-only L probe at open; the first
	// reply after a fresh adapter open was once corrupted in its first field.
	probeAttempts   = 3
	probeRetryDelay = 100 * time.Millisecond
)

// Port is the serial line the PSP plugin needs. plugins/uart's Port satisfies
// it (pure Go, no cgo).
type Port interface {
	io.ReadWriteCloser
	SetReadTimeout(d time.Duration) error
	SetDTR(on bool) error
	ResetInput() error
}

// OpenPort opens a serial port in the mode the supply uses (8N1, no flow
// control) at baud. It is a variable so tests can replace it; production code
// uses uart.OpenPort.
func OpenPort(path string, baud int) (Port, error) {
	p, err := uart.OpenPort(path, uart.Mode{
		Baud: baud, DataBits: 8, Parity: "none", StopBits: "1", Flow: uart.FlowNone,
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

type device struct {
	id     string
	path   string
	baud   int
	port   Port
	model  string
	rating protocol.Profile
	// timeout bounds one command-response exchange.
	timeout time.Duration
	// offOnClose sends KOD before the port closes, for experiments that opt in.
	offOnClose bool

	mu sync.Mutex // serialises commands and status exchanges
}

// openDevice connects and probes the line with L. A port that does not answer
// with a parseable L reply is not a PSP (or the cable/DTR is wrong).
func openDevice(open Opener, e Entry, opts options) (*device, error) {
	port, err := open(e, opts.path, opts.baud)
	if err != nil {
		return nil, err
	}
	if opts.dtr {
		if err := port.SetDTR(true); err != nil {
			_ = port.Close()
			return nil, fmt.Errorf("assert DTR (needed for pin 4 / +12 V and readback): %w", err)
		}
	}
	d := &device{
		id:         e.ID,
		path:       opts.path,
		baud:       opts.baud,
		port:       port,
		model:      opts.model,
		rating:     opts.profile,
		timeout:    opts.timeout,
		offOnClose: opts.offOnClose,
	}
	var probeErr error
	for attempt := 0; attempt < probeAttempts; attempt++ {
		if _, err := d.status(); err == nil {
			return d, nil
		} else {
			probeErr = err
		}
		if attempt+1 < probeAttempts {
			time.Sleep(probeRetryDelay)
		}
	}
	_ = port.Close()
	return nil, fmt.Errorf("probe with L failed (want a GW Instek PSP on %s at %d 8N1; use a GTL-232A-type cable with DTR wired to pin 4, and check permissions): %w", opts.path, opts.baud, probeErr)
}

// status sends L and returns the decoded reply.
func (d *device) status() (protocol.Status, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.statusLocked()
}

// execute optionally sends a mutating command and then reads L. The device
// acknowledges no set command, so the follow-up L is the only confirmation.
func (d *device) execute(command string) (protocol.Status, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if command != "" {
		if err := d.writeLocked(command); err != nil {
			return protocol.Status{}, err
		}
		if command == protocol.OutputOff() {
			// The output-off relay/status changes ~0.3-0.4 s after KOD; an
			// immediate L would return the stale output_on value.
			time.Sleep(outputOffSettle)
		}
	}
	return d.statusLocked()
}

func (d *device) statusLocked() (protocol.Status, error) {
	reply, err := d.queryLocked(protocol.CmdStatus())
	if err != nil {
		return protocol.Status{}, err
	}
	st, err := protocol.ParseStatus(reply)
	if err != nil {
		return protocol.Status{}, fmt.Errorf("malformed L reply %q: %w", reply, err)
	}
	return st, nil
}

func (d *device) writeLocked(command string) error {
	if err := d.port.ResetInput(); err != nil {
		return fmt.Errorf("flush input: %w", err)
	}
	if _, err := io.WriteString(d.port, command); err != nil {
		return fmt.Errorf("write command: %w", err)
	}
	return nil
}

// queryLocked writes one command and reads one response line. One command is
// outstanding at a time; no retry is attempted after a timeout because a late
// reply would desynchronise the next exchange.
func (d *device) queryLocked(command string) (string, error) {
	if err := d.writeLocked(command); err != nil {
		return "", err
	}
	deadline := time.Now().Add(d.timeout)
	var buf []byte
	tmp := make([]byte, 64)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return "", fmt.Errorf("no reply within %s", d.timeout)
		}
		if err := d.port.SetReadTimeout(remaining); err != nil {
			return "", fmt.Errorf("set read timeout: %w", err)
		}
		n, err := d.port.Read(tmp)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", io.ErrUnexpectedEOF
			}
			return "", fmt.Errorf("read reply: %w", err)
		}
		if n == 0 {
			if time.Now().After(deadline) {
				return "", fmt.Errorf("no reply within %s", d.timeout)
			}
			continue
		}
		buf = append(buf, tmp[:n]...)
		if len(buf) > maxReplyBytes {
			return "", fmt.Errorf("reply exceeds %d bytes", maxReplyBytes)
		}
		if idx := bytes.IndexByte(buf, '\n'); idx >= 0 {
			line := string(buf[:idx+1])
			return protocol.StripTerminator(line)
		}
	}
}

// close sends KOD first only when the device was opened with off_on_close.
// A plain transient invoke never sets that option, so an explicit set_output
// survives the end of the call.
func (d *device) close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var offErr error
	if d.offOnClose {
		offErr = d.writeLocked(protocol.OutputOff())
		if offErr == nil {
			// KOD takes ~0.3-0.4 s to switch the output off; wait before
			// Close drops the line so the unit is really off before the
			// port disappears.
			time.Sleep(outputOffSettle)
		}
	}
	closeErr := d.port.Close()
	if closeErr != nil {
		return closeErr
	}
	return offErr
}
