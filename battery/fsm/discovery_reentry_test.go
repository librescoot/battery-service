package fsm

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/librescoot/librefsm"
)

// reentryActions counts poller goroutines by their contexts and records the
// presence-check traffic.
type reentryActions struct {
	noopActions
	mu        sync.Mutex
	pollers   map[context.Context]bool
	finished  []time.Time
	inserted  int
	reads     int
	readFails bool
}

func (a *reentryActions) PollForTagArrival(ctx context.Context) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pollers[ctx] = true
	return true
}

func (a *reentryActions) livePollers() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for ctx := range a.pollers {
		if ctx.Err() == nil {
			n++
		}
	}
	return n
}

func (a *reentryActions) FinishDiscovery() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.finished = append(a.finished, time.Now())
}

func (a *reentryActions) WriteCommand(cmd BMSCommand) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if cmd == BMSCmdInsertedInScooter {
		a.inserted++
	}
}

func (a *reentryActions) ReadStatus() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reads++
	if a.readFails {
		return errors.New("arbiter busy")
	}
	return nil
}

func (a *reentryActions) counts() (inserted, reads int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inserted, a.reads
}

func startReentryMachine(t *testing.T, readFails bool) (*StateMachine, *reentryActions) {
	t.Helper()
	a := &reentryActions{pollers: map[context.Context]bool{}, readFails: readFails}
	sm := New(a, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		synctest.Wait()
	})
	if err := sm.Start(ctx); err != nil {
		t.Fatal(err)
	}
	sm.SendEvent(EvInitComplete)
	synctest.Wait()
	return sm, a
}

func TestTagAbsentIgnoresRestartAndDeparture(t *testing.T) {
	for _, ev := range []librefsm.EventID{EvRestart, EvTagDeparted} {
		t.Run(string(ev), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sm, a := startReentryMachine(t, false)
				time.Sleep(timeDeparture)
				synctest.Wait()
				if s := sm.State(); s != StateTagAbsent {
					t.Fatalf("state = %s", s)
				}
				entered := time.Now()
				for i := 0; i < 5; i++ {
					time.Sleep(time.Second)
					sm.SendEvent(ev)
					synctest.Wait()
					if n := a.livePollers(); n != 1 {
						t.Fatalf("%d live pollers after %d events", n, i+1)
					}
				}
				time.Sleep(entered.Add(timeCheckReader).Sub(time.Now()))
				synctest.Wait()
				a.mu.Lock()
				finished := append([]time.Time(nil), a.finished...)
				a.mu.Unlock()
				if len(finished) != 1 || !finished[0].Equal(entered.Add(timeCheckReader)) {
					t.Fatalf("watchdog fired at %v, want once at %v", finished, entered.Add(timeCheckReader))
				}
				if n := a.livePollers(); n != 0 {
					t.Fatalf("%d pollers outlived tag_absent", n)
				}
			})
		})
	}
}

func TestCheckPresenceIgnoresRestart(t *testing.T) {
	run := func(t *testing.T, restarts int) (inserted, reads int) {
		var gotInserted, gotReads int
		synctest.Test(t, func(t *testing.T) {
			sm, a := startReentryMachine(t, true)
			sm.SendEvent(EvTagArrived)
			synctest.Wait()
			if s := sm.State(); s != StateCheckPresence {
				t.Fatalf("state = %s", s)
			}
			_, before := a.counts()
			for i := 0; i < restarts; i++ {
				time.Sleep(time.Second)
				sm.SendEvent(EvRestart)
			}
			time.Sleep(timeCheckPresence - time.Duration(restarts)*time.Second - time.Millisecond)
			synctest.Wait()
			if s := sm.State(); s != StateCheckPresence {
				t.Fatalf("state = %s before the presence timeout", s)
			}
			gotInserted, gotReads = a.counts()
			gotReads -= before
		})
		return gotInserted, gotReads
	}
	baseInserted, baseReads := run(t, 0)
	inserted, reads := run(t, 3)
	if baseInserted != 1 || inserted != 1 {
		t.Fatalf("INSERTED writes = %d with restarts, %d without, want 1", inserted, baseInserted)
	}
	if reads != baseReads {
		t.Fatalf("presence reads = %d with restarts, %d without: extra poller", reads, baseReads)
	}
}

func TestTagArrivedIgnoredWhilePresent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sm, a := startReentryMachine(t, false)
		sm.SendEvent(EvTagArrived)
		time.Sleep(time.Second)
		synctest.Wait()
		if s := sm.State(); s != StateWaitUpdate {
			t.Fatalf("state = %s", s)
		}
		_, reads := a.counts()
		sm.SendEvent(EvTagArrived)
		time.Sleep(time.Second)
		synctest.Wait()
		if s := sm.State(); s != StateWaitUpdate {
			t.Fatalf("state = %s after late arrival", s)
		}
		if _, after := a.counts(); after != reads {
			t.Fatal("late arrival restarted the presence check")
		}
	})
}
