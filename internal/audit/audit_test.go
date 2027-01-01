// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package audit

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A request can run for longer than anybody guessed: a large upload, a slow
// cluster. Its result still has to reach the log.
func TestAnOutcomeIsRecordedHoweverLateItComes(t *testing.T) {
	clk := newClock(t)
	l := openAt(t, t.TempDir(), clk)
	defer l.Close()

	seq, err := l.Attempt(context.Background(), Record{Actor: "operator", Action: "etcd.restore"})
	if err != nil {
		t.Fatalf("attempt: %v", err)
	}
	clk.t = clk.t.Add(3 * time.Hour)
	// Other requests in the meantime, which is what used to drop it.
	if _, err := l.Attempt(context.Background(), Record{Action: "auth.login"}); err != nil {
		t.Fatalf("attempt: %v", err)
	}
	if err := l.Outcome(context.Background(), seq, OutcomeSuccess, nil); err != nil {
		t.Fatalf("the outcome was lost: %v", err)
	}
}

// The middleware deliberately writes no outcome for a handler that panicked, so
// those entries stay. Their number is bounded, and the oldest goes first.
func TestPendingIsBounded(t *testing.T) {
	SkipRecordSyncForTest()
	defer skipRecordSync.Store(false)
	l := openAt(t, t.TempDir(), newClock(t))
	defer l.Close()

	var first, last uint64
	for i := range maxPending + 10 {
		seq, err := l.Attempt(context.Background(), Record{Action: fmt.Sprintf("action%d", i)})
		if err != nil {
			t.Fatalf("attempt: %v", err)
		}
		if i == 0 {
			first = seq
		}
		last = seq
	}
	if got := len(l.pending); got != maxPending {
		t.Errorf("pending = %d, want %d", got, maxPending)
	}
	if _, ok := l.pending[first]; ok {
		t.Error("the oldest entry was kept")
	}
	if _, ok := l.pending[last]; !ok {
		t.Error("the newest entry was dropped")
	}
}
