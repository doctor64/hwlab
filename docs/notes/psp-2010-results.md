# GW Instek PSP-2010 hardware results — 2026-12-25

One PSP unit was exercised over a Prolific USB-RS232 adapter on `/dev/ttyUSB0`
(DTR asserted at 2400 8N1). The protocol has no model/ID query, so the model is
the bench PSP-2010 identified by the operator; serial numbers and host/kernel
details are not recorded here.

Commands run:

```sh
HWLAB_PSP_HOSTS=psu=/dev/ttyUSB0 \
  go test -tags=hardware ./plugins/psp -run TestHardwarePSPStatusOnly -v

HWLAB_PSP_HOSTS=psu=/dev/ttyUSB0 HWLAB_PSP_TEST_OUTPUT=1 \
  go test -tags=hardware ./plugins/psp -run TestHardwarePSPSafeCycle -v
```

Both tests pass on the unit (output off and left in remote mode). The safe
cycle used 5 V, 5 V voltage limit, 100 mA current limit, 1 W power limit, then
switched KOE/KOD and verified `off_on_close`.

## Observed protocol behaviour

- **Response format is the "A" variant**: replies end `CR CR LF` and sub-10 V
  voltage readbacks carry a leading zero (`V05.00`). The parser accepts this and
  the non-A `CR LF`/`V5.00` form (non-A is covered by tests only).
- Example replies on the unit:
  - `L` → `V05.00A0.000W000.0U05I0.10P001F000010\r\r\n`
  - `V` → `V05.00`, `I` → `I0.10`, `U` → `U05`, `P` → `P1` (unpadded when
    small), `F` → `F000010`.
- **Relay bit polarity resolved**: both `L` and `F` report `f1 0=off, 1=on`.
  `KOE` changed `L` `f1` 0→1 and `KOD` changed it 1→0. The manual's `L` table
  and example description are wrong; `ParseStatus` now uses the same mapping as
  `ParseFlags`.
- **Output-off latency**: the `L` flag changed to off only ~0.3–0.4 s after
  `KOD` (a L sent immediately returned the stale on value). The plugin now waits
  500 ms after `KOD` before reading status or closing an `off_on_close` device.
- **First probe glitch**: the first `L` after a fresh adapter open once returned
  a reply with its first field corrupted; immediate retries were clean. The
  read-only probe now retries `L` up to 3 times at open.
- **Setpoint formats accepted**: `SV 05.00`, `SU 05`, `SI 0.10`, `SP 001`.
  Observed query replies: `I0.10`, `U05`, `P1` (query values need not be
  zero-padded; parser tolerates 1–3 digit P values).
- **Voltage readback**: `V` reports the voltage value/clamped setpoint even with
  the output off (e.g. `V05.00` after `KOD`), so it is not an output-on
  indicator. `SV 20.00` with `SU 05` still read back `V05.00` (clamped by the
  voltage limit).
- **Current limit boundary/precision**:
  - `SI 1.10` → `L` `I1.10 P006` (power adjusted to ~U×I rounded to whole W).
  - `SI 1.105` → `L` `I1.11` (a third decimal was accepted and rounded to
    10 mA; no finer resolution was exposed).
  - `SI 10.00` → `L` `I9.99 P050` (requested 10.00 A came back as 9.99 A; the
    returned status is authoritative). The `SIM` max command was not tested.
- **Limit coupling observed**:
  - after `SU 10` with `I9.99`: `P100`;
  - after `SI 5.00` with `U10`: `I5.00 P050`;
  - after `SP 10` with `U10`: `I1.00 P010`;
  - after `SU 5` with `I1.00`: `P005`;
  - after `SP 1` with `U05`: `I0.20 P001`;
  - after `SI 0.10` with `U05`: `P001` (minimum/rounded 1 W).
  Setters return the post-command `L` snapshot, and the plugin makes no claim
  that independently requested coupled limits all survive.
- **Remote mode**: any command set `remote=true` (`f5=1`); the panel remains in
  remote mode after the port closes/reopens and is only cleared with the
  physical `REM` key (not exercised by the automated test).

## Not verified

- PSP-405 / PSP-603 hardware profiles (codec/profile tests only).
- Non-A response format on a real unit, and 9600 baud operation.
- `SIM`/`SUM`/`SPM`, `EEP`, offsets, step mode, increment commands and `KO`.
- Readback capture (deferred; control-only MVP) and measurement accuracy.
- The exact physical output state during `off_on_close` beyond the reopened
  status/relay flag (no external meter attached; output left off).
