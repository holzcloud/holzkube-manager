// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talossim_test

import (
	"bytes"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/talossim"
)

// The simulator reuses one secrets bundle per cluster name, and that is only
// safe while two names still mean two authorities: a test that mixes clusters
// relies on one cluster's certificates being refused by the other.
func TestClustersOfOneNameShareSecretsAndOfTwoNamesDoNot(t *testing.T) {
	t.Parallel()

	a, err := talossim.NewCluster("shares-a", "https://192.168.1.10:6443")
	if err != nil {
		t.Fatal(err)
	}
	a2, err := talossim.NewCluster("shares-a", "https://192.168.1.11:6443")
	if err != nil {
		t.Fatal(err)
	}
	b, err := talossim.NewCluster("shares-b", "https://192.168.1.10:6443")
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(a.OSKeyPEM(), a2.OSKeyPEM()) {
		t.Error("two clusters of one name should share their authority")
	}
	if bytes.Equal(a.OSKeyPEM(), b.OSKeyPEM()) {
		t.Error("clusters of different names must not share an authority")
	}
}
