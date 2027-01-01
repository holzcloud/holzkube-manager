// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package nodestream_test

import (
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/nodestream"
)

// TestAStoppedTopicIsForgotten: every name ever asked for would otherwise keep
// its buffer until the daemon restarts.
func TestAStoppedTopicIsForgotten(t *testing.T) {
	t.Parallel()

	m, hub, _ := newManager(t)
	for _, service := range []string{"kubelet", "invented-service"} {
		release, err := m.Acquire(t.Context(), nodestream.Source{
			Machine: machineID, Kind: nodestream.KindLogs, Service: service,
		})
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
		release()
	}

	deadline := time.Now().Add(10 * time.Second)
	for len(hub.Topics()) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("topics left behind: %v", hub.Topics())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
