// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package hostaction

import (
	"errors"
	"testing"
)

func TestADryRunPlacesOnlyTheUpdateCheck(t *testing.T) {
	t.Parallel()

	for _, a := range Actions() {
		var placed int
		box := NewBox(Config{
			DataDir: t.TempDir(),
			Place:   func(string, []byte) error { placed++; return nil },
			DryRun:  true,
		})
		_, err := box.Place(a)

		if a == CheckUpdate {
			if err != nil || placed != 1 {
				t.Errorf("%s: err = %v, placed %d; the check changes nothing", a, err, placed)
			}
		} else if !errors.Is(err, ErrDryRun) || placed != 0 {
			t.Errorf("%s: err = %v, placed %d; want ErrDryRun and nothing placed", a, err, placed)
		}
	}
}
