package battery

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"battery-service/battery/fsm"
)

func TestHeartbeatCycleHoldsOneInhibitorConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := useRigDialer(t)
		r, c := newRigReader(t)
		r.fsm.SendEvent(fsm.EvInitComplete)
		waitRigState(t, r, fsm.StateWaitUpdate, 2*time.Second)
		// Let the unconfirmed-tag early reads finish before measuring.
		time.Sleep(tagConfirmDeadline + time.Second)
		waitRigState(t, r, fsm.StateWaitUpdate, time.Second)
		synctest.Wait()
		_, opens, closes := d.counts()
		if opens != closes {
			t.Fatalf("inhibitor held in wait_update: opens=%d closes=%d", opens, closes)
		}
		before := len(c.snapshot())

		time.Sleep(r.GetHeartbeatInterval())
		waitRigState(t, r, fsm.StateWaitUpdate, 2*time.Second)
		synctest.Wait()
		ops := c.snapshot()[before:]
		if len(ops) != 3 || ops[0].cmd != fsm.BMSCmdSeatboxClosed || ops[1].cmd != fsm.BMSCmdOn || ops[2].write {
			t.Fatalf("cycle ops = %+v, want SEATBOX_CLOSED, ON, read", ops)
		}
		_, opens2, closes2 := d.counts()
		if opens2-opens != 1 || closes2-closes != 1 {
			t.Fatalf("cycle opened %d and closed %d inhibitor connections, want 1 and 1", opens2-opens, closes2-closes)
		}
	})
}

func TestInhibitorFailureCostsOneAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := useRigDialer(t)
		d.fail = true
		r, c := newRigReader(t)
		r.tagsDiscovered = true
		start := time.Now()
		if err := r.writeCommand(fsm.BMSCmdSeatboxClosed, false); err != nil {
			t.Fatal(err)
		}
		if attempts, _, _ := d.counts(); attempts != 1 || time.Since(start) != 0 {
			t.Fatalf("attempts=%d elapsed=%s, want one immediate attempt", attempts, time.Since(start))
		}
		r.tagsDiscovered = true
		time.Sleep(inhibitorRetryCooldown - time.Second)
		if err := r.writeCommand(fsm.BMSCmdSeatboxClosed, false); err != nil {
			t.Fatal(err)
		}
		if attempts, _, _ := d.counts(); attempts != 1 {
			t.Fatalf("attempts=%d during cooldown", attempts)
		}
		r.tagsDiscovered = true
		time.Sleep(time.Second)
		if err := r.writeCommand(fsm.BMSCmdSeatboxClosed, false); err != nil {
			t.Fatal(err)
		}
		if attempts, _, _ := d.counts(); attempts != 2 {
			t.Fatalf("attempts=%d after cooldown", attempts)
		}
		if writes := len(c.snapshot()); writes != 3 {
			t.Fatalf("writes=%d, want all three unprotected writes", writes)
		}
	})
}

func TestInhibitorDialDoesNotHoldNFCLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := useRigDialer(t)
		d.block, d.dialing = make(chan struct{}), make(chan struct{})
		r, _ := newRigReader(t)
		r.tagsDiscovered = true
		done := make(chan error)
		go func() { done <- r.writeCommand(fsm.BMSCmdSeatboxClosed, false) }()
		<-d.dialing
		if !r.pollForTagArrival(context.Background()) {
			t.Fatal("poll stopped")
		}
		close(d.block)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if _, opens, closes := d.counts(); opens != 1 || closes != 1 {
			t.Fatalf("write-owned inhibitor opens=%d closes=%d", opens, closes)
		}
	})
}
