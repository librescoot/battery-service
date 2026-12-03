package battery

import (
	"errors"
	"io"
	"log"
	"testing"
	"testing/synctest"
	"time"

	"battery-service/battery/fsm"
)

func TestUnknownVehicleBlocksOnlySecondPack(t *testing.T) {
	idle, active := admissionFrame(53000, BMSStateIdle), admissionFrame(53000, BMSStateActive)
	for _, tc := range []struct {
		name       string
		self, peer *BMSData
		want       bool
		reason     string
	}{
		{"first pack", &idle, nil, true, "activation admitted"},
		{"second pack", &idle, &active, false, "waiting for non-drive vehicle state"},
		{"held pack keeps supply", &active, &active, true, "maintaining supply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAdmissionTestPolicy()
			a.setVehicleAt(VehicleStateUnknown, admissionTestTime)
			observeWritten(a, 0, *tc.self, admissionTestTime)
			if tc.peer != nil {
				observeWritten(a, 1, *tc.peer, admissionTestTime)
			} else {
				a.observeAbsent(1, admissionTestTime)
			}
			got, reason := a.requestOn(0, admissionTestTime, DefaultMaxVoltageDeltaMV)
			if got != tc.want || reason != tc.reason {
				t.Fatalf("requestOn = %t (%s), want %t (%s)", got, reason, tc.want, tc.reason)
			}
		})
	}
}

func newInitTestReader(s *Service, index int) *BatteryReader {
	r := &BatteryReader{
		index:   index,
		service: s, ctx: s.ctx, logger: s.logger,
		stopChan:         make(chan struct{}),
		restartChan:      make(chan struct{}, 1),
		vehicleStateChan: make(chan VehicleState, 1),
		seatboxLockChan:  make(chan bool, 1),
		enabledChan:      make(chan bool, 1),
		keepActiveChan:   make(chan struct{}, 1),
		faultStates:      make(map[BMSFault]*FaultState),
		roleChan:         make(chan roleUpdate, 1),
	}
	r.role.Store(BatteryRoleActive)
	r.enabled.Store(true)
	// Never started: init events queue without driving NFC actions.
	r.fsm = fsm.New(nil, s.logger)
	return r
}

func TestMissingVehicleStateDelaysSecondPackUntilStill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, hook := admissionSettingService(t, map[string]string{"vehicle/seatbox:lock": "closed"})
		s.stdLogger = log.New(io.Discard, "", 0)
		s.redis.AddHook(&absenceRedisHook{})
		s.admission = newAdmissionTestPolicy()
		a := s.admission
		r := newInitTestReader(s, 0)
		s.readers = []*BatteryReader{r}
		s.loadInitialVehicleState()
		go r.run()
		t.Cleanup(func() { close(r.stopChan) })

		time.Sleep(initCompleteTimeout)
		synctest.Wait()
		if !r.initCompleteSent || r.vehicleState.Load() != VehicleStateUnknown {
			t.Fatalf("after init timeout: sent=%t vehicle=%q", r.initCompleteSent, r.vehicleState.Load())
		}
		observe := func() {
			now := time.Now()
			observeWritten(a, 1, admissionFrame(53000, BMSStateActive), now)
			observeWritten(a, 0, admissionFrame(53000, BMSStateIdle), now)
		}
		observe()
		if ok, reason := a.requestOn(0, time.Now(), DefaultMaxVoltageDeltaMV); ok || reason != "waiting for non-drive vehicle state" {
			t.Fatalf("second pack with unknown vehicle state: %t (%s)", ok, reason)
		}

		hook.values["vehicle/state"] = string(VehicleStateStandby)
		s.handleVehicleStateMessage()
		time.Sleep(admissionStillTime - time.Second)
		observe()
		if ok, reason := a.requestOn(0, time.Now(), DefaultMaxVoltageDeltaMV); ok {
			t.Fatalf("second pack admitted before still time: %s", reason)
		}
		time.Sleep(time.Second)
		observe()
		if ok, reason := a.requestOn(0, time.Now(), DefaultMaxVoltageDeltaMV); !ok {
			t.Fatalf("second pack not admitted after still time: %s", reason)
		}
		synctest.Wait()
		if r.vehicleState.Load() != VehicleStateStandby {
			t.Fatalf("reader vehicle state = %q", r.vehicleState.Load())
		}
	})
}

func TestVehicleStateReadErrorKeepsHandoverKeepalive(t *testing.T) {
	s, hook := admissionSettingService(t, map[string]string{"vehicle/state": string(VehicleStateReadyToDrive)})
	s.readers = nil
	a := newAdmissionTestPolicy()
	s.admission = a
	stablePair(a, 0, 51000, 55000, 0, admissionTestTime)
	now := admissionTestTime.Add(admissionStableTime)
	if !a.shouldIsolate(0, now, 1000) || !a.isolationOffAttempt(0, now) {
		t.Fatal("handover failed to start")
	}
	s.handleVehicleStateMessage()
	now = now.Add(time.Second)
	a.observe(0, admissionFrame(51001, BMSStateActive), now)
	now = now.Add(100 * time.Millisecond)
	requireAdmission(t, a, 0, now, true)

	hook.err = errors.New("i/o timeout")
	s.handleVehicleStateMessage()
	if a.shouldIsolate(0, now, 1000) {
		t.Fatal("read error resumed the paused handover OFF")
	}
	requireAdmission(t, a, 0, now, true)

	hook.err = nil
	delete(hook.values, "vehicle/state")
	s.handleVehicleStateMessage()
	if ok, reason := a.requestOn(0, now, DefaultMaxVoltageDeltaMV); ok || reason != "waiting for OFF confirmation" {
		t.Fatalf("missing vehicle state: %t (%s)", ok, reason)
	}
}
