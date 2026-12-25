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

# Full hardware suite (all four tests; output control and EEP opt-in):
HWLAB_PSP_HOSTS=psu=/dev/ttyUSB0 \
HWLAB_PSP_TEST_OUTPUT=1 HWLAB_PSP_TEST_EEP=1 \
  go test -tags=hardware ./plugins/psp -run Hardware -v -count=1
```

All four hardware tests pass (`TestHardwarePSPStatusOnly` 1.67 s,
`TestHardwarePSPSafeCycle` 8.08 s, `TestHardwarePSPDeferredCommands` 19.47 s,
`TestHardwarePSPEEP` 3.95 s; `ok ... 33.166s`). The unit was left with output
off in remote mode and restored to the safe settings 5 V, 5 V voltage limit,
100 mA current limit, 1 W power limit. The safe cycle used those limits, then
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
    returned status is authoritative). `SIM`/`SUM`/`SPM` were tested in the
    deferred-command run below (`SIM` → `I9.99/P199`).
- **Limit coupling observed**:
  - after `SU 10` with `I9.99`: `P100`;
  - after `SI 5.00` with `U10`: `I5.00 P050`;
  - after `SP 10` with `U10`: `I1.00 P010`;
  - after `SU 5` with `I1.00`: `P005`;
  - after `SP 1` with `U05`: `I0.20 P001`;
  - after `SI 0.10` with `U05`: `P001` (minimum/rounded 1 W).
  Setters return the post-command `L` snapshot, and the plugin makes no claim
  that independently requested coupled limits all survive.
- **Query formatting quirks seen on hardware**:
  - `P` query can be unpadded (`P1` vs `P001`).
  - `D` query is unpadded when below 100 (`D50`, not `D050`); the parser
    accepts 1–3 digits with the documented range check.
  - `Q` returned `Q0000000` (7 digits) where the manual shows 6; the parser
    accepts both widths and reads q1/q2 as minus/plus status.
- **Remote mode**: any command set `remote=true` (`f5=1`); the panel remains in
  remote mode after the port closes/reopens and is only cleared with the
  physical `REM` key (not exercised by the automated test).

## Deferred protocol commands (verified 2026-12-25)

Run with:

```sh
HWLAB_PSP_HOSTS=psu=/dev/ttyUSB0 HWLAB_PSP_TEST_OUTPUT=1 \
HWLAB_PSP_TEST_EEP=1 \
  go test -tags=hardware ./plugins/psp -run 'TestHardwarePSP(DeferredCommands|EEP)' -v
```

`TestHardwarePSPDeferredCommands` passes (and restores 5 V / 5 V limit /
100 mA / 1 W, output off). Observed results:

- **Step mode**: `KF` sets the fine bit (`f3=1`) in `L` and `F`; `KN` clears
  it. The flag change was visible after ~0.6 s (not at 0.2 s).
- **Max limits** (from safe baseline U05/I0.10/P001):
  - `SUM` → `U20` (confirms the 20 V PSP-2010 limit), `P002`.
  - `SIM` → `I9.99`, `P199` (status is authoritative; not 10.00 A / 200 W).
  - `SPM` → `P199`, `I9.95`.
- **Offsets**:
  - Initial `B100`, `D50`, `Q0000000` (offset status both disabled).
  - `SB+` → `B101`; `SB-` → `B100`.
  - `SD+` → `D51`; `SD-` → `D50`.
  - Offset values were restored; enabling/applying offsets to the output was
    not exercised (Q remained 000...).
- **Increment commands** (baseline `U10 I1.00 P010`, output off):
  - coarse `SV+`/`SV-`: `V05.00 → V06.00 → V05.00`.
  - `SU+`/`SU-`: `U11 → U10`.
  - `SI+`/`SI-`: `I1.10 (P11) → I1.00 (P10)`.
  - `SP+`/`SP-`: `P11 / I1.10 → P10 / I1.00`.
  - fine mode (`KF`): `SV+`/`SV-`: `V05.01 → V05.00` (10 mV step);
    `SI+`/`SI-`: `I1.01 → I1.00` (10 mA step). The manual prose says 1 mV /
    1 mA fine but its examples and the hardware show 10 mV / 10 mA.
- **`KO` toggle**: toggled output on then off with ~0.8 s before the follow-up
  query/next `KO`. A second `KO` sent about 0.5 s after the first was ignored
  in one run; explicit `KOE`/`KOD` with the 500 ms off settle is safer.
- **`EEP`**: `TestHardwarePSPEEP` (opt-in `HWLAB_PSP_TEST_EEP=1`) configured
  5 V / 5 V limit / 100 mA / 1 W with output off, sent `EEP`, and verified the
  unit stayed responsive with that state.
  - Manual recall test 2026-12-25 (two power cycles, operator confirmed the
    display went dark and came back on):
    1. Saved `V04.00 / U08 / I0.30 / P002` with `EEP` (twice), then changed
       live settings without `EEP` to `V02.50 / U06 / I0.15 / P001`; after
       power cycle the unit still reported `V02.50 / U06 / I0.15 / P001`.
    2. An earlier cycle with saved safe `V05.00 / U05 / I0.10 / P001` and live
       `V03.00 / U07 / I0.20 / P001` likewise retained the live state.
  - **EEP recall was not demonstrated**: the unit retained settings changed
    after `EEP` across power cycles (either settings persist automatically on
    this firmware or `EEP` has no observable effect). The unit was restored to
    5 V / 5 V limit / 100 mA / 1 W with output off afterwards.

## Not verified

- PSP-405 / PSP-603 hardware profiles (codec/profile tests only).
- Non-A response format on a real unit, and 9600 baud operation.
- `EEP` recall/persistence semantics (two power cycles retained live settings
  changed after `EEP`; see above), and offset enable/application to output.
- Exact `SIM`/`SPM` maximum values (returned 9.99 A / 199 W; status is
  authoritative).
- Readback capture (deferred; control-only MVP) and measurement accuracy.
- The exact physical output state during `off_on_close` beyond the reopened
  status/relay flag (no external meter attached; output left off).
