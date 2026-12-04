package battery

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"battery-service/battery/fsm"
)

var (
	uvFrame      = rigFrame{state: BMSStateIdle, faultCode: uvBit, voltage: uvLatchMv}
	supplyFrame  = rigFrame{state: BMSStateActive, voltage: 50000}
	healthyFrame = rigFrame{state: BMSStateIdle, voltage: 49800}
)

// knownBadRig runs both readers and the admission poller: slot 1 supplies,
// slot 0 holds the pack under test.
type knownBadRig struct {
	s           *Service
	bad, good   *BatteryReader
	badC, goodC *rigController
}

func newKnownBadRig(t *testing.T, bad rigFrame) *knownBadRig {
	t.Helper()
	s := newRigService(t)
	s.config.MaxVoltageDelta.Store(DefaultMaxVoltageDeltaMV)
	s.batteryConfig = &BatteryConfiguration{Readers: []BatteryReaderConfig{
		{Index: 0, Role: BatteryRoleActive, Enabled: true},
		{Index: 1, Role: BatteryRoleActive, Enabled: true},
	}}
	s.admission = newPackAdmission(s.batteryConfig)
	s.admission.conservative = false
	s.admission.sampling.enabled = true
	s.admission.maxDelta = s.config.MaxVoltageDelta.Load
	s.admission.setVehicleAt(VehicleStateParked, time.Now().Add(-time.Hour))
	s.admission.setSeatbox(true)

	rig := &knownBadRig{s: s}
	rig.bad, rig.badC = addRigReader(t, s, 0)
	rig.good, rig.goodC = addRigReader(t, s, 1)
	rig.badC.setFrame(bad)
	rig.goodC.setFrame(supplyFrame)
	return rig
}

// start runs both readers and the admission poller until slot 1 supplies.
func (rig *knownBadRig) start(t *testing.T) {
	t.Helper()
	s := rig.s
	startRigReader(t, rig.bad)
	startRigReader(t, rig.good)

	startAdmissionPoller(t, s)

	rig.bad.fsm.SendEvent(fsm.EvInitComplete)
	rig.good.fsm.SendEvent(fsm.EvInitComplete)
	// Slot 1 is admitted as the sole supply and slot 0 settles beside it.
	time.Sleep(2 * time.Minute)
	synctest.Wait()
	if state := rig.good.dataSnapshot().State; state != BMSStateActive {
		t.Fatalf("supply state = %s, want active", state)
	}
}

func startAdmissionPoller(t *testing.T, s *Service) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(admissionPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.pollAdmission(false)
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
}

func startKnownBadRig(t *testing.T, bad rigFrame) *knownBadRig {
	t.Helper()
	rig := newKnownBadRig(t, bad)
	rig.start(t)
	return rig
}

// opsSince returns c's operations after the first n.
func opsSince(c *rigController, n int) (reads int, writes []fsm.BMSCommand) {
	for _, op := range c.snapshot()[n:] {
		if op.write {
			writes = append(writes, op.cmd)
		} else {
			reads++
		}
	}
	return reads, writes
}

// waitNextRead advances virtual time until c serves another status read and
// returns how long that took.
func waitNextRead(t *testing.T, c *rigController, limit time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	n := len(c.snapshot())
	for time.Since(start) < limit {
		time.Sleep(100 * time.Millisecond)
		if reads, _ := opsSince(c, n); reads > 0 {
			return time.Since(start)
		}
	}
	t.Fatalf("no status read within %s", limit)
	return 0
}

func assertSlowCadence(t *testing.T, rig *knownBadRig) {
	t.Helper()
	interval := rig.s.config.OffUpdateTime
	// Align to the slot's own heartbeat, then watch one full interval.
	waitNextRead(t, rig.badC, interval+time.Minute)
	time.Sleep(5 * time.Second)
	n := len(rig.badC.snapshot())
	time.Sleep(interval - 10*time.Second)
	synctest.Wait()
	reads, writes := opsSince(rig.badC, n)
	if reads != 0 || len(writes) != 0 {
		t.Fatalf("between heartbeats: %d reads, writes %v, want none", reads, writes)
	}
	if d := waitNextRead(t, rig.badC, 30*time.Second); d < 4*time.Second {
		t.Fatalf("next heartbeat %s early", 5*time.Second-d)
	}
}

func TestUndervoltagePackRestsAtSlowCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := startKnownBadRig(t, uvFrame)
		if !rig.bad.faultActive(BMSFaultCellVoltLowProt) {
			t.Fatal("undervoltage fault not raised")
		}
		assertSlowCadence(t, rig)
	})
}

// An empty tag beside a supply keeps the active heartbeat for
// emptyTagRestGrace, since the command cycles are what wake a discharged BMS,
// and rests only after that.
func TestEmptyTagRestsAfterGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newKnownBadRig(t, uvFrame)
		rig.badC.setZero(true)
		start := time.Now()
		rig.start(t)
		if !rig.bad.emptyTag.Load() {
			t.Fatal("empty tag not recorded")
		}
		n := len(rig.badC.snapshot())
		time.Sleep(emptyTagRestGrace - time.Since(start) - time.Minute)
		synctest.Wait()
		if reads, _ := opsSince(rig.badC, n); reads < 3 {
			t.Fatalf("%d reads within the grace period, want the active heartbeat", reads)
		}
		time.Sleep(2 * time.Minute)
		assertSlowCadence(t, rig)
	})
}

func TestValidFrameWithinGraceEndsEmptyTag(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newKnownBadRig(t, uvFrame)
		rig.badC.setZero(true)
		rig.start(t)
		rig.badC.setFrame(rigFrame{state: BMSStateIdle, voltage: 45000})
		rig.badC.setZero(false)
		waitNextRead(t, rig.badC, rig.s.config.HeartbeatTimeout+time.Second)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if rig.bad.emptyTag.Load() {
			t.Fatal("valid frame did not end the empty tag")
		}
		time.Sleep(emptyTagRestGrace)
		assertNormalCadence(t, rig)
	})
}

// waitRestingRead aligns to the resting slot's next heartbeat.
func waitRestingRead(t *testing.T, rig *knownBadRig) {
	t.Helper()
	waitNextRead(t, rig.badC, rig.s.config.OffUpdateTime+time.Minute)
	time.Sleep(5 * time.Second)
	synctest.Wait()
}

func TestRestingPackCyclesOnSeatboxEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := startKnownBadRig(t, uvFrame)
		waitRestingRead(t, rig)

		n := len(rig.badC.snapshot())
		rig.s.admission.setSeatbox(false)
		rig.bad.seatboxLockClosed.Store(false)
		rig.bad.latchedSeatboxLockClosed.Store(false)
		rig.bad.fsm.SendEvent(fsm.EvSeatboxOpened)
		time.Sleep(time.Second)
		if _, writes := opsSince(rig.badC, n); len(writes) == 0 || writes[0] != fsm.BMSCmdOff {
			t.Fatalf("seatbox open: writes %v, want OFF first", writes)
		}

		rig.s.admission.setSeatbox(true)
		rig.bad.seatboxLockClosed.Store(true)
		rig.bad.latchedSeatboxLockClosed.Store(true)
		rig.bad.fsm.SendEvent(fsm.EvSeatboxClosed)
		waitRigState(t, rig.bad, fsm.StateSendClosed, 10*time.Second)
		if d := waitNextRead(t, rig.badC, 10*time.Second); d > 5*time.Second {
			t.Fatalf("seatbox close: status read after %s", d)
		}

		// The closed seatbox leaves the pack resting: no admission rounds and
		// no early heartbeat.
		time.Sleep(5 * time.Second)
		synctest.Wait()
		n, good := len(rig.badC.snapshot()), len(rig.goodC.snapshot())
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if reads, writes := opsSince(rig.badC, n); reads != 0 || len(writes) != 0 {
			t.Fatalf("after close: %d reads, writes %v, want none", reads, writes)
		}
		if reads, _ := opsSince(rig.goodC, good); reads > 8 {
			t.Fatalf("supply read %d times in 5 minutes, want its heartbeat only", reads)
		}
	})
}

func TestRestingPackCyclesOnTagChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := startKnownBadRig(t, uvFrame)
		waitRestingRead(t, rig)

		rig.badC.setUID([]byte{9, 9, 9, 9})
		rig.badC.setFrame(rigFrame{state: BMSStateIdle, voltage: 45000})
		rig.bad.fsm.SendEvent(fsm.EvTagDeparted)
		if d := waitNextRead(t, rig.badC, 10*time.Second); d > 5*time.Second {
			t.Fatalf("tag change: status read after %s", d)
		}
		// The read is counted before its result is stored.
		synctest.Wait()
		if v := rig.bad.dataSnapshot().Voltage; v != 45000 {
			t.Fatalf("voltage after tag change = %d, want the new pack's 45000", v)
		}
		assertNormalCadence(t, rig)
	})
}

// assertNormalCadence checks that the slot is read again within a heartbeat.
func assertNormalCadence(t *testing.T, rig *knownBadRig) {
	t.Helper()
	time.Sleep(tagConfirmDeadline + time.Second)
	limit := rig.s.config.HeartbeatTimeout + time.Second
	waitNextRead(t, rig.badC, limit)
	waitNextRead(t, rig.badC, limit)
}

func TestRestingPackReturnsToNormalCadenceOnRecovery(t *testing.T) {
	t.Run("undervoltage latch released", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rig := startKnownBadRig(t, uvFrame)
			waitRestingRead(t, rig)
			rig.badC.setFrame(rigFrame{state: BMSStateIdle, voltage: uvLatchMv + 2*undervoltageReleaseMarginMv})
			waitRestingRead(t, rig)
			if rig.bad.faultActive(BMSFaultCellVoltLowProt) {
				t.Fatal("undervoltage latch not released")
			}
			assertNormalCadence(t, rig)
		})
	})
	t.Run("empty tag carries data", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rig := newKnownBadRig(t, rigFrame{state: BMSStateIdle, voltage: 45000})
			rig.badC.setZero(true)
			rig.start(t)
			waitRestingRead(t, rig)
			rig.badC.setZero(false)
			waitRestingRead(t, rig)
			if rig.bad.emptyTag.Load() {
				t.Fatal("empty tag state not cleared")
			}
			assertNormalCadence(t, rig)
		})
	})
}

func TestSensorArtifactOnRestingPackSchedulesNoReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := startKnownBadRig(t, uvFrame)
		waitRestingRead(t, rig)

		frame := uvFrame
		frame.cold01 = 1
		rig.badC.setFrame(frame)
		waitRestingRead(t, rig)
		if rig.bad.sensors01Artifacts == 0 {
			t.Fatal("artifact frame not served")
		}
		if rig.s.admission.needsPoll() {
			t.Fatal("artifact on a resting pack opened an admission round")
		}
		n, good := len(rig.badC.snapshot()), len(rig.goodC.snapshot())
		time.Sleep(time.Minute)
		synctest.Wait()
		if reads, writes := opsSince(rig.badC, n); reads != 0 || len(writes) != 0 {
			t.Fatalf("after artifact: %d reads, writes %v, want none", reads, writes)
		}
		if reads, _ := opsSince(rig.goodC, good); reads > 2 {
			t.Fatalf("supply read %d times in a minute, want its heartbeat only", reads)
		}
	})
}

// When the supply stops, the resting pack becomes a sole pack again and its
// admission round restarts the active heartbeat.
func TestRestingPackWakesWhenSupplyStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := startKnownBadRig(t, uvFrame)
		waitRestingRead(t, rig)

		rig.goodC.setFrame(rigFrame{state: BMSStateIdle, faultCode: tempBit, voltage: 50000})
		waitNextRead(t, rig.badC, 2*rig.s.config.HeartbeatTimeout)
		time.Sleep(time.Second)
		if got := rig.bad.GetHeartbeatInterval(); got != rig.s.config.HeartbeatTimeout {
			t.Fatalf("heartbeat interval = %s, want %s", got, rig.s.config.HeartbeatTimeout)
		}
		assertNormalCadence(t, rig)
	})
}

// startSolePackRig runs reader 0 alone; slot 1 is a storage slot with no pack,
// as in single-battery mode.
func startSolePackRig(t *testing.T, frame rigFrame) (*Service, *BatteryReader, *rigController) {
	t.Helper()
	s := newRigService(t)
	s.config.MaxVoltageDelta.Store(DefaultMaxVoltageDeltaMV)
	s.batteryConfig = &BatteryConfiguration{Readers: []BatteryReaderConfig{
		{Index: 0, Role: BatteryRoleActive, Enabled: true},
		{Index: 1, Role: BatteryRoleInactive, Enabled: true},
	}}
	s.admission = newPackAdmission(s.batteryConfig)
	s.admission.conservative = false
	s.admission.sampling.enabled = true
	s.admission.maxDelta = s.config.MaxVoltageDelta.Load
	s.admission.setVehicleAt(VehicleStateParked, time.Now().Add(-time.Hour))
	s.admission.setSeatbox(true)
	r, c := addRigReader(t, s, 0)
	c.setFrame(frame)
	startRigReader(t, r)
	startAdmissionPoller(t, s)
	r.fsm.SendEvent(fsm.EvInitComplete)
	time.Sleep(2 * time.Minute)
	synctest.Wait()
	return s, r, c
}

// A sole known-bad pack keeps the active heartbeat and its admission rounds,
// and is admitted as soon as its fault clears.
func TestSoleKnownBadPackKeepsActiveCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, r, c := startSolePackRig(t, uvFrame)
		if !r.faultActive(BMSFaultCellVoltLowProt) {
			t.Fatal("undervoltage fault not raised")
		}
		if got := r.GetHeartbeatInterval(); got != s.config.HeartbeatTimeout {
			t.Fatalf("heartbeat interval = %s, want %s", got, s.config.HeartbeatTimeout)
		}
		n := len(c.snapshot())
		time.Sleep(2 * s.config.HeartbeatTimeout)
		synctest.Wait()
		if reads, _ := opsSince(c, n); reads < 2 {
			t.Fatalf("%d reads in two heartbeat intervals, want at least 2", reads)
		}

		frame := uvFrame
		frame.cold01 = 1
		c.setFrame(frame)
		waitNextRead(t, c, s.config.HeartbeatTimeout+time.Second)
		synctest.Wait()
		if r.sensors01Artifacts == 0 {
			t.Fatal("artifact frame not served")
		}
		if !s.admission.needsPoll() {
			t.Fatal("artifact on a sole pack closed its admission rounds")
		}

		c.setFrame(rigFrame{state: BMSStateIdle, voltage: uvLatchMv + 2*undervoltageReleaseMarginMv})
		n = len(c.snapshot())
		time.Sleep(20 * time.Second)
		synctest.Wait()
		if r.faultActive(BMSFaultCellVoltLowProt) {
			t.Fatal("undervoltage latch not released")
		}
		_, writes := opsSince(c, n)
		for _, cmd := range writes {
			if cmd == fsm.BMSCmdOn {
				return
			}
		}
		t.Fatalf("recovered sole pack not sent ON within 20s: writes %v", writes)
	})
}

// An artifact frame invalidates the candidate's reading. A healthy idle pack
// within reach still asks for a round; a resting pack next to a supply does
// not, while a sole faulted pack keeps asking.
func TestSensorArtifactRoundDemand(t *testing.T) {
	now := admissionTestTime
	for _, tc := range []struct {
		name         string
		frame        BMSData
		undervoltage bool
		peerSupplies bool
		want         bool
	}{
		{"healthy", admissionFrame(49800, BMSStateIdle), false, true, true},
		{"undervoltage latched, asleep frame", admissionFrame(49800, BMSStateAsleep), true, true, false},
		{"faulted frame", BMSData{Present: true, Voltage: 49800, State: BMSStateIdle, FaultCode: uvBit}, false, true, false},
		{"sole faulted frame", BMSData{Present: true, Voltage: 49800, State: BMSStateIdle, FaultCode: uvBit}, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAdmissionTestPolicy()
			a.sampling.enabled = true
			a.maxDelta = func() uint64 { return DefaultMaxVoltageDeltaMV }
			a.setSeatbox(true)
			if tc.peerSupplies {
				observeWritten(a, 1, admissionFrame(50000, BMSStateActive), now)
			} else {
				a.observeAbsent(1, now)
			}
			observeWritten(a, 0, tc.frame, now)
			a.setUndervoltage(0, tc.undervoltage)
			a.sampling.pairedID, a.sampling.pairedAt = 1, now
			if tc.peerSupplies && a.needsPollLocked(now) {
				t.Fatal("round wanted before the artifact")
			}
			a.failAcquisition(0, 0, acquisition{})
			if got := a.needsPollLocked(now); got != tc.want {
				t.Fatalf("round wanted after artifact = %t, want %t", got, tc.want)
			}
		})
	}
}

// An idle pack with a latched undervoltage fault whose tag serves the same frame
// on every read, next to a supplying pack. Without a frame change admission has
// no write evidence for it, which must not turn into a state-correction loop.
func TestStillUndervoltagePackBesideSupplyDoesNotLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frame := uvFrame
		frame.still = true
		rig := newKnownBadRig(t, frame)
		start := time.Now()
		rig.start(t)
		time.Sleep(6*time.Minute - time.Since(start))
		synctest.Wait()

		reads, writes := opsSince(rig.badC, 0)
		inserted := 0
		for _, cmd := range writes {
			if cmd == fsm.BMSCmdInsertedInScooter {
				inserted++
			}
		}
		t.Logf("6 minutes: %d reads, writes %v", reads, writes)
		if inserted != 0 || reads > 6 {
			t.Fatalf("6 minutes: %d reads, %d INSERTED_IN_SCOOTER writes, want at most 6 and 0", reads, inserted)
		}
		if state := rig.bad.fsm.State(); state != fsm.StateWaitUpdate {
			t.Fatalf("state = %s, want wait_update", state)
		}
		if got := rig.bad.heartbeatInterval; got != rig.s.config.OffUpdateTime {
			t.Fatalf("armed heartbeat interval = %s, want %s", got, rig.s.config.OffUpdateTime)
		}
	})
}

// The same pack alone keeps the active heartbeat, also without a correction loop.
func TestStillUndervoltageSolePackDoesNotLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frame := uvFrame
		frame.still = true
		s, r, c := startSolePackRig(t, frame)
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		_, writes := opsSince(c, 0)
		for _, cmd := range writes {
			if cmd == fsm.BMSCmdInsertedInScooter {
				t.Fatalf("INSERTED_IN_SCOOTER written: writes %v", writes)
			}
		}
		if got := r.heartbeatInterval; got != s.config.HeartbeatTimeout {
			t.Fatalf("armed heartbeat interval = %s, want %s", got, s.config.HeartbeatTimeout)
		}
	})
}
