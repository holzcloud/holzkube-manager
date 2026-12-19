// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"fmt"
	"testing"
	"time"
)

// A flood of source addresses cannot grow the table past its cap, and cannot
// be used to wipe a source that is still being slowed down.
func TestLimiterCapKeepsWaitingSources(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	l := NewLimiterWithClock(func() time.Time { return now })

	// One source deep into its backoff.
	for range 12 {
		l.Fail("attacker")
	}
	if l.Delay("attacker") == 0 {
		t.Fatal("setup: the attacker is not waiting")
	}

	// Everybody else fails once, over the cap, one second apart.
	for i := range maxSources + 5_000 {
		now = now.Add(time.Millisecond)
		l.Fail(fmt.Sprintf("peer-%d", i))
	}

	if n := l.Len(); n > maxSources {
		t.Errorf("table holds %d sources, cap is %d", n, maxSources)
	}
	if l.Failures("attacker") == 0 {
		t.Error("a source still waiting was evicted by the flood")
	}
}
