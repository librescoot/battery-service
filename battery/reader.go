package battery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"battery-service/battery/fsm"
	"github.com/librescoot/pn7150"
	"github.com/redis/go-redis/v9"
)

// initCompleteTimeout bounds how long the FSM waits for initial Redis state.
const initCompleteTimeout = 5 * time.Second

func NewBatteryReader(index int, role BatteryRole, deviceName string, logLevel int, service *Service) (*BatteryReader, error) {
	reader := &BatteryReader{
		index:      index,
		deviceName: deviceName,
		logLevel:   logLevel,
		service:    service,
		ctx:        service.ctx,

		stopChan:         make(chan struct{}),
		restartChan:      make(chan struct{}, 1),
		vehicleStateChan: make(chan VehicleState, 1),
		seatboxLockChan:  make(chan bool, 1),
		enabledChan:      make(chan bool, 1),
		keepActiveChan:   make(chan struct{}, 1),
		roleChan:         make(chan roleUpdate, 1),

		data: BMSData{
			Present: false,
		},

		faultStates: make(map[BMSFault]*FaultState),

		lastCmdTime: time.Now(),
	}
	reader.role.Store(role)
	reader.enabled.Store(role == BatteryRoleActive)

	reader.logger = slog.New(NewFSMHandler(service.stdLogger.Writer(), LogLevel(logLevel), index))

	var err error
	reader.hal, err = hal.NewPN7150(deviceName, reader.makeLogCallback(), nil, true, true, service.debug)
	if err != nil {
		return nil, fmt.Errorf("failed to create NFC HAL for reader %d: %v", index, err)
	}

	reader.initializeFaultManagement()

	fsmLogger := slog.New(NewFSMHandler(service.stdLogger.Writer(), LogLevel(logLevel), index))

	reader.fsmCtx, reader.fsmCancel = context.WithCancel(reader.ctx)
	reader.fsm = fsm.New(reader, fsmLogger)

	return reader, nil
}

func (r *BatteryReader) Start() error {
	r.logger.Info(fmt.Sprintf("Starting battery reader on device %s", r.deviceName))

	// Start the FSM synchronously so it is guaranteed to be in StateInit
	// before the event-loop / Redis-fetch goroutine starts pushing events.
	// Spawning fsm.Run as a goroutine in parallel with r.run() races: r.run()
	// can call checkInitComplete() before the FSM has entered StateInit, the
	// EvInitComplete event is then skipped, and the 5s timeout fallback fires
	// with broken defaults (notably seatboxLockClosed=false).
	if err := r.fsm.Start(r.fsmCtx); err != nil {
		return fmt.Errorf("start fsm: %w", err)
	}

	go r.run()

	return nil
}

func (r *BatteryReader) Stop() {
	r.logger.Info(fmt.Sprintf("Stopping battery reader %d", r.index))

	r.fsmCancel()

	close(r.stopChan)

	r.cleanupFaultManagement()

	if r.hal != nil {
		r.logger.Info("Deinitializing NFC reader")
		r.hal.Deinitialize()
	}

	r.logger.Info(fmt.Sprintf("Battery reader %d stopped", r.index))
}

func (r *BatteryReader) run() {
	r.logger.Debug(fmt.Sprintf("Battery reader %d event loop started", r.index))

	// Apply a role loaded before Start, so the FSM never runs on the old one.
	select {
	case u := <-r.roleChan:
		r.handleRoleChange(u)
	default:
	}

	r.nfcMu.Lock()
	r.sendStatusUpdate()
	r.nfcMu.Unlock()

	r.fetchInitialRedisState()

	r.checkInitComplete()

	initTimeout := time.After(initCompleteTimeout)

	for {
		select {
		case <-r.stopChan:
			r.logger.Debug(fmt.Sprintf("Battery reader %d event loop stopping", r.index))
			return

		case <-r.restartChan:
			r.handleRestart()

		case vehicleState := <-r.vehicleStateChan:
			r.handleVehicleStateChange(vehicleState)

		case seatboxLockClosed := <-r.seatboxLockChan:
			r.handleSeatboxLockChange(seatboxLockClosed)

		case enabled := <-r.enabledChan:
			r.handleEnabledChange(enabled)

		case <-r.keepActiveChan:
			r.handleKeepActiveChange()

		case u := <-r.roleChan:
			r.handleRoleChange(u)

		case <-initTimeout:
			r.handleInitTimeout()
		}
	}
}

// handleInitTimeout starts the FSM when Redis has not supplied every initial
// value in time. Only values never received are filled in. A missing vehicle
// state stays unknown; a missing seatbox lock defaults to closed, the resting
// state, so a freshly inserted battery doesn't take the idle path.
func (r *BatteryReader) handleInitTimeout() {
	if r.initCompleteSent {
		return
	}
	if !r.initComplete.VehicleState {
		r.initComplete.VehicleState = true
		r.logger.Warn("Initialization timeout, vehicle state unknown")
	}
	if !r.initComplete.SeatboxLock {
		r.seatboxLockClosed.Store(true)
		r.initComplete.SeatboxLock = true
		r.logger.Warn("Initialization timeout, defaulting seatbox lock to closed")
	}
	r.checkInitComplete()
}

func (r *BatteryReader) handleRestart() {
	currentState := r.fsm.State()
	r.logger.Debug(fmt.Sprintf("Restart requested - currentState=%s", currentState))

	if r.fsm.IsInState(fsm.StateTagPresent) && !r.fsm.IsInState(fsm.StateCheckPresence) {
		r.logger.Debug("Sending restart event")
		r.fsm.SendEvent(fsm.EvRestart)
	} else {
		r.logger.Debug("Restart skipped - not in valid state")
	}
}

func (r *BatteryReader) handleVehicleStateChange(newState VehicleState) {
	r.initComplete.VehicleState = true
	oldVehicleState := r.vehicleState.Load()
	r.vehicleState.Store(newState)

	if oldVehicleState == VehicleStateReadyToDrive &&
		newState != VehicleStateReadyToDrive &&
		!r.seatboxLockClosed.Load() &&
		r.latchedSeatboxLockClosed.Load() {
		r.latchedSeatboxLockClosed.Store(false)
		if r.fsm.IsInState(fsm.StateTagPresent) {
			r.triggerRestart()
		}
	}

	if oldVehicleState != VehicleStateReadyToDrive && newState != VehicleStateReadyToDrive {
		r.zeroRetryReset.Store(true)
	}

	r.checkInitComplete()
}

// nextLatchedSeatboxClosed returns the new latched seatbox-closed value used to
// gate battery power. While ready-to-drive an opening report is ignored (the
// latch holds its previous value) so a latch-sensor bounce on a rough road
// can't cut 48V to the motor mid-ride; only a closing report updates it.
// Leaving ready-to-drive with the seatbox physically open unwinds the latch in
// handleVehicleStateChange. Outside ready-to-drive the latch tracks the raw
// value, so this only changes the ready-to-drive case.
func nextLatchedSeatboxClosed(vehicleState VehicleState, currentLatch, rawClosed bool) bool {
	if vehicleState != VehicleStateReadyToDrive || (rawClosed && !currentLatch) {
		return rawClosed
	}
	return currentLatch
}

func (r *BatteryReader) handleSeatboxLockChange(closed bool) {
	r.initComplete.SeatboxLock = true
	r.seatboxLockClosed.Store(closed)

	oldLatch := r.latchedSeatboxLockClosed.Load()
	vehicleState := r.vehicleState.Load()
	latchClosed := nextLatchedSeatboxClosed(vehicleState, oldLatch, closed)
	r.latchedSeatboxLockClosed.Store(latchClosed)
	// Seatbox changes have FSM edges of their own, so they carry themselves.
	latchChanged := latchClosed != oldLatch
	role := r.role.Load()

	r.logger.Debug(fmt.Sprintf("Seatbox %s (latched %s) - role=%s, state=%s, enabled=%t",
		map[bool]string{true: "closed", false: "opened"}[closed],
		map[bool]string{true: "closed", false: "opened"}[latchClosed],
		role, r.fsm.State(), r.enabled.Load()))

	if role == BatteryRoleActive {
		var newEnabled bool
		switch {
		case r.service.config.EffectiveKeepActiveOnSeatboxOpen():
			newEnabled = true
			if !latchClosed {
				r.logger.Info("Seatbox opened but battery staying active (keep-active-on-seatbox-open)")
			}
		default:
			newEnabled = latchClosed
		}
		if oldEnabled := r.enabled.Swap(newEnabled); oldEnabled != newEnabled {
			r.logger.Debug(fmt.Sprintf("Active battery enabled state changing from %t to %t", oldEnabled, newEnabled))
			// An enabled change with no seatbox event to carry it still needs one.
			if !latchChanged && r.fsm.IsInState(fsm.StateTagPresent) {
				r.logger.Debug("Triggering restart due to enabled state change")
				r.triggerRestart()
			}
		}
	}

	if vehicleState != VehicleStateReadyToDrive || !latchClosed {
		r.zeroRetryReset.Store(true)
	}

	if !latchClosed && oldLatch {
		r.fsm.SendEvent(fsm.EvSeatboxOpened)
	} else if latchClosed && !oldLatch {
		r.fsm.SendEvent(fsm.EvSeatboxClosed)
	}

	r.checkInitComplete()
}

func (r *BatteryReader) handleKeepActiveChange() {
	if r.role.Load() == BatteryRoleActive {
		// Reapply policy on the reader loop before requesting any restart.
		// An unchanged effective policy must not interrupt a command cycle.
		r.handleSeatboxLockChange(r.seatboxLockClosed.Load())
	}
}

func (r *BatteryReader) handleEnabledChange(enabled bool) {
	if r.enabled.Swap(enabled) != enabled && r.fsm.IsInState(fsm.StateTagPresent) {
		r.triggerRestart()
	}
}

func (r *BatteryReader) handleRoleChange(u roleUpdate) {
	roleChanged := r.role.Load() != u.role
	r.role.Store(u.role)
	enabledChanged := r.enabled.Swap(u.enabled) != u.enabled
	if (roleChanged || enabledChanged) && r.fsm.IsInState(fsm.StateTagPresent) {
		r.triggerRestart()
	}
}

func (r *BatteryReader) checkInitComplete() {
	if r.initCompleteSent {
		return
	}
	if r.initComplete.VehicleState && r.initComplete.SeatboxLock {
		r.initCompleteSent = true
		r.fsm.SendEvent(fsm.EvInitComplete)
	}
}

func (r *BatteryReader) triggerRestart() {
	select {
	case r.restartChan <- struct{}{}:
	default:
	}
}

// SetRole hands a role change to the run loop, the only writer of role.
func (r *BatteryReader) SetRole(role BatteryRole, enabled bool) {
	tryUpdateChannel(r.roleChan, roleUpdate{role: role, enabled: enabled})
}

func (r *BatteryReader) SetEnabled(enabled bool) {
	tryUpdateChannel(r.enabledChan, enabled)
}

func (r *BatteryReader) SendVehicleStateChange(state VehicleState) {
	tryUpdateChannel(r.vehicleStateChan, state)
}

func (r *BatteryReader) SendSeatboxLockChange(closed bool) {
	tryUpdateChannel(r.seatboxLockChan, closed)
}

func (r *BatteryReader) fetchInitialRedisState() {
	r.logger.Debug("Fetching initial Redis state from hashes")

	vehicleState, err := r.service.redis.HGet(r.ctx, "vehicle", "state").Result()
	switch {
	case err == nil:
		r.logger.Debug(fmt.Sprintf("Found vehicle state: %s", vehicleState))
		r.handleVehicleStateChange(VehicleState(vehicleState))
	case errors.Is(err, redis.Nil):
		// vehicle-service hasn't written state yet — expected on cold boot.
		r.logger.Debug("No vehicle state in Redis hash yet")
	default:
		r.logger.Warn(fmt.Sprintf("Failed to read vehicle state from Redis: %v", err))
	}

	seatboxLock, err := r.service.redis.HGet(r.ctx, "vehicle", "seatbox:lock").Result()
	switch {
	case err == nil:
		closed := (seatboxLock == "closed")
		r.logger.Debug(fmt.Sprintf("Found seatbox lock state: %s (closed=%t)", seatboxLock, closed))
		r.handleSeatboxLockChange(closed)
	case errors.Is(err, redis.Nil):
		r.logger.Debug("No seatbox lock state in Redis hash yet")
	default:
		r.logger.Warn(fmt.Sprintf("Failed to read seatbox lock state from Redis: %v", err))
	}
}

func (r *BatteryReader) makeLogCallback() hal.LogCallback {
	return func(level hal.LogLevel, message string) {
		if int(level) > r.logLevel {
			return
		}

		var levelPrefix string
		switch level {
		case hal.LogLevelError:
			levelPrefix = "ERROR: "
		case hal.LogLevelWarning:
			levelPrefix = "WARN: "
		case hal.LogLevelInfo:
			levelPrefix = ""
		case hal.LogLevelDebug:
			levelPrefix = "DEBUG: "
		}

		msg := fmt.Sprintf("Battery %d: NFC: %s%s", r.index, levelPrefix, message)
		r.service.stdLogger.Printf("%s", msg)
	}
}

func (r *BatteryReader) handleDeparture(reason string) {
	if a := r.packAdmission(); a != nil {
		a.observeAbsent(r.index, time.Now())
	}
	r.logger.Info(fmt.Sprintf("Tag departed (%s): UID=%X, last serial=%s",
		reason, r.currentTagUID, r.data.SerialNumber))
	r.currentTagUID = nil
	r.fresh.stopTimer()
	r.fresh = tagFreshness{}
	r.data = BMSData{Present: false}
	r.sessionFrame = false
	r.emptyTag.Store(false)
	r.hwFaults = hwFaultFrame{}
	r.powerSample = BMSData{}
	r.setFault(BMSFaultUnexpectedPowerOff, false)

	// The pack is gone, so clear every pack-reported fault below the
	// reader-error fault, whether already active (remove it from Redis) or
	// still debouncing (cancel the pending set). The reader-error fault tracks
	// the reader itself and is managed by init/deinit, not by tag departure.
	r.faultMu.Lock()
	for fault := range r.faultStates {
		if fault < BMSFaultNFCReaderError {
			r.setFaultLocked(fault, false)
		}
	}
	r.faultMu.Unlock()

	r.sendStatusUpdate()
}
