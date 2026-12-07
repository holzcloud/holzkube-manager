// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package machineconfig

import "testing"

// FuzzValidatePatch feeds the patch check arbitrary text. It is called on
// whatever an operator types into the editor, so a panic here is a request that
// takes the handler down.
func FuzzValidatePatch(f *testing.F) {
	f.Add("")
	f.Add("machine:\n  network:\n    hostname: homeserver\n")
	f.Add("[{\"op\":\"add\",\"path\":\"/machine\",\"value\":1}]")
	f.Add("- op: remove\n  path: /x\n")
	f.Add("a: &a [*a]\n")
	f.Fuzz(func(_ *testing.T, body string) {
		_ = ValidatePatch(body)
	})
}
