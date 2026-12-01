package battery

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Run under -race: every goroutine that touches reader state in production
// runs at once against a cycling FSM.
func TestReaderStateConcurrentAccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		useRigDialer(t)
		r, c := newRigReader(t)
		go r.run()
		t.Cleanup(func() { close(r.stopChan) })

		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		loop := func(every time.Duration, step func(i int)) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; ctx.Err() == nil; i++ {
					step(i)
					time.Sleep(every)
				}
			}()
		}
		// Redis subscriber: role, vehicle and seatbox reports.
		roles := []BatteryRole{BatteryRoleActive, BatteryRoleInactive}
		states := []VehicleState{VehicleStateParked, VehicleStateReadyToDrive, VehicleStateStandby}
		loop(700*time.Millisecond, func(i int) {
			r.SetRole(roles[i%2], i%3 != 0)
			r.SendVehicleStateChange(states[i%3])
			r.SendSeatboxLockChange(i%4 != 1)
			r.service.refreshKeepActiveReaders()
		})
		// FSM-loop decisions read from another goroutine.
		loop(50*time.Millisecond, func(int) {
			r.ShouldSendOn()
			r.CheckStateCorrect()
			r.IsInactive()
			r.GetOpenedTime(false, true)
			r.GetEnabled()
			r.GetSeatboxLockClosed()
			r.GetVehicleActive()
			r.IsRoleInactive()
			r.ShouldKeepActiveOnSeatboxOpen()
		})
		// check_presence poller reads.
		loop(300*time.Millisecond, func(int) { _ = r.ReadStatus() })
		// Comms failures arm the 5 s set debounce; a success arms the 10 s reset.
		loop(6*time.Second, func(i int) {
			r.nfcMu.Lock()
			defer r.nfcMu.Unlock()
			if i%2 == 0 {
				for range maxCommsFailureBeforeFault {
					r.noteCommsFailure()
				}
			} else {
				r.noteCommsSuccess()
			}
		})

		time.Sleep(time.Minute)
		cancel()
		wg.Wait()
		if len(c.snapshot()) == 0 {
			t.Fatal("FSM never reached the pack")
		}
	})
}

// blockingRigController holds a status read inside nfcMu until released.
type blockingRigController struct {
	*rigController
	reading chan struct{}
	release chan struct{}
	during  func()
}

func (c *blockingRigController) ReadBinary(address uint16) ([]byte, error) {
	if address == 0x0310 && c.reading != nil {
		close(c.reading)
		c.reading = nil
		<-c.release
		if c.during != nil {
			c.during()
		}
	}
	return c.rigController.ReadBinary(address)
}

// A debounce expiry takes nfcMu before faultMu, so it waits out a status read
// instead of rewriting r.data under it, and a fire superseded meanwhile is
// dropped. Real time: a fire blocked on a mutex would stall a synctest bubble.
func TestFaultDebounceExpiryDuringStatusRead(t *testing.T) {
	config := faultConfigs[BMSFaultNFCReaderError]
	t.Cleanup(func() { faultConfigs[BMSFaultNFCReaderError] = config })
	short := config
	short.DebounceTimeSet = 10 * time.Millisecond
	faultConfigs[BMSFaultNFCReaderError] = short

	for _, cancelled := range []bool{false, true} {
		name := "expires"
		if cancelled {
			name = "superseded"
		}
		t.Run(name, func(t *testing.T) {
			r, rc := buildRigReader(t)
			c := &blockingRigController{rigController: rc, reading: make(chan struct{}), release: make(chan struct{})}
			r.hal = c
			reading := c.reading
			if cancelled {
				// Runs inside the read, under nfcMu, as any setFault caller must.
				c.during = func() { r.setFault(BMSFaultNFCReaderError, false) }
			}
			r.tagsDiscovered = true

			r.nfcMu.Lock()
			r.setFault(BMSFaultNFCReaderError, true)
			r.nfcMu.Unlock()
			done := make(chan bool)
			go func() { done <- r.readStatus() }()
			<-reading
			time.Sleep(50 * time.Millisecond)
			if !r.faultMu.TryLock() {
				t.Fatal("debounce expiry holds faultMu while waiting for nfcMu")
			}
			present := r.faultStates[BMSFaultNFCReaderError].Present
			r.faultMu.Unlock()
			if present {
				t.Fatal("debounce expiry ran during the status read")
			}
			close(c.release)
			select {
			case ok := <-done:
				if !ok {
					t.Fatal("status read failed")
				}
			case <-time.After(time.Second):
				t.Fatal("status read deadlocked against the debounce expiry")
			}

			state := func() (fault, data bool) {
				r.nfcMu.Lock()
				defer r.nfcMu.Unlock()
				return r.faultStates[BMSFaultNFCReaderError].Present, r.data.Present
			}
			if cancelled {
				time.Sleep(50 * time.Millisecond)
				if fault, data := state(); fault || !data {
					t.Fatal("superseded debounce expiry activated the fault")
				}
				return
			}
			for deadline := time.Now().Add(time.Second); ; time.Sleep(5 * time.Millisecond) {
				fault, data := state()
				if fault {
					if data {
						t.Fatal("critical fault left the read's data published")
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatal("debounce expiry never applied")
				}
			}
		})
	}
}
