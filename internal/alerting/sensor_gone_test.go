// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"errors"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/inventory"
)

// A sensor can be missing from a reading that succeeded: a file of the node
// that will not be read comes back as "not there", and the rest of the answer
// is fine. One such reading must not forget what was said about the sensor, or
// the next one says it all again.

// hotNode is a rig whose node has one sensor past its red line, told to the
// receiver.
func hotNode(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.tick(1) // what stands at the first look is not announced
	r.read(11, hot())
	r.wantRequests(1, "after five minutes of heat")
	return r
}

func hot() inventory.HardwareView {
	return inventory.HardwareView{Temperatures: []inventory.HardwareTemperature{temperature("Tctl", 99)}}
}

// read is n passes, each after a successful hardware read of the node.
func (r *rig) read(n int, v inventory.HardwareView) {
	for range n {
		r.svc.ObserveHardware("m1", v, nil)
		r.tick(1)
	}
}

func (r *rig) sensorRemembered() bool {
	r.t.Helper()
	st, _ := r.stored()
	for _, e := range st.Entries {
		if e.Node.Name == "cp-1" && e.Announced {
			return true
		}
	}
	return false
}

func TestASensorMissingFromOneReadingIsNotAnnouncedAgain(t *testing.T) {
	r := hotNode(t)

	r.read(1, inventory.HardwareView{})
	if !r.sensorRemembered() {
		t.Error("one reading without the sensor forgot what the receiver was told")
	}
	r.read(30, hot())
	r.wantRequests(1, "fifteen minutes after the sensor was back")
}

func TestASensorThatStaysAwayIsDroppedAfterAnHourWithoutAWord(t *testing.T) {
	r := hotNode(t)
	passes := int(time.Hour / (30 * time.Second))

	r.read(passes, inventory.HardwareView{})
	if !r.sensorRemembered() {
		t.Fatal("the sensor was dropped before it had been away for an hour")
	}
	r.read(2, inventory.HardwareView{})
	if r.sensorRemembered() {
		t.Error("a sensor that is gone for good stays open for ever")
	}
	r.wantRequests(1, "after the sensor was dropped: gone is not fine again")
}

func TestOnlySuccessfulReadingsCountAsASensorBeingAway(t *testing.T) {
	r := hotNode(t)
	fortyMinutes := int(40 * time.Minute / (30 * time.Second))

	r.read(fortyMinutes, inventory.HardwareView{})
	r.svc.ObserveHardware("m1", inventory.HardwareView{}, errors.New("no answer"))
	r.tick(1)
	r.read(fortyMinutes, inventory.HardwareView{})
	if !r.sensorRemembered() {
		t.Error("eighty minutes with a failed reading in the middle counted as one hour away")
	}
}
