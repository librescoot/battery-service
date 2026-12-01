package battery

import (
	"errors"
	"fmt"
	"time"
)

// inhibitorRetryCooldown spaces acquisition attempts after a failure, so an
// unreachable pm-service costs one dial per cooldown instead of one per NFC
// write. Writes in the meantime proceed without suspend protection.
const inhibitorRetryCooldown = 30 * time.Second

var errInhibitorCooldown = errors.New("suspend inhibitor unavailable, retry pending")

// takeInhibitor reports whether this call acquired the inhibitor. Only the
// acquirer releases it, so a cycle-level holder keeps it across its writes.
func (r *BatteryReader) takeInhibitor() (owned bool, err error) {
	if r.suspendInhibitor != nil && r.suspendInhibitor.IsActive() {
		return false, nil
	}
	if !r.inhibitorFailedAt.IsZero() && time.Since(r.inhibitorFailedAt) < inhibitorRetryCooldown {
		return false, errInhibitorCooldown
	}
	inhibitor, err := NewSuspendInhibitor(
		"BATTERY_NFC_TRANSACTION_INHIBITOR",
		"NFC_TRANSACTION",
		"block",
	)
	if err != nil {
		r.inhibitorFailedAt = time.Now()
		return false, err
	}
	r.inhibitorFailedAt = time.Time{}
	r.suspendInhibitor = inhibitor
	r.logger.Debug("Inhibitor acquired")
	return true, nil
}

func (r *BatteryReader) releaseInhibitor() {
	if r.suspendInhibitor == nil {
		return
	}

	r.logger.Debug("Releasing inhibitor")

	if err := r.suspendInhibitor.Release(); err != nil {
		r.logger.Warn(fmt.Sprintf("Failed to release inhibitor: %v", err))
	}

	r.suspendInhibitor = nil
}

func (r *BatteryReader) clearHeartbeatTimer() {
	if r.heartbeatTimer != nil {
		r.heartbeatTimer.Stop()
		r.heartbeatTimer = nil
	}
	r.heartbeatRunning = false
}
