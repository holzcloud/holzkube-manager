// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package nodestream_test

import (
	"strings"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/nodestream"
)

// TestOnlyATopicThatCarriedNothingIsForgotten: every invented name would
// otherwise keep its buffer until the daemon restarts. A topic that carried
// lines keeps it: a panel reopened later counts on the numbering going on, and
// numbers starting again would hide new lines behind the ones it still holds.
func TestOnlyATopicThatCarriedNothingIsForgotten(t *testing.T) {
	t.Parallel()

	m, hub, sim := newManager(t)
	watch := func(service string) {
		release, err := m.Acquire(t.Context(), nodestream.Source{
			Machine: machineID, Kind: nodestream.KindLogs, Service: service,
		})
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
		release()
	}

	// This one has to have carried a line before it is released, and on a busy
	// machine a fixed pause is not long enough to be sure of that.
	source := nodestream.Source{Machine: machineID, Kind: nodestream.KindLogs, Service: "kubelet"}
	lines, cancel, err := hub.Subscribe(source.Topic(), 0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	release, err := m.Acquire(t.Context(), source)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	collect(t, lines, 20*time.Second, func(msg nodestream.Message) bool { return msg.Line != "" })
	cancel()
	release()
	// With the node gone nothing arrives, which is what an invented name gets.
	// The simulator itself serves lines for any name.
	_ = sim.Close()
	watch("invented-service")

	// Past the linger, so both readers have stopped.
	time.Sleep(3 * time.Second)

	var left []string
	for _, topic := range hub.Topics() {
		left = append(left, string(topic))
	}
	if len(left) != 1 || !strings.HasSuffix(left[0], ":kubelet") {
		t.Fatalf("topics left: %v, want only the one that carried lines", left)
	}
}
