// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package streamhub_test

import (
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/streamhub"
)

// TestAPositionFromADroppedTopicHidesNothing: a panel reconnecting with where
// it stood before the topic was forgotten must see the new events.
func TestAPositionFromADroppedTopicHidesNothing(t *testing.T) {
	t.Parallel()

	h := streamhub.New()
	defer h.Close() //nolint:errcheck // a test hub

	for range 5 {
		_, _ = h.Publish("t", []byte("old"))
	}
	h.DropIdle("t")
	_, _ = h.Publish("t", []byte("new"))

	ch, cancel, err := h.Subscribe("t", 5)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer cancel()
	select {
	case item := <-ch:
		if item.Event == nil || string(item.Event.Data) != "new" {
			t.Errorf("got %+v, want the new event", item)
		}
	default:
		t.Error("the new event is hidden behind the old position")
	}
}
