package fsm

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type cycleOp struct {
	at   time.Time
	name string
}

// cycleActions records NFC operations with virtual timestamps and runs a real
// heartbeat timer, so the FSM's command spacing can be checked end to end.
type cycleActions struct {
	noopActions
	sm      *StateMachine
	mu      sync.Mutex
	ops     []cycleOp
	gen     uint64
	timer   *time.Timer
	inject  string
	onHit   func(a *cycleActions)
	stateOK []bool
}

func (a *cycleActions) record(name string) {
	a.mu.Lock()
	a.ops = append(a.ops, cycleOp{at: time.Now(), name: name})
	hit := a.inject == name
	if hit {
		a.inject = ""
	}
	a.mu.Unlock()
	if hit {
		a.onHit(a)
	}
}

func (a *cycleActions) snapshot() []cycleOp {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]cycleOp(nil), a.ops...)
}

func (a *cycleActions) arm(at string, onHit func(*cycleActions)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inject, a.onHit = at, onHit
}

func (a *cycleActions) ShouldSendOn() bool                  { return true }
func (a *cycleActions) GetHeartbeatInterval() time.Duration { return 40 * time.Second }
func (a *cycleActions) WriteCommand(cmd BMSCommand)         { a.record(cmd.String()) }
func (a *cycleActions) ReadStatus() error                   { a.record("read"); return nil }

func (a *cycleActions) CheckStateCorrect() bool {
	a.record("check_state")
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.stateOK) == 0 {
		return true
	}
	ok := a.stateOK[0]
	a.stateOK = a.stateOK[1:]
	return ok
}

func (a *cycleActions) StopHeartbeatTimer() {
	a.gen++
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
}

func (a *cycleActions) StartHeartbeatTimer() {
	a.StopHeartbeatTimer()
	gen := a.gen
	a.timer = time.AfterFunc(a.GetHeartbeatInterval(), func() {
		a.sm.SendEventPayload(EvHeartbeatTimeout, gen)
	})
}

func (a *cycleActions) ClearHeartbeatTimer()        { a.StopHeartbeatTimer() }
func (a *cycleActions) HeartbeatGeneration() uint64 { return a.gen }

// startCycleMachine runs one full heartbeat cycle and returns in wait_update
// with the index of the first operation after it.
func startCycleMachine(t *testing.T) (*StateMachine, *cycleActions, int) {
	t.Helper()
	a := &cycleActions{}
	a.sm = New(a, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		synctest.Wait()
	})
	if err := a.sm.Start(ctx); err != nil {
		t.Fatal(err)
	}
	a.sm.SendEvent(EvInitComplete)
	synctest.Wait()
	a.sm.SendEvent(EvTagArrived)
	time.Sleep(time.Second)
	synctest.Wait()
	if s := a.sm.State(); s != StateWaitUpdate {
		t.Fatalf("state = %s after first cycle", s)
	}
	return a.sm, a, len(a.snapshot())
}

// commandTrace drops the state checks, which are not NFC operations.
func commandTrace(ops []cycleOp) []string {
	var names []string
	for _, op := range ops {
		if op.name != "check_state" {
			names = append(names, op.name)
		}
	}
	return names
}

// spacingViolations lists writes or reads less than timeCmd after the previous
// write, and SEATBOX_CLOSED following ON without the status read between them.
func spacingViolations(ops []cycleOp) []string {
	var violations []string
	var lastWrite time.Time
	afterOn := false
	for _, op := range ops {
		if op.name == "check_state" {
			continue
		}
		if !lastWrite.IsZero() && op.at.Sub(lastWrite) < timeCmd {
			violations = append(violations, fmt.Sprintf("%s %s after previous write", op.name, op.at.Sub(lastWrite)))
		}
		if op.name == "read" {
			afterOn = false
			continue
		}
		if op.name == BMSCmdSeatboxClosed.String() && afterOn {
			violations = append(violations, "SEATBOX_CLOSED after ON without status read")
		}
		afterOn = op.name == BMSCmdOn.String()
		lastWrite = op.at
	}
	return violations
}

func TestCycleRequestWaitsForRunningCycle(t *testing.T) {
	closed, on, inserted := BMSCmdSeatboxClosed.String(), BMSCmdOn.String(), BMSCmdInsertedInScooter.String()
	cycle := []string{closed, on, "read"}
	for _, tc := range []struct {
		at      string
		stateOK []bool
		want    []string
	}{
		{closed, nil, append(append([]string{}, cycle...), cycle...)},
		{on, nil, append(append([]string{}, cycle...), cycle...)},
		{"check_state", nil, append(append([]string{}, cycle...), cycle...)},
		{"wait_update", nil, cycle},
		{inserted, []bool{false, false}, []string{closed, on, "read", inserted, closed, on, "read", closed, on, "read"}},
	} {
		t.Run(tc.at, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sm, a, before := startCycleMachine(t)
				a.mu.Lock()
				a.stateOK = tc.stateOK
				a.mu.Unlock()
				if tc.at != "wait_update" {
					a.arm(tc.at, func(*cycleActions) { sm.SendEvent(EvAdmissionPoll) })
				}
				sm.SendEvent(EvAdmissionPoll)
				time.Sleep(5 * time.Second)
				synctest.Wait()
				ops := a.snapshot()
				if v := spacingViolations(ops); len(v) != 0 {
					t.Fatalf("spacing violations %v in %v", v, commandTrace(ops))
				}
				if got := commandTrace(ops[before:]); fmt.Sprint(got) != fmt.Sprint(tc.want) {
					t.Fatalf("trace = %v, want %v", got, tc.want)
				}
				if s := sm.State(); s != StateWaitUpdate {
					t.Fatalf("state = %s", s)
				}
			})
		})
	}
}

func TestStaleHeartbeatTimeoutIgnored(t *testing.T) {
	closed, on := BMSCmdSeatboxClosed.String(), BMSCmdOn.String()
	for _, tc := range []struct {
		name   string
		offset uint64
		want   []string
	}{
		{"stale", 1, []string{closed, on, "read"}},
		{"current", 0, []string{closed, closed, on, "read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sm, a, before := startCycleMachine(t)
				a.arm(closed, func(a *cycleActions) {
					sm.SendEventPayload(EvHeartbeatTimeout, a.gen-tc.offset)
				})
				sm.SendEvent(EvAdmissionPoll)
				time.Sleep(5 * time.Second)
				synctest.Wait()
				ops := a.snapshot()[before:]
				if got := commandTrace(ops); fmt.Sprint(got) != fmt.Sprint(tc.want) {
					t.Fatalf("trace = %v, want %v", got, tc.want)
				}
				if tc.offset == 0 && ops[1].at != ops[0].at {
					t.Fatal("current heartbeat timeout did not restart the cycle at once")
				}
			})
		})
	}
}
