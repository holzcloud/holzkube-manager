// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package machineconfig_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/machineconfig"
)

// TestADiffIsMaskedLikeTheDocument: a diff carries values of its own, for the
// drift view as well as for a plan.
func TestADiffIsMaskedLikeTheDocument(t *testing.T) {
	t.Parallel()

	d := machineconfig.MaskDiff(machineconfig.Diff{Changes: []machineconfig.Change{
		{Path: ".machine.env.APP", Kind: machineconfig.ChangeModified, Before: "planted-old", After: "planted-new"},
		{Path: ".machine.files", Kind: machineconfig.ChangeListGrew, LenAfter: 1,
			After: "content: planted-file path: /var/tmp/x"},
		{Path: ".machine.kubelet", Kind: machineconfig.ChangeAdded,
			After: "extraArgs:\n    token: planted-arg\nimage: example.com/kubelet:v1"},
		{Path: ".machine.certSANs", Kind: machineconfig.ChangeListGrew, LenAfter: 1, After: "192.168.1.10"},
	}})

	out, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(out), "planted") {
		t.Errorf("the masked diff still carries a value: %s", out)
	}
	for _, kept := range []string{"example.com/kubelet:v1", "192.168.1.10"} {
		if !strings.Contains(string(out), kept) {
			t.Errorf("the masked diff lost %q: %s", kept, out)
		}
	}
}
