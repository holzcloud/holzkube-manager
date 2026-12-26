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
		".machine.networkx", // starts like .machine.network but is another key
		".machine.install.image",
		".machine.features.kubernetesTalosAPIAccess",
		".machine.kubelet.image",
		".machine.kubelet",
		".cluster.proxy.image",
		".cluster.network.cni",
		".cluster.externalCloudProvider",
		".cluster",
		".",
		".machine.time.servers",
		".machine.certSANs",
		".machine.nodeLabels.zone",
	})
	want := []string{
		".",
		".cluster",
		".cluster.apiServer.extraArgs.x",
		".cluster.externalCloudProvider",
		".cluster.inlineManifests[0].contents",
		".cluster.network.cni",
		".cluster.proxy.image",
		".machine.features.kubernetesTalosAPIAccess",
		".machine.files[0].path",
		".machine.install.image",
		".machine.kubelet",
		".machine.kubelet.extraMounts[0].source",
		".machine.kubelet.image",
		".machine.networkx",
		".machine.pods",
	}
	if !slices.Equal(got, want) {
		t.Errorf("AdminOnlyPaths = %v, want %v", got, want)
	}
}

// TestEveryOtherDocumentIsAdminOnly: the table of paths describes the first
// document. Kubelet image and arguments, registry mirrors and trusted roots
// live in documents beside it, and a deny-list by name would be behind with
// every Talos release, so every path outside the first document is an Admin's.
func TestEveryOtherDocumentIsAdminOnly(t *testing.T) {
	got := AdminOnlyPaths([]string{
		".machine.network.hostname",
		"KubeletConfig.image",
		"KubeletConfig.extraArgs",
		"RegistryMirrorConfig/ghcr.io",
		"TrustedRootsConfig/x",
		"v1alpha1#2.machine.files",
	})
	want := []string{
		"KubeletConfig.extraArgs",
		"KubeletConfig.image",
		"RegistryMirrorConfig/ghcr.io",
		"TrustedRootsConfig/x",
		"v1alpha1#2.machine.files",
	}
	if !slices.Equal(got, want) {
		t.Errorf("AdminOnlyPaths = %v, want %v", got, want)
	}
}
