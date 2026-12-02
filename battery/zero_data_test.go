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

// No paired round can complete while a tracked pack reads empty, so the poller
// must stop prompting both readers until its tag carries data again.
func TestZeroDataPackStopsAdmissionRounds(t *testing.T) {
	a := newAdmissionTestPolicy()
	a.sampling.enabled = true
	a.conservative = true
	a.setVehicleAt(VehicleStateStandby, admissionTestTime.Add(-time.Hour))
	for i, mv := range []uint{41676, 57116} {
		a.tag(i, []byte{byte(i + 1)})
		observeWritten(a, i, admissionFrame(mv, BMSStateIdle), admissionTestTime)
	}
	now := admissionTestTime.Add(time.Second)
	requireBeginRound(t, a, now, true)

	a.setZeroData(0, true)
	a.failAcquisition(0, 0, acquisition{})
	for i := 1; i <= 20; i++ {
		requireBeginRound(t, a, now.Add(time.Duration(i)*admissionPollInterval), false)
	}

	later := now.Add(time.Minute)
	a.setZeroData(0, false)
	a.observe(0, admissionFrame(41680, BMSStateIdle), later)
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
