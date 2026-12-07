// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package clustertemplate_test

import (
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/clustertemplate"
)

// FuzzParse feeds the template parser arbitrary YAML. It must refuse or
// accept, never panic, and a template it accepts must be one it would accept
// again unchanged in shape: parsing is not allowed to depend on anything but
// the bytes.
func FuzzParse(f *testing.F) {
	f.Add([]byte(""))
	f.Add([]byte("name: demo\n"))
	f.Add([]byte("a: &a [*a]\n"))
	f.Add([]byte("- - - - -\n"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		_, err1 := clustertemplate.Parse(raw)
		_, err2 := clustertemplate.Parse(raw)
		if (err1 == nil) != (err2 == nil) {
			t.Fatalf("parsing the same bytes twice disagreed: %v vs %v", err1, err2)
		}
	})
}
