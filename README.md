# Librescoot Battery Service

Part of the [Librescoot](https://librescoot.org/) open-source platform.

`battery-service` monitors the unu Scooter Pro Battery Packs (Propulsion
Battery Packs) through PN7150 NFC readers
and publishes battery state to Redis. It supports two reader slots and tracks
battery presence, status, temperature, and faults.

## Capabilities

- Reads BMS status from configured NFC devices.
- Publishes per-pack state, measurements, identity data, and fault state.
- Monitors pack temperature and derives `cold`, `ideal`, `hot`, or `unknown`
  temperature state.
- Coordinates reader activity with vehicle and seatbox state.
- Serializes pack activation independently of physical slot, with mandatory
  voltage admission and optional conservative qualification.

## Operation and Redis interface

Each reader maintains a `battery:<index>` hash (`battery:0` and, when enabled,
`battery:1`). Published fields include presence, BMS state, voltage, current,
charge, four temperatures, temperature state, cycle count, state of health,
serial number, manufacture date, and firmware version. Changed fields are
announced on the matching `battery:<index>` channel.

`sample:timestamp` is the Unix-millisecond start time of the STATUS0 NFC read.
`sample:valid` requires a complete status acquisition without a sensor artifact,
a present pack and completed tag confirmation. These fields describe acquisition,
not the BMS's internal measurement time. State-only publications retain the
original timestamp; an absent acquisition is `0`/`false`. Consumers must also
check age and identity. This metadata does not change NFC polling or activation.

Active pack faults are held in `battery:<index>:fault`; fault events are also
appended to `events:faults` with the corresponding battery group.

BMS hardware faults 1-16 follow the pack's `fault-code` bits. Frames read while
the BMS is `asleep` report no fault bits and neither raise nor clear them; changes
are judged against the last frame read while awake. Undervoltage faults 10 and 11
latch: once raised, they clear only when an awake frame lacks the bit and the pack
voltage is at least 250 mV above its value when the fault was raised. Departure
or a pack with a different serial number resets the latch.

Software fault **B36**, "Battery switched off unexpectedly", records a complete,
artifact-free acquisition changing from `active` to `idle` or `asleep` for the
same pack while its active-role reader still requests ON. It is independent of
the BMS's `fault-code`, which can remain zero. Successful OFF writes, tag changes,
inactive roles, disabled readers and empty-pack shutdowns do not trigger it.
The event includes state, voltage, signed reported current, charge, BMS fault
code, serial number and vehicle state. It does not identify a protection cause.
Repeated inactive readings do not duplicate the event. A valid `active` reading
or confirmed pack departure clears the active fault; history remains in the
bounded stream. The fault does not mark the pack absent or change power policy.

The service subscribes to `vehicle`, `settings`, and `aux-battery`. Vehicle `state` and
`seatbox:lock` changes control reader behavior. A missing or unreadable
`vehicle[state]` is treated as unknown, not as `stand-by`. If Redis supplies no
vehicle state within 5 seconds of startup, the reader starts its NFC cycle
without one; a missing seatbox lock defaults to closed.

A closed seatbox is latched while the vehicle is `ready-to-drive`. Opening the
seatbox during that state does not disable an enabled battery or interrupt its
ON heartbeats, including across heartbeat restarts. On leaving `ready-to-drive`,
an open seatbox resumes normal seatbox-open handling. This protection is always
on, independently of the keep-active setting and experimental admission flags;
it does not override empty-pack, voltage-difference or explicit disable decisions.

With `scooter.battery-keep-active-on-seatbox-open` enabled or the AUX-low override
engaged, active-role readers also preserve a running pack across an open seatbox,
NFC heartbeat recovery, and close/open sensor changes outside `ready-to-drive`.
Runtime changes reapply the effective policy on the reader loop before restarting
affected readers. Changes that leave the reader enabled do not restart its cycle.
Empty-pack and activation-admission checks still apply; inactive-role readers do
not use keep-active.

### NFC recovery

Notification and credit-response timeouts trigger reader reinitialization after
a two-second delay rather than publishing pack removal. Hardware errors end the
current read retry loop immediately. RF deactivation and a quiet notification
wait request rediscovery without clearing the cached battery snapshot.

A discovery search uses the existing ten-second watchdog. The PN7150 library
separates quiet receive waits, pending notifications, available tags, RF
deactivation and errors. At watchdog expiry, the service clears cached presence,
identity and measurements only if polling was quiet throughout, with no error or
ambiguous notification, and a final receive check is still quiet. Otherwise it
retains the snapshot and retries discovery. A cancelled poll cannot update the
next search. Failed Redis publication is retried after a subsequent quiet search.

Ten seconds is the host's search/recovery budget, not a hardware guarantee of
physical removal. PN7150 notification waits are shorter than an RF polling cycle;
absence of one notification is not an empty-slot result. RF absence also does
not establish electrical OFF: admission retains possible running supplies and
unresolved power commands. The exception is a removed pack: packs can only leave
their slot through the open seatbox. If the seatbox has closed again since the
pack's last valid read and a full search started after the close still finds no
tag (including the final poll, with no ambiguous results or errors), a seated
pack would be back in RF range, so admission releases its running supply and any
unconfirmed OFF, and the other pack is no longer held back by it. A dropout while
the seatbox is open never releases a pack, since keep-active readers may switch
packs on then. No OFF command is sent by discovery cleanup.
Pack fault handling and power-management rules are unchanged; recovery does not
hold a permanent suspend inhibitor. Restart and departure events during a search
neither start a second poller nor push the watchdog back, a restart during the
insertion presence check does not repeat its `INSERTED_IN_SCOOTER` command, and a
late arrival from the discovery poller does not interrupt a present pack.

A tag whose status blocks read all zero, or whose frame reports 0 mV pack
voltage (left by a BMS that has not written the tag yet), carries no data for
that read; it is not a fault. The last frame read from the current tag stays published, or, with
none yet, the pack is published not present with state `unknown` and zero
measurements while the reader keeps tracking it. Fault states, including a
latched undervoltage, are unchanged.
With no BMS state to compare, the cycle skips the state-correction retry and
waits for the next heartbeat. Admission treats it as described under the shared
rules below.

### Resting known-bad packs

While the other pack supplies power (reported ACTIVE or holding an ON
reservation), an active-role pack that cannot be supplying power and is known
bad is polled at the inactive-slot interval (`--off-update-time`, 30 minutes by
default) instead of the active heartbeat, so its BMS can sleep. A sole
known-bad pack keeps the active heartbeat and its admission rounds, so it is
admitted as soon as its fault clears and the AUX battery charges again. Known
bad means a latched undervoltage fault (10 or 11), a last complete frame that
admission refuses as empty or faulted (any BMS fault bit, or low-SOC flag with
zero charge), or a tag that has read empty for 5 minutes. Within those 5
minutes an empty tag keeps the active heartbeat, since command cycles are what
wake a discharged BMS into writing its tag. Not supplying means the last frame is not `active` and no
ON or OFF command is outstanding; an empty tag additionally must not have
reported `active` or received ON since it arrived. Each slow cycle runs the
normal command sequence; admission still defers ON, so the only write is
`SEATBOX_CLOSED`. Whether or not the other pack supplies, a known-bad pack
reading idle or asleep with no power command outstanding is not expected to be
`active`: the cycle skips the state-correction retry (`INSERTED_IN_SCOOTER`),
also before a frame change has confirmed its tag.

The interval is chosen when a cycle starts and re-timed from that start once its
status read changes the classification, so the first read showing a known-bad
pack moves the next heartbeat out to the slow interval, and a read showing
recovery (latch release, fault cleared, data on an empty tag) brings it back to
the active interval. If the other pack stops supplying, the resting pack is no
longer exempt from admission rounds, and the next round's cycle restarts its
heartbeat at the active interval. Seatbox events and tag changes still start a
cycle immediately. A resting pack opens no admission rounds: neither an invalidated
reading, such as a frame with the sensor 0/1 temperature artifact, nor a pending
requalification after a seatbox or tag event polls it early. Drive-start demand
still prompts reads. The ON gate itself is unchanged.

NFC transactions hold pm-service's suspend inhibitor. A heartbeat cycle holds one
connection from its first command until it waits for the next heartbeat; a write
outside such a cycle holds its own for the write only. A failed acquisition is
attempted once; the next attempt follows 30 seconds later, and writes in between
proceed without suspend protection.

## Configuration

Run `bin/battery-service -help` after building for the authoritative flag list.
Command-line configuration selects Redis, update and heartbeat intervals,
reader device paths, reader roles, logging, and debug output. Reader 0 is active
by default. Reader 1 can be enabled as active with a command-line option or by
the `scooter.dual-battery` Redis setting; it can also be disabled entirely.

The following `settings` hash fields are read at startup and reloaded on
notification:

- `scooter.dual-battery`
- `scooter.battery-keep-active-on-seatbox-open`
- `scooter.max-voltage-delta`
- `scooter.battery-aux-low-keep-active-enter-mv`
- `scooter.battery-aux-low-keep-active-exit-mv`

The two aux-low keep-active settings drive a Schmitt trigger over the
`aux-battery` voltage: the override engages below the enter threshold and
disengages at or above the exit threshold. The latch lives in memory only, so
the first aux reading after a service start is judged against the exit
threshold rather than the enter one. If `aux-battery` has no voltage yet, the
override stays off until the first reading arrives.

Temperature, battery activation, and voltage-difference settings affect power
behavior. Restrict their modification to trusted configuration components.

## Dual-battery activation

`experimental.battery.dual-pack-admission` defaults to **false**. It is read at
startup; changes require a service restart. It does not enable reader 1: that
still requires `scooter.dual-battery=true` or `--battery1-active`.

The shared activation guard is always enabled, including when the experimental
setting is false, missing or unreadable. The flag enables higher-voltage selection,
confirmed-OFF handovers and conservative qualification in known non-drive states.
It cannot disable the voltage or stationary-second-pack guards. The operating modes are:

- Single battery: slot 0 is eligible; slot 1 is commanded off. A reader that
  has never been eligible or reported ACTIVE is used only for storage-pack
  monitoring. Missing data from that reader does not block slot 0. Once a
  reader has been eligible or reported ACTIVE, it remains part of the power
  checks for the service lifetime, including after role or tag changes.
  Possible live supplies and pending OFF commands still require confirmation.
- Ordinary dual battery: slot 0 starts first when both packs are inactive.
  A compatible second pack can join; a mismatched incoming pack stays off in
  either insertion order without displacing the running supply.
- Experimental admission: a sole pack in either slot can run. With two packs,
  voltage takes priority, SOC breaks a voltage tie, and compatible packs can
  run together. A higher-voltage incompatible pack can replace a lower-voltage
  running pack through a confirmed-OFF handover.

The shared rules are:

- Both readers share a gate for every ON command. Slot 0 breaks an exact tie
  in experimental voltage/SOC selection.
- The first qualified supply may start in `ready-to-drive`, in either slot,
  provided the peer is not a possible live supply. A pending/uncertain peer ON or
  OFF still counts as possible power. It may also start while the vehicle state is
  missing, so the AUX battery keeps charging. Unrecognized vehicle states block
  new activation.
- A peer whose tag reads all zero and which has neither reported ACTIVE nor been
  admitted ON since its tag arrived is not a possible live supply; the other pack
  is judged as a first supply. An empty peer that reported ACTIVE or received ON
  in that tag session still counts. Once its tag carries data again, the normal
  dual-pack rules apply. No admission round runs while an empty peer counts as
  possible power, or once the other pack runs next to it.
- A confirmed idle or asleep pack at 0% with low SOC or undervoltage may rest
  beyond the normal freshness window without blocking the other pack. A failed
  read, tag change, seatbox change or unresolved power command prevents this
  exception. An unchanged snapshot on a newly selected tag does not prove OFF.
- Adding another supply requires standstill: a known non-drive state such as
  `parked` or `stand-by` that has held for 5 seconds, or `ready-to-drive` with the
  ECU reporting zero rpm, zero speed and throttle off continuously for 5 seconds.
  Missing and unrecognized vehicle states block it; after a missing state the
  5 seconds start at the first non-drive report. Established supplies retain their
  heartbeat permission across state changes.
- A second pack also requires fresh voltage qualification. A fresh movement or
  throttle report vetoes it in any state. In `ready-to-drive`, missing ECU data is
  not a zero-speed reading and does not qualify. Admission never overrides
  reader disable, seatbox OFF handling or service shutdown.
- A mismatched second pack cannot be added alongside the running supply.
  Stale readings alone do not withdraw a confirmed supply's heartbeat.
- OFF commands still follow seatbox, empty-pack and disable handling. An OFF
  attempt needs a later inactive reading before ON is allowed again.

Admission uses complete NFC reads acquired within the last 10 seconds, after
one-time confirmation of the selected tag, not cached Redis voltage. Missing, stale, truncated or substituted data cannot
admit a pack. When a decision is open, a round prompts both reader FSMs to read
their packs together. A decision is open while an OFF command or isolation is
pending, a pack that is not resting (see above) awaits (re)qualification, two running packs have not been read
together since the last tag, role, vehicle-state or OFF event, or an idle pack
could join. Two running packs and a single pack are not read in between; their
regular heartbeats and status reads continue, and a heartbeat read outside a
round does not reopen the decision.

An idle pack next to a running one is read by its own heartbeat; a resting
known-bad pack next to a supply never asks for a round. No round runs
while their voltages differ by more than `scooter.max-voltage-delta`. Once they
are within it (or a voltage is unknown) and the vehicle has stood in a non-drive
state for 5 seconds, one round reads both packs and decides. A pack that was read
and did not join is read again after 30 seconds. With experimental selection
enabled, a higher-voltage idle pack always counts as reachable. A round runs as a
normal heartbeat cycle and restarts the heartbeat timer, so it can only bring the
next heartbeat forward.
A `vehicle[drive-start-status]` value of `waiting-battery` requests an immediate
round instead of waiting for that tick. Requests coalesce with an in-progress
round and remain pending through BMS commands and their settling delays. Newly
confirmed tag data and completed paired readings prompt immediate admission
rechecks while that request remains active, for at most 30 seconds. Clearing the
status stops these foreground retries; periodic sampling remains available.
With both readers configured for active roles,
rounds are attempted regardless of vehicle state, including `stand-by`, while a
decision is open. Sampling alone does not authorize activation;
unknown states block second-pack activation. Second-pack admission always requires
standstill, as described above.
The baseline guard requires a fresh paired acquisition within the configured
voltage limit before a second pack can join. Pending second-pack ON retries
recheck admission and retain their reservation even when a write fails.
With conservative qualification enabled, the same single reading must also show
absolute current ≤1000 mA on both packs, STATUS0 acquisition skew ≤1 second and a
voltage difference within `scooter.max-voltage-delta` minus 10% (capped at 100 mV).
The baseline accepts the configured limit itself. A limit of 0 disables only the
voltage check.
Inactive-role readers remain sampled so disabling a slot cannot hide a live
supply or discard an outstanding OFF command. Even an unconfirmed ACTIVE frame
ends the storage-only exemption. A storage pack with unreadable or zero status
data still reports its communication fault; this exemption does not fabricate
battery data or authorize ON for that pack. A successful eligible-pack acquisition
completes the sampling round without waiting for a storage-only reader. This keeps
activation retries within the 10-second freshness limit even if that reader cannot
initialize. Foreground drive-start demand also receives an immediate retry signal;
no paired acquisition is claimed without both readings.

A changed tag UID or a changed nonempty pack serial invalidates measurement
confirmation and the previous pack's ON permission. The serial identity survives
measurement invalidation. A replacement reporting ACTIVE still needs fresh
qualification before an ON write; it cannot authorize switching off the established
supply merely by reporting ACTIVE. Outstanding power reservations remain held.

Seatbox opening and closing invalidate both packs' measurement evidence and paired
rounds before reader events are queued. This does not revoke an established
identity's heartbeat permission. The reader still issues OFF for an open seatbox
unless effective keep-active (manual or AUX-low) or the drive latch protects it.
Pending OFF commands remain pending, and changed identities or previously inactive
packs cannot inherit heartbeat permission. Duplicate seatbox reports do not
restart qualification. Identity-bound tag-refresh confirmation survives seatbox
changes, so new acquisitions with unchanged values can qualify.

Detected tag absence or same-identity rediscovery in a known non-drive state
requires requalification, even with the same UID and serial. Possible power and
OFF reservations remain held. Known running identities retain heartbeats across
RF loss outside those states. A later vehicle-state change alone does not revoke
that permission; a different identity never inherits it. Vehicle changes retain
readings between known non-drive states.
Movement and throttle transitions invalidate readings.

A newly selected tag needs one observed payload change within the same identity
to confirm that its memory has been refreshed; the opposite-side tag can hold an old snapshot.
While a tag is unconfirmed the reader requests an early heartbeat cycle every
3 seconds, for up to 9 seconds. The request waits for a running cycle to reach
its idle point, so it never shortens the 400 ms command spacing or skips the
status read between ON and the next `SEATBOX_CLOSED`.
An unconfirmed inactive tag continues through the insertion wake-up sequence
while ON remains blocked. Once confirmed, a pack waiting for admission stays
inactive without repeating that recovery sequence.
After that per-identity confirmation, unchanged measurements remain valid when
complete NFC reads succeed. Read freshness expires when acquisition stops or
fails, not when voltage, current or temperature stays constant. Frame-change age
is diagnostic and is used separately to resolve uncertain commands; it is not a
BMS measurement timestamp.

ON writes reserve the slot before I/O. Failed writes and lost tags do not prove
the pack is off. Reservations need inactive readings to clear; unconfirmed ON
retries stop after 10 seconds. An unchanged inactive payload cannot clear an
uncertain ON or OFF: changed inactive evidence after the relevant command and
its settling delay is required. Tag changes retain unresolved power reservations
and their settling deadlines. Admission state is not persisted across restarts.

If a fresh paired observation finds both packs already active above the limit,
known non-drive states permit isolation of one pack. The
healthy higher-voltage running pack is retained; the other is selected once and
commanded OFF. Voltage ordering changes cannot reverse that selection. Every OFF
write and retry requires fresh confirmation that the retained pack is active.
A failed or ambiguous OFF remains reserved until a subsequent inactive reading
confirms it. This is separate from the user enable setting and seatbox latch.
Experimental handovers also permit a healthy, higher-voltage inactive pack to
replace the sole running pack after both readings settle. The lower pack must
be positively OFF before the target receives ON. A removed target with no ON
reservation releases the completed handover so the old pack can resume.
Handovers and corrective OFF commands are allowed in known non-drive states,
not `ready-to-drive`.

If driving begins during an uncertain handover OFF, fresh post-attempt ACTIVE
proof can maintain the old sole supply while the target remains confirmed
inactive. Its OFF reservation is retained; another OFF after that keepalive
and subsequent inactive confirmation are required before the target can start.
This avoids treating a paused handover as permission to activate both packs.

### Two-pack decision diagnostics

While both packs have observations, the service logs decisions when their reason
changes and at least every 30 seconds at INFO. `--log=4` logs each 3-second poll;
it does not require `--debug` or verbose NFC protocol logging. Slot-1 reader
logging can remain disabled with `--log1=0`.

`Dual-pack decision` records include both voltages and currents, charge, faults,
vehicle state, observation and frame-change ages, paired round, sample counts,
stability, reservations, ON/OFF ages and pending OFF confirmations. They show:

- `command_on`: permission for the current command, including maintaining an
  existing supply; this is not evidence that a new pack would qualify.
- `baseline_new_on`: whether the same measurements would admit this slot as a
  new supply under the mandatory gate, with a reason.
- `strict_new_on`: the corresponding conservative qualification decision.

Each preview uses an independent snapshot and never changes live reservations,
qualification history or sampling state. Actual activation decisions and
isolation OFF deferrals are logged separately by the readers.

### Stationary second-pack admission

`experimental.battery.dual-pack-admission-while-stopped` is obsolete and ignored.
Stationary qualification cannot be disabled by either experimental setting.
Adding another supply requires standstill: a known non-drive state that has held
for 5 seconds, or, in `ready-to-drive`, a series of fresh ECU samples with zero
rpm, zero speed and throttle off spanning 5 seconds. Unknown states never qualify.
The first qualified supply needs no motion evidence, including in
`ready-to-drive`. A fresh movement or throttle report vetoes second-pack
admission in every state and discards earlier readings; the voltage and optional
conservative checks above still apply.

The gate is checked immediately before every command write attempt, including
arbiter retries. A pending ON for an additional supply is not retried in
`ready-to-drive` unless standstill still holds. A sole supply can retry within the
existing confirmation limits. A failed gate never substitutes OFF or releases a
supply reservation. Once positively confirmed active, an admitted supply keeps its
heartbeats across state changes and motion telemetry loss.

Motion evidence comes from the ECU's published `engine-ecu` state (`rpm`,
`raw-speed`, `throttle`) and only counts while `vehicle[engine-power]` is `on`
and `engine-ecu[updated-at]` is no more than 2 seconds old. The timestamp comes
from a received motion frame; cached values alone do not establish freshness.
The hash is read whenever an ON command is considered, and every 3 seconds
while an idle pack within the voltage limit waits for standstill in
`ready-to-drive`. Unreadable, missing, stale or malformed values are no evidence:
they do not block in a known non-drive state
and do not qualify in `ready-to-drive`. Battery-service opens no CAN socket and
has no live motion subscription.
Readings gathered in a drive state do not carry over: changing between a drive
and a non-drive state discards them and both packs are read again.
Remove any obsolete `--admission-can-device` unit argument before upgrading.

### Coordinated acquisition

Each round has a process-local increasing ID and one read attempt per reader.
A 10-second round deadline leaves room for command settling and discovery before
acquisition. Each complete frame must also finish within 2 seconds of its STATUS0
start. The scheduler checks every 3 seconds and skips ticks while a round remains
in flight; there are no overlapping rounds or repeated prompts within a round.
While a decision is open a healthy pair can be sampled every 3 seconds, while
busy readers slow the cadence. An unanswered round is retired on the first tick after its deadline,
normally at 12 seconds. This bounds extra NFC traffic. Readers execute
concurrently on their independent NFC controllers through the existing FSMs and
`nfcMu` locks. A poll starts a normal heartbeat only in `wait_update`: commands,
400 ms settling delays, OFF confirmation, discovery and retries take precedence.
Each read claims its round at entry, before discovery; a read already in flight
when a round opens cannot be relabeled into it.
There is no barrier, extra NFC worker, catch-up loop or retry of a failed round.
Busy readers may miss rounds; heartbeats never wait for the peer. Sampling does
not bypass OFF confirmation, wake a stopped reader or prevent service shutdown.

STATUS0 contains voltage/current. Its start and end are recorded around the
verified read, including any retries; full-frame completion is recorded separately.
For two intervals `[start0,end0]` and `[start1,end1]`, the conservative skew bound
is `max(end0,end1) - min(start0,start1)`. Only bounds ≤1 second are accepted.
Thus even identical start times cannot hide a slow read. Both complete frames
must belong to the same round, meet its deadline and pass existing tag freshness
checks. Completion timestamps alone do not establish alignment.

Incomplete rounds expire at the first scheduler tick after their deadline;
results beyond the 10-second round or 2-second frame limits are already ineligible.
Failed, stale, slow, late or superseded reads clear the paired stability window. Tag, role and vehicle changes, activation
reservations, OFF attempts and shutdown also invalidate it. Late results cannot
join a newer round. An unpaired observation can still establish supply state or
OFF confirmation, but cannot combine with an older peer observation to admit a
second pack. Sampling failure itself issues no OFF command and does not release
a supply reservation. Missing packs retain the existing fresh-absence rules for
starting the first supply. Single-reader configurations do not create rounds.
With both readers enabled, inactive-role packs also participate so that a role
change does not conceal a possible supply or outstanding OFF confirmation.

Service debug logs emit at most one round summary per scheduler tick: round ID,
result, conservative skew, STATUS0 durations and full-frame durations from
STATUS0 start. Missing observations have zero durations. Sampling adds no public
Redis status fields.

Synchronized NFC acquisition does **not** guarantee synchronized BMS measurements.
The tags contain independently refreshed data without proven sample timestamps.
The 1-second bound applies to NFC acquisition, not to the underlying voltage or
current measurement instants. Frame-change freshness is not a BMS sample clock.

### Bench validation procedure

This implementation has not been hardware validated. Before vehicle use, validate
on an electrically protected, stationary dual-reader bench with independently
logged pack voltages/currents and bus voltage. Do not infer continuity from Redis.

1. Establish a flag-disabled baseline and a single-enabled-reader baseline.
   Record command order, settling intervals, heartbeat spacing and OFF confirmation.
2. Enable the experimental flag and both readers, restart the service, and capture
   service debug logs alongside NFC traces and electrical measurements. Verify
   STATUS0 interval bounds, round/frame deadlines and one successful round after
   5 seconds of stand-still before parked second-pack admission. Include
   discovery delays longer than one scheduler tick.
3. Exercise reader delay, arbiter busy, discovery, dropped reads, unchanged tag
   data and removal of either pack. Verify missed/late rounds are rejected without
   tight retries, cross-round pairing, lost supply reservations or sampling-induced
   OFF commands. Confirm heartbeat deadlines and command settling still hold.
4. Test voltage mismatch, load above 1000 mA, moving vehicle state, OFF in progress,
   role changes, shutdown and restart. Confirm no unsafe second-pack admission and
   measure running-supply continuity, including restart behavior.
5. With both packs active, record NFC traffic for an extended run, including
   `stand-by`. Confirm that rounds stop once the pair is read and resume after a
   tag, role, vehicle-state or OFF event, while second-pack admission always
   requires stationary evidence.
   Compare NFC data against independently timestamped load/voltage changes to
   characterize tag refresh latency and inter-pack measurement age. Report those
   separately from the NFC acquisition bound; do not claim measurement synchronization
   from successful rounds alone.
6. On the protected bench, verify that a qualified first supply can start in
   `ready-to-drive` in either slot, and that a second supply joins there only after
   5 seconds of ECU-reported standstill and never while moving or with the throttle
   on. Verify second-pack activation in `parked` after 5 seconds. Exercise fresh
   movement/throttle reports, uncertain peer power and pending OFF. Confirm that ON
   retries for an additional supply stop in `ready-to-drive` once it moves, while a
   sole supply can retry and running supplies keep heartbeating through state cycles.

## Build and test

```bash
make build         # Linux ARMv7 binary: bin/battery-service
make build-host    # local-development binary: bin/battery-service-host
make build-native  # local-development binary: bin/battery-service
make test
make lint          # requires golangci-lint
```

The production-policy simulation covers 216 mode/insertion-order/voltage/SOC
combinations, startup states and a disabled voltage limit, parked/stopped
qualification, sag, load, faults, confirmed-OFF handovers and target removal.
It also runs 256 reproducible seeds of 256 events involving lost reads, command
failures, role/threshold changes, tag churn and simulated heartbeat expiry.
Constant-value acquisitions are exercised without artificial sensor noise,
including cold start, parallel admission, missing reads and uncertain-command
barriers. Failures include the event trace and seed. Run or reproduce a case with:

```bash
go test -race ./battery -run '^TestSimulation' -count=1
go test ./battery -run '^TestSimulationSeededEvents$/^seed42$' -count=1
```

## Deployment and operations

The Yocto layer ships `librescoot-battery.service`, which requires Valkey,
starts after the vehicle service, and wants systemd-logind. The service requires
a reachable Redis-compatible datastore, access to the configured PN7150 NFC
devices (defaults are `/dev/pn5xx_i2c0` and `/dev/pn5xx_i2c1`), and hardware
compatible with the battery reader protocol.

It handles `SIGINT` and `SIGTERM`, then stops readers before closing Redis.
Redis status is useful for monitoring but should not replace electrical safety
controls or direct diagnosis of a pack.

## License

This project is licensed under the [Creative Commons Attribution-NonCommercial-ShareAlike 4.0 International License](LICENSE).

Made with ❤️ by the Librescoot community
