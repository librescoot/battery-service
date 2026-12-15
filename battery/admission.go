package battery

import (
	"sync"
	"time"
)

// These conservative admission bounds are independent of the BMS heartbeat.
// Current is signed: charging and discharging both count as load.
const (
	admissionPollInterval = 3 * time.Second
	admissionMaxAge       = 10 * time.Second
	admissionMaxSkew      = 3 * time.Second
	// admissionStillTime is how long the vehicle must have stood in a non-drive
	// admissionRetryInterval is how long a candidate that was read but not
	// admitted waits before it is read again.
	admissionRetryInterval = 30 * time.Second
	// state before a second pack is read for admission.
	admissionStillTime  = 5 * time.Second
	admissionMaxCurrent = 1000 // mA
	admissionOnSettle   = 10 * time.Second
	// emptyTagRestGrace keeps an empty tag on the active heartbeat before it
	// counts as known bad. A discharged BMS wakes on command cycles and only
	// then writes its tag.
	emptyTagRestGrace = 5 * time.Minute
)

type admissionSample struct {
	data BMSData
	at   time.Time
}

type admissionSlot struct {
	monitored bool
	eligible  bool
	// Retain power tracking across role and identity changes. A storage-only
	// reader must not gate ON until enabled or observed reporting ACTIVE.
	powerTracked  bool
	uid           string
	serial        string
	absent        bool
	observed      time.Time
	observedRound uint64
	frame         BMSData
	haveFrame     bool
	written       time.Time
	valid         bool
	// zeroData records that the latest status read decoded an empty tag.
	zeroData bool
	// emptySince is when the tag started reading empty.
	emptySince time.Time
	// undervoltage records the reader's latched undervoltage fault, which
	// outlasts asleep frames that carry no fault bits.
	undervoltage bool
	// tagPowered records an ACTIVE frame or an admitted ON since the current
	// tag arrived.
	tagPowered bool
	// lastRead is the latest valid status read of this tag.
	lastRead time.Time
	history  []admissionSample

	// A command reservation counts as a possible live supply even if its
	// write fails. Only positive OFF evidence may release it; a read error
	// or an NFC departure is not evidence that power stopped flowing, except
	// as in releaseRemovedLocked.
	held              bool
	active            bool
	onAt              time.Time
	lastOnAt          time.Time
	offPending        bool
	offAt             time.Time
	identityUncertain bool
	requiresAdmission bool
}

func (s *admissionSlot) replaceIdentity(uid string) {
	*s = admissionSlot{monitored: s.monitored, eligible: s.eligible, powerTracked: s.powerTracked, uid: uid,
		held: s.held, onAt: s.onAt, lastOnAt: s.lastOnAt, offPending: s.offPending, offAt: s.offAt,
		identityUncertain: s.held, requiresAdmission: s.requiresAdmission || s.uid != "" || s.serial != "" || s.haveFrame}
}

// packAdmission serializes the readers' decisions without holding a lock
// across NFC or Redis I/O. Reserving a slot precedes its first ON write.
// Once dual operation has been enabled, protection remains engaged even
// when its setting is disabled: an OFF command still needs confirmation.
type packAdmission struct {
	mu           sync.Mutex
	coordinated  bool
	conservative bool
	isolation    *isolationEpisode
	vehicle      VehicleState
	vehicleSince time.Time
	slots        [2]admissionSlot
	sampling     samplingRounds
	motion       stoppedAdmission
	// maxDelta supplies the configured voltage limit; nil means the default.
	maxDelta        func() uint64
	seatboxKnown    bool
	seatboxClosed   bool
	seatboxClosedAt time.Time
}

func newPackAdmission(config *BatteryConfiguration) *packAdmission {
	a := &packAdmission{conservative: true}
	for _, r := range config.Readers {
		if r.Index < 0 || r.Index >= len(a.slots) {
			continue
		}
		a.slots[r.Index].monitored = r.Enabled
		a.setRole(r.Index, r.Enabled && r.Role == BatteryRoleActive)
	}
	a.coordinated = a.slots[0].monitored && a.slots[1].monitored
	return a
}

func (a *packAdmission) setRole(index int, eligible bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cancelRoundLocked("role changed")
	a.slots[index].eligible = eligible
	a.slots[index].powerTracked = a.slots[index].powerTracked || eligible
	if a.slots[0].eligible && a.slots[1].eligible {
		a.coordinated = true
	}
	for i := range a.slots {
		a.slots[i].history = nil
	}
}

func (a *packAdmission) setVehicle(state VehicleState) {
	a.setVehicleAt(state, time.Now())
}

func (a *packAdmission) setVehicleAt(state VehicleState, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.vehicle != state && (!nonDrivingVehicle(a.vehicle) || !nonDrivingVehicle(state)) {
		a.vehicleSince = now
		a.cancelRoundLocked("vehicle changed")
		for i := range a.slots {
			a.slots[i].history = nil
		}
	}
	a.vehicle = state
}

func (a *packAdmission) setSeatbox(closed bool) {
	a.setSeatboxAt(closed, time.Now())
}

func (a *packAdmission) setSeatboxAt(closed bool, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.seatboxKnown {
		a.seatboxKnown, a.seatboxClosed = true, closed
		return
	}
	if a.seatboxClosed == closed {
		return
	}
	a.seatboxClosed = closed
	if closed {
		a.seatboxClosedAt = now
	}
	a.invalidateSeatboxLocked()
}

// releaseRemovedLocked releases a possibly running pack whose tag is absent.
// A pack only leaves its slot through the open seatbox. Once the seatbox has
// closed again after the pack's last valid read, a seated pack is back in RF
// range, so a search that still finds nothing after the close means it is
// gone. While the seatbox is open, keep-active readers may switch packs on,
// and an RF dropout of a connected pack must never release it.
func (a *packAdmission) releaseRemovedLocked(index int, searchStarted time.Time) {
	s := &a.slots[index]
	reserved := s.held || s.offPending
	closedSinceRead := a.seatboxKnown && a.seatboxClosed && !a.seatboxClosedAt.IsZero() && a.seatboxClosedAt.After(s.lastRead)
	if !reserved || !closedSinceRead || !searchStarted.After(a.seatboxClosedAt) {
		return
	}
	s.held, s.active, s.offPending, s.identityUncertain = false, false, false, false
	s.absent = true
	if e := a.isolation; e != nil && (e.victim == index || e.survivor == index) {
		a.isolation = nil
	}
}

func (a *packAdmission) invalidateSeatboxLocked() {
	a.cancelRoundLocked("seatbox changed")
	for i := range a.slots {
		s := &a.slots[i]
		// Require new acquisitions without forgetting that this identity has
		// already refreshed its tag. Constant new readings remain usable.
		s.valid = false
		s.history = nil
		s.observedRound = 0
		// Reader seatbox policy issues OFF when required. Invalid measurements
		// cannot revoke an established supply's heartbeat permission.
		if !s.held || !s.active {
			s.requiresAdmission = true
		}
	}
}

func (a *packAdmission) tag(index int, uid []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cancelRoundLocked("tag changed")
	s := &a.slots[index]
	if s.uid != string(uid) {
		// A new tag invalidates permission, not an unresolved power command.
		s.replaceIdentity(string(uid))
	} else {
		s.valid = false
		s.haveFrame = false
		s.zeroData = false
		s.undervoltage = false
		s.tagPowered = false
		s.written = time.Time{}
		s.history = nil
		if nonDrivingVehicle(a.vehicle) {
			s.requiresAdmission = true
		}
	}
	s.absent = false
}

func (a *packAdmission) invalidate(index int) {
	a.failAcquisition(index, 0, acquisition{})
}

func (a *packAdmission) failAcquisition(index int, id uint64, sample acquisition) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := &a.slots[index]
	if r := a.sampling.round; r != nil && r.id == id {
		r.samples[index] = sample
	}
	a.cancelRoundLocked("read failed")
	s.valid = false
	s.absent = false
	s.history = nil
}

func (a *packAdmission) setZeroData(index int, zero bool, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := &a.slots[index]
	if zero && !s.zeroData {
		s.emptySince = now
	}
	s.zeroData = zero
}

func (a *packAdmission) setUndervoltage(index int, latched bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.slots[index].undervoltage = latched
}

// knownBadInactive reports a known-bad pack reading inactive with no power
// command outstanding. Admission refuses it, so it is not expected ACTIVE even
// before a frame change has confirmed its tag.
func (a *packAdmission) knownBadInactive(index int, state BMSState, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return (state == BMSStateIdle || state == BMSStateAsleep) && a.slots[index].resting(now)
}

func (a *packAdmission) resting(index int, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.restingLocked(index, now)
}

// restingLocked applies only while the peer supplies. A sole known-bad pack
// keeps the active heartbeat and admission rounds so it is admitted as soon as
// its fault clears; the AUX battery depends on it.
func (a *packAdmission) restingLocked(index int, now time.Time) bool {
	peer := &a.slots[1-index]
	return (peer.held || peer.active) && a.slots[index].resting(now)
}

// A quiet poll can refresh an unused slot but cannot release a supply.
func (a *packAdmission) observeQuiet(index int, now time.Time) {
	a.observeAbsence(index, now, time.Time{})
}

func (a *packAdmission) observeAbsence(index int, now, searchStarted time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := &a.slots[index]
	s.valid, s.haveFrame, s.zeroData = false, false, false
	s.written = time.Time{}
	s.observedRound = 0
	s.history = nil
	// RF absence does not prove electrical OFF, but a reinserted pack must
	// not inherit keepalive permission, even with the same UID and serial.
	if nonDrivingVehicle(a.vehicle) {
		s.requiresAdmission = true
	}
	a.cancelRoundLocked("pack absent")
	s.absent = !s.held
	s.observed = now
	a.releaseRemovedLocked(index, searchStarted)
}

// A newly selected tag needs one observed payload change: its memory may hold
// an old snapshot from the pack's other orientation. After that confirmation,
// complete NFC reads renew freshness even with constant values. Further changes
// are separate evidence for resolving uncertain commands.
func (a *packAdmission) observe(index int, data BMSData, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.observeLocked(index, data, now)
}

func (a *packAdmission) observeLocked(index int, data BMSData, now time.Time) {
	s := &a.slots[index]
	// Even an unconfirmed ACTIVE frame prevents treating this reader as
	// storage-only; missing data afterwards cannot establish electrical OFF.
	if data.State == BMSStateActive {
		s.powerTracked = true
		s.tagPowered = true
	}
	if s.serial != "" && data.SerialNumber != "" && s.serial != data.SerialNumber {
		a.cancelRoundLocked("pack identity changed")
		s.replaceIdentity(s.uid)
	}
	if data.SerialNumber != "" {
		s.serial = data.SerialNumber
	}
	s.observedRound = 0
	if s.haveFrame && statusFrameChanged(s.frame, data) {
		s.written = now
	}
	s.frame, s.haveFrame, s.observed, s.absent = data, true, now, false
	s.valid = data.Present && data.Voltage > 0 &&
		(data.State == BMSStateActive || data.State == BMSStateIdle || data.State == BMSStateAsleep) && !s.written.IsZero()
	if !s.valid {
		s.history = nil
		return
	}
	s.lastRead = now

	if data.State == BMSStateActive {
		s.held, s.active, s.identityUncertain = true, true, false
		if e := a.isolation; e != nil && e.handover && e.offConfirmed && e.survivor == index {
			a.isolation = nil
		}
	} else if (!s.offPending && s.written.After(s.lastOnAt) && ((s.active && now.Sub(s.lastOnAt) >= BMSTimeCmd) || now.Sub(s.lastOnAt) >= admissionOnSettle)) ||
		(s.offPending && !s.offAt.Before(s.lastOnAt) && now.Sub(s.offAt) >= BMSTimeCmd && s.written.After(s.offAt)) {
		if s.held {
			a.cancelRoundLocked("supply became inactive")
			for i := range a.slots {
				a.slots[i].history = nil
			}
		}
		s.held, s.active, s.offPending, s.identityUncertain = false, false, false, false
		if e := a.isolation; e != nil {
			if e.victim == index {
				if e.handover {
					e.offConfirmed = true
				} else {
					a.isolation = nil
				}
			} else if !e.handover && e.survivor == index && !e.attempted {
				a.isolation = nil
			}
		}
	}

	if a.sampling.enabled && a.coordinated {
		return
	}
	s.appendHistory(data, now)
}

// Only the latest complete reading is kept: at rest one reading of both packs
// decides.
func (s *admissionSlot) appendHistory(data BMSData, now time.Time) {
	s.history = []admissionSample{{data: data, at: now}}
}

// emptyUnpowered reports a pack whose tag reads empty and which has neither
// reported ACTIVE nor been admitted ON since its tag arrived. It cannot be
// supplying power, so it does not block the other pack.
func (s *admissionSlot) emptyUnpowered() bool {
	return s.zeroData && !s.tagPowered && !s.held && !s.offPending
}

// A confirmed depleted pack rests longer than admissionMaxAge. Its last
// inactive reading is enough to start the other slot, never to join it.
func (s *admissionSlot) depletedOff() bool {
	const undervoltageBits = 1<<(BMSFaultCellVoltLowProt-1) | 1<<(BMSFaultPackVoltLowProt-1)
	return s.valid && !s.zeroData && !s.held && !s.active && !s.offPending && !s.identityUncertain &&
		(s.frame.State == BMSStateIdle || s.frame.State == BMSStateAsleep) &&
		s.frame.Charge == 0 && (s.frame.LowSOC || s.undervoltage || s.frame.FaultCode&undervoltageBits != 0)
}

func (s *admissionSlot) fresh(now time.Time) bool {
	return s.valid && now.Sub(s.observed) <= admissionMaxAge
}

func (s *admissionSlot) usable() bool {
	return s.eligible && !s.emptyOrFaulted()
}

func (s *admissionSlot) emptyOrFaulted() bool {
	return s.frame.FaultCode != 0 || ((s.frame.LowSOC || s.undervoltage) && s.frame.Charge == 0)
}

// resting reports a known-bad pack that cannot be supplying power: an empty tag
// not powered in this tag session and empty for emptyTagRestGrace, or, with no
// ON or OFF outstanding, a latched undervoltage fault or a frame requestOn
// refuses as empty or faulted.
func (s *admissionSlot) resting(now time.Time) bool {
	if s.held || s.offPending || s.active {
		return false
	}
	if s.zeroData {
		return !s.tagPowered && now.Sub(s.emptySince) >= emptyTagRestGrace
	}
	return s.undervoltage || (s.haveFrame && s.emptyOrFaulted())
}

// stable reports whether the latest complete reading was taken under low load.
func (s *admissionSlot) stable(now time.Time) bool {
	if !s.fresh(now) || len(s.history) == 0 {
		return false
	}
	current := s.history[len(s.history)-1].data.Current
	return current >= -admissionMaxCurrent && current <= admissionMaxCurrent
}

func voltageDistance(v0, v1 uint) uint64 {
	if v0 > v1 {
		return uint64(v0 - v1)
	}
	return uint64(v1 - v0)
}

func (a *packAdmission) requestOn(index int, now time.Time, maxDelta uint64) (allowed bool, reason string) {
	a.mu.Lock()
	defer func() {
		if allowed {
			a.slots[index].lastOnAt = now
			a.slots[index].requiresAdmission = false
			a.slots[index].tagPowered = true
		}
		a.mu.Unlock()
	}()
	a.reconcileLocked(now, maxDelta)
	s, peer := &a.slots[index], &a.slots[1-index]
	if !s.eligible {
		return false, "inactive role"
	}
	if s.offPending {
		if a.maintainHandoverLocked(index, now) {
			return true, "maintaining sole supply; handover paused while driving"
		}
		return false, "waiting for OFF confirmation"
	}
	if e := a.isolation; e != nil && e.victim == index &&
		(e.attempted || a.isolationReadyLocked(now) || !s.held || !s.active) {
		return false, "isolating mismatched running pack"
	}
	if e := a.isolation; e != nil && e.handover && e.survivor == index && !e.offConfirmed {
		return false, "waiting for lower-voltage pack OFF confirmation"
	}
	if s.identityUncertain && s.held && !s.active {
		return false, "waiting for tag power confirmation"
	}
	// ACTIVE establishes possible power flow, not fresh admission.
	if s.held && s.active && !s.requiresAdmission {
		return true, "maintaining supply"
	}
	if a.sampling.stopped {
		return false, "service shutting down"
	}
	// An uncertain or pending peer still counts as possible parallel power.
	if !nonDrivingVehicle(a.vehicle) {
		// An unknown vehicle state still lets a sole supply run, so the AUX
		// battery keeps charging; it never admits a second pack.
		soleSupply := !peer.held && !peer.offPending
		if a.vehicle != VehicleStateReadyToDrive && (a.vehicle != VehicleStateUnknown || !soleSupply) {
			return false, "waiting for non-drive vehicle state"
		}
		if (peer.held || peer.offPending) && !a.stationaryLocked(now) {
			return false, "waiting for stand-still"
		}
	}
	if s.held && !s.active {
		if now.Sub(s.onAt) > admissionOnSettle {
			return false, "waiting for ON confirmation"
		}
	}
	if !s.fresh(now) {
		return false, "waiting for fresh pack data"
	}
	if !s.usable() {
		return false, "pack empty or faulted"
	}
	if peer.monitored && (peer.powerTracked || peer.held || peer.offPending) && !peer.emptyUnpowered() {
		absent := peer.absent && now.Sub(peer.observed) <= admissionMaxAge
		if !absent && !peer.fresh(now) && !peer.depletedOff() {
			return false, "waiting for fresh peer data"
		}
		if peer.held {
			if !a.stationaryLocked(now) {
				return false, "waiting for stationary second-pack qualification"
			}
			if !nonDrivingVehicle(a.vehicle) && peer.requiresAdmission {
				return false, "waiting for qualified running peer"
			}
			if !peer.active || peer.offPending {
				return false, "waiting for peer power confirmation"
			}
			if peer.emptyOrFaulted() {
				return false, "peer empty or faulted"
			}
			if a.sampling.enabled && (a.sampling.pairedAt.IsZero() || now.Sub(a.sampling.pairedAt) > admissionMaxAge ||
				s.observedRound != a.sampling.pairedID || peer.observedRound != a.sampling.pairedID) {
				return false, "waiting for paired acquisition"
			}
			skew := s.observed.Sub(peer.observed)
			if skew < -admissionMaxSkew || skew > admissionMaxSkew {
				return false, "waiting for aligned readings"
			}
			if maxDelta > 0 && voltageDistance(s.frame.Voltage, peer.frame.Voltage) > maxDelta {
				return false, "voltage difference too large"
			}
			if a.conservative || !nonDrivingVehicle(a.vehicle) {
				if !s.stable(now) || !peer.stable(now) {
					return false, "waiting for stable low-load readings"
				}
				if maxDelta > 0 {
					limit := maxDelta - min(uint64(100), maxDelta/10)
					for _, own := range s.history {
						for _, other := range peer.history {
							if voltageDistance(own.data.Voltage, other.data.Voltage) > limit {
								return false, "voltage difference too large"
							}
						}
					}
				}
			}
		} else if !absent && peer.usable() {
			if !a.conservative {
				if index > 0 {
					return false, "primary slot selected"
				}
			} else if peer.frame.Voltage > s.frame.Voltage ||
				(peer.frame.Voltage == s.frame.Voltage && peer.frame.Charge > s.frame.Charge) ||
				(peer.frame.Voltage == s.frame.Voltage && peer.frame.Charge == s.frame.Charge && index > 0) {
				return false, "higher-voltage pack selected"
			}
		}
	}
	if s.held {
		if s.requiresAdmission {
			a.cancelRoundLocked("activation requalified")
			for i := range a.slots {
				a.slots[i].history = nil
			}
			return true, "pack requalified"
		}
		return true, "awaiting ON confirmation"
	}
	a.cancelRoundLocked("activation reserved")
	s.held, s.onAt = true, now
	// Samples before a command cannot establish its settled load.
	for i := range a.slots {
		a.slots[i].history = nil
	}
	return true, "activation admitted"
}

func (a *packAdmission) offAttempt(index int, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.offAttemptLocked(index, now)
}

func (a *packAdmission) offAttemptLocked(index int, now time.Time) {
	if e := a.isolation; e != nil && e.victim == index {
		e.attempted = true
	}
	a.cancelRoundLocked("OFF command")
	s := &a.slots[index]
	if s.held && (!s.offPending || s.lastOnAt.After(s.offAt)) {
		s.offPending, s.offAt = true, now
	}
	for i := range a.slots {
		a.slots[i].history = nil
	}
}

func (a *packAdmission) waiting(index int, state BMSState) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := &a.slots[index]
	// A confirmed tag may remain inactive while ON is deferred. An unconfirmed
	// tag still needs the insertion wake-up path to refresh its cached frame.
	// Neither case bypasses requestOn or an outstanding supply reservation.
	return a.coordinated && !s.written.IsZero() && !s.held && !s.offPending &&
		(state == BMSStateIdle || state == BMSStateAsleep)
}

func (a *packAdmission) needsPoll() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.needsPollLocked(time.Now())
}

// decisionOpenLocked reports whether a paired reading could still change an
// admission or isolation decision. Rounds are demand-driven: two packs that are
// both running and already paired need no further sampling, and any event that
// invalidates the pairing (tag, role, vehicle state, OFF command) reopens the
// decision. A drive-start request polls independently of this. Heartbeats and
// their status reads continue regardless.
func (a *packAdmission) decisionOpenLocked(now time.Time) bool {
	if a.isolation != nil {
		return true
	}
	for i, s := range a.slots {
		if s.offPending || (s.eligible && !s.absent && !s.zeroData && s.requiresAdmission && !a.restingLocked(i, now)) {
			return true
		}
	}
	if a.slots[0].held && a.slots[0].active && a.slots[1].held && a.slots[1].active {
		return !a.sampling.settled
	}
	return a.candidateWantsRoundLocked(now)
}

// candidateWantsRoundLocked reports whether an idle pack could be admitted on
// a paired reading. An idle pack next to a running one is already read by its
// own heartbeat, so nothing is polled while the two voltages are too far apart;
// the round runs once the heartbeat readings bring them within the limit. In
// the baseline mode one paired reading decides, so no further round follows
// until an event invalidates it. Conservative qualification needs several
// paired samples and keeps sampling until the pack joins.
func (a *packAdmission) candidateWantsRoundLocked(now time.Time) bool {
	wants, _ := a.candidateStateLocked(now)
	return wants
}

// candidateStateLocked reports whether an idle pack wants a round now, and
// whether it would except that the vehicle has not stood still long enough.
func (a *packAdmission) candidateStateLocked(now time.Time) (wants, needsStill bool) {
	for i := range a.slots {
		c, peer := &a.slots[i], &a.slots[1-i]
		if !c.eligible || c.absent || c.zeroData || c.held || c.offPending || c.active || a.sampling.stopped || a.restingLocked(i, now) {
			continue
		}
		if !c.valid || !c.haveFrame {
			return true, needsStill
		}
		if !peer.held || !peer.active || !peer.haveFrame {
			// First supply: nothing is running yet.
			return true, needsStill
		}
		if a.conservative && c.frame.Voltage > peer.frame.Voltage {
			// Experimental selection can hand the supply to a higher-voltage pack.
			return true, needsStill
		}
		limit := uint64(DefaultMaxVoltageDeltaMV)
		if a.maxDelta != nil {
			limit = a.maxDelta()
		}
		if limit != 0 && voltageDistance(peer.frame.Voltage, c.frame.Voltage) > limit {
			continue
		}
		// One reading decides, once the vehicle has stood still for a moment. A
		// pack that was read and still did not join (load, fault, a pending
		// command) is looked at again later.
		if a.sampling.pairedID != 0 && now.Sub(a.sampling.pairedAt) < admissionRetryInterval {
			continue
		}
		if a.stationaryLocked(now) {
			return true, needsStill
		}
		needsStill = true
	}
	return false, needsStill
}

func (a *packAdmission) needsPollLocked(now time.Time) bool {
	if !a.coordinated {
		return false
	}
	// No round can pair or admit while a possibly powered pack reads empty,
	// and every round would drive both readers through a command cycle.
	for _, s := range a.slots {
		if s.monitored && s.zeroData && !s.emptyUnpowered() {
			return false
		}
	}
	if a.sampling.enabled {
		return a.slots[0].monitored && a.slots[1].monitored && (a.slots[0].eligible || a.slots[1].eligible) &&
			a.decisionOpenLocked(now)
	}
	if !nonDrivingVehicle(a.vehicle) {
		return false
	}
	for _, s := range a.slots {
		if s.monitored && s.eligible && ((!s.active || s.requiresAdmission) && !s.absent || s.offPending) {
			return true
		}
	}
	return false
}
