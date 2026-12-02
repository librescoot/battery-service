package battery

import (
	"encoding/binary"
	"fmt"
	"maps"
	"testing"
	"testing/synctest"
	"time"

	"battery-service/battery/fsm"

	"github.com/redis/go-redis/v9"
)

// A tag that reads empty has no state to compare. The heartbeat cycle must
// settle in wait_update and release the suspend inhibitor instead of retrying
// the state correction.
func TestZeroDataPackKeepsHeartbeatCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := useRigDialer(t)
		r, c := newRigReader(t)
		r.fsm.SendEvent(fsm.EvInitComplete)
		waitRigState(t, r, fsm.StateWaitUpdate, 2*time.Second)
		time.Sleep(tagConfirmDeadline + time.Second)
		waitRigState(t, r, fsm.StateWaitUpdate, time.Second)

		c.setZero(true)
		time.Sleep(r.GetHeartbeatInterval())
		synctest.Wait()
		if !r.emptyTag.Load() {
			t.Fatal("empty tag not recorded")
		}
		before := len(c.snapshot())

		time.Sleep(2 * r.GetHeartbeatInterval())
		synctest.Wait()
		ops := c.snapshot()[before:]
		reads, inserted := 0, 0
		for _, op := range ops {
			switch {
			case !op.write:
				reads++
			case op.cmd == fsm.BMSCmdInsertedInScooter:
				inserted++
			}
		}
		if reads > 2 || inserted != 0 {
			t.Fatalf("two heartbeat intervals: %d reads, %d INSERTED writes, want at most 2 and 0", reads, inserted)
		}
		if state := r.fsm.State(); state != fsm.StateWaitUpdate {
			t.Fatalf("state = %s, want wait_update", state)
		}
		if _, opens, closes := d.counts(); opens != closes {
			t.Fatalf("inhibitor held between heartbeats: opens=%d closes=%d", opens, closes)
		}
	})
}

// emptyPeerPolicy models two eligible packs in stand-by, slot 0 deeply
// discharged and slot 1 healthy, both idle with confirmed tags. powerSlot0
// gives slot 0 a power history in its current tag session before its tag
// reads empty.
func emptyPeerPolicy(t *testing.T, powerSlot0 func(a *packAdmission, now time.Time)) (*packAdmission, time.Time) {
	t.Helper()
	a := newAdmissionTestPolicy()
	a.sampling.enabled = true
	a.conservative = true
	a.setVehicleAt(VehicleStateStandby, admissionTestTime.Add(-time.Hour))
	a.observeAbsent(1, admissionTestTime.Add(-time.Minute))
	a.tag(0, []byte{1})
	observeWritten(a, 0, admissionFrame(41676, BMSStateIdle), admissionTestTime.Add(-50*time.Second))
	if powerSlot0 != nil {
		powerSlot0(a, admissionTestTime.Add(-40*time.Second))
		if a.slots[0].held || a.slots[0].offPending {
			t.Fatal("setup must leave only the tag session's power history")
		}
	}
	a.setZeroData(0, true, admissionTestTime.Add(-time.Hour))
	a.failAcquisition(0, 0, acquisition{})
	a.tag(1, []byte{2})
	observeWritten(a, 1, admissionFrame(57116, BMSStateIdle), admissionTestTime)
	return a, admissionTestTime.Add(time.Second)
}

func TestEmptyNeverPoweredPeerAdmitsSoleSupply(t *testing.T) {
	a, now := emptyPeerPolicy(t, nil)
	requireAdmission(t, a, 1, now, true)
	requireAdmission(t, a, 0, now, false)
}

func TestEmptyPoweredPeerStillBlocks(t *testing.T) {
	for name, power := range map[string]func(a *packAdmission, at time.Time){
		"seen active": func(a *packAdmission, at time.Time) {
			a.observe(0, admissionFrame(41700, BMSStateActive), at)
			a.observe(0, admissionFrame(41690, BMSStateIdle), at.Add(time.Second))
		},
		"ON written": func(a *packAdmission, at time.Time) {
			a.observeAbsent(1, at)
			requireAdmission(t, a, 0, at, true)
			a.observe(0, admissionFrame(41690, BMSStateIdle), at.Add(admissionOnSettle+time.Second))
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, now := emptyPeerPolicy(t, power)
			if ok, why := a.requestOn(1, now, DefaultMaxVoltageDeltaMV); ok || why != "waiting for fresh peer data" {
				t.Fatalf("slot 1 admission = %t (%s), want blocked on peer data", ok, why)
			}
			requireBeginRound(t, a, now, false)
		})
	}
}

func TestEmptyPeerRecoveryRestoresPairingRules(t *testing.T) {
	a, now := emptyPeerPolicy(t, nil)
	requireAdmission(t, a, 1, now, true)
	running := now.Add(2 * time.Second)
	a.observe(1, admissionFrame(57110, BMSStateActive), running)

	later := running.Add(time.Second)
	a.setZeroData(0, false, later)
	a.observe(0, admissionFrame(41680, BMSStateIdle), later)
	if ok, why := a.requestOn(0, later, DefaultMaxVoltageDeltaMV); ok || why == "waiting for fresh pack data" {
		t.Fatalf("recovered pack admission = %t (%s), want a pairing refusal", ok, why)
	}
	requireAdmission(t, a, 1, later, true)
}

// Rounds keep prompting reads while the healthy pack can still be admitted
// next to an empty, never-powered peer; once it runs, nothing further can be
// decided until the empty tag carries data again.
func TestEmptyPeerRoundsStopOnceSupplyRuns(t *testing.T) {
	a, now := emptyPeerPolicy(t, nil)
	requireBeginRound(t, a, now, true)
	requireAdmission(t, a, 1, now.Add(time.Second), true)
	running := now.Add(2 * time.Second)
	a.observe(1, admissionFrame(57110, BMSStateActive), running)
	for i := 1; i <= 20; i++ {
		requireBeginRound(t, a, running.Add(time.Duration(i)*admissionPollInterval), false)
	}

	later := running.Add(time.Minute)
	a.setZeroData(0, false, later)
	a.observe(0, admissionFrame(56900, BMSStateIdle), later)
	requireBeginRound(t, a, later.Add(time.Second), true)
}

func TestStatusReadReportsZeroDataToAdmission(t *testing.T) {
	r, c := buildRigReader(t)
	a := newAdmissionTestPolicy()
	r.service.admission = a
	for _, zero := range []bool{true, false} {
		c.setZero(zero)
		r.tagsDiscovered = true
		if !r.readStatus() {
			t.Fatal("status read failed")
		}
		if a.slots[0].zeroData != zero {
			t.Fatalf("zeroData = %t after a read with zero=%t", a.slots[0].zeroData, zero)
		}
	}
}

// zeroReadRig is a reader on rigController whose Redis hook records the
// published hash fields and the fault stream.
func zeroReadRig(t *testing.T) (*BatteryReader, *rigController, *powerFaultHook) {
	t.Helper()
	r, c := buildRigReader(t)
	h := &powerFaultHook{}
	client := redis.NewClient(&redis.Options{Addr: "unused", MaxRetries: -1})
	client.AddHook(h)
	t.Cleanup(func() { _ = client.Close() })
	r.service.redis = client
	r.tagsDiscovered = true
	return r, c, h
}

func requireRead(t *testing.T, r *BatteryReader) {
	t.Helper()
	if !r.readStatus() {
		t.Fatal("status read failed")
	}
}

func requirePublished(t *testing.T, h *powerFaultHook, field, want string) {
	t.Helper()
	if got := fmt.Sprint(h.fields[field]); got != want {
		t.Fatalf("published %s = %q, want %q", field, got, want)
	}
}

func requireNoFaultEvents(t *testing.T, h *powerFaultHook, fault BMSFault) {
	t.Helper()
	if set, cleared := faultEvents(h, fault); set != 0 || cleared != 0 {
		t.Fatalf("fault %d events: set=%d cleared=%d, want none", fault, set, cleared)
	}
}

// A deeply discharged pack's tag reads all zero until its BMS wakes. The pack
// is published not present without a fault, the reader keeps tracking it, and
// its undervoltage latches once data arrives.
func TestZeroReadsBeforeFirstFrame(t *testing.T) {
	r, c, h := zeroReadRig(t)
	c.setZero(true)
	for i := 0; i < 3; i++ {
		requireRead(t, r)
	}
	requirePublished(t, h, "present", "false")
	requirePublished(t, h, "state", "unknown")
	requirePublished(t, h, "voltage", "0")
	if h.writes != 1 {
		t.Fatalf("%d publications for three empty reads, want 1", h.writes)
	}
	if !r.dataSnapshot().Present || !r.hasCachedBattery() {
		t.Fatal("reader stopped tracking the pack")
	}
	if len(h.events) != 0 {
		t.Fatalf("fault events for empty reads: %v", h.events)
	}

	c.setZero(false)
	c.setFrame(uvFrame)
	requireRead(t, r)
	requirePublished(t, h, "present", "true")
	requirePublished(t, h, "state", "idle")
	requirePublished(t, h, "voltage", fmt.Sprint(uvLatchMv))
	if set, cleared := faultEvents(h, BMSFaultCellVoltLowProt); set != 1 || cleared != 0 {
		t.Fatalf("fault 11 events: set=%d cleared=%d, want 1/0", set, cleared)
	}
	requireNoFaultEvents(t, h, 33)
}

// An empty read after a valid frame is no data for that read: the published
// frame and the undervoltage latch stay.
func TestZeroReadKeepsLastFrame(t *testing.T) {
	r, c, h := zeroReadRig(t)
	c.setFrame(uvFrame)
	requireRead(t, r)
	published, writes := maps.Clone(h.fields), h.writes

	c.setZero(true)
	requireRead(t, r)
	requireRead(t, r)
	if h.writes != writes || !maps.Equal(h.fields, published) {
		t.Fatalf("empty reads republished the pack: %d writes, fields %v", h.writes-writes, h.fields)
	}
	if d := r.dataSnapshot(); !d.Present || d.Voltage != uvLatchMv || d.State != BMSStateIdle {
		t.Fatalf("snapshot after empty reads = %+v, want the last frame", d)
	}

	c.setZero(false)
	c.setFrame(rigFrame{state: BMSStateIdle, voltage: uvLatchMv + 10})
	requireRead(t, r)
	if !r.faultActive(BMSFaultCellVoltLowProt) {
		t.Fatal("undervoltage latch lost across empty reads")
	}
	if set, cleared := faultEvents(h, BMSFaultCellVoltLowProt); set != 1 || cleared != 0 {
		t.Fatalf("fault 11 events: set=%d cleared=%d, want 1/0", set, cleared)
	}
	requireNoFaultEvents(t, h, 33)
}

// junkController serves the frame a not-yet-awake BMS leaves on its tag:
// 0 mV, a nonsense current and every sensor at -40 °C.
type junkController struct {
	*rigController
	junk bool
}

func (c *junkController) ReadBinary(address uint16) ([]byte, error) {
	data, err := c.rigController.ReadBinary(address)
	if err != nil || !c.junk {
		return data, err
	}
	data = make([]byte, 16)
	switch address {
	case 0x0300:
		binary.LittleEndian.PutUint16(data[2:], uint16(0x10000-27680))
		data[12], data[13], data[14] = 0xd8, 0xd8, 100
	case 0x0310:
		binary.LittleEndian.PutUint32(data, uint32(BMSStateIdle))
		copy(data[4:], "T-UNU2220509")
	case 0x0320:
		copy(data, "0007")
		data[14], data[15] = 0xd8, 0xd8
	}
	return data, nil
}

func junkReadRig(t *testing.T) (*BatteryReader, *junkController, *powerFaultHook) {
	t.Helper()
	r, c, h := zeroReadRig(t)
	j := &junkController{rigController: c, junk: true}
	r.hal = j
	return r, j, h
}

func TestZeroVoltageFrameBeforeFirstFrame(t *testing.T) {
	r, c, h := junkReadRig(t)
	a := newAdmissionTestPolicy()
	r.service.admission = a
	requireRead(t, r)
	requireRead(t, r)
	if !a.slots[0].zeroData || a.slots[0].valid || a.slots[0].haveFrame {
		t.Fatal("admission took the junk frame as data")
	}
	requirePublished(t, h, "present", "false")
	requirePublished(t, h, "state", "unknown")
	requirePublished(t, h, "current", "0")
	requirePublished(t, h, "temperature:0", "0")
	requirePublished(t, h, "temperature-state", "unknown")
	if !r.emptyTag.Load() || r.sessionFrame || len(h.events) != 0 {
		t.Fatalf("junk frame: emptyTag=%t sessionFrame=%t fault events %v", r.emptyTag.Load(), r.sessionFrame, h.events)
	}

	c.junk = false
	c.setFrame(rigFrame{state: BMSStateIdle, voltage: 41765})
	requireRead(t, r)
	requirePublished(t, h, "present", "true")
	requirePublished(t, h, "voltage", "41765")
}

func TestZeroVoltageFrameKeepsLastFrame(t *testing.T) {
	r, c, h := junkReadRig(t)
	c.junk = false
	c.setFrame(uvFrame)
	requireRead(t, r)
	published, writes := maps.Clone(h.fields), h.writes

	c.junk = true
	requireRead(t, r)
	if h.writes != writes || !maps.Equal(h.fields, published) {
		t.Fatalf("junk frame republished the pack: %d writes, fields %v", h.writes-writes, h.fields)
	}
	if d := r.dataSnapshot(); d.Voltage != uvLatchMv || d.Current == -27680 {
		t.Fatalf("snapshot after junk frame = %+v, want the last frame", d)
	}
	if !r.faultActive(BMSFaultCellVoltLowProt) {
		t.Fatal("undervoltage latch lost across a junk frame")
	}
}
