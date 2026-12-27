// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package nodestream

import (
	"strings"
	"testing"
)

func TestChunksArePutBackTogetherIntoWholeLines(t *testing.T) {
	t.Parallel()

	var b lineBuffer
	for _, tc := range []struct{ chunk, want string }{
		{"first li", ""},
		{"ne\nsecond\nthi", "first line\nsecond\n"},
		{"rd\n", "third\n"},
		{"tail", ""},
	} {
		if got := b.add(tc.chunk); got != tc.want {
			t.Errorf("add(%q) = %q, want %q", tc.chunk, got, tc.want)
		}
	}
	if got := b.rest(); got != "tail" {
		t.Errorf("rest() = %q, want the unfinished line", got)
	}

	// A line that never ends is not held without limit.
	long := strings.Repeat("x", maxLine)
	if got := b.add(long); got != "tail"+long || b.rest() != "" {
		t.Errorf("an endless line was held: %d bytes passed on, %d kept", len(got), len(b.rest()))
	}
}
