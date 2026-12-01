package battery

import (
	"testing"
	"testing/synctest"
	"time"

	"battery-service/battery/fsm"
)

func TestTagConfirmReadsKeepCommandSpacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		useRigDialer(t)
		r, c := newRigReader(t)
		c.discoveryDelay = 1500 * time.Millisecond
		r.fsm.SendEvent(fsm.EvInitComplete)
		time.Sleep(tagConfirmDeadline + 5*time.Second)
		c.setUID([]byte{5, 6, 7, 8})
		time.Sleep(tagConfirmDeadline + 5*time.Second)
		synctest.Wait()
		ops := c.snapshot()
		if v := rigSpacingViolations(ops); len(v) != 0 {
			t.Fatalf("spacing violations: %v", v)
		}
		reads := 0
		for _, op := range ops {
			if !op.write {
				reads++
			}
		}
		if reads < 4 {
			t.Fatalf("only %d status reads; confirm reads did not run", reads)
		}
	})
}
