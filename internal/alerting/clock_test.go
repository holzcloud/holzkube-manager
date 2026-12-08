// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/health"
)

// A waiting time is time somebody watched. What passed while the daemon was not
// running, or what the clock claims to have passed when it was moved, was
// watched by nobody. A Pi has its clock set by the network some time after it
// starts, so a moved clock is an ordinary day here.

// downForAMinute is a rig whose node has been down for one minute, four short of
// being worth a message.
func downForAMinute(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.tick(1) // what stands at the first look is not announced
	r.setNode(health.StageDown)
	r.tick(2)
	r.wantRequests(0, "one minute down")
	return r
}

// wantTheWholeWaitAgain says nothing goes out until five watched minutes have
// passed from here, and then it does.
func (r *rig) wantTheWholeWaitAgain(when string) {
	r.t.Helper()
	r.tick(10)
	r.wantRequests(0, when+", four and a half watched minutes")
	r.tick(2)
	r.wantRequests(1, when+", five watched minutes")
}

func TestTheTimeTheDaemonWasStoppedIsNotWaitingTime(t *testing.T) {
	r := downForAMinute(t)
	r.service()
	r.advance(72 * time.Hour)
	r.wantTheWholeWaitAgain("after three days without the daemon")
}

func TestAShortRestartStartsTheWaitAgain(t *testing.T) {
	r := downForAMinute(t)
	r.service()
	r.wantTheWholeWaitAgain("after a restart")
}

func TestAClockSetForwardIsNotWaitingTime(t *testing.T) {
	r := downForAMinute(t)
	r.advance(72 * time.Hour)
	r.wantTheWholeWaitAgain("after the clock went forward")
}

func TestAClockSetBackDoesNotSilenceACondition(t *testing.T) {
	r := downForAMinute(t)
	r.advance(-6 * time.Hour)
	r.wantTheWholeWaitAgain("after the clock went back")
}

// After a restart a node that is still dead fails one pass before it is called
// down. That one pass is not the node answering.
func TestADeadNodeIsNotTakenForRecoveredAfterARestart(t *testing.T) {
	r := downForAMinute(t)
	r.tick(10)
	r.wantRequests(1, "down")
	r.service()
	r.failRead()
	r.tick(10)
	r.wantRequests(1, "a failed pass after the restart")
	if st, _ := r.stored(); len(st.Entries) != 1 {
		t.Fatalf("entries %+v", st.Entries)
	} else {
		for _, e := range st.Entries {
			if !e.Firing || !e.ClearSince.IsZero() {
				t.Errorf("the dead node is on its way to an all-clear: %+v", e)
			}
		}
	}
}

// The same for the all-clear: a node that answered for a minute before the
// daemon stopped has not been seen answering for two.
func TestTheTimeTheDaemonWasStoppedDoesNotRecoverANode(t *testing.T) {
	r := downForAMinute(t)
	r.tick(10)
	r.wantRequests(1, "down")
	r.setNode(health.StageWatching)
	r.tick(2)
	r.service()
	r.advance(72 * time.Hour)
	r.tick(4)
	r.wantRequests(1, "answering for a minute and a half after the stop")
	r.tick(2)
	r.wantRequests(2, "answering for two watched minutes")
}
