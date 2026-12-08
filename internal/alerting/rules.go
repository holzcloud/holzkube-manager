// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"time"

	"github.com/holzcloud/holzkube-manager/internal/history"
)

// Every threshold, hold and hysteresis is in this file. Each one says where it
// comes from: "chosen by the operator", or "our own judgement" for a number
// nobody was asked about.

const (
	// NodeDownFor is how long a node has to be unreachable before it is
	// reported, so that a reboot is not an alarm. Chosen by the operator; how
	// long a real node takes to reboot has not been measured here.
	NodeDownFor = 5 * time.Minute

	// NodeDownClear is how long it has to answer again before the recovery is
	// reported. Our own judgement.
	NodeDownClear = 2 * time.Minute
)

func nodeUnreachableHold() Hold {
	return Hold{ForWarning: NodeDownFor, ForCritical: NodeDownFor, Clear: NodeDownClear}
}

const (
	// TemperatureCriticalFor is how long a sensor has to be past its red line.
	// Chosen by the operator. The lines themselves are the sensor's own, the
	// ones the screens use.
	TemperatureCriticalFor = 5 * time.Minute

	// TemperatureWarningFor is how long it has to be past its amber line.
	// Chosen by the operator.
	TemperatureWarningFor = 30 * time.Minute

	// TemperatureClear is how long it has to stay below before the recovery.
	// Our own judgement.
	TemperatureClear = 5 * time.Minute

	// TemperatureHysteresisC is how far below its warning line a firing sensor
	// has to fall to be fine again. Chosen by the operator.
	TemperatureHysteresisC = 3
)

func temperatureHold() Hold {
	return Hold{ForWarning: TemperatureWarningFor, ForCritical: TemperatureCriticalFor, Clear: TemperatureClear}
}

const (
	// DiskWarnPercent is where a filesystem is a warning: where the screens
	// turn amber. Chosen by the operator.
	DiskWarnPercent = 80

	// DiskDangerPercent is where it is critical: where the screens turn red.
	// Chosen by the operator.
	DiskDangerPercent = 90

	// DiskClearPercent is below what a firing filesystem has to fall to be
	// fine again. Chosen by the operator.
	DiskClearPercent = 75

	// DiskFor is how long a filesystem has to be past its line. Chosen by the
	// operator.
	DiskFor = 15 * time.Minute

	// DiskClear is how long it has to stay below before the recovery. Our own
	// judgement.
	DiskClear = 5 * time.Minute
)

func diskHold() Hold { return Hold{ForWarning: DiskFor, ForCritical: DiskFor, Clear: DiskClear} }

// SensorGoneAfter is how long a node's sensor has to be missing from every
// successful reading before it counts as gone. A sensor file that will not be
// read looks the same as one that is not there, so one reading without it says
// nothing. Our own judgement.
const SensorGoneAfter = time.Hour

// HardwareFreshFor is how old a hardware or host reading may be: three missed
// passes of the sampler, after which the wall turns grey too.
const HardwareFreshFor = 3 * history.FineStep

// unwatchedAfter is how many periods may lie between two passes before the
// time between them counts as watched by nobody, and every waiting time starts
// over. It is above one so that a slow pass is not a gap. Our own judgement.
const unwatchedAfter = 4

// noHold is for sources that are discrete already, or have a rule of their own:
// a certificate stands on a rung, a snapshot is overdue after twice its
// interval, a drift counts after a day.
func noHold() Hold { return Hold{} }
