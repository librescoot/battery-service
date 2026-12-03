package battery

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

func NewService(config *ServiceConfig, batteryConfig *BatteryConfiguration, logger *log.Logger, logLevel LogLevel, debugMode bool) (*Service, error) {
	ctx, cancel := context.WithCancel(context.Background())

	s := &Service{
		config:            config,
		batteryConfig:     batteryConfig,
		logger:            slog.New(NewServiceHandler(logger.Writer(), logLevel)),
		stdLogger:         logger,
		ctx:               ctx,
		cancel:            cancel,
		debug:             debugMode,
		readers:           make([]*BatteryReader, len(batteryConfig.Readers)),
		admissionRequests: make(chan struct{}, 1),
		admissionReady:    make(chan struct{}, 1),
	}

	s.redis = redis.NewClient(&redis.Options{
		Addr: fmt.Sprintf("%s:%d", config.RedisServerAddress, config.RedisServerPort),
	})

	if err := s.redis.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("failed to connect to Redis: %v", err)
	}

	var activeReadersCreated bool
	for i, readerConfig := range batteryConfig.Readers {
		if !readerConfig.Enabled {
			s.logger.Info(fmt.Sprintf("Reader %d is disabled in configuration", readerConfig.Index))
			continue
		}

		reader, err := NewBatteryReader(readerConfig.Index, readerConfig.Role, readerConfig.DeviceName, readerConfig.LogLevel, s)
		if err != nil {
			s.logger.Error(fmt.Sprintf("Failed to create reader %d: %v", readerConfig.Index, err))
			continue
		}
		s.readers[i] = reader

		if readerConfig.Role == BatteryRoleActive {
			activeReadersCreated = true
		}
	}

	if !activeReadersCreated {
		return nil, fmt.Errorf("failed to create any active role readers - service cannot function")
	}

	return s, nil
}

func (s *Service) Start() error {
	s.logger.Info("Starting battery service")

	s.loadBoolSetting(s.keepActiveOnSeatboxOpenSettingSpec())
	s.loadUint64Setting(s.maxVoltageDeltaSettingSpec())
	s.config.AuxLowKeepActiveEnterMv.Store(auxLowKeepActiveDefaultEnterMv)
	s.config.AuxLowKeepActiveExitMv.Store(auxLowKeepActiveDefaultExitMv)
	s.loadUint64Setting(s.auxLowKeepActiveEnterSettingSpec())
	s.loadUint64Setting(s.auxLowKeepActiveExitSettingSpec())
	s.loadAdmissionSetting()
	s.loadDualBatterySetting()

	s.loadInitialVehicleState()
	s.recomputeAuxLowKeepActive(false)

	go s.runRedisSubscriber()

	for _, reader := range s.readers {
		if reader != nil {
			if err := reader.Start(); err != nil {
				s.logger.Error(fmt.Sprintf("Failed to start reader %d: %v", reader.index, err))
				continue
			}
		}
	}

	if s.admission != nil {
		go s.runAdmissionPoller()
	}

	s.logger.Info("Battery service started successfully")
	return nil
}

func (s *Service) Stop() {
	s.logger.Info("Stopping battery service")

	s.cancel()
	if s.admission != nil {
		s.admission.stopSampling()
	}

	var wg sync.WaitGroup
	for _, reader := range s.readers {
		if reader != nil {
			wg.Add(1)
			go func(r *BatteryReader) {
				defer wg.Done()
				r.Stop()
			}(reader)
		}
	}

	wg.Wait()

	if s.redis != nil {
		if err := s.redis.Close(); err != nil {
			s.logger.Warn(fmt.Sprintf("Failed to close Redis connection: %v", err))
		}
	}

	s.logger.Info("Battery service stopped")
}

func (s *Service) SetBatteryEnabled(index int, enabled bool) error {
	if index >= len(s.readers) || s.readers[index] == nil {
		return fmt.Errorf("invalid battery index: %d", index)
	}

	s.readers[index].SetEnabled(enabled)
	return nil
}

func (s *Service) runRedisSubscriber() {
	s.logger.Info("Starting Redis subscriber for channels: vehicle(state, seatbox:lock, drive-start-status), settings, aux-battery(voltage)")

	pubsub := s.redis.Subscribe(s.ctx,
		"vehicle",
		"settings",
		"aux-battery",
	)
	defer pubsub.Close()

	_, err := pubsub.Receive(s.ctx)
	if err != nil {
		s.logger.Error(fmt.Sprintf("Failed to establish Redis subscription: %v", err))
		s.stdLogger.Fatal("Redis connection failed, exiting to allow systemd restart")
	}
	s.logger.Info("Redis subscription established successfully")
	s.handleDriveStartStatusMessage()

	ch := pubsub.Channel()
	s.logger.Debug("Listening for Redis messages...")

	for {
		select {
		case msg := <-ch:
			if msg == nil {
				s.logger.Error("Redis channel closed unexpectedly")
				s.stdLogger.Fatal("Redis connection lost, exiting to allow systemd restart")
			}
			s.logger.Debug(fmt.Sprintf("Received Redis message: channel=%s, payload=%s", msg.Channel, msg.Payload))

			switch msg.Channel {
			case "vehicle":
				switch msg.Payload {
				case "state":
					s.handleVehicleStateMessage()
				case "seatbox:lock":
					s.handleSeatboxUpdate()
				case "drive-start-status":
					s.handleDriveStartStatusMessage()
				}
			case "settings":
				switch msg.Payload {
				case "scooter.battery-keep-active-on-seatbox-open":
					s.reloadBoolSetting(s.keepActiveOnSeatboxOpenSettingSpec())
				case "scooter.max-voltage-delta":
					s.reloadUint64Setting(s.maxVoltageDeltaSettingSpec())
				case "scooter.battery-aux-low-keep-active-enter-mv":
					s.reloadUint64Setting(s.auxLowKeepActiveEnterSettingSpec())
				case "scooter.battery-aux-low-keep-active-exit-mv":
					s.reloadUint64Setting(s.auxLowKeepActiveExitSettingSpec())
				case "scooter.dual-battery":
					s.handleDualBatterySettingChange()
				}
			case "aux-battery":
				if msg.Payload == "voltage" {
					s.recomputeAuxLowKeepActive(true)
				}
			default:
				s.logger.Warn(fmt.Sprintf("Unknown Redis channel: %s", msg.Channel))
			}

		case <-s.ctx.Done():
			s.logger.Info("Redis subscriber context cancelled")
			return
		}
	}
}

// loadInitialVehicleState reads the vehicle state and seatbox lock from Redis
// before the readers start, so each reader's init completes against real
// values instead of the 5-second timeout fallback. A missing vehicle state
// stays unknown, which blocks only second-pack admission. A missing seatbox key
// defaults to closed (the resting state), so a reader waking up between
// vehicle-service publishes doesn't take the "seatbox open" path and walk a
// running pack through StateSendOff/StateSendOpened instead of heartbeat.
func (s *Service) loadInitialVehicleState() {
	vehicleState := VehicleStateUnknown
	if raw, err := s.redis.HGet(s.ctx, "vehicle", "state").Result(); err == nil {
		vehicleState = VehicleState(raw)
	} else if err != redis.Nil {
		s.logger.Warn(fmt.Sprintf("Failed to read initial vehicle state: %v", err))
	}
	s.vehicleState = vehicleState
	if s.admission != nil {
		s.admission.setVehicle(vehicleState)
	}
	if vehicleState == VehicleStateUnknown {
		s.logger.Info("Initial vehicle state: unknown")
	} else {
		s.logger.Info(fmt.Sprintf("Initial vehicle state: %s", vehicleState))
	}

	// Default to closed (true) when the key is missing, matching the reader's
	// own 5-second timeout fallback and the resting state. Defaulting to open
	// would walk a previously-running pack through SendOff on a boot race.
	seatboxClosed := true
	if raw, err := s.redis.HGet(s.ctx, "vehicle", "seatbox:lock").Result(); err == nil {
		seatboxClosed = (raw == "closed")
	} else if err != redis.Nil {
		s.logger.Warn(fmt.Sprintf("Failed to read initial seatbox lock state: %v", err))
	}
	if s.admission != nil {
		s.admission.setSeatbox(seatboxClosed)
	}
	s.logger.Info(fmt.Sprintf("Initial seatbox lock: closed=%t", seatboxClosed))

	for _, reader := range s.readers {
		if reader != nil {
			if vehicleState != VehicleStateUnknown {
				reader.SendVehicleStateChange(vehicleState)
			}
			reader.SendSeatboxLockChange(seatboxClosed)
		}
	}
}

func (s *Service) handleVehicleStateMessage() {
	vehicleState, err := s.redis.HGet(s.ctx, "vehicle", "state").Result()
	if err == redis.Nil {
		// Readers keep their last state; only admission treats the vehicle as
		// unknown until the next report.
		s.logger.Error("Vehicle state missing")
		s.vehicleState = VehicleStateUnknown
		if s.admission != nil {
			s.admission.setVehicle(VehicleStateUnknown)
		}
		return
	}
	if err != nil {
		// A failed read says nothing about the vehicle; dropping a known
		// ready-to-drive here would stall a paused handover's keepalives.
		s.logger.Error(fmt.Sprintf("Failed to fetch vehicle state, keeping %q: %v", s.vehicleState, err))
		return
	}

	newState := VehicleState(vehicleState)
	s.logger.Info(fmt.Sprintf("Vehicle state changed: %s", newState))

	s.vehicleState = newState
	if s.admission != nil {
		s.admission.setVehicle(newState)
	}

	for _, reader := range s.readers {
		if reader != nil {
			reader.SendVehicleStateChange(newState)
		}
	}
}

func (s *Service) handleSeatboxUpdate() {
	seatboxLock, err := s.redis.HGet(s.ctx, "vehicle", "seatbox:lock").Result()
	if err != nil {
		s.logger.Error(fmt.Sprintf("Failed to fetch seatbox lock state: %v", err))
		return
	}

	closed := (seatboxLock == "closed")
	if s.admission != nil {
		s.admission.setSeatbox(closed)
	}
	s.logger.Info(fmt.Sprintf("Seatbox lock changed: %s (closed=%t)", seatboxLock, closed))

	for _, reader := range s.readers {
		if reader != nil {
			reader.SendSeatboxLockChange(closed)
		}
	}
}

// ----- Hot-reloaded settings plumbing -----

// redisBoolSetting describes a bool Redis setting that can be loaded at
// startup and hot-reloaded from a Redis "settings" pub/sub notification.
type redisBoolSetting struct {
	key      string
	target   *atomic.Bool
	onChange func(oldValue, newValue bool) // optional; called on reload only
}

// redisUint64Setting is the uint64-valued counterpart to redisBoolSetting.
// valueSuffix is appended to the value when logging, e.g. " mV".
type redisUint64Setting struct {
	key         string
	target      *atomic.Uint64
	valueSuffix string
	onChange    func(oldValue, newValue uint64)
}

func parseBoolSetting(raw string) (bool, bool) {
	switch raw {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

func (s *Service) loadBoolSetting(spec redisBoolSetting) {
	raw, err := s.redis.HGet(s.ctx, "settings", spec.key).Result()
	if err != nil {
		if err != redis.Nil {
			s.logger.Warn(fmt.Sprintf("Failed to load %s setting: %v", spec.key, err))
		}
		return
	}
	value, ok := parseBoolSetting(raw)
	if !ok {
		s.logger.Warn(fmt.Sprintf("Invalid %s value: %q (must be 'true' or 'false')", spec.key, raw))
		return
	}
	spec.target.Store(value)
	s.logger.Info(fmt.Sprintf("Loaded %s setting: %t", spec.key, value))
}

func (s *Service) reloadBoolSetting(spec redisBoolSetting) {
	raw, err := s.redis.HGet(s.ctx, "settings", spec.key).Result()
	if err != nil {
		s.logger.Error(fmt.Sprintf("Failed to fetch %s setting: %v", spec.key, err))
		return
	}
	value, ok := parseBoolSetting(raw)
	if !ok {
		s.logger.Warn(fmt.Sprintf("Invalid %s value: %q (must be 'true' or 'false')", spec.key, raw))
		return
	}
	oldValue := spec.target.Swap(value)
	if oldValue == value {
		return
	}
	s.logger.Info(fmt.Sprintf("%s setting changed: %t -> %t", spec.key, oldValue, value))
	if spec.onChange != nil {
		spec.onChange(oldValue, value)
	}
}

func formatValueSuffix(suffix string) string {
	if suffix == "" {
		return ""
	}
	return " " + suffix
}

func (s *Service) loadUint64Setting(spec redisUint64Setting) {
	raw, err := s.redis.HGet(s.ctx, "settings", spec.key).Result()
	if err != nil {
		if err != redis.Nil {
			s.logger.Warn(fmt.Sprintf("Failed to load %s setting: %v", spec.key, err))
		}
		return
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		s.logger.Warn(fmt.Sprintf("Invalid %s value: %q (must be a non-negative integer)", spec.key, raw))
		return
	}
	spec.target.Store(value)
	s.logger.Info(fmt.Sprintf("Loaded %s setting: %d%s", spec.key, value, formatValueSuffix(spec.valueSuffix)))
}

func (s *Service) reloadUint64Setting(spec redisUint64Setting) {
	raw, err := s.redis.HGet(s.ctx, "settings", spec.key).Result()
	if err != nil {
		s.logger.Error(fmt.Sprintf("Failed to fetch %s setting: %v", spec.key, err))
		return
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		s.logger.Warn(fmt.Sprintf("Invalid %s value: %q (must be a non-negative integer)", spec.key, raw))
		return
	}
	oldValue := spec.target.Swap(value)
	if oldValue == value {
		return
	}
	suffix := formatValueSuffix(spec.valueSuffix)
	s.logger.Info(fmt.Sprintf("%s setting changed: %d%s -> %d%s", spec.key, oldValue, suffix, value, suffix))
	if spec.onChange != nil {
		spec.onChange(oldValue, value)
	}
}

// ----- Setting specs -----

// Keep-active changes are applied by the reader loop so enabled is updated
// before the FSM restarts, and an unchanged effective policy keeps cycling.
func (s *Service) keepActiveOnSeatboxOpenSettingSpec() redisBoolSetting {
	return redisBoolSetting{
		key:    "scooter.battery-keep-active-on-seatbox-open",
		target: &s.config.KeepActiveOnSeatboxOpen,
		onChange: func(_, _ bool) {
			s.refreshKeepActiveReaders()
		},
	}
}

func (s *Service) refreshKeepActiveReaders() {
	for _, reader := range s.readers {
		if reader != nil && reader.role.Load() == BatteryRoleActive {
			select {
			case reader.keepActiveChan <- struct{}{}:
			default:
			}
		}
	}
}

func (s *Service) maxVoltageDeltaSettingSpec() redisUint64Setting {
	return redisUint64Setting{
		key:         "scooter.max-voltage-delta",
		target:      &s.config.MaxVoltageDelta,
		valueSuffix: "mV",
	}
}

// Default Schmitt-trigger thresholds for the aux-low keep-active override.
// Enter at <11.5V, exit at >=12.0V; the exit threshold matches the existing
// "warning" boundary in lsc/internal/format/units.go (12000 mV).
const (
	auxLowKeepActiveDefaultEnterMv uint64 = 11500
	auxLowKeepActiveDefaultExitMv  uint64 = 12000
)

func (s *Service) auxLowKeepActiveEnterSettingSpec() redisUint64Setting {
	return redisUint64Setting{
		key:         "scooter.battery-aux-low-keep-active-enter-mv",
		target:      &s.config.AuxLowKeepActiveEnterMv,
		valueSuffix: "mV",
		onChange: func(_, _ uint64) {
			s.recomputeAuxLowKeepActive(true)
		},
	}
}

func (s *Service) auxLowKeepActiveExitSettingSpec() redisUint64Setting {
	return redisUint64Setting{
		key:         "scooter.battery-aux-low-keep-active-exit-mv",
		target:      &s.config.AuxLowKeepActiveExitMv,
		valueSuffix: "mV",
		onChange: func(_, _ uint64) {
			s.recomputeAuxLowKeepActive(true)
		},
	}
}

// auxLowKeepActiveLatch returns the latched override state for a valid aux
// reading of mv millivolts. haveHistory is false until the first reading has
// been applied since start, when there is no previous latch to resume: that
// first reading is judged against exit, so a boot that cannot see the previous
// latch errs toward keeping the pack awake instead of dropping the override
// across the Enter..Exit band. Later readings follow the usual hysteresis.
func auxLowKeepActiveLatch(was, haveHistory bool, mv, enter, exit uint64) bool {
	if was || !haveHistory {
		return mv < exit
	}
	return mv < enter
}

// recomputeAuxLowKeepActive reads the current aux battery voltage and updates
// the AuxLowKeepActive override using a Schmitt-trigger over the configured
// enter/exit thresholds. The first reading applied since start is judged by
// auxLowKeepActiveLatch; the latch is not persisted, so that reading is what
// establishes it. State changes notify active readers to reapply the effective
// policy, just like a user setting change. allowRestart=false suppresses that
// notification on startup, before readers have started.
func (s *Service) recomputeAuxLowKeepActive(allowRestart bool) {
	raw, err := s.redis.HGet(s.ctx, "aux-battery", "voltage").Result()
	if err != nil {
		if err == redis.Nil {
			s.logger.Warn("aux-low keep-active: no aux-battery voltage yet, override stays off until the first reading")
		} else {
			s.logger.Warn(fmt.Sprintf("aux-low keep-active: failed to read aux-battery voltage: %v", err))
		}
		return
	}
	mv, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		s.logger.Warn(fmt.Sprintf("aux-low keep-active: invalid aux-battery voltage %q: %v", raw, err))
		return
	}

	enter := s.config.AuxLowKeepActiveEnterMv.Load()
	exit := s.config.AuxLowKeepActiveExitMv.Load()
	if exit <= enter {
		s.logger.Warn(fmt.Sprintf("aux-low keep-active: exit threshold (%d mV) must be greater than enter (%d mV); using values as-is", exit, enter))
	}

	was := s.config.AuxLowKeepActive.Load()
	haveHistory := s.config.AuxLowKeepActiveEvaluated.Swap(true)
	engaged := auxLowKeepActiveLatch(was, haveHistory, mv, enter, exit)
	if engaged == was && haveHistory {
		return
	}
	s.config.AuxLowKeepActive.Store(engaged)
	if engaged {
		s.logger.Info(fmt.Sprintf("aux-low keep-active engaged (mv=%d enter=%d exit=%d first=%t)", mv, enter, exit, !haveHistory))
	} else {
		s.logger.Info(fmt.Sprintf("aux-low keep-active disengaged (mv=%d enter=%d exit=%d first=%t)", mv, enter, exit, !haveHistory))
	}
	if engaged != was && allowRestart {
		s.refreshKeepActiveReaders()
	}
}

// Admission mode is fixed before readers start. Changing the policy while a
// pack may be supplying power would discard command reservations.
func (s *Service) loadAdmissionSetting() {
	s.admission = newPackAdmission(s.batteryConfig)
	s.admission.conservative = false
	s.admission.maxDelta = s.config.MaxVoltageDelta.Load
	s.admission.sampling.enabled = true
	const key = "experimental.battery.dual-pack-admission"
	raw, err := s.redis.HGet(s.ctx, "settings", key).Result()
	if err != nil {
		if err != redis.Nil {
			s.logger.Warn("Failed to load experimental admission setting", "error", err)
		}
		return
	}
	enabled, valid := parseBoolSetting(raw)
	if !valid {
		s.logger.Warn("Invalid experimental admission setting", "value", raw)
		return
	}
	s.admission.conservative = enabled
	s.logger.Info(fmt.Sprintf("Slot-independent activation guard enabled; conservative qualification=%t", enabled))
}

func (s *Service) runAdmissionPoller() {
	ticker := time.NewTicker(admissionPollInterval)
	defer ticker.Stop()
	s.runAdmissionRequests(ticker.C)
}

func (s *Service) runAdmissionRequests(ticks <-chan time.Time) {
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticks:
			s.pollAdmission(false)
		case <-s.admissionRequests:
			if s.driveStartDemandActive() {
				s.pollAdmission(true)
			}
		case <-s.admissionReady:
			if s.driveStartDemandActive() {
				s.pollAdmission(true)
			}
		}
	}
}

func (s *Service) logSamplingReport(report samplingReport) {
	if report.id == 0 {
		return
	}
	// ServiceHandler renders message text only, not structured attributes.
	s.logger.Debug(fmt.Sprintf("Paired status round: round=%d result=%q skew=%s status0_duration=%v frame_duration=%v",
		report.id, report.reason, report.skew, report.status0, report.frame))
}

func (s *Service) loadDualBatterySetting() {
	setting, err := s.redis.HGet(s.ctx, "settings", "scooter.dual-battery").Result()
	if err != nil {
		if err != redis.Nil {
			s.logger.Warn(fmt.Sprintf("Failed to load scooter.dual-battery setting: %v", err))
		}
		return
	}

	if setting != "true" && setting != "false" {
		s.logger.Warn(fmt.Sprintf("Invalid scooter.dual-battery value: %q (must be 'true' or 'false')", setting))
		return
	}

	dualBattery := (setting == "true")

	// Update battery 1 role based on setting
	if len(s.batteryConfig.Readers) > 1 {
		newRole := BatteryRoleInactive
		if dualBattery {
			newRole = BatteryRoleActive

		}
		s.batteryConfig.Readers[1].Role = newRole
		if s.admission != nil {
			s.admission.setRole(1, s.batteryConfig.Readers[1].Enabled && newRole == BatteryRoleActive)
		}

		if len(s.readers) > 1 && s.readers[1] != nil {
			s.readers[1].SetRole(newRole, newRole == BatteryRoleActive)
		}

		s.logger.Info(fmt.Sprintf("Loaded scooter.dual-battery setting: %t (battery 1 role: %v)", dualBattery, newRole))
	}
}

func (s *Service) handleDualBatterySettingChange() {
	setting, err := s.redis.HGet(s.ctx, "settings", "scooter.dual-battery").Result()
	if err != nil {
		s.logger.Error(fmt.Sprintf("Failed to fetch scooter.dual-battery setting: %v", err))
		return
	}

	if setting != "true" && setting != "false" {
		s.logger.Warn(fmt.Sprintf("Invalid scooter.dual-battery value: %q (must be 'true' or 'false')", setting))
		return
	}

	dualBattery := (setting == "true")

	// Check if battery 1 exists
	if len(s.readers) <= 1 || s.readers[1] == nil {
		s.logger.Warn("Battery 1 reader not available, cannot change dual-battery setting")
		return
	}

	reader := s.readers[1]
	oldRole := s.batteryConfig.Readers[1].Role
	newRole := BatteryRoleInactive
	if dualBattery {
		newRole = BatteryRoleActive
	}

	if oldRole == newRole {
		s.logger.Debug(fmt.Sprintf("Battery dual-battery setting unchanged: %t (role: %v)", dualBattery, newRole))
		return
	}

	if s.admission != nil {
		s.admission.setRole(1, s.batteryConfig.Readers[1].Enabled && newRole == BatteryRoleActive)
	}

	s.batteryConfig.Readers[1].Role = newRole

	s.logger.Info(fmt.Sprintf("Scooter dual-battery setting changed: %v -> %v", oldRole, newRole))

	// Inactive batteries are always disabled; active ones follow the seatbox
	// unless kept active. The reader restarts its cycle to apply the change.
	enabled := false
	if newRole == BatteryRoleActive {
		enabled = reader.GetEnabled()
		if s.config.EffectiveKeepActiveOnSeatboxOpen() {
			enabled = true
		} else if seatboxLock, err := s.redis.HGet(s.ctx, "vehicle", "seatbox:lock").Result(); err == nil {
			enabled = seatboxLock == "closed"
		}
	}
	reader.SetRole(newRole, enabled)
}
