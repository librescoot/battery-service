package battery

import (
	"testing"
	"testing/synctest"
	"time"

	"battery-service/battery/fsm"
)

// A tag that reads empty raises the critical zero-data fault and publishes the
// pack as absent. The heartbeat cycle must then settle in wait_update and
// release the suspend inhibitor instead of retrying the state correction.
func TestZeroDataPackKeepsHeartbeatCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := useRigDialer(t)
		r, c := newRigReader(t)
		r.fsm.SendEvent(fsm.EvInitComplete)
		waitRigState(t, r, fsm.StateWaitUpdate, 2*time.Second)
		time.Sleep(tagConfirmDeadline + time.Second)
		waitRigState(t, r, fsm.StateWaitUpdate, time.Second)

		c.setZero(true)
		time.Sleep(r.GetHeartbeatInterval())
		synctest.Wait()
		if !r.faultActive(BMSFaultBMSZeroData) {
			t.Fatal("empty tag did not raise the zero-data fault")
		}
		before := len(c.snapshot())

		time.Sleep(2 * r.GetHeartbeatInterval())
		synctest.Wait()
		ops := c.snapshot()[before:]
		reads, inserted := 0, 0
		for _, op := range ops {
			switch {
			case !op.write:
				reads++
			case op.cmd == fsm.BMSCmdInsertedInScooter:
				inserted++
			}
		}
		if reads > 2 || inserted != 0 {
			t.Fatalf("two heartbeat intervals: %d reads, %d INSERTED writes, want at most 2 and 0", reads, inserted)
		}
		if state := r.fsm.State(); state != fsm.StateWaitUpdate {
			t.Fatalf("state = %s, want wait_update", state)
		}
		if _, opens, closes := d.counts(); opens != closes {
			t.Fatalf("inhibitor held between heartbeats: opens=%d closes=%d", opens, closes)
		}
	})
}

// emptyPeerPolicy models two eligible packs in stand-by, slot 0 deeply
// discharged and slot 1 healthy, both idle with confirmed tags. powerSlot0
// gives slot 0 a power history in its current tag session before its tag
// reads empty.
func emptyPeerPolicy(t *testing.T, powerSlot0 func(a *packAdmission, now time.Time)) (*packAdmission, time.Time) {
	t.Helper()
	a := newAdmissionTestPolicy()
	a.sampling.enabled = true
	a.conservative = true
	a.setVehicleAt(VehicleStateStandby, admissionTestTime.Add(-time.Hour))
	a.observeAbsent(1, admissionTestTime.Add(-time.Minute))
	a.tag(0, []byte{1})
	observeWritten(a, 0, admissionFrame(41676, BMSStateIdle), admissionTestTime.Add(-50*time.Second))
	if powerSlot0 != nil {
		powerSlot0(a, admissionTestTime.Add(-40*time.Second))
		if a.slots[0].held || a.slots[0].offPending {
			t.Fatal("setup must leave only the tag session's power history")
		}
	}
	a.setZeroData(0, true)
	a.failAcquisition(0, 0, acquisition{})
	a.tag(1, []byte{2})
	observeWritten(a, 1, admissionFrame(57116, BMSStateIdle), admissionTestTime)
	return a, admissionTestTime.Add(time.Second)
}

func TestEmptyNeverPoweredPeerAdmitsSoleSupply(t *testing.T) {
	a, now := emptyPeerPolicy(t, nil)
	requireAdmission(t, a, 1, now, true)
	requireAdmission(t, a, 0, now, false)
}

func TestEmptyPoweredPeerStillBlocks(t *testing.T) {
	for name, power := range map[string]func(a *packAdmission, at time.Time){
		"seen active": func(a *packAdmission, at time.Time) {
			a.observe(0, admissionFrame(41700, BMSStateActive), at)
			a.observe(0, admissionFrame(41690, BMSStateIdle), at.Add(time.Second))
		},
		"ON written": func(a *packAdmission, at time.Time) {
			a.observeAbsent(1, at)
			requireAdmission(t, a, 0, at, true)
			a.observe(0, admissionFrame(41690, BMSStateIdle), at.Add(admissionOnSettle+time.Second))
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, now := emptyPeerPolicy(t, power)
			if ok, why := a.requestOn(1, now, DefaultMaxVoltageDeltaMV); ok || why != "waiting for fresh peer data" {
				t.Fatalf("slot 1 admission = %t (%s), want blocked on peer data", ok, why)
			}
			requireBeginRound(t, a, now, false)
		})
	}
}

func TestEmptyPeerRecoveryRestoresPairingRules(t *testing.T) {
	a, now := emptyPeerPolicy(t, nil)
	requireAdmission(t, a, 1, now, true)
	running := now.Add(2 * time.Second)
	a.observe(1, admissionFrame(57110, BMSStateActive), running)

	later := running.Add(time.Second)
	a.setZeroData(0, false)
	a.observe(0, admissionFrame(41680, BMSStateIdle), later)
	if ok, why := a.requestOn(0, later, DefaultMaxVoltageDeltaMV); ok || why == "waiting for fresh pack data" {
		t.Fatalf("recovered pack admission = %t (%s), want a pairing refusal", ok, why)
	}
	requireAdmission(t, a, 1, later, true)
}

// Rounds keep prompting reads while the healthy pack can still be admitted
// next to an empty, never-powered peer; once it runs, nothing further can be
// decided until the empty tag carries data again.
func TestEmptyPeerRoundsStopOnceSupplyRuns(t *testing.T) {
	a, now := emptyPeerPolicy(t, nil)
	requireBeginRound(t, a, now, true)
	requireAdmission(t, a, 1, now.Add(time.Second), true)
	running := now.Add(2 * time.Second)
	a.observe(1, admissionFrame(57110, BMSStateActive), running)
	for i := 1; i <= 20; i++ {
		requireBeginRound(t, a, running.Add(time.Duration(i)*admissionPollInterval), false)
	}

	later := running.Add(time.Minute)
	a.setZeroData(0, false)
	a.observe(0, admissionFrame(56900, BMSStateIdle), later)
	requireBeginRound(t, a, later.Add(time.Second), true)
}

func TestStatusReadReportsZeroDataToAdmission(t *testing.T) {
	r, c := buildRigReader(t)
	a := newAdmissionTestPolicy()
	r.service.admission = a
	for _, zero := range []bool{true, false} {
		c.setZero(zero)
		r.tagsDiscovered = true
		if !r.readStatus() {
			t.Fatal("status read failed")
		}
		if a.slots[0].zeroData != zero {
			t.Fatalf("zeroData = %t after a read with zero=%t", a.slots[0].zeroData, zero)
		}
	}
}
