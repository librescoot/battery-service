package battery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"battery-service/battery/fsm"
	"github.com/librescoot/pn7150"
)

func (r *BatteryReader) deinitializeNFC() {
	if r.hal != nil {
		r.hal.Deinitialize()
	}
	r.logger.Info("NFC deinitialized")
}

func (r *BatteryReader) startDiscovery() bool {
	// Starting discovery invalidates any previous tag selection
	r.tagsDiscovered = false
	r.discovery = discoveryEvidence{started: time.Now()}

	pollPeriod := uint(DiscoveryPollFast)
	if r.seatboxLockClosed.Load() {
		pollPeriod = DiscoveryPollSlow
	}

	r.logger.Debug(fmt.Sprintf("Starting discovery with poll period %d ms", pollPeriod))
	if err := r.hal.StartDiscovery(pollPeriod); err != nil {
		// Check for semantic error (status 0x06) which indicates cold boot condition
		if strings.Contains(err.Error(), "status: 06") {
			r.logger.Warn("Discovery failed with semantic error (cold boot condition), attempting reinitialization")
			// Attempt full reinitialization once
			if reinitErr := r.hal.FullReinitialize(); reinitErr != nil {
				r.logger.Error(fmt.Sprintf("Reinitialization failed: %v", reinitErr))
				r.handleNFCError(reinitErr)
				return false
			}
			// Try starting discovery again after reinitialization
			if err := r.hal.StartDiscovery(pollPeriod); err != nil {
				r.logger.Error(fmt.Sprintf("Failed to start discovery after reinitialization: %v", err))
				r.handleNFCError(err)
				return false
			}
			r.logger.Info("Discovery started successfully after reinitialization")
			return true
		}
		r.logger.Error(fmt.Sprintf("Failed to start discovery: %v", err))
		r.handleNFCError(err)
		return false
	}
	r.logger.Debug("Discovery started successfully")
	return true
}

func (r *BatteryReader) stopDiscovery() {
	r.logger.Debug("Stopping discovery")
	if err := r.hal.StopDiscovery(); err != nil {
		if strings.Contains(err.Error(), "invalid state for stopping discovery") {
			r.logger.Debug("Discovery already stopped")
			r.tagsDiscovered = false
			return
		}
		// Handle HAL errors from stop_discovery (triggers reinit if I2C stuck)
		r.logger.Warn(fmt.Sprintf("Failed to stop discovery: %v", err))
		r.handleNFCError(err)
	}
	r.logger.Debug("Discovery stopped successfully")
	r.tagsDiscovered = false
}

func (r *BatteryReader) discoverBatteryTag() bool {
	if r.tagsDiscovered {
		return true
	}

	if !r.startDiscovery() {
		return false
	}

	result, err := r.hal.PollDiscovery()
	if err != nil {
		r.logger.Warn(fmt.Sprintf("Failed to detect tags: %v", err))
		r.handleNFCError(err)
		return false
	}
	if result.Kind != hal.DiscoveryTags || len(result.Tags) == 0 {
		// A receive wait is shorter than a slow RF discovery cycle. Continue
		// discovery without treating pending work or silence as pack removal.
		r.fsm.SendEvent(fsm.EvTagDeparted)
		return false
	}

	r.previousTagPresent = true
	r.tagsDiscovered = true
	r.noteTagPresent(result.Tags[0].ID)

	return true
}

// pollForTagArrival polls once for a returning tag while in tag_absent. It
// returns false to ask the poll loop to stop. A HAL error means the reader is
// wedged: it would otherwise be swallowed and the slot would never recover, so
// reinitialize (EvReinit) and stop the loop so it can't queue a second
// EvReinit before the FSM leaves tag_absent (a stray EvReinit in NFCReaderOff
// would cut the reinit settle short). Transient errors are logged and polling
// continues.
func (r *BatteryReader) pollForTagArrival(ctx context.Context) bool {
	r.nfcMu.Lock()
	defer r.nfcMu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	result, err := r.hal.PollDiscovery()
	if ctx.Err() != nil {
		// The watchdog may cancel an in-flight receive before checking the
		// completed search. Do not turn its error or late notification into
		// silence. nfcMu prevents a new search from starting until we return.
		if err != nil || result.Kind != hal.DiscoveryQuiet {
			r.discovery.uncertain = true
		}
		return false
	}
	return r.processTagArrivalPoll(result, err)
}

// Caller holds nfcMu; observations belong to the current discovery search.
func (r *BatteryReader) processTagArrivalPoll(result hal.DiscoveryResult, err error) bool {
	if err != nil {
		r.discovery.uncertain = true
		if isHALError(err) {
			r.commFailureCount++
			r.logger.Warn(fmt.Sprintf("PollDiscovery HAL error in tag_absent (failure %d), reinitializing: %v", r.commFailureCount, err))
			r.fsm.SendEvent(fsm.EvReinit)
			return false
		}
		r.logger.Debug(fmt.Sprintf("PollDiscovery transient error in tag_absent, retrying: %v", err))
		return true
	}
	switch result.Kind {
	case hal.DiscoveryQuiet:
		r.discovery.quiet = true
		if a := r.packAdmission(); a != nil {
			a.observeQuiet(r.index, time.Now())
		}
	case hal.DiscoveryTags:
		r.discovery.uncertain = true
		if len(result.Tags) > 0 {
			r.previousTagPresent = true
			r.tagsDiscovered = true
			r.noteTagPresent(result.Tags[0].ID)
			r.fsm.SendEvent(fsm.EvTagArrived)
		}
	default:
		// Partial discovery, other notifications and RF deactivation cannot
		// establish an empty slot, even if later receive waits are quiet.
		r.discovery.uncertain = true
	}
	return true
}

// noteTagPresent records the UID of the tag now selected on this reader and
// reports it at info level the first time it is seen, or when it changes.
// Discovery runs again after every command cycle, so logging every hit would
// repeat the same UID every few seconds.
//
// The UID is worth having in the log because a pack carries a tag on each side
// and each slot's reader faces a different one, so the same pack answers with a
// different UID depending on which slot it sits in.
func (r *BatteryReader) noteTagPresent(uid []byte) {
	if len(uid) == 0 || bytes.Equal(uid, r.currentTagUID) {
		r.logger.Debug(fmt.Sprintf("Tag discovered: UID=%X on reader %d", uid, r.index))
		return
	}
	if a := r.packAdmission(); a != nil {
		a.tag(r.index, uid)
	}
	r.powerSample = BMSData{}
	r.sessionFrame = false
	r.currentTagUID = append([]byte(nil), uid...)
	r.logger.Info(fmt.Sprintf("Tag arrived: UID=%X", uid))

	// This tag may not have been written to since the pack last faced this
	// reader, so its data is unconfirmed until the pack is seen writing to it.
	r.fresh.stopTimer()
	r.fresh = tagFreshness{unconfirmed: true, since: time.Now()}
	r.armConfirmRead()
}

// armConfirmRead asks the FSM for an early heartbeat cycle, whose status read
// is what gets the tag confirmed; without it the next read could be a whole
// poll interval away. Re-armed after each read that has not confirmed yet, so
// a slot stays bounded however slowly it polls. The request is held until the
// running cycle reaches wait_update, so it never cuts a command interval short
// or skips the status read. Send is non-blocking, so this cannot wedge.
func (r *BatteryReader) armConfirmRead() {
	r.fresh.stopTimer()
	r.fresh.timer = time.AfterFunc(tagConfirmRetry, func() {
		if r.fsm != nil {
			r.fsm.SendEvent(fsm.EvAdmissionPoll)
		}
	})
}

func (r *BatteryReader) readWithVerification(address uint16) ([]byte, error) {
	const maxRetries = 5
	var checkBuffer []byte
	check := false
	var lastErr error

	for retry := 0; retry < maxRetries; retry++ {
		data, err := r.hal.ReadBinary(address)
		if err == nil {
			if check {
				if len(data) == len(checkBuffer) && bytes.Equal(data, checkBuffer) {
					return data, nil
				}
				if r.service.debug {
					r.logger.Debug(fmt.Sprintf("Read verification mismatch at 0x%04X, retry %d", address, retry))
				}
			}
			checkBuffer = make([]byte, len(data))
			copy(checkBuffer, data)
			check = true
			continue
		}
		lastErr = err

		// A lost selection or stalled controller needs discovery, not more reads.
		if isTagDepartedError(err) || isHALError(err) {
			return nil, err
		}

		// Arbiter busy - retry with SelectTag(0)
		if isArbiterBusyError(err) {
			if r.service.debug {
				r.logger.Debug(fmt.Sprintf("Arbiter busy at 0x%04X, calling SelectTag(0) (retry %d)", address, retry))
			}
			if err := r.hal.SelectTag(0); err != nil {
				if isTagDepartedError(err) || isHALError(err) {
					return nil, err
				}
				r.logger.Warn(fmt.Sprintf("SelectTag failed: %v, continuing retry", err))
			}
			check = false
			continue
		}

		if r.service.debug {
			r.logger.Debug(fmt.Sprintf("Read error at 0x%04X: %v (retry %d)", address, err, retry))
		}
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("read failed after %d retries", maxRetries)
}

func (r *BatteryReader) readStatus() bool {
	r.nfcMu.Lock()
	defer r.nfcMu.Unlock()

	ok, _ := r.readStatusLocked()
	return ok
}

// readStatusLocked reads and publishes status while the caller holds nfcMu.
// The second result says whether this read decoded a new state value; state is
// parsed from status1 alone, so the frame that carries it is what is checked.
func (r *BatteryReader) readStatusLocked() (bool, bool) {
	if r.zeroRetryReset.Swap(false) {
		r.data.EmptyOr0Data = 0
	}
	admissionSampleOK := false
	var roundID uint64
	var status0Start, status0End time.Time
	if a := r.packAdmission(); a != nil {
		roundID = a.claimRound(r.index, time.Now())
	}
	defer func() {
		if a := r.packAdmission(); a != nil && !admissionSampleOK {
			a.failAcquisition(r.index, roundID, acquisition{
				start: status0Start, end: status0End, complete: time.Now(),
			})
		}
	}()
	// Only start discovery if not already discovered
	if !r.tagsDiscovered {
		if !r.discoverBatteryTag() {
			return false, false
		}
	}

	status0Start = time.Now()
	status0, err := r.readWithVerification(0x0300)
	status0End = time.Now()
	if err != nil {
		r.logger.Warn(fmt.Sprintf("Failed to read status0: %v", err))
		r.noteCommsFailure()
		r.handleNFCError(err)
		return false, false
	}

	status1, err := r.readWithVerification(0x0310)
	if err != nil {
		r.logger.Warn(fmt.Sprintf("Failed to read status1: %v", err))
		r.noteCommsFailure()
		r.handleNFCError(err)
		return false, false
	}

	status2, err := r.readWithVerification(0x0320)
	if err != nil {
		r.logger.Warn(fmt.Sprintf("Failed to read status2: %v", err))
		r.noteCommsFailure()
		r.handleNFCError(err)
		return false, false
	}

	if r.service.debug {
		r.logger.Debug(fmt.Sprintf("STATUS0 raw: %x", status0))
		r.logger.Debug(fmt.Sprintf("STATUS1 raw: %x", status1))
		r.logger.Debug(fmt.Sprintf("STATUS2 raw: %x", status2))
		if len(status1) >= 4 {
			state := uint32(status1[0]) | uint32(status1[1])<<8 | uint32(status1[2])<<16 | uint32(status1[3])<<24
			r.logger.Debug(fmt.Sprintf("Raw state bytes STATUS1[0-3]: %02x %02x %02x %02x = 0x%08x (%s)",
				status1[0], status1[1], status1[2], status1[3], state, BMSState(state)))
		}
	}

	// NFC reads succeeded regardless of data content
	r.noteCommsSuccess()
	r.commFailureCount = 0
	r.lastSuccessfulComm = time.Now()

	artifacts := r.sensors01Artifacts
	parsed := r.parseStatusData(status0, status1, status2)
	if a := r.packAdmission(); a != nil {
		a.setZeroData(r.index, !parsed, time.Now())
		a.setUndervoltage(r.index, r.faultActive(BMSFaultPackVoltLowProt) || r.faultActive(BMSFaultCellVoltLowProt))
	}
	if !parsed {
		r.holdEmptyTagData()
		return true, false
	}

	admissionSampleOK = len(status0) >= 16 && len(status1) >= 16 && len(status2) >= 16 && artifacts == r.sensors01Artifacts
	r.data.SampleTime = status0Start
	r.data.SampleValid = admissionSampleOK
	r.observePowerState()
	if a := r.packAdmission(); a != nil && admissionSampleOK {
		if a.observeAcquisition(r.index, roundID, acquisition{
			start: status0Start, end: status0End, complete: time.Now(), data: r.data,
		}) {
			r.service.notifyAdmissionReady()
		}
	}

	r.logger.Debug(fmt.Sprintf("Status read on reader %d: serial=%s charge=%d%% state=%s", r.index, r.data.SerialNumber, r.data.Charge, r.data.State))

	r.logger.Info(fmt.Sprintf("Status: state=%s, voltage=%dmV, current=%dmA, charge=%d%%, temp=[%d,%d,%d,%d]°C (%s), soh=%d%%, cycles=%d, sn=%s, fw=%s",
		r.data.State.String(), r.data.Voltage, r.data.Current, r.data.Charge,
		r.data.Temperature[0], r.data.Temperature[1], r.data.Temperature[2], r.data.Temperature[3],
		r.temperatureStateString(), r.data.StateOfHealth, r.data.CycleCount, r.data.SerialNumber, r.data.FwVersion))

	r.sendStatusUpdate()

	return true, len(status1) >= 16
}

// holdEmptyTagData keeps the last frame of this tag session through an empty
// read. With none yet, the pack is published not present in an unknown state.
// Caller holds nfcMu.
func (r *BatteryReader) holdEmptyTagData() {
	if r.sessionFrame {
		return
	}
	unknown := BMSData{Present: true, EmptyOr0Data: r.data.EmptyOr0Data}
	if r.data != unknown {
		r.data = unknown
		r.sendStatusUpdate()
	}
}

func (r *BatteryReader) WriteCommand(cmd fsm.BMSCommand) {
	correctiveOff := cmd == fsm.BMSCmdOff && r.enabled.Load() && r.role.Load() == BatteryRoleActive && !r.isBatteryEmpty()
	_ = r.writeCommand(cmd, correctiveOff)
}

func (r *BatteryReader) WriteOffCommand() error {
	return r.writeCommand(fsm.BMSCmdOff, false)
}

func (r *BatteryReader) writeCommand(cmd fsm.BMSCommand, correctiveOff bool) error {
	// The dial can block for seconds; it must not hold nfcMu meanwhile.
	owned, err := r.takeInhibitor()
	if err != nil {
		r.logInhibitorFailure("Proceeding with NFC write WITHOUT suspend protection", err)
	}
	if owned {
		defer r.releaseInhibitor()
	}

	r.nfcMu.Lock()
	defer r.nfcMu.Unlock()

	// Only start discovery if not already discovered
	if !r.tagsDiscovered {
		if !r.discoverBatteryTag() {
			r.stopDiscovery()
			return fmt.Errorf("battery %d: tag unavailable for command %s", r.index, cmd)
		}
	}

	cmdBytes := make([]byte, 4)
	cmdBytes[0] = byte(cmd)
	cmdBytes[1] = byte(cmd >> 8)
	cmdBytes[2] = byte(cmd >> 16)
	cmdBytes[3] = byte(cmd >> 24)

	// Retry logic for arbiter busy
	const maxRetries = 5
	var lastErr error
	for retry := 0; retry < maxRetries; retry++ {
		// Discovery and retries can outlive stopped/throttle-off evidence.
		// Recheck immediately before each write; denial never becomes OFF.
		if !r.admitCommandPolicy(cmd, time.Now(), correctiveOff) {
			return fmt.Errorf("battery %d: command %s deferred: %s", r.index, cmd, r.lastAdmissionReason)
		}
		err := r.hal.WriteBinary(0x0330, cmdBytes)
		if err == nil {
			if cmd == fsm.BMSCmdOff {
				r.powerSample = BMSData{}
			}
			r.updateLastCmdTime()
			r.commFailureCount = 0
			r.lastSuccessfulComm = time.Now()
			r.noteCommsSuccess()
			// Debug level: each heartbeat cycle sends SEATBOX_CLOSED and ON,
			// and the state-machine transitions logged around this give the
			// same signal (send_closed / send_on_off). Demoting to debug
			// drops ~40% of heartbeat-cycle spam in the journal without
			// losing diagnostics.
			r.logger.Debug(fmt.Sprintf("Sent command: %s", cmd))
			r.stopDiscovery()
			return nil
		}

		lastErr = err

		// Arbiter busy - retry with SelectTag(0)
		if isArbiterBusyError(err) {
			if r.service.debug {
				r.logger.Debug(fmt.Sprintf("Arbiter busy writing command %s, calling SelectTag(0) (retry %d)", cmd, retry))
			}
			if err := r.hal.SelectTag(0); err != nil {
				if isTagDepartedError(err) || isHALError(err) {
					lastErr = err
					break
				}
				r.logger.Warn(fmt.Sprintf("SelectTag failed: %v, continuing retry", err))
			}
			continue
		}

		break
	}

	r.logger.Error(fmt.Sprintf("Failed to write command %s after %d retries: %v", cmd, maxRetries, lastErr))
	r.noteCommsFailure()
	r.handleNFCError(lastErr)
	r.stopDiscovery()
	return lastErr
}

// maxCommsFailureBeforeFault gates BMSFaultBMSCommsError activation so a
// single transient NACK (e.g. arbiter busy) doesn't flip the battery to
// "not present" — especially harmful for inactive-role slots whose next
// heartbeat is 30 minutes away and can't clear a stale fault.
const maxCommsFailureBeforeFault = 3

// noteCommsFailure records a failed read/write cycle. Below threshold,
// the fault stays unset so its 5s set-debounce can't activate. At
// threshold we request the fault normally; any subsequent success
// resets the counter and clears it.
func (r *BatteryReader) noteCommsFailure() {
	r.commsFaultCount++
	if r.commsFaultCount >= maxCommsFailureBeforeFault {
		r.setFault(BMSFaultBMSCommsError, true)
		return
	}
	r.logger.Debug(fmt.Sprintf("Comms failure %d/%d — below fault threshold",
		r.commsFaultCount, maxCommsFailureBeforeFault))
}

// noteCommsSuccess resets the consecutive-failure counter and clears
// any pending or active comms fault.
func (r *BatteryReader) noteCommsSuccess() {
	r.commsFaultCount = 0
	r.setFault(BMSFaultBMSCommsError, false)
}

func (r *BatteryReader) handleNFCError(err error) {
	r.logger.Error(fmt.Sprintf("NFC communication error: %v (type: %T)", err, err))
	r.logger.Warn(fmt.Sprintf("Error type: isHALError=%t, isI2CError=%t, isNCIError=%t, isTransient=%t, isTagDeparted=%t",
		isHALError(err), hal.IsI2CError(err), hal.IsNCIError(err), isTransientError(err), isTagDepartedError(err)))

	// RF deactivation is loss of selection, not proof of physical removal.
	if isTagDepartedError(err) {
		r.tagsDiscovered = false
		r.fsm.SendEvent(fsm.EvTagDeparted)
		return
	}

	if isMultipleTagsError(err) {
		r.logger.Warn("Multiple tags detected - retrying")
		return
	}

	if isHALError(err) {
		r.commFailureCount++
		r.logger.Warn(fmt.Sprintf("Communication failure %d: %v", r.commFailureCount, err))
		// Always send EvReinit - let FSM decide what to do based on current state
		r.fsm.SendEvent(fsm.EvReinit)
	} else {
		r.logger.Debug(fmt.Sprintf("Transient error, retrying: %v", err))
	}
}

// pn7150 v0.1.11 labels notification/credit timeouts as tag departure.
// A missing response is not removal evidence; reinitialize to rediscover it.
func isNFCResponseTimeout(err error) bool {
	var departed *hal.TagDepartedError
	if !errors.As(err, &departed) {
		return false
	}
	message := departed.Error()
	return strings.HasPrefix(message, "timeout waiting for notification 0x") ||
		message == "timeout waiting for response after credit notification"
}

func isTagDepartedError(err error) bool {
	var departed *hal.TagDepartedError
	return errors.As(err, &departed) && !isNFCResponseTimeout(err)
}

func isMultipleTagsError(err error) bool {
	return hal.IsMultipleTagsError(err)
}

func isArbiterBusyError(err error) bool {
	return hal.IsArbiterBusyError(err)
}

func isTransientError(err error) bool {
	return hal.IsTransientError(err)
}

func isHALError(err error) bool {
	return isNFCResponseTimeout(err) || hal.IsHALError(err)
}
