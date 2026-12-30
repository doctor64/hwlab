package psp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/faronov/hwlab/internal/serialio"
	"github.com/faronov/hwlab/pkg/pluginsdk"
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
	// net status flag (observed ~0.3-0.5 s; KOE can be ignored while residual
	// current readback remains, cleared by a second KOD).
	outputOffSettle = 500 * time.Millisecond
	// maxReplyBytes bounds a response line; valid replies are < 64 bytes.
	maxReplyBytes = 256
	// outputVerifyAttempts bounds KOE/KOD sends when the status flag does not
	// confirm the requested state; both commands are idempotent.
	outputVerifyAttempts = 2
	outputVerifyTimeout  = 1 * time.Second
	outputVerifyPoll     = 100 * time.Millisecond
	// outputRollbackTimeout bounds the background KOD confirmation after a
	// power-on attempt whose result was not confirmed, independent of the
	// caller's context.
	outputRollbackTimeout = 3 * time.Second
	// setpointVerifyAttempts/Timeout bound verification of SV/SU/SI/SP
	// setpoint commands whose status must reflect the expected value.
	setpointVerifyAttempts = 2
	setpointVerifyTimeout  = 1 * time.Second
	setpointVerifyPoll     = 100 * time.Millisecond
	// residualCurrentThresholdA is the current readback above zero seen after
	// a first KOD (~0.009-0.011 A); KOE is ignored until a second KOD clears
	// it to 0.000.
	residualCurrentThresholdA = 0.0005
	// probeAttempts bounds retries of the read-only L probe at open; the first
	// reply after a fresh adapter open was once corrupted in its first field.
	probeAttempts   = 3
	probeRetryDelay = 100 * time.Millisecond
)

// ResultUnknown is the shared error-text marker for a failure after at least
// part of a mutating command was written.
const ResultUnknown = pluginsdk.ResultUnknown

var errResultUnknown = errors.New(ResultUnknown)

// errWriteStuck marks a port whose command write did not return in time. The
// serial driver's Write is a plain blocking system call that closing the port
// does not reliably interrupt, so the plugin stops waiting for it and refuses
// that port until the device is closed and opened again.
var errWriteStuck = errors.New("serial write did not complete")

// errWriterPending refuses to open a supply while a write that an earlier
// session gave up on has not returned: its remaining bytes may still go out,
// and the port is closed only when it returns.
var errWriterPending = errors.New("an earlier serial write to this supply has not returned yet")

// writeTracker is shared by every session of one configured supply. It counts
// writes that were given up on and have not returned. Such a write owns its
// port: it closes the port itself when it returns, and only then is it
// uncounted, so a new session cannot open the port while the old write could
// still reach it or its file descriptor.
type writeTracker struct {
	hanging atomic.Int32
}

func markResultUnknown(err error) error {
	if err == nil || errors.Is(err, errResultUnknown) {
		return err
	}
	return fmt.Errorf("%w: command was sent, result unknown: %w", errResultUnknown, err)
}

// writeError records whether any bytes of a failed write reached the port.
type writeError struct {
	sent bool
	err  error
}

func (e *writeError) Error() string { return e.err.Error() }
func (e *writeError) Unwrap() error { return e.err }

func writeMayHaveSent(err error) bool {
	var we *writeError
	return errors.As(err, &we) && we.sent
}

func sentErr(sent bool, err error) error {
	if err == nil {
		return nil
	}
	if sent || writeMayHaveSent(err) {
		return markResultUnknown(err)
	}
	return err
}

// Port is the serial line the PSP plugin needs. plugins/uart's Port satisfies
// it (pure Go, no cgo).
type Port interface {
	io.ReadWriteCloser
	SetReadTimeout(d time.Duration) error
	SetDTR(on bool) error
	ResetInput() error
}

// OpenPort opens a serial port in the mode the supply uses (8N1, no flow
// control) at baud, without changing DTR.
func OpenPort(path string, baud int) (Port, error) {
	return openPort(path, baud, nil)
}

// openSerial is uart.OpenPort; tests replace it to inspect the open Mode.
var openSerial = func(path string, mode uart.Mode) (Port, error) {
	return uart.OpenPort(path, mode)
}

func openPort(path string, baud int, dtr *bool) (Port, error) {
	mode := uart.Mode{
		Baud: baud, DataBits: 8, Parity: "none", StopBits: "1", Flow: uart.FlowNone,
	}
	if dtr != nil && !isPtyPath(path) {
		v := *dtr
		mode.DTR = &v
	}
	return openSerial(path, mode)
}

type dtrSetAtOpenPort struct{ Port }

func (dtrSetAtOpenPort) dtrSetAtOpen() {}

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
	// desynced records that an exchange was abandoned before its complete
	// reply was consumed; the next command must resynchronise first.
	desynced   bool
	desyncFrom string
	// stuck is set when a write did not return within its limit; a write may
	// still be in flight, so no further command is sent on this port, and
	// that write closes the port when it returns.
	stuck error
	// writes is the supply's tracker of abandoned writes.
	writes *writeTracker

	mu ctxLock // serialises commands and status exchanges
}

func isPtyPath(path string) bool {
	return strings.HasPrefix(path, "/dev/pts/") || path == "/dev/ptmx"
}

// openDevice connects and probes the line with L. A port that does not answer
// with a parseable L reply is not a PSP (or the cable/DTR is wrong).
func openDevice(open Opener, e Entry, opts options) (*device, error) {
	return openDeviceContext(context.Background(), open, e, opts, &writeTracker{})
}

// openDeviceContext opens and probes the supply. writes is the supply's
// tracker of abandoned writes; the open is refused while one has not
// returned.
func openDeviceContext(ctx context.Context, open Opener, e Entry, opts options, writes *writeTracker) (*device, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if writes == nil {
		writes = &writeTracker{}
	}
	if n := writes.hanging.Load(); n > 0 {
		return nil, fmt.Errorf("%w (%d pending); the port is closed when it returns, open again then", errWriterPending, n)
	}
	dtr := opts.dtr
	e.openDTR = &dtr
	port, err := open(e, opts.path, opts.baud)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = port.Close()
		return nil, err
	}
	if !isPtyPath(opts.path) {
		// dtr is the explicit desired DTR level: true asserts it (pin 4 /
		// +12 V), false deasserts it. PTYs have no modem lines and skip this.
		// defaultOpen applies it in the serial open mode; injected openers
		// that do not apply it there get the fallback SetDTR.
		if _, setAtOpen := port.(interface{ dtrSetAtOpen() }); !setAtOpen {
			if err := port.SetDTR(opts.dtr); err != nil {
				_ = port.Close()
				if opts.dtr {
					return nil, fmt.Errorf("assert DTR (needed for pin 4 / +12 V and readback): %w", err)
				}
				return nil, fmt.Errorf("deassert DTR: %w", err)
			}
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
		writes:     writes,
		// A late reply to an exchange that an earlier session abandoned (a
		// transient invoke lease, a failed open probe, another process) can
		// still arrive on this link. Start out of step, so the probe
		// resynchronises with B (Q if B fails) and discards such lines
		// before it sends L.
		desynced: true,
	}
	var probeErr error
	for attempt := 0; attempt < probeAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			probeErr = err
			break
		}
		if _, err := d.statusCtx(ctx); err == nil {
			return d, nil
		} else {
			probeErr = err
		}
		if ctx.Err() != nil {
			break
		}
		if attempt+1 < probeAttempts {
			if err := sleepContext(ctx, probeRetryDelay); err != nil {
				probeErr = err
				break
			}
		}
	}
	if d.stuck == nil {
		_ = port.Close()
	} // else the probe's abandoned write closes the port when it returns
	return nil, fmt.Errorf("probe with L failed (want a GW Instek PSP on %s at %d 8N1; use a GTL-232A-type cable with DTR wired to pin 4, and check permissions): %w", opts.path, opts.baud, probeErr)
}

// status sends L and returns the decoded reply.
func (d *device) status() (protocol.Status, error) {
	return d.statusCtx(context.Background())
}

func (d *device) statusCtx(ctx context.Context) (protocol.Status, error) {
	if err := d.mu.lock(ctx); err != nil {
		return protocol.Status{}, err
	}
	defer d.mu.Unlock()
	return d.statusLockedCtx(ctx)
}

// executeVerifiedCtx sends an idempotent setpoint command and verifies the
// expected field in L with bounded retries. If the device keeps reporting a
// stale value (dropped/delayed command), it returns an error instead of the
// old status as success.
func (d *device) executeVerifiedCtx(ctx context.Context, command, target string, verify func(protocol.Status) bool) (protocol.Status, error) {
	if err := d.mu.lock(ctx); err != nil {
		return protocol.Status{}, err
	}
	defer d.mu.Unlock()
	sent := false
	var last protocol.Status
	for attempt := 0; attempt < setpointVerifyAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return protocol.Status{}, sentErr(sent, err)
		}
		if err := d.writeLockedCtx(ctx, command); err != nil {
			return protocol.Status{}, sentErr(sent, err)
		}
		sent = true
		deadline := time.Now().Add(setpointVerifyTimeout)
		for {
			if err := ctx.Err(); err != nil {
				return protocol.Status{}, sentErr(sent, err)
			}
			st, err := d.statusLockedCtx(ctx)
			if err != nil {
				return protocol.Status{}, sentErr(sent, fmt.Errorf("read status after %s: %w", target, err))
			}
			last = st
			if verify(st) {
				return st, nil
			}
			if time.Now().After(deadline) {
				break
			}
			if err := sleepContext(ctx, setpointVerifyPoll); err != nil {
				return protocol.Status{}, sentErr(sent, err)
			}
		}
	}
	return last, sentErr(sent, fmt.Errorf("setpoint status not updated (not confirmed) after %d commands (%s; last L reply %q)", setpointVerifyAttempts, target, last.Reply))
}

// setOutputCtx sends KOE/KOD and verifies the output_on flag in the subsequent
// L reply, retrying within outputVerifyTimeout. KOD also waits the observed
// output-off settle before the first status query.
func (d *device) setOutputCtx(ctx context.Context, on bool) (protocol.Status, error) {
	if err := d.mu.lock(ctx); err != nil {
		return protocol.Status{}, err
	}
	defer d.mu.Unlock()
	return d.setOutputLocked(ctx, on)
}

// setOutputLocked is setOutput with d.mu held; close uses it to verify the
// output is off before releasing the port.
func (d *device) setOutputLocked(ctx context.Context, on bool) (protocol.Status, error) {
	cmd := protocol.OutputOff()
	target := "off"
	if on {
		cmd = protocol.OutputOn()
		target = "on"
	}
	sent := false
	koeSent := false
	fail := func(err error) (protocol.Status, error) {
		err = sentErr(sent || koeSent, err)
		if on && koeSent {
			return protocol.Status{}, d.rollbackOutputLocked(err)
		}
		return protocol.Status{}, err
	}
	var last protocol.Status
	for attempt := 0; attempt < outputVerifyAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if attempt > 0 && on && last.CurrentA > residualCurrentThresholdA {
			// After a KOD the flag turns off before the current readback
			// clears (~0.009-0.011 A); KOE is ignored in that state, and a
			// second KOD clears it to 0.000. Do that before retrying KOE.
			if err := d.writeOutputOffLocked(ctx); err != nil {
				return fail(err)
			}
			sent = true
			if err := sleepContext(ctx, outputOffSettle); err != nil {
				return fail(err)
			}
			st, err := d.statusLockedCtx(ctx)
			if err != nil {
				return fail(fmt.Errorf("clear residual output-off state: %w", err))
			}
			last = st
		}
		var err error
		if on {
			err = d.writeLockedCtx(ctx, cmd)
		} else {
			err = d.writeOutputOffLocked(ctx)
		}
		if err != nil {
			if on && writeMayHaveSent(err) {
				koeSent = true
			}
			return fail(err)
		}
		sent = true
		if on {
			koeSent = true
		}
		if !on {
			// The output-off relay/status changes ~0.3-0.4 s after KOD; an
			// immediate L would return the stale output_on value.
			if err := sleepContext(ctx, outputOffSettle); err != nil {
				return fail(err)
			}
		}
		deadline := time.Now().Add(outputVerifyTimeout)
		for {
			if err := ctx.Err(); err != nil {
				return fail(err)
			}
			st, err := d.statusLockedCtx(ctx)
			if err != nil {
				return fail(fmt.Errorf("read status after output %s: %w", target, err))
			}
			last = st
			if on {
				if st.OutputOn {
					return st, nil
				}
				if st.CurrentA > residualCurrentThresholdA && attempt+1 < outputVerifyAttempts {
					// KOE was ignored while a residual off current was
					// still present; retry after clearing it with KOD.
					break
				}
			} else if !st.OutputOn {
				if st.CurrentA > residualCurrentThresholdA && attempt+1 < outputVerifyAttempts {
					// Send another KOD to clear the residual readback so a
					// later KOE is accepted.
					break
				}
				return st, nil
			}
			if time.Now().After(deadline) {
				break
			}
			if err := sleepContext(ctx, outputVerifyPoll); err != nil {
				return fail(err)
			}
		}
	}
	return fail(fmt.Errorf("output did not switch %s after %d commands (status output_on=%v)", target, outputVerifyAttempts, last.OutputOn))
}

// rollbackOutputLocked switches the output off after a failed power-on with a
// fresh bounded context: the caller may have cancelled, but the output could
// still be on. It says whether the off state was confirmed.
func (d *device) rollbackOutputLocked(cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), outputRollbackTimeout)
	defer cancel()
	if _, err := d.setOutputLocked(ctx, false); err != nil {
		return fmt.Errorf("%w; output off not confirmed (MAY STILL BE ON): %w", cause, err)
	}
	return fmt.Errorf("%w; the output was switched off", cause)
}

func (d *device) statusLockedCtx(ctx context.Context) (protocol.Status, error) {
	reply, err := d.queryLockedCtx(ctx, protocol.CmdStatus())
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
	return d.writeLockedCtx(context.Background(), command)
}

func (d *device) writeLockedCtx(ctx context.Context, command string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.desynced {
		if err := d.resyncLocked(ctx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return d.rawWriteLocked(ctx, command)
}

// writeOutputOffLocked sends KOD without resynchronising first, even when the
// link is out of step. KOD has no reply, so it cannot be confused with a late
// L line, and repeating it is harmless. Resynchronising first would let a
// silent supply (e.g. the L reply after KOE lost) keep KOD off the wire while
// the output may be on. The link stays marked out of step, so the status
// query that verifies the off state resynchronises before trusting a reply.
func (d *device) writeOutputOffLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return d.rawWriteLocked(ctx, protocol.OutputOff())
}

// rawWriteLocked writes one command, waiting for it at most the exchange
// timeout or until ctx's deadline, whichever comes first, so a blocked write
// cannot outlive a bounded caller such as the failed-KOE rollback. A write that
// does not return in time counts as sent (result unknown) and leaves the port
// unusable for this device; the abandoned write closes the port when it
// returns, and until then the supply cannot be opened again.
func (d *device) rawWriteLocked(ctx context.Context, command string) error {
	if d.stuck != nil {
		return fmt.Errorf("port not used after an earlier write did not complete; close and reopen the device: %w", d.stuck)
	}
	limit := d.timeout
	if dl, ok := ctx.Deadline(); ok {
		if r := time.Until(dl); r < limit {
			limit = r
		}
	}
	if limit <= 0 {
		return context.DeadlineExceeded
	}
	if err := d.port.ResetInput(); err != nil {
		return fmt.Errorf("flush input: %w", err)
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	if d.writes == nil {
		d.writes = &writeTracker{} // a device built without a supply's tracker
	}
	port, writes := d.port, d.writes
	// settled is set by the write or by the timeout, whichever is first. A
	// write that finds it already set was given up on: nobody uses the port
	// any more, so the write closes it.
	var settled atomic.Bool
	writes.hanging.Add(1)
	go func() {
		n, _, err := serialio.WriteAll(port, []byte(command))
		if !settled.CompareAndSwap(false, true) {
			_ = port.Close()
		}
		writes.hanging.Add(-1)
		done <- result{n, err}
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	var r result
	select {
	case r = <-done:
	case <-timer.C:
		if settled.CompareAndSwap(false, true) {
			d.stuck = fmt.Errorf("%w: %q not written within %s", errWriteStuck, strings.TrimSpace(command), limit)
			d.markDesynced(command)
			return &writeError{sent: true, err: d.stuck}
		}
		r = <-done // the write returned just in time
	}
	if r.err != nil {
		return &writeError{sent: r.n > 0, err: fmt.Errorf("write command (%d of %d bytes): %w", r.n, len(command), r.err)}
	}
	return nil
}

func (d *device) markDesynced(command string) {
	d.desynced = true
	d.desyncFrom = command
}

// resyncQuery picks a read-only query whose reply format cannot be mistaken
// for a late/partial L status reply (L has no B or Q field).
func (d *device) resyncQuery() (string, func(string) bool) {
	if strings.HasPrefix(strings.TrimSpace(d.desyncFrom), "B") {
		return protocol.QueryOffsetStatus(), func(line string) bool {
			_, _, err := protocol.ParseOffsetStatus(line)
			return err == nil
		}
	}
	return protocol.QueryOffsetPlus(), func(line string) bool {
		_, err := protocol.ParseOffsetPlus(line)
		return err == nil
	}
}

func (d *device) resyncLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	command, accept := d.resyncQuery()
	if _, err := d.rawExchangeLocked(ctx, command, accept); err != nil {
		// The resync query is read-only: bytes of it on the wire say nothing
		// about the command that was about to be written, so drop the
		// writeError and keep only its cause. Otherwise a half-written B
		// would be reported as a sent KOE or setpoint (result unknown).
		var we *writeError
		if errors.As(err, &we) {
			err = we.err
		}
		return fmt.Errorf("serial link out of step after an abandoned reply; resynchronization failed: %w", err)
	}
	d.desynced = false
	d.desyncFrom = ""
	return nil
}

func (d *device) rawExchangeLocked(ctx context.Context, command string, accept func(string) bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := d.rawWriteLocked(ctx, command); err != nil {
		if writeMayHaveSent(err) {
			d.markDesynced(command)
		}
		return "", err
	}
	line, err := d.readReplyLineLocked(ctx, accept)
	if err != nil {
		d.markDesynced(command)
		return "", err
	}
	return line, nil
}

// queryLocked writes one command and reads one response line. One command is
// outstanding at a time; after an abandoned exchange the link is marked out of
// step and the next query resynchronises before sending anything.
func (d *device) queryLocked(command string) (string, error) {
	return d.queryLockedCtx(context.Background(), command)
}

func (d *device) queryLockedCtx(ctx context.Context, command string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if d.desynced {
		if err := d.resyncLocked(ctx); err != nil {
			return "", err
		}
	}
	return d.rawExchangeLocked(ctx, command, nil)
}

func (d *device) readReplyLineLocked(ctx context.Context, accept func(string) bool) (string, error) {
	deadline := time.Now().Add(d.timeout)
	ctxDeadline := false
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
		ctxDeadline = true
	}
	var buf []byte
	tmp := make([]byte, 64)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if ctxDeadline {
				return "", context.DeadlineExceeded
			}
			return "", fmt.Errorf("no reply within %s", d.timeout)
		}
		slice := remaining
		if ctx.Done() != nil && slice > 50*time.Millisecond {
			// Keep reads short enough that cancellation interrupts a
			// blocked exchange promptly.
			slice = 50 * time.Millisecond
		}
		if err := d.port.SetReadTimeout(slice); err != nil {
			return "", fmt.Errorf("set read timeout: %w", err)
		}
		n, err := d.port.Read(tmp)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", ctxErr
			}
			if errors.Is(err, io.EOF) {
				return "", io.ErrUnexpectedEOF
			}
			return "", fmt.Errorf("read reply: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if n == 0 {
			if time.Now().After(deadline) {
				if err := ctx.Err(); err != nil {
					return "", err
				}
				if ctxDeadline {
					return "", context.DeadlineExceeded
				}
				return "", fmt.Errorf("no reply within %s", d.timeout)
			}
			continue
		}
		buf = append(buf, tmp[:n]...)
		if len(buf) > maxReplyBytes {
			return "", fmt.Errorf("reply exceeds %d bytes", maxReplyBytes)
		}
		for {
			idx := bytes.IndexByte(buf, '\n')
			if idx < 0 {
				break
			}
			line := string(buf[:idx+1])
			buf = buf[idx+1:]
			stripped, err := protocol.StripTerminator(line)
			if err != nil {
				return "", err
			}
			if accept == nil || accept(stripped) {
				return stripped, nil
			}
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// close sends KOD first only when the device was opened with off_on_close.
// A plain transient invoke never sets that option, so an explicit set_output
// survives the end of the call. The port of a write that was given up on is
// left to that write, which closes it when it returns.
func (d *device) close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var offErr, closeErr error
	if d.offOnClose {
		if _, err := d.setOutputLocked(context.Background(), false); err != nil {
			offErr = fmt.Errorf("off_on_close: output off not confirmed (MAY STILL BE ON): %w", err)
		}
	}
	if d.stuck != nil {
		return offErr
	}
	closeErr = d.port.Close()
	if closeErr != nil {
		return errors.Join(offErr, fmt.Errorf("close port: %w", closeErr))
	}
	return offErr
}
