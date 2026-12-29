# ADR 0053: GW Instek PSP power supply plugin (control-only PowerSource)

Status: accepted

## Context

The lab has a GW Instek PSP-2010 programmable switching DC power supply
(0–20 V, 0–10 A, 200 W) with an RS-232 remote interface. The same command
protocol is documented for the PSP-405 (40 V, 5 A, 200 W) and PSP-603
(60 V, 3.5 A, 200 W). Experiments need to set voltage and limits and switch the
DUT rail on/off at scheduled times while a PPK2/scope supplies the measurement
stream on the same timeline.

Vendor documentation (not vendored; links are the source of record):

- PSP Series User Manual, ch. 5 "Remote Control" (pp. 26–52) and
  specifications (pp. 60–61):
  <https://www.gwinstek.com/en-global/download/downloadFile/7327>
- Programming Manual, "RS-232 Communication for PSP Series" (5 pages:
  connection check, HyperTerminal example, converter list):
  <https://www.gwinstek.com/en-global/download/downloadFile/7315>

The protocol is **not SCPI**: 25+ short, case-sensitive ASCII commands with
CR terminators, fixed-width decimal parameters, and CR/LF (or CR/CR/LF)
responses. It does not fit the generic `scpi` plugin.

## Decision

### Capability and methods

`plugins/psp` advertises only `PowerSource` and works as a control device
(ADR 0014). `StartCapture` returns `Unimplemented`; the MVP produces no
capture stream.

| Method | Danger | Args | Command | Notes |
|---|---|---|---|---|
| `status` | `SAFE` | — | `L` | One-shot snapshot of output V/A/W, limits, flags, `raw_flags` and full `raw` L reply. |
| `set_voltage` | `CONFIRM` | `mv` int, model range, model step | `SV` | Setpoint; does not enable output. Allowed while the output is on only when `V` readback matches the requested value; refused when `mv` exceeds the voltage limit (clamped off-state `V` readback cannot confirm such a setpoint), and, with the output off, when `mv` equals the limit while `V` already reads the limit (an older setpoint above the limit reads the same). Followed by `L`; success requires matching `V` readback. |
| `set_voltage_limit` | `CONFIRM` | `v` int, 0..model max | `SU` | Whole volts; may adjust the power limit. Followed by `L`. |
| `set_current_limit` | `CONFIRM` | `ma` int, model range/ceiling, 10 mA step | `SI` | Device auto-adjusts the power limit; returned `status` is authoritative. PSP-2010 maximum representable setting is 9990 mA despite the 10 A rating (`SI 10.00`/`SIM` returned `I9.99`). |
| `set_power_limit` | `CONFIRM` | `w` int, 0..200 | `SP` | Device auto-adjusts the current limit; returned `status` is authoritative. |
| `set_output` | `CONFIRM` | `on` bool | `KOE` / `KOD` | Output on/off; `KOD` is idempotent. |

All mutating methods are `DANGER_CONFIRM`; core policy requires `--yes` /
MCP `confirm=true`. Setter results keep the requested key/value and add
explicit `requested`/`effective` maps plus the full post-command `status`;
`effective` is parsed from the device's `L` reply, so clamped or coupled
limits are visible (e.g. `SI 10.00` reporting `I9.99`). `set_output` verifies
the requested `output_on` flag within a bounded retry window and fails if the
output does not switch. No open/capture config applies a setpoint, but `dtr`
and `off_on_close` change hardware and are declared `DangerousConfigKeys`.
`PrepareConfig` validates the config without opening the port and returns the
effective config (`model`, `baud`, `timeout_ms`, `dtr`, `off_on_close`, and
`port` for a serial entry), adding danger descriptions when the effective
config deasserts DTR on a real serial port or enables `off_on_close`. Asserted
DTR is the default needed for communication and adds no extra danger, so a
bare open with defaults needs no confirmation; explicit `dtr` or
`off_on_close` keys remain declared dangerous and require confirmation even
for a status-only experiment. The protocol package
encodes/parses `EEP`, offsets, step-mode and increment/max commands, and they
were verified on hardware, but they are not exposed as plugin methods yet.

Integer milli-units follow the `ppk2` `PowerSource.set_voltage` contract and
avoid float/JSON ambiguity. Model profiles enforce both ratings and resolution.

| Model | Max V | Max A | Max SI setting | Max W | Output/readback V res | Output/readback A res | Accepted `SV` step | Accepted `SI` step |
|---|---|---|---|---|---|---|---|---|
| PSP-2010 | 20 V | 10 A | 9990 mA (9.99 A) | 200 W | 10 mV | 5 mA | 10 mV | 10 mA |
| PSP-405 | 40 V | 5 A | 5000 mA (unverified) | 200 W | 10 mV | 2 mA | 10 mV | 10 mA |
| PSP-603 | 60 V | 3.5 A | 3500 mA (unverified) | 200 W | 20 mV | 2 mA | 20 mV (spec-based, unverified) | 10 mA |

The specification/panel current resolution is finer than the documented
`SI x.xx` format (2/5 mA vs 10 mA). Hardware confirmed that raw finer requests
are rounded by the device (`SI 0.005` -> `I0.01`, `SI 1.105` -> `I1.11`), so
the plugin rejects values off the documented 10 mA grid rather than silently
rounding them and enforces the 9990 mA representable ceiling for the PSP-2010.
The PSP-603 20 mV voltage step comes from the specification and its
compatibility with the 10 mV two-decimal `SV` wire format is not verified on a
603; its profile rejects 10 mV-off-grid values.

### Discovery and connection

Serial ports are never probed unless configured, matching `scpi`/`modbus`:
sending `B`/`L` to an unknown serial device can disturb it.

- `HWLAB_PSP_HOSTS` lists supplies as comma-separated
  `name=port[@baud]` or `name=port[@baud],model` entries (default baud
  2400, 8N1, no flow control; default model `psp-2010`), e.g.
  `psu=/dev/ttyUSB0@2400,psp-603`. A colon is part of the port path, as in
  udev `by-path` names. The model is stored on the entry, so direct
  CLI/MCP invokes use that supply's profile without an experiment config;
  `psp-2010`, `psp-405` and `psp-603` are accepted and unknown models are
  refused. Malformed entries are not silently dropped: parsing returns an
  error listing every skipped entry while keeping valid entries for
  diagnostics. Two entries that name the same port (including symlinks/alias
  spellings via `serialio.SamePort`) are refused, and the duplicate list is
  rejected by `ListDevices`/`OpenDevice`/transient invokes.
- `OpenDevice` accepts `path`/`port`, `baud`, `model` (`psp-2010` default,
  `psp-405`, `psp-603`), `timeout_ms`, `dtr` and `off_on_close` (default
  false); an explicit `model` config overrides the entry's model. `path`/`port` may only repeat the selected entry's configured port
  (`serialio.SamePort`); a different port is refused instead of switching
  another supply, and fake entries have no serial port to override. Example
  config:
  `{"port":"/dev/ttyUSB0","baud":2400,"model":"psp-2010","timeout_ms":2000,"dtr":true,"off_on_close":false}`.
  `dtr` is the explicit desired level of the DTR modem line: default true
  asserts it, false deasserts it. For a real serial port the level is applied
  through `uart.Mode.DTR` (`serial.Mode.InitialStatusBits`) while the port is
  opened, rather than a separate `SetDTR` afterwards; injected openers that do
  not apply it during open get the fallback `SetDTR`. Pseudo-terminal paths
  such as `/dev/pts/N` have no modem lines and skip the DTR ioctl.
  `off_on_close: true` sends `KOD` and verifies `output_on=false` before
  closing (returning `MAY STILL BE ON` if unconfirmed).
- `HWLAB_PSP_FAKE=1` adds a synthetic device (`fake-psp`) for demos/tests.
  It models the hardware-observed protocol quirks (A-format CR CR LF, V
  readback of the clamped setpoint while off, SU/SI/SP coupling, SI/SP
  rounding/clamping including 9.99 A/199 W limits, SIM truncation, coarse/fine
  increments, unpadded B/D, Q0000000, remote offset steps and CR/LF variants)
  but still has no analogue load or discharge model. Its state persists
  between transient open/close calls in one plugin process.
- Port I/O uses `plugins/uart`'s pure-Go `OpenPort` (no cgo).

The PSP uses a custom RS-232 pinout (GTL-232A cable): pin 4 carries +12 V and
is driven from PC DTR, so the plugin asserts DTR before probing by default
(setting `dtr:false` explicitly deasserts it; with DTR low the unit does not
answer). The programming manual names only the Advantech ADAM-4562 and MOXA
UPort U1110 as recommended USB-RS-232 converters; error messages name the
cable/DTR/permission checks. The plugin probes by sending `L\r` and requires a
strictly parseable `L` reply.

### Protocol handling observations

- Commands are sent CR-only (`\r`); the manual's prose mentioning CR+LF is
  contradicted by every syntax line and the HyperTerminal example.
- Responses end in `CR LF`, or `CR CR LF` when the unit is configured with the
  "A" format (`URPSP1`/`URPSP2` within 15 s of power-on). The plugin accepts
  both and never sends `URPSP*` (that would alter persistent settings).
- The A format uses `CR CR LF`; non-A uses `CR LF`. The manual also claims a
  sub-10 V readback gains a leading zero only in A format, but hardware
  returned `V05.00` in both A and non-A, so the parser always accepts leading
  zeros and variable integer widths rather than using that as a format probe.
- I query documents two decimals but its example is `I1.500` (three); the
  `L` example shows `I5.00`. Both 2- and 3-decimal current limits parse.
- Manual errata: `SD-` syntax shows `SB-` / hex `53 42 2D 0D`; the codec uses
  corrected `SD-` (`53 44 2D 0D`). The `D` table header says `Bbbb`.
- Hardware formatting quirks: `D` below 100 is unpadded (`D50`), `P` can be
  unpadded (`P1`), and `Q` returned 7 trailing digits (`Q0000000`) where the
  manual shows 6. Parsers accept both documented and observed widths/ranges.
- `KF`/`KN` fine/coarse flags became visible after ~0.6 s. Observed fine
  increments were 10 mV (`SV±`) and 10 mA (`SI±`), matching the manual's
  examples rather than its "1 mV / 1 mA" prose.
- Relay bit `f1` polarity contradicts between manual sections: `L` says 0=on,
  1=off (its example agrees), `F` says 0=off, 1=on (its example agrees). A
  hardware run on 2026-12-25 resolved it: both `L` and `F` use **0=off, 1=on**.
  `ParseStatus` and `ParseFlags` both follow the `F` convention; the manual's
  `L` table/example is wrong. Raw bits remain in `status.raw_flags`/`raw`.

### Transport, remote mode and safety

- `Invoke` and `OpenDevice` (including the probe in a transient invoke lease)
  honor the call context: canceled calls report gRPC `Canceled`, earlier
  context deadlines cap the command-response timeout and report
  `DeadlineExceeded`, and serial reads are split into short slices while a
  context can be canceled so a stalled reply stops promptly. Waiting for the
  per-device-id lock or the device command lock is context-aware: a canceled
  waiter reports `Canceled`/`DeadlineExceeded` promptly and never runs its
  command later; a command already in progress releases its lock without
  desynchronising later calls. `CloseDevice`/`off_on_close` keep a bounded
  background timeout so turning the output off is not skipped just because the
  caller canceled.
- One command/status exchange at a time per device; input flushed before each
  write. After an abandoned exchange (timeout, cancellation, read error or
  malformed terminator), the link is marked out of step and the next command
  first resynchronises with a distinct read-only query (`B`, or `Q` after a
  failed `B`) while discarding late or partial `L` lines; if resynchronisation
  fails, the next command is refused with `serial link out of step` instead of
  pairing a stale reply with a new request. Every open starts out of step, so
  its probe resynchronises with `B` (`Q` if `B` fails) before it sends `L`: a
  late reply to an exchange that an earlier session abandoned (a transient
  invoke lease, a failed open probe, another process) is discarded instead of
  being taken for the probe's answer. `KOD` is the exception: it has no
  reply and repeating it is harmless, so `set_output off`, the failed-`KOE`
  rollback and `off_on_close` send it even on an out-of-step link, and only
  the status query that verifies the off state resynchronises. A silent supply
  therefore cannot keep `KOD` off the wire. Default timeout is 2 s because an
  `L` reply is ~50 bytes (about 0.21 s at 2400 baud).
- Setpoint commands (`SV`/`SU`/`SI`/`SP`) are idempotent and verified after
  sending: bounded polling/retries check the expected `L` field (`SU` exact
  voltage limit, `SI` exact current limit, `SP` requested/capacity-clamped
  power, `SV` exact requested readback). `SV` is allowed while the output is
  on, with success requiring `V` readback to match; when off it is refused
  above the voltage limit because the clamped `V` readback cannot confirm the
  setpoint. For the same reason it is refused, while off, at exactly the
  limit when `V` already reads the limit before `SV`: an older setpoint of
  12 V under a 5 V limit reads `V05.00` like 5 V does, so a dropped
  `SV 05.00` would pass and raising the limit later would bring 12 V back.
  The way out is to set the voltage under a higher limit and lower the limit
  afterwards; a request at the limit from a lower readback is still sent and
  confirmed. A status that never confirms the command returns `setpoint status
  not updated (not confirmed)` instead of silently returning the old snapshot.
  Writes use `serialio.WriteAll`, and failures after any bytes of a mutating
  command were written (including partial writes, timeouts/malformed replies
  during confirmation, and stale verification) begin their status message
  with the `SENT_RESULT_UNKNOWN` marker so the core reports `UNKNOWN_OUTCOME`
  rather than a retryable failure; the core recognises the marker only at
  the start, so a refusal that merely quotes it stays an ordinary error. Failures before any bytes are sent (validation, preflight reads,
  zero-byte writes, canceled context, and a failed read-only resync query,
  even one written halfway) remain ordinary retryable errors.
- Each write is waited for at most the exchange timeout, or until the
  caller's deadline if that is sooner, so a blocked write cannot outlive the
  3 s failed-`KOE` rollback or `off_on_close`. The serial driver's `Write` is
  a plain blocking system call that closing the port does not reliably
  interrupt, so the plugin stops waiting rather than cancelling it: the write
  counts as sent (`SENT_RESULT_UNKNOWN`; a rollback `KOD` that does not return
  reports `MAY STILL BE ON`), and the device sends nothing more on that port,
  because the bytes may still reach the supply later. The write that was
  given up on owns the port from then on: closing the session (or a failed
  open whose probe write blocked) leaves the port to it, and it closes the
  port itself when it returns, as in the PPK2 plugin. Until then the supply
  cannot be opened again, explicitly or by a transient invoke lease
  (`Unavailable`), so a new session never shares the port, or a reused file
  descriptor, with the old write.
- Operations for each configured device id are serialized across
  `OpenDevice`/`CloseDevice`/`Invoke`, including transient invoke leases, so
  two concurrent invokes on an unopened device cannot open the same serial port
  twice. A second `OpenDevice` while the device is already open is refused
  (`FailedPrecondition`); it does not replace or close the existing handle.
  A `CloseDevice` whose caller gives up waiting for the id lock finishes in
  the background, closing only the device that was open when it was called.
  The next `CloseDevice` or `OpenDevice` of that id waits for it and returns
  its error (e.g. `MAY STILL BE ON`) to exactly one caller; such an
  `OpenDevice` opens nothing, and the next one proceeds. They check for a
  pending close again once they hold the id lock, and if one was registered
  in between they release the lock and wait for it, so an old close result is
  never left for a device opened afterwards.
- Any remote command puts the supply in remote mode and locks the front panel.
  Remote mode persists after the port closes and is only released by the
  front-panel `REM` key; the plugin cannot clear it and documents this.
- Output is off by default and editable setpoints are allowed while off.
  Experiments configure voltage/limits first, then `set_output`; `set_voltage`
  also works while the output is on only when `V` readback confirms the
  requested value, and requires the voltage to be within the active limit so
  off-state readback is not clamped (at the limit only when the readback can
  show the change).
- `CloseDevice` never changes output by default, so a transient
  `hwlab invoke psp/psu PowerSource.set_output on=true` persists. Experiments
  can set `off_on_close: true`; close then verifies the output is off using the
  same KOD/residual-current retry logic as `set_output`, before closing the
  port. If off cannot be confirmed, it still closes the port but returns an
  error containing `MAY STILL BE ON`. Hardware showed the output-off status
  flag changes only ~0.3–0.4 s after `KOD`.
- Hardware also showed that after a first `KOD` the current readback can stay
  ~0.009–0.011 A with `output_on=false`, and `KOE` is ignored in that state
  until a second `KOD` clears it to `0.000`. `set_output` verifies the requested
  state with bounded retries, detects residual current, clears it with another
  `KOD`, and retries `KOE`; `set_output off` also retries `KOD` once when
  residual current is present. A failed `set_output on` after `KOE` may have
  reached the device rolls back with `KOD` under a fresh bounded background
  deadline (independent of a cancelled caller context): confirmation reports
  that the output was switched off, otherwise the error says `MAY STILL BE ON`.
  A call that still cannot confirm the requested state returns an error
  instead of reporting success.
- The read-only probe at open (resync `B`, then `L`) retries up to 3 times:
  the first reply after a fresh adapter open once had a corrupted leading
  field while immediate retries were clean. That first reply is now the `B`
  answer; a corrupted one is not accepted, so it costs one reply timeout
  before the retry.
- Editing voltage limit, current limit or power limit auto-adjusts the coupled
  power/current limit (hardware confirmed `SU` and `SI` adjust `P`; `SP`
  adjusts `I`). Setters return the post-command `L` snapshot; callers must not
  assume two coupled limits are independently settable.
- `V` reports the voltage value/clamped setpoint even with output off, so it is
  not an output-on indicator. Requested `SI 10.00` came back as `I9.99`; the
  post-command `status` is authoritative. See
  `docs/notes/psp-2010-results.md` for the raw observations.

## Validation status

Protocol golden/errata tests, fake-device plugin tests, a real-pty plugin
test, a pty end-to-end control experiment through the core (including replay
of recorded `invoke` events) and hardware-tagged tests exist. Every
hardware test that switches the output on (`KOE`, or a `KO` from off) first
reads a fresh status and stops unless the output is off and the voltage and
all three limits match the expected safe values.

On 2026-12-25 one real PSP-2010 was exercised through a Prolific USB-RS232
adapter: the recorded hardware suite

    HWLAB_PSP_HOSTS=psu=/dev/ttyUSB0 HWLAB_PSP_TEST_OUTPUT=1 HWLAB_PSP_TEST_EEP=1 \
      go test -tags=hardware ./plugins/psp -run Hardware -v -count=1

passed (`TestHardwarePSPStatusOnly`, `TestHardwarePSPSafeCycle`,
`TestHardwarePSPDeferredCommands` and `TestHardwarePSPEEP`; 33.2 s total). This
verified status, setpoints, voltage/current/power limits, KOE/KOD with settle
delay, `off_on_close`, coupling, A-format `CR CR LF`/leading-zero replies,
`SUM`/`SIM`/`SPM`, `SB±`/`SD±` offsets with `B`/`D`/`Q` queries, `KF`/`KN`,
`SV±`/`SU±`/`SI±`/`SP±` coarse/fine increments, `KO` with command spacing, and
`EEP` command acceptance. Further P2 hardware probes on the same unit:

- status exchange latency 279–293 ms; latency/settle checks (`TestHardwarePSPLatencyDistribution`)
- limit-coupling matrix (`SU`/`SI`/`SP`) and boundary setpoints
  (`TestHardwarePSPLimitCouplingMatrix`, `TestHardwarePSPBoundarySetpoints`)
- DTR deassertion silences replies and reassertion recovers
  (`TestHardwarePSPDTRDependency`)
- remote offset steps with `Q` remaining disabled (`TestHardwarePSPOffsetRemote`)
- manual front-panel `+%`/`-%`/`NORMAL` test: `+%` at 110% gave `Q1100000`
  and `V05.55`; `-%` at 90% gave `Q1000000` and `V04.55` (each 0.05 V above
  simple 5.00 V × percentage); `KOD` cleared active offset bits while values
  remained; values and safe settings restored
- response-format A/non-A switching via interactive `URPSP2`/`URPSP1` within
  15 s of power-on (`TestHardwarePSPFormatSetNonA`, `TestHardwarePSPFormatRestoreA`);
  non-A switched to `CR LF` but kept the leading zero, and A was restored
- 9600 8N1 probe got no reply; 2400 still worked (`TestHardwarePSP9600Baud`)
- interactive EEP power-cycle probe (`TestHardwarePSPEEPPowerCycleProbe`):
  another power cycle retained the post-EEP live settings (recall not
  demonstrated)
- interactive adapter unplug/replug probe (`TestHardwarePSPUnplugReplugProbe`):
  call failed with `Unavailable`, reopen succeeded after replug

Results: `docs/notes/psp-2010-results.md`. `internal/status` records `complete`
implementation with `real-hardware-partial` validation. The 2026-12-25 recorded
hardware suite predates the later review-hardening changes. On 2026-12-27 the
rebuilt plugin was rerun through the non-interactive hardware suite
(`StatusOnly`, `SafeCycle`, `DeferredCommands`, `EEP`,
`LatencyDistribution`, `LimitCouplingMatrix`, `BoundarySetpoints`,
`DTRDependency`, `OffsetRemote`, `ResponseFormat`, `9600Baud`; 93.2 s) and all
passed, covering the current readback-verified setters, DTR-at-open
(asserted), `off_on_close`, safe-cycle pre-KOE checks and status paths. On
2026-12-28 the same unit, now on `/dev/ttyUSB1`, passed the read-only run, the
non-interactive suite again (status exchange 278–303 ms) and the interactive
EEP power-cycle probe: with `V04.00 U08 I0.30 P002` saved by `EEP` and
`V02.50 U06 I0.15 P001` set live, the unit came back after power-on with the
live values, the fourth power cycle to retain post-EEP live settings rather
than recall the saved ones. `EEP` was then rerun to save the safe settings.
The interactive unplug/replug and format-switch probes remain from the earlier
revision; failure-path hardening (`SENT_RESULT_UNKNOWN` /
`UNKNOWN_OUTCOME`, KOE rollback, successful late-reply resync), entry
model/port validation, PrepareConfig confirmation through the core, canceled
lock waits, second-open refusal, persistent fake state and the bounded
write wait are unit/fake/pty tested only. PSP-405/603, 9600 baud, EEP recall/persistence semantics,
external-meter verification of output/offset voltage, and readback capture
remain unverified. The unit was left with output off, restored to 5 V / 5 V
limit / 100 mA / 1 W (the same values saved by `EEP`), offsets at the pre-run
`B110/D50` (`Q` disabled), in A format and remote mode.

## Deferred and consequences

- Readback capture remains deferred: polling V/A/W/L at 2400 baud yields
  irregular few-Hz samples without timestamps, which does not meet the
  `PowerBatch` fixed-period model or the project's clock-honesty rules. A later
  phase needs its own timing/uncertainty design.
- Setpoints, static limits, coupling and timing were only exercised on one
  PSP-2010; PSP-405/603 share the codec/profile table but are unverified on
  hardware. The unit did not answer at 9600 baud.
- Remote commands can be dropped when paced too tightly (one offset step lost
  among commands sent 150–300 ms apart); keep at least one status exchange
  between settings or use the plugin's one-command-at-a-time methods.
- Readback accuracy varies by model and serial-number range in the manual and
  is not claimed by this control-only plugin.
