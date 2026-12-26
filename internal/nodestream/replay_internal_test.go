// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package nodestream

import (
	"fmt"
	"testing"
)

func TestOnlyLinesAnEarlierStreamDidNotDeliverAreFresh(t *testing.T) {
	t.Parallel()

	line := func(second int, message string) string {
		return fmt.Sprintf("kern:    info: [2026-01-01T10:00:%02d.5Z]: %s", second, message)
	}

	r := &replay{}
	first := r.begin()
	// The kernel writing one message twice is two lines.
	for _, l := range []string{line(1, "link up"), line(1, "link up")} {
		if !r.fresh(first, l) {
			t.Fatalf("%q was not fresh on the first stream", l)
		}
	}

	second := r.begin()
	for _, tc := range []struct {
		line string
		want bool
		why  string
	}{
		{line(2, "link up"), false, "replayed, the timestamp a second off"},
		{line(1, "link up"), false, "replayed, the second of the two"},
		{line(1, "link up"), true, "a third one is new"},
		{line(1, "link down"), true, "a new message"},
		{line(40, "link up"), true, "the same message after a reboot"},
	} {
		if got := r.fresh(second, tc.line); got != tc.want {
			t.Errorf("fresh(%q) = %v, want %v: %s", tc.line, got, tc.want, tc.why)
		}
	}
}
