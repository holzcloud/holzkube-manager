// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package kube

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestABodyCutOffByTheDeadlineIsReportedAsNoAnswer.
func TestABodyCutOffByTheDeadlineIsReportedAsNoAnswer(t *testing.T) {
	t.Parallel()

	var into struct{}
	decodeErr := json.Unmarshal(nil, &into)

	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if got := shortReason(cutShort(expired, decodeErr)); !strings.HasPrefix(got, "no answer within") {
		t.Errorf("after the deadline the reason is %q, want no answer within the budget", got)
	}
	if got := shortReason(cutShort(t.Context(), decodeErr)); got != decodeErr.Error() {
		t.Errorf("before the deadline the reason is %q, want the decoding error itself", got)
	}
}
