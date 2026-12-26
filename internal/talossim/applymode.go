// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talossim

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

	"github.com/cosi-project/runtime/pkg/safe"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gopkg.in/yaml.v3"

	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	configres "github.com/siderolabs/talos/pkg/machinery/resources/config"
)

// How a node answers the apply modes, which differs by Talos version.
//
// Up to v1.13 a node checks no-reboot and try against a list of settings it can
// change while running, and auto reboots for anything outside it. From v1.14 on
// there is no such check: no-reboot, try and auto take anything and never
// reboot, and reboot is not implemented once the node is configured.
//
// The simulator keeps its own list rather than asking the product's, or a test
// of the product's verdict would only be the verdict agreeing with itself.

// liveSettings are the first-document settings a node up to v1.13 changes
// while running.
var liveSettings = [][]string{
	{"debug"},
	{"cluster"},
	{"machine", "ca"},
	{"machine", "acceptedCAs"},
	{"machine", "time"},
	{"machine", "certSANs"},
	{"machine", "install"},
	{"machine", "network"},
	{"machine", "sysfs"},
	{"machine", "sysctls"},
	{"machine", "logging"},
	{"machine", "controlplane"},
	{"machine", "kubelet"},
	{"machine", "kernel"},
	{"machine", "registries"},
	{"machine", "pods"},
	{"machine", "seccompProfiles"},
	{"machine", "nodeAnnotations"},
	{"machine", "nodeLabels"},
	{"machine", "nodeTaints"},
	{"machine", "features", "kubernetesTalosAPIAccess"},
	{"machine", "features", "kubePrism"},
	{"machine", "features", "hostDNS"},
	{"machine", "features", "imageCache"},
	{"machine", "features", "nodeAddressSortAlgorithm"},
}

// rebootRemoved reports a node from v1.14 on. A version that cannot be read is
// an older node.
func rebootRemoved(version string) bool {
	var major, minor int
	if _, err := fmt.Sscanf(version, "v%d.%d", &major, &minor); err != nil {
		return false
	}
	return major > 1 || (major == 1 && minor >= 14)
}

// applyMode decides what the node does with an apply in the requested mode:
// the mode it answers with, or the refusal.
func (s *Server) applyMode(ctx context.Context, mode machine.ApplyConfigurationRequest_Mode, data []byte) (machine.ApplyConfigurationRequest_Mode, error) {
	//nolint:staticcheck // the zero value is what a client that names no mode sends
	const reboot = machine.ApplyConfigurationRequest_REBOOT

	if s.opts.Maintenance {
		if mode == reboot {
			return machine.ApplyConfigurationRequest_NO_REBOOT, nil
		}
		return mode, nil
	}

	if rebootRemoved(s.node.snapshot().Version) {
		switch mode {
		case reboot:
			return 0, status.Error(codes.Unimplemented,
				"the REBOOT mode is not supported, please use AUTO or NO_REBOOT modes instead")
		case machine.ApplyConfigurationRequest_AUTO:
			return machine.ApplyConfigurationRequest_NO_REBOOT, nil
		}
		return mode, nil
	}

	// A node without a cluster serves no configuration to compare with.
	if s.opts.Cluster == nil {
		return mode, nil
	}

	switch mode {
	case machine.ApplyConfigurationRequest_NO_REBOOT, machine.ApplyConfigurationRequest_TRY:
		if err := s.canApplyLive(ctx, data); err != nil {
			return 0, status.Error(codes.InvalidArgument, err.Error())
		}
	case machine.ApplyConfigurationRequest_AUTO:
		// auto does not refuse what it cannot do live: it reboots for it.
		live := s.canApplyLive(ctx, data) == nil
		if !live {
			return reboot, nil
		}
		return machine.ApplyConfigurationRequest_NO_REBOOT, nil
	}
	return mode, nil
}

// canApplyLive compares the first document of the active and the new
// configuration with everything a node changes while running taken out.
func (s *Server) canApplyLive(ctx context.Context, data []byte) error {
	res, err := safe.StateGetByID[*configres.MachineConfig](ctx, s.COSI(), configres.ActiveID)
	if err != nil {
		return fmt.Errorf("talossim: no current config: %w", err)
	}
	active, err := res.Provider().Bytes()
	if err != nil {
		return err
	}

	before, err := bootOnly(active)
	if err != nil {
		return err
	}
	after, err := bootOnly(data)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(before, after) {
		return errors.New("talossim: this config change can't be applied in immediate mode")
	}
	return nil
}

// bootOnly is the v1alpha1 document of a configuration without the live
// settings. A configuration that does not parse is left to the validator.
func bootOnly(raw []byte) (map[string]any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, nil
			}
			return nil, fmt.Errorf("talossim: %w", err)
		}
		if kind, ok := doc["kind"].(string); ok && strings.TrimSpace(kind) != "" {
			continue
		}
		for _, path := range liveSettings {
			drop(doc, path)
		}
		return doc, nil
	}
}

func drop(m map[string]any, path []string) {
	for _, key := range path[:len(path)-1] {
		next, ok := m[key].(map[string]any)
		if !ok {
			return
		}
		m = next
	}
	delete(m, path[len(path)-1])
}
