package battery

import (
	"fmt"
	"testing"
)

const (
	uvBit      = 1 << (BMSFaultCellVoltLowProt - 1)
	packUVBit  = 1 << (BMSFaultPackVoltLowProt - 1)
	uvLatchMv  = 41670
	uvSerial   = "T-UNU22205090007"
	uvSerial2  = "T-UNU22205090042"
	tempBit    = 1 << (BMSFaultChgTempOverHighProt - 1)
	currentBit = 1 << (BMSFaultDsgOverCurrentProt - 1)
)

func newUVTestReader(t *testing.T) (*BatteryReader, *powerFaultHook) {
	t.Helper()
	r, h := newPowerFaultReader(t, 0)
	r.data.Charge = 0
	return r, h
}

// readFrame stands in for a status read: parse, then publish.
func readFrame(r *BatteryReader, state BMSState, faultCode, voltageMv uint, serial string) {
	r.data.Present = true
	r.data.State = state
	r.data.FaultCode = faultCode
	r.data.Voltage = voltageMv
	r.data.SerialNumber = serial
	r.updateFaultsFromBatteryData()
	r.sendStatusUpdate()
}

func faultEvents(h *powerFaultHook, fault BMSFault) (set, cleared int) {
	for _, e := range h.events {
		switch e["code"] {
		case fmt.Sprint(int(fault)):
			set++
		case fmt.Sprint(-int(fault)):
			cleared++
		}
	}
	return set, cleared
}

func TestAsleepFramesKeepUndervoltageRaised(t *testing.T) {
	r, h := newUVTestReader(t)
	for i := 0; i < 6; i++ {
		readFrame(r, BMSStateIdle, uvBit, uvLatchMv, uvSerial)
		readFrame(r, BMSStateAsleep, 0, uvLatchMv, uvSerial)
	}
	set, cleared := faultEvents(h, BMSFaultCellVoltLowProt)
	if set != 1 || cleared != 0 {
		t.Fatalf("fault 11 events: set=%d cleared=%d, want 1/0", set, cleared)
	}
	if !r.faultStates[BMSFaultCellVoltLowProt].Present {
		t.Fatal("fault 11 not raised")
	}
}

func TestUndervoltageLatchRelease(t *testing.T) {
	tests := []struct {
		name      string
		fault     BMSFault
		bit       uint
		voltageMv uint
		wantSet   bool
	}{
		{"cell, jitter", BMSFaultCellVoltLowProt, uvBit, uvLatchMv + 10, true},
		{"cell, just below margin", BMSFaultCellVoltLowProt, uvBit, uvLatchMv + undervoltageReleaseMarginMv - 1, true},
		{"cell, at margin", BMSFaultCellVoltLowProt, uvBit, uvLatchMv + undervoltageReleaseMarginMv, false},
		{"pack, below margin", BMSFaultPackVoltLowProt, packUVBit, uvLatchMv + undervoltageReleaseMarginMv/2, true},
		{"pack, above margin", BMSFaultPackVoltLowProt, packUVBit, uvLatchMv + 2*undervoltageReleaseMarginMv, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, h := newUVTestReader(t)
			readFrame(r, BMSStateIdle, tt.bit, uvLatchMv, uvSerial)
			readFrame(r, BMSStateIdle, 0, tt.voltageMv, uvSerial)
			// A later frame without the bit is judged on its own voltage.
			readFrame(r, BMSStateIdle, 0, tt.voltageMv, uvSerial)
			if got := r.faultStates[tt.fault].Present; got != tt.wantSet {
				t.Fatalf("fault %d present=%t, want %t", tt.fault, got, tt.wantSet)
			}
			if set, _ := faultEvents(h, tt.fault); set != 1 {
				t.Fatalf("fault %d set events=%d, want 1", tt.fault, set)
			}
		})
	}
}

func TestUndervoltageLatchHoldsAcrossBitlessFrames(t *testing.T) {
	r, _ := newUVTestReader(t)
	readFrame(r, BMSStateIdle, uvBit, uvLatchMv, uvSerial)
	readFrame(r, BMSStateIdle, 0, uvLatchMv+undervoltageReleaseMarginMv/2, uvSerial)
	readFrame(r, BMSStateAsleep, 0, uvLatchMv+2*undervoltageReleaseMarginMv, uvSerial)
	if !r.faultStates[BMSFaultCellVoltLowProt].Present {
		t.Fatal("asleep frame released the latch")
	}
	readFrame(r, BMSStateActive, 0, uvLatchMv+2*undervoltageReleaseMarginMv, uvSerial)
	if r.faultStates[BMSFaultCellVoltLowProt].Present {
		t.Fatal("recovered awake frame did not release the latch")
	}
}

func TestAsleepFramesCarryNoHardwareFaults(t *testing.T) {
	r, h := newUVTestReader(t)
	bits := uint(tempBit | currentBit)
	readFrame(r, BMSStateIdle, bits, uvLatchMv, uvSerial)
	readFrame(r, BMSStateAsleep, 0, uvLatchMv, uvSerial)
	readFrame(r, BMSStateIdle, bits, uvLatchMv, uvSerial)
	for _, f := range []BMSFault{BMSFaultChgTempOverHighProt, BMSFaultDsgOverCurrentProt} {
		set, cleared := faultEvents(h, f)
		if !r.faultStates[f].Present || set != 1 || cleared != 0 {
			t.Fatalf("fault %d present=%t set=%d cleared=%d, want true/1/0", f, r.faultStates[f].Present, set, cleared)
		}
	}

	readFrame(r, BMSStateIdle, 0, uvLatchMv, uvSerial)
	readFrame(r, BMSStateAsleep, bits, uvLatchMv, uvSerial)
	for _, f := range []BMSFault{BMSFaultChgTempOverHighProt, BMSFaultDsgOverCurrentProt} {
		if r.faultStates[f].Present {
			t.Fatalf("fault %d: awake clear did not apply or asleep frame raised it", f)
		}
	}
}

func TestUndervoltageLatchResetsForNewPack(t *testing.T) {
	t.Run("different serial without the bit", func(t *testing.T) {
		r, _ := newUVTestReader(t)
		readFrame(r, BMSStateIdle, uvBit, uvLatchMv, uvSerial)
		readFrame(r, BMSStateAsleep, 0, uvLatchMv, uvSerial2)
		if !r.faultStates[BMSFaultCellVoltLowProt].Present {
			t.Fatal("asleep frame cleared the fault")
		}
		readFrame(r, BMSStateIdle, 0, uvLatchMv, uvSerial2)
		if r.faultStates[BMSFaultCellVoltLowProt].Present {
			t.Fatal("old pack's latch held the fault for a new pack")
		}
	})
	t.Run("different serial with the bit relatches", func(t *testing.T) {
		r, _ := newUVTestReader(t)
		readFrame(r, BMSStateIdle, uvBit, uvLatchMv, uvSerial)
		readFrame(r, BMSStateIdle, uvBit, 40000, uvSerial2)
		readFrame(r, BMSStateIdle, 0, 41000, uvSerial2)
		if r.faultStates[BMSFaultCellVoltLowProt].Present {
			t.Fatal("latch kept the old pack's voltage")
		}
	})
	t.Run("departure", func(t *testing.T) {
		r, _ := newUVTestReader(t)
		readFrame(r, BMSStateIdle, uvBit, uvLatchMv, uvSerial)
		r.handleDeparture("test")
		if r.faultStates[BMSFaultCellVoltLowProt].Present {
			t.Fatal("departure did not clear the fault")
		}
		readFrame(r, BMSStateIdle, uvBit, 40000, uvSerial)
		readFrame(r, BMSStateIdle, 0, 41000, uvSerial)
		if r.faultStates[BMSFaultCellVoltLowProt].Present {
			t.Fatal("latch survived departure")
		}
	})
}
