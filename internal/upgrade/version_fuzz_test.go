// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade

import "testing"

// FuzzParseVersion feeds the version parser anything a form field can hold.
// A version it accepts must order consistently with itself.
func FuzzParseVersion(f *testing.F) {
	f.Add("v1.14.0")
	f.Add("1.13.9-beta.1+build")
	f.Add("")
	f.Add("v..")
	f.Add("v99999999999999999999.0.0")
	f.Fuzz(func(t *testing.T, s string) {
		v, err := ParseVersion(s)
		if err != nil {
			return
		}
		if v.Less(v) {
			t.Fatalf("%q parsed to a version that is less than itself", s)
		}
	})
}
