// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import "time"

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

// noHold is for sources that are discrete already, or have a rule of their own:
// a certificate stands on a rung, a snapshot is overdue after twice its
// interval, a drift counts after a day.
func noHold() Hold { return Hold{} }
