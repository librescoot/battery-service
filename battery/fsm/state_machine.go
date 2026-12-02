package fsm

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/librescoot/librefsm"
)

// Timing constants
const (
	timeCmd           = 400 * time.Millisecond
	timeReinit        = 2 * time.Second
	timeDeparture     = 500 * time.Millisecond
	timeCheckReader   = 10 * time.Second
	timeCheckPresence = 5 * time.Second

	// Poll backoff bounds for check_presence recovery: start short (tag
	// mirror typically clears within tens of ms) and cap well below
	// timeCheckPresence so we get multiple attempts in the window.
	checkPresencePollMin = 100 * time.Millisecond
	checkPresencePollMax = 800 * time.Millisecond
	// Note: Heartbeat interval is dynamic - see GetHeartbeatInterval()
	// Active batteries: 40s (configurable via --heartbeat-timeout)
	// Inactive batteries and resting known-bad packs: 30min (configurable via --off-update-time)
	timeMaintPollInterval = 30 * time.Minute
)

// maxConsecutiveReadFailures is the number of back-to-back status read
// failures tolerated in the heartbeat cycle before falling back to a full
// presence-check restart. A single arbiter-busy NACK is absorbed so the
// heartbeat can resend ON on the next cycle and keep the BMS active.
const maxConsecutiveReadFailures = 3

// offConfirmTimeout bounds StateReadOffStatus. The state derives its result
// synchronously in OnEnter and then sends one event; if that single send were
// ever dropped (full event queue) the OFF loop would otherwise stall with no
// timer. Reads are expected to finish well under this bound: if one outlives
// it, the queued retry wins and the result is discarded, costing one redundant
// OFF write rather than misapplying anything. The timer is cancelled when the
// state exits.
//
// Overridden by sequential tests only; it is read once when the definition is
// built, so parallel tests must not change it.
var offConfirmTimeout = 3 * time.Second

// OffState is the result of a fresh status read during OFF confirmation.
type OffState int

const (
	OffStateUnknown OffState = iota
	OffStateActive
	OffStateInactive
)

// BatteryActions is the interface for battery hardware operations
type BatteryActions interface {
	TakeInhibitor()
	ReleaseInhibitor()
	StartDiscovery() error
	StopDiscovery()
	SelectTag()
	PollForTagArrival(context.Context) bool
	FinishDiscovery()
	Initialize() error
	Deinitialize()
	ReadStatus() error
	ReadFreshOffState() (OffState, error)
	SendCheckPresenceReady()
	WriteCommand(cmd BMSCommand)
	WriteOffCommand() error
	GetEnabled() bool
	ShouldSendOn() bool
	GetSeatboxLockClosed() bool
	GetVehicleActive() bool
	CheckStateCorrect() bool
	GetRemainingCmdTime() time.Duration
	GetOpenedTime(justInserted, justOpened bool) time.Duration
	GetInsertedTime(justInserted bool) time.Duration
	GetHeartbeatInterval() time.Duration
	IsInactive() bool
	ZeroRetryCounters()
	StopHeartbeatTimer()
	ShouldKeepActiveOnSeatboxOpen() bool
	StartHeartbeatTimer()
	ClearHeartbeatTimer()
	// HeartbeatGeneration identifies the running heartbeat timer; its fire
	// carries the value as payload.
	HeartbeatGeneration() uint64
	StopTimerIfBatteryEmpty()
	// RefreshHeartbeatInterval re-times the running heartbeat when the
	// cycle's status read changed the slot's cadence.
	RefreshHeartbeatInterval()
	IsRoleInactive() bool
}

// fsmData holds the FSM-specific state
type fsmData struct {
	actions                 BatteryActions
	log                     *slog.Logger
	ctx                     context.Context // FSM context for cancellation
	justInserted            bool
	justOpened              bool
	latchedSeatboxClosed    bool
	tagAbsentCancel         context.CancelFunc
	checkPresenceCancel     context.CancelFunc
	consecutiveReadFailures int
	tagPresent              atomic.Bool
	admissionPollPending    atomic.Bool
}

// StateMachine wraps librefsm.Machine to provide the same interface as before
type StateMachine struct {
	machine *librefsm.Machine
	data    *fsmData
	log     *slog.Logger
}

// New creates a new StateMachine
func New(actions BatteryActions, log *slog.Logger) *StateMachine {
	data := &fsmData{
		actions: actions,
		log:     log,
	}

	def := buildDefinition(data)

	machine, err := def.Build(
		librefsm.WithData(data),
		librefsm.WithLogger(log),
		librefsm.WithStateChangeCallback(func(from, to librefsm.StateID) {
			log.Info("State Transition", "from", from, "to", to)
		}),
	)
	if err != nil {
		log.Error("Failed to build FSM", "error", err)
		return nil
	}

	return &StateMachine{
		machine: machine,
		data:    data,
		log:     log,
	}
}

// Start enters the initial state synchronously and spawns the event loop.
// When Start returns nil, State() is guaranteed to be StateInit, so callers
// can rely on that invariant without racing the FSM goroutine. A background
// goroutine waits on ctx and stops the machine when the context is cancelled.
func (sm *StateMachine) Start(ctx context.Context) error {
	sm.log.Info("state machine started", "initial_state", StateInit)

	// Store context in fsmData so state handlers can use it for cancellation.
	sm.data.ctx = ctx

	if err := sm.machine.Start(ctx); err != nil {
		sm.log.Error("Failed to start FSM", "error", err)
		return err
	}

	go func() {
		<-ctx.Done()
		if err := sm.machine.Stop(); err != nil {
			sm.log.Error("Failed to stop FSM", "error", err)
		}
		sm.log.Info("state machine stopping")
	}()

	return nil
}

// SendEvent sends an event to the FSM
func (sm *StateMachine) SendEvent(id librefsm.EventID) {
	if id == EvAdmissionPoll {
		// Send is best-effort: a full queue must not suppress later prompts.
		sm.data.admissionPollPending.Store(true)
	}
	sm.machine.Send(librefsm.Event{ID: id})
}

// SendEventPayload sends an event carrying a payload to the FSM.
func (sm *StateMachine) SendEventPayload(id librefsm.EventID, payload any) {
	sm.machine.Send(librefsm.Event{ID: id, Payload: payload})
}

// currentHeartbeat reports whether a heartbeat timeout came from the running
// timer. A fire that was already queued when the timer was stopped or
// restarted carries an older generation.
func currentHeartbeat(c *librefsm.Context) bool {
	d := c.Data.(*fsmData)
	gen, ok := c.Event.Payload.(uint64)
	if !ok || gen != d.actions.HeartbeatGeneration() {
		d.log.Debug("ignoring stale heartbeat timeout", "generation", c.Event.Payload)
		return false
	}
	return true
}

// State returns the current state
func (sm *StateMachine) State() State {
	return sm.machine.CurrentState()
}

// IsInState checks if the FSM is in the given state or any of its children
func (sm *StateMachine) IsInState(id State) bool {
	// Fault callbacks query presence while holding the fault mutex. They
	// must not wait for an FSM action that may need that same mutex.
	if id == StateTagPresent {
		return sm.data.tagPresent.Load()
	}
	return sm.machine.IsInState(id)
}

// readStatusAction reads status on the FSM event loop after command settling.
// Timer callbacks only enqueue events; NFC work must not race transitions.
// A single transient failure (e.g. NTAG arbiter busy) is absorbed: the
// natural timer transition continues with last-known state, and the next
// heartbeat cycle resends ON and retries the read. Only after
// maxConsecutiveReadFailures back-to-back misses do we fall back to
// EvRestart, which re-enters cond_check_presence for a full recovery.
func readStatusAction(c *librefsm.Context) error {
	d := c.Data.(*fsmData)
	err := d.actions.ReadStatus()
	if err == nil {
		d.consecutiveReadFailures = 0
		return nil
	}
	d.consecutiveReadFailures++
	if d.consecutiveReadFailures >= maxConsecutiveReadFailures {
		d.log.Warn("status read failed repeatedly, restarting",
			"error", err, "failures", d.consecutiveReadFailures)
		d.consecutiveReadFailures = 0
		c.Send(librefsm.Event{ID: EvRestart})
		return nil
	}
	d.log.Debug("status read failed, will retry on next heartbeat",
		"error", err, "failures", d.consecutiveReadFailures)
	return nil
}

// markJustInsertedAction sets justInserted on any EvTagArrived transition
// into StateTagPresent, so StateCondJustInserted reflects the real insertion
// state and not just a sticky FSM-lifetime flag from first startup.
func markJustInsertedAction(c *librefsm.Context) error {
	d := c.Data.(*fsmData)
	d.justInserted = true
	return nil
}

// buildDefinition creates the librefsm definition for the battery FSM
func buildDefinition(data *fsmData) *librefsm.Definition {
	return librefsm.NewDefinition().
		// ================================================================
		// Root-level states
		// ================================================================

		// Init state - just sends init complete event
		State(StateInit,
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				// Don't auto-send init complete - reader.go controls this
				return nil
			}),
		).

		// NFC Reader Off - deinitialize and wait for reinit
		State(StateNFCReaderOff,
			librefsm.WithTimeout(timeReinit, EvReinit),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.actions.Deinitialize()
				return nil
			}),
		).

		// NFC Reader On - parent for discovery and tag present states
		State(StateNFCReaderOn,
			librefsm.WithDefaultChild(StateDiscoverTag),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				if err := d.actions.Initialize(); err != nil {
					d.log.Error("failed to initialize NFC", "error", err)
					c.Send(librefsm.Event{ID: EvReinit})
				}
				return nil
			}),
		).

		// ================================================================
		// Discovery states (children of NFCReaderOn)
		// ================================================================

		// Discover Tag - parent for wait arrival and tag absent
		State(StateDiscoverTag,
			librefsm.WithParent(StateNFCReaderOn),
			librefsm.WithDefaultChild(StateWaitArrival),
		).

		// Wait Arrival - polling for tag with departure timeout
		State(StateWaitArrival,
			librefsm.WithParent(StateDiscoverTag),
			librefsm.WithTimeout(timeDeparture, EvDepartureTimeout),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.actions.TakeInhibitor()
				if err := d.actions.StartDiscovery(); err != nil {
					d.log.Warn("failed to start discovery in wait_arrival", "error", err)
				}
				return nil
			}),
			librefsm.WithOnExit(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.actions.ReleaseInhibitor()
				return nil
			}),
		).

		// Tag Absent - tag was present but now gone, poll for return
		// Restart and departure are blocked here: as self-transitions they would
		// re-run OnEnter without OnExit, start a second poller and push the
		// watchdog back.
		State(StateTagAbsent,
			librefsm.WithParent(StateDiscoverTag),
			librefsm.WithTimeout(timeCheckReader, EvCheckReaderTimeout),
			librefsm.WithBlockedEvents(EvRestart, EvTagDeparted),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				if d.tagAbsentCancel != nil {
					d.tagAbsentCancel()
					d.tagAbsentCancel = nil
				}
				if err := d.actions.StartDiscovery(); err != nil {
					d.log.Error("failed to start discovery", "error", err)
					c.Send(librefsm.Event{ID: EvReinit})
					return nil
				}

				// Start polling goroutine for tag arrivals
				// Derive from FSM context so goroutine stops when FSM stops
				pollCtx, cancel := context.WithCancel(d.ctx)
				d.tagAbsentCancel = cancel

				go func() {
					ticker := time.NewTicker(100 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {
						case <-pollCtx.Done():
							return
						case <-ticker.C:
							if !d.actions.PollForTagArrival(pollCtx) {
								return
							}
						}
					}
				}()

				return nil
			}),
			librefsm.WithOnExit(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				// Cancel polling goroutine
				if d.tagAbsentCancel != nil {
					d.tagAbsentCancel()
					d.tagAbsentCancel = nil
				}
				d.actions.ReleaseInhibitor()
				return nil
			}),
		).

		// ================================================================
		// Tag Present states (children of NFCReaderOn)
		// ================================================================

		// Tag Present - parent for all tag communication states
		// A late arrival from the discovery poller must not drop a present tag
		// back into discovery.
		State(StateTagPresent,
			librefsm.WithParent(StateNFCReaderOn),
			librefsm.WithDefaultChild(StateCondCheckPresence),
			librefsm.WithBlockedEvents(EvTagArrived),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				c.Data.(*fsmData).tagPresent.Store(true)
				return nil
			}),
			librefsm.WithOnExit(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.tagPresent.Store(false)
				d.admissionPollPending.Store(false)
				return nil
			}),
		).

		// Condition: Check Presence - decides if tag read succeeded
		ConditionState(StateCondCheckPresence,
			func(c *librefsm.Context) librefsm.StateID {
				d := c.Data.(*fsmData)
				d.actions.TakeInhibitor()
				d.actions.ZeroRetryCounters()
				if d.actions.ReadStatus() == nil {
					d.consecutiveReadFailures = 0
					return StateWaitLastCmd
				}
				return StateCheckPresence
			},
			librefsm.WithParent(StateTagPresent),
			librefsm.WithOnExit(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.actions.ReleaseInhibitor()
				return nil
			}),
		).

		// Check Presence - send inserted command, then poll ReadStatus with
		// exponential backoff. Exits early via EvCheckPresenceReady on the
		// first successful read, or at timeCheckPresence via EvCheckPresenceTimeout.
		// Restart is blocked while presence is already being verified.
		State(StateCheckPresence,
			librefsm.WithParent(StateTagPresent),
			librefsm.WithTimeout(timeCheckPresence, EvCheckPresenceTimeout),
			librefsm.WithBlockedEvents(EvRestart),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				if d.checkPresenceCancel != nil {
					d.checkPresenceCancel()
					d.checkPresenceCancel = nil
				}
				d.log.Info("entering check_presence",
					"timeout", timeCheckPresence,
					"poll_min", checkPresencePollMin,
					"poll_max", checkPresencePollMax)
				d.actions.WriteCommand(BMSCmdInsertedInScooter)

				pollCtx, cancel := context.WithCancel(d.ctx)
				d.checkPresenceCancel = cancel

				go func() {
					backoff := checkPresencePollMin
					attempt := 0
					for {
						select {
						case <-pollCtx.Done():
							return
						case <-time.After(backoff):
						}
						attempt++
						if err := d.actions.ReadStatus(); err == nil {
							d.log.Info("check_presence recovered",
								"attempt", attempt, "backoff", backoff)
							d.actions.SendCheckPresenceReady()
							return
						} else {
							d.log.Debug("check_presence poll failed",
								"attempt", attempt, "backoff", backoff, "error", err)
						}
						backoff *= 2
						if backoff > checkPresencePollMax {
							backoff = checkPresencePollMax
						}
					}
				}()
				return nil
			}),
			librefsm.WithOnExit(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				if d.checkPresenceCancel != nil {
					d.checkPresenceCancel()
					d.checkPresenceCancel = nil
				}
				d.log.Info("exiting check_presence")
				return nil
			}),
		).

		// Wait Last Cmd - wait for remaining command time
		State(StateWaitLastCmd,
			librefsm.WithParent(StateTagPresent),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.actions.ClearHeartbeatTimer()
				remaining := d.actions.GetRemainingCmdTime()
				c.StartTimer("last_cmd", remaining, librefsm.Event{ID: EvLastCmdTimeout})
				return nil
			}),
		).

		// Condition: Seatbox Lock - check seatbox state
		ConditionState(StateCondSeatboxLock,
			func(c *librefsm.Context) librefsm.StateID {
				d := c.Data.(*fsmData)
				if d.latchedSeatboxClosed {
					d.justInserted = false
					return StateHeartbeat
				}
				return StateCondJustInserted
			},
			librefsm.WithParent(StateTagPresent),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.latchedSeatboxClosed = d.actions.GetSeatboxLockClosed()
				if !d.latchedSeatboxClosed {
					d.actions.ReleaseInhibitor()
				}
				return nil
			}),
		).

		// ================================================================
		// Heartbeat states (children of TagPresent)
		// ================================================================

		// Heartbeat - parent for heartbeat action states
		State(StateHeartbeat,
			librefsm.WithParent(StateTagPresent),
			librefsm.WithDefaultChild(StateHeartbeatActions),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.actions.StartHeartbeatTimer()
				return nil
			}),
			librefsm.WithOnExit(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.actions.ClearHeartbeatTimer()
				return nil
			}),
		).

		// Heartbeat Actions - parent for send states
		State(StateHeartbeatActions,
			librefsm.WithParent(StateHeartbeat),
			librefsm.WithDefaultChild(StateSendClosed),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.actions.TakeInhibitor()
				return nil
			}),
			librefsm.WithOnExit(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.actions.ReleaseInhibitor()
				return nil
			}),
		).

		// Send Closed - send seatbox closed command
		State(StateSendClosed,
			librefsm.WithParent(StateHeartbeatActions),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.actions.WriteCommand(BMSCmdSeatboxClosed)
				// NFC discovery and retries must not consume the pack's processing time.
				c.StartTimer("closed", timeCmd, librefsm.Event{ID: EvClosedTimeout})
				return nil
			}),
		).

		// Send On/Off - send on for an enabled, non-empty pack; off otherwise
		State(StateSendOnOff,
			librefsm.WithParent(StateHeartbeatActions),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				var cmd BMSCommand
				if d.actions.ShouldSendOn() {
					cmd = BMSCmdOn
				} else {
					cmd = BMSCmdOff
				}
				d.actions.WriteCommand(cmd)
				// Timer starts AFTER write so the BMS has the full delay to process
				c.StartTimer("on_off", timeCmd, librefsm.Event{ID: EvOnOffTimeout})
				return nil
			}),
		).

		// Condition: State OK - check if BMS state is correct
		ConditionState(StateCondStateOK,
			func(c *librefsm.Context) librefsm.StateID {
				d := c.Data.(*fsmData)
				if d.actions.CheckStateCorrect() {
					return StateWaitUpdate
				}
				return StateSendInsertedClosed
			},
			librefsm.WithParent(StateHeartbeatActions),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				if d.actions.CheckStateCorrect() {
					d.actions.StopDiscovery()
				}
				return nil
			}),
		).

		// Wait Update - wait for heartbeat timeout
		State(StateWaitUpdate,
			librefsm.WithParent(StateHeartbeatActions),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				// An empty pack stops cycling here and reports idle.
				d.actions.StopTimerIfBatteryEmpty()
				d.actions.RefreshHeartbeatInterval()
				d.actions.ReleaseInhibitor()
				if d.admissionPollPending.Load() {
					c.Send(librefsm.Event{ID: EvAdmissionPoll})
				}
				// Timer is managed by parent StateHeartbeat
				return nil
			}),
		).

		// Send Inserted Closed - send inserted command when state incorrect
		State(StateSendInsertedClosed,
			librefsm.WithParent(StateHeartbeatActions),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.actions.WriteCommand(BMSCmdInsertedInScooter)
				c.StartTimer("inserted_closed", timeCmd, librefsm.Event{ID: EvInsertedClosedTimeout})
				return nil
			}),
		).

		// ================================================================
		// Seatbox open states (children of TagPresent)
		// ================================================================

		// Condition: Just Inserted - check if battery was just inserted
		ConditionState(StateCondJustInserted,
			func(c *librefsm.Context) librefsm.StateID {
				d := c.Data.(*fsmData)
				// Restarts and close/open bounces also enter here with an
				// established pack, without setting justInserted again.
				if d.actions.ShouldKeepActiveOnSeatboxOpen() && !d.actions.IsInactive() {
					d.justInserted = false
					return StateHeartbeat
				}
				if d.justInserted {
					return StateCondOff
				}
				return StateSendOff
			},
			librefsm.WithParent(StateTagPresent),
		).

		// Condition: Off - check if battery is inactive
		ConditionState(StateCondOff,
			func(c *librefsm.Context) librefsm.StateID {
				d := c.Data.(*fsmData)
				if d.actions.IsInactive() {
					d.justOpened = true
					return StateSendOpened
				}
				return StateSendOff
			},
			librefsm.WithParent(StateTagPresent),
		).

		// Send Off - send one command and wait the normal command interval.
		State(StateSendOff,
			librefsm.WithParent(StateTagPresent),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				if err := d.actions.WriteOffCommand(); err != nil {
					d.log.Warn("OFF command write failed", "error", err)
				} else {
					d.log.Debug("OFF command accepted by NTAG")
				}
				c.StartTimer("off", timeCmd, librefsm.Event{ID: EvOffTimeout})
				return nil
			}),
		).

		// Read Off Status - block in OnEnter to derive a fresh result under the
		// reader's NFC lock, then send the outcome. librefsm processes one event
		// at a time, so nothing can move the machine while the read runs, and the
		// transitions for these two events exist only on this state, so a result
		// that arrives after an interruption, departure or reinit is dropped
		// rather than applied somewhere else. The declarative timeout re-arms the
		// OFF attempt if the result event is ever dropped.
		State(StateReadOffStatus,
			librefsm.WithParent(StateTagPresent),
			librefsm.WithTimeout(offConfirmTimeout, EvOffRetry),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				state, err := d.actions.ReadFreshOffState()
				if err != nil {
					d.log.Warn("OFF fresh status read failed", "error", err)
					c.Send(librefsm.Event{ID: EvOffRetry})
					return nil
				}
				switch state {
				case OffStateInactive:
					c.Send(librefsm.Event{ID: EvOffConfirmedInactive})
				case OffStateActive:
					d.log.Info("OFF fresh status remains ACTIVE")
					c.Send(librefsm.Event{ID: EvOffRetry})
				default:
					d.log.Warn("OFF fresh status is unknown")
					c.Send(librefsm.Event{ID: EvOffRetry})
				}
				return nil
			}),
		).

		// Send Opened - send seatbox opened command
		State(StateSendOpened,
			librefsm.WithParent(StateTagPresent),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.actions.WriteCommand(BMSCmdSeatboxOpened)
				openedTime := d.actions.GetOpenedTime(d.justInserted, d.justOpened)
				c.StartTimer("opened", openedTime, librefsm.Event{ID: EvOpenedTimeout})
				return nil
			}),
		).

		// Send Inserted Open - send inserted command when seatbox open
		State(StateSendInsertedOpen,
			librefsm.WithParent(StateTagPresent),
			librefsm.WithOnEnter(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.actions.WriteCommand(BMSCmdInsertedInScooter)
				insertedTime := d.actions.GetInsertedTime(d.justInserted)
				c.StartTimer("inserted_open", insertedTime, librefsm.Event{ID: EvInsertedOpenTimeout})
				return nil
			}),
		).

		// ================================================================
		// Transitions
		// ================================================================

		// Init transitions
		Transition(StateInit, EvInitComplete, StateNFCReaderOn,
			librefsm.WithAction(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.log.Info("Initialization complete, starting NFC operations")
				return nil
			}),
		).

		// NFC Reader Off transitions
		Transition(StateNFCReaderOff, EvReinit, StateNFCReaderOn).

		// NFC Reader On transitions
		Transition(StateNFCReaderOn, EvReinit, StateNFCReaderOff).
		Transition(StateNFCReaderOn, EvTagArrived, StateDiscoverTag).

		// Discover Tag transitions
		Transition(StateDiscoverTag, EvReinit, StateNFCReaderOff).
		Transition(StateDiscoverTag, EvTagArrived, StateTagPresent,
			librefsm.WithAction(markJustInsertedAction),
		).
		Transition(StateDiscoverTag, EvTagDeparted, StateTagAbsent).

		// Wait Arrival transitions
		Transition(StateWaitArrival, EvReinit, StateNFCReaderOff).
		Transition(StateWaitArrival, EvTagArrived, StateTagPresent,
			librefsm.WithAction(markJustInsertedAction),
		).
		Transition(StateWaitArrival, EvDepartureTimeout, StateTagAbsent).

		// Tag Absent transitions
		Transition(StateTagAbsent, EvReinit, StateNFCReaderOff).
		Transition(StateTagAbsent, EvCheckReaderTimeout, StateNFCReaderOff,
			librefsm.WithAction(func(c *librefsm.Context) error {
				c.Data.(*fsmData).actions.FinishDiscovery()
				return nil
			}),
		).
		Transition(StateTagAbsent, EvTagArrived, StateTagPresent,
			librefsm.WithAction(markJustInsertedAction),
		).

		// Tag Present parent transitions (apply to ALL child states including condition states)
		Transition(StateTagPresent, EvTagDeparted, StateDiscoverTag).
		Transition(StateTagPresent, EvReinit, StateNFCReaderOff).
		Transition(StateTagPresent, EvRestart, StateTagPresent).
		// A close has no other route out of the seatbox-open loop
		// (send_opened/send_inserted_open). Waiting out the command interval and
		// letting cond_seatbox_lock re-read the latch mirrors the restart walk
		// without its presence check. Guard callbacks must not call IsInState,
		// which takes the machine lock the event loop already holds.
		Transition(StateTagPresent, EvSeatboxClosed, StateWaitLastCmd).

		// Check Presence transitions
		Transition(StateCheckPresence, EvCheckPresenceTimeout, StateCondCheckPresence).
		Transition(StateCheckPresence, EvCheckPresenceReady, StateCondCheckPresence).

		// Wait Last Cmd transitions
		Transition(StateWaitLastCmd, EvLastCmdTimeout, StateCondSeatboxLock).

		// Heartbeat transitions (apply to all heartbeat substates via hierarchy)
		// Guarded: with keep-active-on-seatbox-open, the event is absorbed and
		// the battery keeps heartbeating across the seatbox open.
		Transition(StateHeartbeat, EvSeatboxOpened, StateCondJustInserted,
			librefsm.WithGuard(func(c *librefsm.Context) bool {
				d := c.Data.(*fsmData)
				return !d.actions.ShouldKeepActiveOnSeatboxOpen()
			}),
		).

		// HeartbeatActions transitions
		// A genuine expiry mid-cycle restarts it so a stuck cycle cannot starve
		// the pack of commands.
		Transition(StateHeartbeatActions, EvHeartbeatTimeout, StateHeartbeat,
			librefsm.WithGuard(currentHeartbeat),
		).

		// Send Closed transitions
		Transition(StateSendClosed, EvClosedTimeout, StateSendOnOff).

		// Send OnOff transitions
		Transition(StateSendOnOff, EvOnOffTimeout, StateCondStateOK,
			librefsm.WithAction(readStatusAction),
		).

		// Requests received during a command remain pending until this boundary.
		// Preserve the running pack's ON heartbeat before the potentially slow
		// status read. The command gate rejects stale admission observations.
		Transition(StateWaitUpdate, EvAdmissionPoll, StateHeartbeat,
			librefsm.WithGuard(func(c *librefsm.Context) bool {
				return c.Data.(*fsmData).admissionPollPending.Swap(false)
			}),
		).

		// Wait Update transitions
		// Transition to StateHeartbeat (not HeartbeatActions) to restart the timer
		// State check moved here from timer callback to avoid race conditions
		Transition(StateWaitUpdate, EvHeartbeatTimeout, StateHeartbeat,
			librefsm.WithGuard(currentHeartbeat),
			librefsm.WithAction(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				if !d.actions.CheckStateCorrect() {
					// BMS state doesn't match expected - trigger tag departure
					d.log.Warn("State mismatch on heartbeat, triggering departure")
					c.Send(librefsm.Event{ID: EvTagDeparted})
				}
				return nil
			}),
		).

		// Send Inserted Closed transitions
		Transition(StateSendInsertedClosed, EvInsertedClosedTimeout, StateSendClosed).

		// Seatbox open state transitions
		Transition(StateSendOff, EvOffTimeout, StateReadOffStatus).
		Transition(StateReadOffStatus, EvOffConfirmedInactive, StateSendOpened,
			librefsm.WithAction(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.justOpened = true
				return nil
			}),
		).
		Transition(StateReadOffStatus, EvOffRetry, StateSendOff).
		Transition(StateSendOpened, EvOpenedTimeout, StateSendInsertedOpen,
			librefsm.WithAction(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.justOpened = false
				return nil
			}),
		).

		// With keep-active-on-seatbox-open, break out of the seatbox-open
		// maintenance loop into heartbeat after the wake-up cycle completes.
		// The battery has now seen OFF -> OPENED -> INSERTED_IN_SCOOTER and
		// is awake, so heartbeat can take over and send ON.
		Transition(StateSendInsertedOpen, EvInsertedOpenTimeout, StateHeartbeat,
			librefsm.WithGuard(func(c *librefsm.Context) bool {
				d := c.Data.(*fsmData)
				return d.actions.ShouldKeepActiveOnSeatboxOpen()
			}),
			librefsm.WithAction(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.justInserted = false
				return readStatusAction(c)
			}),
		).
		Transition(StateSendInsertedOpen, EvInsertedOpenTimeout, StateSendOpened,
			librefsm.WithAction(func(c *librefsm.Context) error {
				d := c.Data.(*fsmData)
				d.justInserted = false
				return readStatusAction(c)
			}),
		).

		// Set initial state
		Initial(StateInit)
}
