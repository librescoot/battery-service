package battery

import (
	"fmt"
	"time"

	"battery-service/battery/fsm"

	"github.com/redis/go-redis/v9"
)

type FaultConfig struct {
	Fault             BMSFault
	Description       string
	DebounceTimeSet   time.Duration // Time to confirm fault presence
	DebounceTimeReset time.Duration // Time to confirm fault absence
	IsCritical        bool          // Critical faults cause battery not present
}

var faultConfigs = map[BMSFault]FaultConfig{
	BMSFaultChgTempOverHighProt: {BMSFaultChgTempOverHighProt, "High temperature during charging", 0, 0, false},
	BMSFaultChgTempOverLowProt:  {BMSFaultChgTempOverLowProt, "Low temperature during charging", 0, 0, false},
	BMSFaultDsgTempOverHighProt: {BMSFaultDsgTempOverHighProt, "High temperature during discharge", 0, 0, false},
	BMSFaultDsgTempOverLowProt:  {BMSFaultDsgTempOverLowProt, "Low temperature during discharge", 0, 0, false},
	BMSFaultSignalWireBrokeProt: {BMSFaultSignalWireBrokeProt, "Signal wire disconnected", 0, 0, false},
	// The second-level over-temperature latch is permanent and the BMS drives the
	// fuse trigger from it, so the pack cannot deliver power again. Publish it as
	// not present instead of leaving a present pack with a non-critical fault.
	BMSFaultSecondLvlOverTemp:   {BMSFaultSecondLvlOverTemp, "Critical temperature level", 0, 0, true},
	BMSFaultPackVoltHighProt:    {BMSFaultPackVoltHighProt, "Battery pack overvoltage", 0, 0, false},
	BMSFaultMosTempOverHighProt: {BMSFaultMosTempOverHighProt, "Power transistor overheating", 0, 0, false},
	BMSFaultCellVoltHighProt:    {BMSFaultCellVoltHighProt, "Cell overvoltage", 0, 0, false},
	BMSFaultPackVoltLowProt:     {BMSFaultPackVoltLowProt, "Battery pack undervoltage", 0, 0, false},
	BMSFaultCellVoltLowProt:     {BMSFaultCellVoltLowProt, "Cell undervoltage", 0, 0, false},
	BMSFaultCrgOverCurrentProt:  {BMSFaultCrgOverCurrentProt, "Charging overcurrent", 0, 0, false},
	BMSFaultDsgOverCurrentProt:  {BMSFaultDsgOverCurrentProt, "Discharge overcurrent", 0, 0, false},
	BMSFaultShortCircuitProt:    {BMSFaultShortCircuitProt, "Short circuit detected", 0, 0, false},
	BMSFaultReserved:            {BMSFaultReserved, "Reserved fault 1", 0, 0, false},
	BMSFaultReserved2:           {BMSFaultReserved2, "Reserved fault 2", 0, 0, false},

	BMSFaultBMSNotFollowingCmd: {BMSFaultBMSNotFollowingCmd, "Battery not responding to commands", 5 * time.Second, 10 * time.Second, false},
	BMSFaultBMSZeroData:        {BMSFaultBMSZeroData, "Battery data unavailable", 0, 0, true},
	BMSFaultBMSCommsError:      {BMSFaultBMSCommsError, "Battery communication failed", 5 * time.Second, 10 * time.Second, true},
	BMSFaultNFCReaderError:     {BMSFaultNFCReaderError, "NFC reader malfunction", 30 * time.Second, 0, true},
	BMSFaultUnexpectedPowerOff: {BMSFaultUnexpectedPowerOff, "Battery switched off unexpectedly", 0, 0, false},
}

func (r *BatteryReader) initializeFaultManagement() {
	r.faultStates = make(map[BMSFault]*FaultState)
	for fault := range faultConfigs {
		r.faultStates[fault] = &FaultState{}
	}
}

// setFault requires nfcMu: activating a critical fault rewrites r.data.
func (r *BatteryReader) setFault(fault BMSFault, present bool) {
	r.faultMu.Lock()
	defer r.faultMu.Unlock()
	r.setFaultLocked(fault, present)
}

func (r *BatteryReader) faultActive(fault BMSFault) bool {
	r.faultMu.Lock()
	defer r.faultMu.Unlock()
	state := r.faultStates[fault]
	return state != nil && state.Present
}

// setFaultLocked implements fault state changes. Must be called with faultMu held.
// Timer callbacks and clearLesserFaults use this to avoid recursive locking.
func (r *BatteryReader) setFaultLocked(fault BMSFault, present bool) {
	config, exists := faultConfigs[fault]
	if !exists {
		r.logger.Warn(fmt.Sprintf("Unknown fault %d", fault))
		return
	}

	state, exists := r.faultStates[fault]
	if !exists {
		state = &FaultState{}
		r.faultStates[fault] = state
	}

	if state.Present == present && !state.PendingSet && !state.PendingReset {
		return
	}

	if state.SetTimer != nil {
		state.SetTimer.Stop()
		state.SetTimer = nil
		state.PendingSet = false
	}
	if state.ResetTimer != nil {
		state.ResetTimer.Stop()
		state.ResetTimer = nil
		state.PendingReset = false
	}

	if present {
		if config.DebounceTimeSet == 0 {
			r.activateFaultLocked(fault, config)
			state.Present = true
		} else {
			state.PendingSet = true
			var timer *time.Timer
			timer = time.AfterFunc(config.DebounceTimeSet, func() {
				r.nfcMu.Lock()
				defer r.nfcMu.Unlock()
				r.faultMu.Lock()
				defer r.faultMu.Unlock()
				// Superseded while this fire waited for the locks.
				if state.SetTimer != timer {
					return
				}
				r.activateFaultLocked(fault, config)
				state.Present = true
				state.PendingSet = false
				state.SetTimer = nil
			})
			state.SetTimer = timer
		}
	} else {
		if !state.Present {
			return
		}
		if config.DebounceTimeReset == 0 {
			r.deactivateFaultLocked(fault, config)
			state.Present = false
		} else {
			state.PendingReset = true
			var timer *time.Timer
			timer = time.AfterFunc(config.DebounceTimeReset, func() {
				r.nfcMu.Lock()
				defer r.nfcMu.Unlock()
				r.faultMu.Lock()
				defer r.faultMu.Unlock()
				if state.ResetTimer != timer {
					return
				}
				r.deactivateFaultLocked(fault, config)
				state.Present = false
				state.PendingReset = false
				state.ResetTimer = nil
			})
			state.ResetTimer = timer
		}
	}
}

// activateFaultLocked must be called with faultMu held.
func (r *BatteryReader) activateFaultLocked(fault BMSFault, config FaultConfig) {
	// For communication faults, only activate if battery is expected to be present
	if fault == BMSFaultBMSCommsError && !r.fsm.IsInState(fsm.StateTagPresent) {
		r.logger.Debug(fmt.Sprintf("Skipping fault %s activation - battery not in StateTagPresent hierarchy", config.Description))
		return
	}

	r.logger.Warn(fmt.Sprintf("Fault %s (%d) activated", config.Description, fault))

	if config.IsCritical {
		r.clearLesserFaultsLocked(fault, false)
		r.sendNotPresent()
	}

	r.reportFault(fault, config, true)
}

// deactivateFaultLocked must be called with faultMu held.
func (r *BatteryReader) deactivateFaultLocked(fault BMSFault, config FaultConfig) {
	r.logger.Info(fmt.Sprintf("Fault %s (%d) cleared", config.Description, fault))

	r.reportFault(fault, config, false)
}

// clearLesserFaultsLocked must be called with faultMu held.
func (r *BatteryReader) clearLesserFaultsLocked(referenceFault BMSFault, includeReference bool) {
	for fault, state := range r.faultStates {
		if fault < referenceFault || (includeReference && fault == referenceFault) {
			if state.Present {
				r.setFaultLocked(fault, false)
			}
		}
	}
}

func (r *BatteryReader) sendNotPresent() {
	r.data = BMSData{}
	r.hwFaults = hwFaultFrame{}
	r.sendStatusUpdate()
	r.logger.Warn("Reported as not present due to critical fault")
}

// raiseNFCReaderError arms the critical NFC reader fault on the first deinit of
// an error episode. It is edge-triggered: the reader bounces through
// deinit/init every timeReinit while a reader is unrecoverable, and re-arming
// on each pass would keep restarting the fault's debounce so it could never
// elapse. Once the debounce does elapse, the critical-fault path publishes the
// battery as not-present instead of leaving a stale present=true with a frozen
// charge. Called from the FSM goroutine (Deinitialize).
func (r *BatteryReader) raiseNFCReaderError() {
	if r.nfcReaderErrorRaised {
		return
	}
	r.nfcReaderErrorRaised = true
	r.setFault(BMSFaultNFCReaderError, true)
}

// clearNFCReaderError clears the NFC reader fault after a successful init,
// disarming the pending debounce (or clearing the active fault if it already
// elapsed). Called from the FSM goroutine (Initialize).
func (r *BatteryReader) clearNFCReaderError() {
	if !r.nfcReaderErrorRaised {
		return
	}
	r.nfcReaderErrorRaised = false
	r.setFault(BMSFaultNFCReaderError, false)
}

// observePowerState runs only after a complete, artifact-free NFC acquisition.
// Detect the loss before admission consumes the new idle state and requalifies it.
func (r *BatteryReader) observePowerState() {
	// ShouldSendOn below reads the published snapshot.
	r.publishData()
	if !r.data.Present || !r.data.SampleValid {
		return
	}
	if r.data.State != BMSStateActive && r.data.State != BMSStateIdle && r.data.State != BMSStateAsleep {
		return
	}
	previous := r.powerSample
	expectedOn := r.role.Load() == BatteryRoleActive && r.ShouldSendOn()
	r.powerSample = BMSData{}
	if expectedOn {
		r.powerSample = r.data
	}
	if r.data.State == BMSStateActive {
		r.setFault(BMSFaultUnexpectedPowerOff, false)
		return
	}
	if previous.State != BMSStateActive || previous.SerialNumber != r.data.SerialNumber ||
		!expectedOn {
		return
	}
	r.logger.Error("Battery switched off unexpectedly",
		"previous_state", previous.State, "state", r.data.State,
		"voltage_mv", r.data.Voltage, "current_ma", r.data.Current,
		"charge", r.data.Charge, "bms_fault_code", r.data.FaultCode,
		"serial", r.data.SerialNumber, "vehicle", r.vehicleState.Load())
	r.setFault(BMSFaultUnexpectedPowerOff, true)
}

func (r *BatteryReader) reportFault(fault BMSFault, config FaultConfig, present bool) {
	batteryName := fmt.Sprintf("battery:%d", r.index)
	faultSetKey := fmt.Sprintf("battery:%d:fault", r.index)

	if present {
		if err := r.service.redis.SAdd(r.ctx, faultSetKey, fmt.Sprintf("%d", fault)).Err(); err != nil {
			r.logger.Warn(fmt.Sprintf("Failed to add fault to set: %v", err))
		}

		values := map[string]any{
			"group": batteryName, "code": fmt.Sprintf("%d", fault), "description": config.Description,
		}
		if fault == BMSFaultUnexpectedPowerOff {
			values["state"] = r.data.State.String()
			values["voltage-mv"] = r.data.Voltage
			values["current-ma"] = r.data.Current
			values["charge"] = r.data.Charge
			values["bms-fault-code"] = r.data.FaultCode
			values["serial-number"] = r.data.SerialNumber
			values["vehicle-state"] = string(r.vehicleState.Load())
		}
		if err := r.service.redis.XAdd(r.ctx, &redis.XAddArgs{
			Stream: "events:faults",
			MaxLen: 1000,
			Values: values,
		}).Err(); err != nil {
			r.logger.Warn(fmt.Sprintf("Failed to add fault event to stream: %v", err))
		}

		if err := r.service.redis.Publish(r.ctx, batteryName, "fault").Err(); err != nil {
			r.logger.Warn(fmt.Sprintf("Failed to publish fault notification: %v", err))
		}
	} else {
		if err := r.service.redis.SRem(r.ctx, faultSetKey, fmt.Sprintf("%d", fault)).Err(); err != nil {
			r.logger.Warn(fmt.Sprintf("Failed to remove fault from set: %v", err))
		}

		if err := r.service.redis.XAdd(r.ctx, &redis.XAddArgs{
			Stream: "events:faults",
			MaxLen: 1000,
			Values: map[string]any{
				"group": batteryName,
				"code":  fmt.Sprintf("-%d", fault),
			},
		}).Err(); err != nil {
			r.logger.Warn(fmt.Sprintf("Failed to add fault clear event to stream: %v", err))
		}

		if err := r.service.redis.Publish(r.ctx, batteryName, "fault").Err(); err != nil {
			r.logger.Warn(fmt.Sprintf("Failed to publish fault clear notification: %v", err))
		}
	}
}

// undervoltageReleaseMarginMv is how far the pack voltage must rise above its
// value when an undervoltage fault was raised before the fault may clear.
const undervoltageReleaseMarginMv = 250

// hwFaultFrame is the BMS fault data of a frame that carries it.
type hwFaultFrame struct {
	code      uint
	serial    string
	voltageMv uint
}

func latchesUndervoltage(fault BMSFault) bool {
	return fault == BMSFaultPackVoltLowProt || fault == BMSFaultCellVoltLowProt
}

// parseHardwareFaults applies the BMS fault bits of cur, set or cleared by change
// against prev, except the undervoltage faults, which latch. Caller holds nfcMu.
func (r *BatteryReader) parseHardwareFaults(cur, prev hwFaultFrame) {
	r.faultMu.Lock()
	defer r.faultMu.Unlock()
	newPack := cur.serial != prev.serial
	for bit := 0; bit < 16; bit++ {
		fault := BMSFault(bit + 1)
		present := (cur.code & (1 << bit)) != 0
		wasPresent := (prev.code & (1 << bit)) != 0

		if latchesUndervoltage(fault) {
			r.updateUndervoltageLatchLocked(fault, present, cur.voltageMv, newPack)
		} else if present != wasPresent {
			r.setFaultLocked(fault, present)
		}
	}
}

// updateUndervoltageLatchLocked keeps an undervoltage fault raised until the
// BMS drops the bit and the pack has recovered by undervoltageReleaseMarginMv
// over its voltage when the fault was raised. A different pack starts afresh.
func (r *BatteryReader) updateUndervoltageLatchLocked(fault BMSFault, present bool, voltageMv uint, newPack bool) {
	state := r.faultStates[fault]
	switch {
	case present:
		if !state.Present || newPack {
			state.LatchMv = voltageMv
		}
		r.setFaultLocked(fault, true)
	case state.Present && (newPack || voltageMv >= state.LatchMv+undervoltageReleaseMarginMv):
		r.setFaultLocked(fault, false)
	}
}

func (r *BatteryReader) updateFaultsFromBatteryData() {
	// An asleep BMS reports no fault bits whatever its condition.
	if r.data.State != BMSStateAsleep {
		prev := r.hwFaults
		r.hwFaults = hwFaultFrame{code: r.data.FaultCode, serial: r.data.SerialNumber, voltageMv: r.data.Voltage}
		r.parseHardwareFaults(r.hwFaults, prev)
	}

	// Check for changes in zero data state
	wasZeroData := r.previousData.EmptyOr0Data > 0
	isZeroData := r.data.EmptyOr0Data > 0
	if wasZeroData != isZeroData {
		r.setFault(BMSFaultBMSZeroData, isZeroData)
	}
}

func (r *BatteryReader) cleanupFaultManagement() {
	r.faultMu.Lock()
	defer r.faultMu.Unlock()
	for _, state := range r.faultStates {
		if state.SetTimer != nil {
			state.SetTimer.Stop()
		}
		if state.ResetTimer != nil {
			state.ResetTimer.Stop()
		}
	}
}
