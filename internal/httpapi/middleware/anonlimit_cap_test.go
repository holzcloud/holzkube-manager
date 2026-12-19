// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package middleware

import (
	"fmt"
	"testing"
	"time"
)

// Rotating source addresses past the cap must not give a throttled peer a
// fresh bucket: the table sheds the buckets that remember least, not all of
// them.
func TestAnonBucketsCapKeepsThrottledPeers(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	l := &anonBuckets{burst: 5, refill: time.Minute, byPeer: map[string]*bucket{}}

	for range 5 {
		l.take("throttled", now)
	}
	if l.take("throttled", now) == 0 {
		t.Fatal("setup: the peer is not throttled")
	}

	// A flood of other peers, each one request, filling the table past the cap.
	for i := range maxAnonPeers + 500 {
		l.take(fmt.Sprintf("flood-%d", i), now)
	}

	if len(l.byPeer) > maxAnonPeers {
		t.Errorf("table holds %d peers, cap is %d", len(l.byPeer), maxAnonPeers)
	}
	if l.take("throttled", now) == 0 {
		t.Error("the flood gave a throttled peer a fresh bucket")
	}
}
