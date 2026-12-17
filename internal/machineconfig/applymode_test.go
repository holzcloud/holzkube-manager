// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package machineconfig

import (
	"slices"
	"testing"
)

func TestAdminOnlyPaths(t *testing.T) {
	got := AdminOnlyPaths([]string{
		".machine.network.hostname",
		".machine.files[0].path",
		".machine.pods",
		".cluster.inlineManifests[0].contents",
		".cluster.apiServer.extraArgs.x",
		".machine.kubelet.extraMounts[0].source",
		".machine.kubelet.nodeIP",
		".machine.filesystem", // starts like .machine.files but is another key
		".machine.install.image",
	})
	want := []string{
		".cluster.apiServer.extraArgs.x",
		".cluster.inlineManifests[0].contents",
		".machine.files[0].path",
		".machine.install.image",
		".machine.kubelet.extraMounts[0].source",
		".machine.pods",
	}
	if !slices.Equal(got, want) {
		t.Errorf("AdminOnlyPaths = %v, want %v", got, want)
	}
}
