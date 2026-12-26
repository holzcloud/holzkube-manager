// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package machineconfig

import (
	"slices"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
)

// TestHostnameNetworkAndTimeStayAnOperators: a configuration from before
// Talos moved these settings into documents of their own, where the list of
// what an Operator may change is what decides.
func TestHostnameNetworkAndTimeStayAnOperators(t *testing.T) {
	in, err := generate.NewInput("x", "https://192.168.1.10:6443", "1.34.0",
		generate.WithVersionContract(config.TalosVersion1_12))
	if err != nil {
		t.Fatal(err)
	}
	provider, err := in.Config(machine.TypeControlPlane)
	if err != nil {
		t.Fatal(err)
	}
	base, err := provider.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
	if err != nil {
		t.Fatal(err)
	}

	for patch, want := range map[string][]string{
		"machine:\n  network:\n    hostname: node-7\n":                                        nil,
		"machine:\n  network:\n    nameservers:\n      - 192.168.1.1\n":                       nil,
		"machine:\n  network:\n    interfaces:\n      - interface: eth0\n        mtu: 1400\n": nil,
		"machine:\n  time:\n    servers:\n      - time.example.com\n":                         nil,
		"machine:\n  kubelet:\n    nodeIP:\n      validSubnets:\n        - 192.168.1.0/24\n":  nil,
		"machine:\n  env:\n    https_proxy: http://proxy.example.com\n":                       {".machine.env"},
	} {
		patched, err := ApplyPatches(base, []string{patch})
		if err != nil {
			t.Fatalf("%q: %v", patch, err)
		}
		got, err := adminOnlyChanges(base, patched)
		if err != nil {
			t.Fatalf("%q: %v", patch, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q needs an Admin for %v, want %v", patch, got, want)
		}
	}
}
