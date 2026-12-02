package battery

import (
	"context"
	"errors"
	"fmt"
	"time"

	"battery-service/battery/fsm"
)

func (r *BatteryReader) TakeInhibitor() {
	if _, err := r.takeInhibitor(); err != nil {
		r.logInhibitorFailure("Failed to acquire suspend inhibitor", err)
	}
}

func (r *BatteryReader) logInhibitorFailure(msg string, err error) {
	if errors.Is(err, errInhibitorCooldown) {
		r.logger.Debug(fmt.Sprintf("%s: %v", msg, err))
		return
	}
	r.logger.Error(fmt.Sprintf("%s: %v", msg, err))
}

func (r *BatteryReader) ReleaseInhibitor() {
	r.releaseInhibitor()
}

func (r *BatteryReader) StartDiscovery() error {
	r.nfcMu.Lock()
	defer r.nfcMu.Unlock()

	if !r.startDiscovery() {
		return fmt.Errorf("battery %d: failed to start discovery", r.index)
	}
	return nil
}

func (r *BatteryReader) StopDiscovery() {
	r.nfcMu.Lock()
	defer r.nfcMu.Unlock()

	r.stopDiscovery()
}

func (r *BatteryReader) SelectTag() {
	r.nfcMu.Lock()
	defer r.nfcMu.Unlock()

	if err := r.hal.SelectTag(0); err != nil {
		r.logger.Warn(fmt.Sprintf("Failed to select tag: %v", err))
		r.handleNFCError(err)
	}
}

func (r *BatteryReader) PollForTagArrival(ctx context.Context) bool {
	return r.pollForTagArrival(ctx)
}

func (r *BatteryReader) Initialize() error {
	r.nfcMu.Lock()
	defer r.nfcMu.Unlock()

	r.logger.Info(fmt.Sprintf("Initializing NFC reader on %s", r.deviceName))
	if err := r.hal.Initialize(); err != nil {
		r.logger.Error(fmt.Sprintf("Initialization failed: %v", err))
		return err
	}

	// Do NOT enable async tag event reader
	// r.hal.SetTagEventReaderEnabled(true)

	r.logger.Info("NFC reader initialized successfully")
	r.clearNFCReaderError()
	return nil
}

func (r *BatteryReader) Deinitialize() {
	r.nfcMu.Lock()
	defer r.nfcMu.Unlock()

	r.deinitializeNFC()
	r.clearHeartbeatTimer()
	r.raiseNFCReaderError()
}

func (r *BatteryReader) ReadStatus() error {
	if !r.readStatus() {
		return fmt.Errorf("battery %d: failed to read status", r.index)
	}
	return nil
}

func (r *BatteryReader) ReadFreshOffState() (fsm.OffState, error) {
	r.nfcMu.Lock()
	defer r.nfcMu.Unlock()

	ok, stateDecoded := r.readStatusLocked()
	if !ok || !stateDecoded {
		return fsm.OffStateUnknown, fmt.Errorf("battery %d: failed to read fresh OFF status", r.index)
	}
	switch r.data.State {
	case BMSStateIdle, BMSStateAsleep:
		return fsm.OffStateInactive, nil
	case BMSStateActive:
		return fsm.OffStateActive, nil
	default:
		return fsm.OffStateUnknown, nil
	}
}

func (r *BatteryReader) SendCheckPresenceReady() {
	if r.fsm != nil {
		r.fsm.SendEvent(fsm.EvCheckPresenceReady)
	}
}

func (r *BatteryReader) GetEnabled() bool {
	return r.enabled.Load()
}

// GetSeatboxLockClosed returns the latched seatbox-closed value (not the raw
// sensor) so the FSM's seatbox gate holds across a latch-sensor bounce while
// ready-to-drive. See nextLatchedSeatboxClosed.
func (r *BatteryReader) GetSeatboxLockClosed() bool {
	return r.latchedSeatboxLockClosed.Load()
}

func (r *BatteryReader) GetVehicleActive() bool {
	return r.vehicleState.Load() == VehicleStateReadyToDrive
}

// publishData makes the current r.data visible to FSM-loop decisions. Caller
// holds nfcMu.
func (r *BatteryReader) publishData() {
	data := r.data
	r.snapshot.Store(&data)
}

// dataSnapshot returns the pack data last published under nfcMu.
func (r *BatteryReader) dataSnapshot() BMSData {
	if p := r.snapshot.Load(); p != nil {
		return *p
	}
	return BMSData{}
}

// isBatteryEmpty reports whether the pack is drained: the BMS itself flags low
// SoC and the charge has reached zero. An empty pack is left to rest rather
// than commanded active.
func (r *BatteryReader) isBatteryEmpty() bool {
	data := r.dataSnapshot()
	return data.LowSOC && data.Charge <= BMSMinSOC
}

// ShouldSendOn reports whether the heartbeat should command the pack ON. An
// empty pack is sent OFF even when enabled, so we don't fight a BMS that
// refuses to activate.
func (r *BatteryReader) ShouldSendOn() bool {
	if !r.enabled.Load() || r.isBatteryEmpty() {
		return false
	}
	if a := r.packAdmission(); a != nil && a.shouldIsolate(r.index, time.Now(), r.service.config.MaxVoltageDelta.Load()) {
		return false
	}
	return true
}

func (r *BatteryReader) CheckStateCorrect() bool {
	// An empty tag carries no state to compare. Retrying the correction would
	// loop without leaving the cycle; the heartbeat keeps reading the pack.
	if r.emptyTag.Load() {
		return true
	}
	state := r.dataSnapshot().State
	if r.enabled.Load() && !r.isBatteryEmpty() {
		if a := r.packAdmission(); a != nil && (a.waiting(r.index, state) || a.knownBadInactive(r.index, state, time.Now())) {
			return true
		}
		if state != BMSStateActive {
			r.logger.Warn("State mismatch", "expected", BMSStateActive, "got", state)
			return false
		}
		return true
	}

	if state != BMSStateIdle && state != BMSStateAsleep {
		r.logger.Warn("State mismatch", "expected", "idle or asleep", "got", state)
		return false
	}
	return true
}

func (r *BatteryReader) GetRemainingCmdTime() time.Duration {
	elapsed := time.Since(r.lastCmdTime)
	if elapsed >= BMSTimeCmd {
		return 0
	}
	return BMSTimeCmd - elapsed
}

// GetOpenedTime returns the delay between the SEATBOX_OPENED and the following
// INSERTED_IN_SCOOTER command in the seatbox-open maintenance loop:
//   - just inserted: BMSTimeCmd, light the LED ring as fast as possible;
//   - else first open of an already-present pack: mirror the wake-up time, 3s
//     if the BMS is asleep (disabled), 2s otherwise;
//   - else steady-state: the slow maintenance rate.
//
// justInserted/justOpened are owned by the FSM and passed in; the previous
// version read a reader field that was never set, so the first-open delay
// never applied.
func (r *BatteryReader) GetOpenedTime(justInserted, justOpened bool) time.Duration {
	switch {
	case justInserted:
		return BMSTimeCmd
	case justOpened:
		if r.dataSnapshot().State == BMSStateAsleep {
			return BMSTimeCmdFirstOpenedAsleep
		}
		return BMSTimeCmdFirstOpenedAwake
	default:
		return BMSTimeCmdSlow
	}
}

// GetInsertedTime returns the delay after the INSERTED_IN_SCOOTER command:
// BMSTimeCmd on the first pass to re-light the ring quickly, the slow
// maintenance rate thereafter.
func (r *BatteryReader) GetInsertedTime(justInserted bool) time.Duration {
	if justInserted {
		return BMSTimeCmd
	}
	return BMSTimeCmdSlow
}

func (r *BatteryReader) IsInactive() bool {
	return r.dataSnapshot().State != BMSStateActive
}

func (r *BatteryReader) ZeroRetryCounters() {
	r.zeroRetryReset.Store(true)
}

// StopHeartbeatTimer also advances the heartbeat generation, so a fire that
// is already queued no longer matches and the FSM ignores it.
func (r *BatteryReader) StopHeartbeatTimer() {
	r.heartbeatRunning = false
	r.heartbeatGen++
	if r.heartbeatTimer != nil {
		r.heartbeatTimer.Stop()
		r.heartbeatTimer = nil
	}
}

func (r *BatteryReader) StartHeartbeatTimer() {
	r.StopHeartbeatTimer()
	r.heartbeatStart = time.Now()
	r.armHeartbeat(r.GetHeartbeatInterval())
}

// armHeartbeat schedules the next heartbeat interval after the cycle start.
func (r *BatteryReader) armHeartbeat(interval time.Duration) {
	r.heartbeatRunning = true
	r.heartbeatInterval = interval
	gen := r.heartbeatGen
	r.heartbeatTimer = time.AfterFunc(time.Until(r.heartbeatStart.Add(interval)), func() {
		if r.fsm != nil {
			r.fsm.SendEventPayload(fsm.EvHeartbeatTimeout, gen)
		}
	})
}

// RefreshHeartbeatInterval moves the running heartbeat when the cycle's read
// put the slot into or out of the resting cadence.
func (r *BatteryReader) RefreshHeartbeatInterval() {
	if !r.heartbeatRunning {
		return
	}
	interval := r.GetHeartbeatInterval()
	if interval == r.heartbeatInterval {
		return
	}
	r.logger.Info("Heartbeat interval changed", "from", r.heartbeatInterval, "to", interval)
	start := r.heartbeatStart
	r.StopHeartbeatTimer()
	r.heartbeatStart = start
	r.armHeartbeat(interval)
}

func (r *BatteryReader) HeartbeatGeneration() uint64 {
	return r.heartbeatGen
}

func (r *BatteryReader) ClearHeartbeatTimer() {
	r.StopHeartbeatTimer()
}

func (r *BatteryReader) StopTimerIfBatteryEmpty() {
	if r.isBatteryEmpty() {
		r.logger.Debug("Battery empty, stopping heartbeat and reporting idle")
		r.StopHeartbeatTimer()
		r.nfcMu.Lock()
		defer r.nfcMu.Unlock()
		r.data.State = BMSStateIdle
		r.sendStatusUpdate()
	}
}

func (r *BatteryReader) IsRoleInactive() bool {
	return r.role.Load() == BatteryRoleInactive
}

func (r *BatteryReader) GetHeartbeatInterval() time.Duration {
	if r.role.Load() == BatteryRoleInactive || r.restingPack() {
		return r.service.config.OffUpdateTime
	}
	return r.service.config.HeartbeatTimeout
}

// restingPack reports a pack polled like an inactive slot: it cannot be
// supplying power, admission would refuse it and the other pack supplies, so
// the BMS is left to sleep.
func (r *BatteryReader) restingPack() bool {
	a := r.packAdmission()
	return a != nil && r.dataSnapshot().State != BMSStateActive && a.resting(r.index, time.Now())
}

func (r *BatteryReader) updateLastCmdTime() {
	r.lastCmdTime = time.Now()
}

func (r *BatteryReader) ShouldKeepActiveOnSeatboxOpen() bool {
	// Inactive-role slots never run the keep-active path: the wake-up cycle
	// lights the battery LED, which we don't want on a slot we're not driving.
	if r.role.Load() != BatteryRoleActive {
		return false
	}
	return r.service.config.EffectiveKeepActiveOnSeatboxOpen()
}
