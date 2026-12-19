// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package provision

import "testing"

// A named list is bounded and every entry must be an address: an unbounded
// list of free text would make the daemon probe whatever it is fed.
func TestExpandBoundsAndValidatesNamedAddrs(t *testing.T) {
	t.Parallel()

	if _, err := expand(ScanRequest{Addrs: []string{"192.168.1.10", "not-an-address"}}); err == nil {
		t.Error("a non-address entry was accepted")
	}

	many := make([]string, 513)
	for i := range many {
		many[i] = "192.168.1.10"
	}
	if _, err := expand(ScanRequest{Addrs: many}); err == nil {
		t.Error("513 named addresses were accepted")
	}

	got, err := expand(ScanRequest{Addrs: []string{" 192.168.1.10 "}})
	if err != nil || len(got) != 1 || got[0] != "192.168.1.10" {
		t.Errorf("expand = %v, %v; want [192.168.1.10]", got, err)
	}
}
