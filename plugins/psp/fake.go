package psp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/faronov/hwlab/plugins/psp/protocol"
)

// fakePSP is an in-process model of the serial protocol, used by tests and by
// HWLAB_PSP_FAKE=1. It models the command grammar and the status/limit
// registers, not the supply's analogue behaviour.
//
// The relay bit follows the hardware-verified convention (f1 0=off, 1=on in
// both L and F); output-off is immediate in the model while real hardware
// needs a settle delay before its status flag changes.
type fakePSP struct {
	mu sync.Mutex

	profile protocol.Profile
	baud    int

	voltageMV     int
	voltageLimit  int
	currentMA     int
	powerW        int
	outputOn      bool
	overtemp      bool
	fineStep      bool
	wheelUnlocked bool
	remote        bool
	panelLocked   bool

	dtr          bool
	readTimeout  time.Duration
	tx           []byte
	buf          []byte
	closed       bool
	commandCount int
}

func newFakePSP() *fakePSP {
	prof := protocol.DefaultProfile()
	return &fakePSP{
		profile:       prof,
		baud:          DefaultBaud,
		voltageLimit:  prof.MaxVoltageLimitV,
		currentMA:     prof.MaxCurrentMA,
		powerW:        prof.MaxPowerW,
		wheelUnlocked: true,
	}
}

func (f *fakePSP) SetDTR(on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dtr = on
	return nil
}

func (f *fakePSP) SetReadTimeout(d time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readTimeout = d
	return nil
}

func (f *fakePSP) ResetInput() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tx = nil
	return nil
}

func (f *fakePSP) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakePSP) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, errors.New("fake psp: port closed")
	}
	// The manual: without DTR the supply does not answer.
	if !f.dtr {
		return len(p), nil
	}
	for _, b := range p {
		if b != '\r' {
			f.buf = append(f.buf, b)
			continue
		}
		cmd := string(f.buf)
		f.buf = f.buf[:0]
		if cmd == "" {
			continue
		}
		f.commandCount++
		f.remote = true
		f.handle(cmd)
	}
	return len(p), nil
}

func (f *fakePSP) Read(p []byte) (int, error) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return 0, io.EOF
	}
	if len(f.tx) > 0 {
		n := copy(p, f.tx)
		f.tx = f.tx[n:]
		f.mu.Unlock()
		return n, nil
	}
	timeout := f.readTimeout
	f.mu.Unlock()
	if timeout > 0 {
		time.Sleep(timeout)
	}
	return 0, nil
}

func (f *fakePSP) handle(cmd string) {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return
	}
	switch fields[0] {
	case "L":
		f.reply(f.statusLine())
	case "V":
		v := 0.0
		if f.outputOn {
			v = float64(f.voltageMV) / 1000
		}
		f.reply(fmt.Sprintf("V%05.2f", v))
	case "A":
		f.reply("A0.000")
	case "W":
		f.reply("W000.0")
	case "U":
		f.reply(fmt.Sprintf("U%02d", f.voltageLimit))
	case "I":
		f.reply("I" + strconv.FormatFloat(float64(f.currentMA)/1000, 'f', 2, 64))
	case "P":
		f.reply(fmt.Sprintf("P%03d", f.powerW))
	case "F":
		f.reply("F" + f.flagBits(true))
	case "B":
		f.reply("B150")
	case "D":
		f.reply("D050")
	case "Q":
		f.reply("Q000000")
	case "SV":
		if v, ok := argFloat(fields); ok {
			f.voltageMV = int(math.Round(v * 1000))
		}
	case "SU":
		if v, ok := argFloat(fields); ok {
			f.voltageLimit = int(math.Round(v))
		}
	case "SI":
		if v, ok := argFloat(fields); ok {
			f.currentMA = int(math.Round(v * 1000))
		}
	case "SP":
		if v, ok := argFloat(fields); ok {
			f.powerW = int(math.Round(v))
		}
	case "SV+", "SV-", "SU+", "SU-", "SI+", "SI-", "SP+", "SP-":
		// Increment commands are not exposed in the MVP.
	case "SUM":
		f.voltageLimit = f.profile.MaxVoltageLimitV
	case "SIM":
		f.currentMA = f.profile.MaxCurrentMA
	case "SPM":
		f.powerW = f.profile.MaxPowerW
	case "KF":
		f.fineStep = true
	case "KN":
		f.fineStep = false
	case "KO":
		f.outputOn = !f.outputOn
	case "KOE":
		f.outputOn = true
	case "KOD":
		f.outputOn = false
	case "EEP":
		// Nothing to persist in the model.
	}
}

func argFloat(fields []string) (float64, bool) {
	if len(fields) != 2 {
		return 0, false
	}
	v, err := strconv.ParseFloat(fields[1], 64)
	return v, err == nil
}

func (f *fakePSP) reply(payload string) {
	f.tx = append(f.tx, payload...)
	f.tx = append(f.tx, '\r', '\n')
}

// flagBits renders the six status digits using the hardware-verified
// convention for both L and F: f1 0=off, 1=on.
func (f *fakePSP) flagBits(_ bool) string {
	on := byte('0')
	if f.outputOn {
		on = '1'
	}
	out := []byte{on, '0', '0', '0', '0', '0'}
	if f.overtemp {
		out[1] = '1'
	}
	if f.fineStep {
		out[2] = '1'
	}
	if f.wheelUnlocked {
		out[3] = '1'
	}
	if f.remote {
		out[4] = '1'
	}
	if f.panelLocked {
		out[5] = '1'
	}
	return string(out)
}

func (f *fakePSP) statusLine() string {
	v := 0.0
	if f.outputOn {
		v = float64(f.voltageMV) / 1000
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "V%05.2fA%05.3fW%05.1fU%02dI%sP%03dF%s",
		v, 0.0, 0.0, f.voltageLimit,
		strconv.FormatFloat(float64(f.currentMA)/1000, 'f', 2, 64),
		f.powerW, f.flagBits(false))
	return b.String()
}
