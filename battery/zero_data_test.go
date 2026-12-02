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
