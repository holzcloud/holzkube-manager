// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talos

// What the automated etcd restore asks a node for: which volumes hold etcd, a
// reset of exactly those, and when the node last booted.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	"github.com/siderolabs/talos/pkg/machinery/resources/hardware"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/holzcloud/holzkube-manager/internal/model"
)

// ErrNoEphemeralVolume reports a node whose EPHEMERAL volume has no block
// device to wipe.
var ErrNoEphemeralVolume = errors.New("talos: the node reports no EPHEMERAL volume on a disk of its own")

// EtcdWipeLabels answers which volumes hold this node's etcd data and so have
// to be wiped to empty it: EPHEMERAL always, and ETCD when it is a volume of
// its own.
//
// An ETCD volume without a location is a directory inside EPHEMERAL. Naming it
// is refused by Talos 1.13 and unnecessary on later ones, so it is left out.
func (c *ClusterClient) EtcdWipeLabels(ctx context.Context) ([]string, error) {
	location := func(id string) (string, bool, error) {
		v, err := safe.StateGetByID[*block.VolumeStatus](ctx, c.COSI(), id)
		switch {
		case state.IsNotFoundError(err):
			return "", false, nil
		case err != nil:
			return "", false, fmt.Errorf("talos: reading the %s volume: %w", id, err)
		}
		return v.TypedSpec().Location, true, nil
	}

	ephemeral, _, err := location(constants.EphemeralPartitionLabel)
	if err != nil {
		return nil, err
	}
	if ephemeral == "" {
		return nil, ErrNoEphemeralVolume
	}
	labels := []string{constants.EphemeralPartitionLabel}

	etcd, present, err := location(constants.EtcdDataVolumeID)
	if err != nil {
		return nil, err
	}
	if present && etcd != "" {
		labels = append(labels, constants.EtcdDataVolumeID)
	}
	return labels, nil
}

// ResetEtcdVolumes wipes the named volumes and reboots the node, without
// leaving etcd first.
//
// Only EPHEMERAL and ETCD can be named, and at least one has to be. Both
// refusals matter: a reset that names no partition wipes the whole system
// disk, STATE and its cluster certificates included.
func (c *ClusterClient) ResetEtcdVolumes(ctx context.Context, labels []string) error {
	if len(labels) == 0 {
		return errors.New("talos: a reset that names no volume would wipe the whole system disk; nothing was sent")
	}
	partitions := make([]*machine.ResetPartitionSpec, 0, len(labels))
	for _, label := range labels {
		if label != constants.EphemeralPartitionLabel && label != constants.EtcdDataVolumeID {
			return fmt.Errorf("talos: %q is not a volume an etcd reset may wipe; nothing was sent", label)
		}
		partitions = append(partitions, &machine.ResetPartitionSpec{Label: label, Wipe: true})
	}

	_, err := c.conn.c.MachineService().Reset(ctx, &machine.ResetRequest{
		Graceful:               false,
		Reboot:                 true,
		Mode:                   machine.ResetRequest_SYSTEM_DISK,
		SystemPartitionsToWipe: partitions,
	})
	return err
}

// BootTime is when the node says it last booted, by its own clock. Comparing
// two of them says whether the node rebooted in between, whatever this
// machine's clock says.
func (c *ClusterClient) BootTime(ctx context.Context) (time.Time, error) {
	resp, err := c.conn.c.MachineService().SystemStat(ctx, &emptypb.Empty{})
	if err != nil {
		return time.Time{}, err
	}
	if len(resp.GetMessages()) == 0 || resp.GetMessages()[0].GetBootTime() == 0 {
		return time.Time{}, fmt.Errorf("talos: %s reports no boot time", c.conn.target.Machine)
	}
	return time.Unix(int64(resp.GetMessages()[0].GetBootTime()), 0), nil //nolint:gosec // a boot time cannot overflow int64
}

// MachineUUID is the SMBIOS identifier the node itself reports, which is what
// the inventory files it under.
func (c *ClusterClient) MachineUUID(ctx context.Context) (model.MachineID, error) {
	info, err := safe.StateGetByID[*hardware.SystemInformation](ctx, c.COSI(), hardware.SystemInformationID)
	if err != nil {
		return "", fmt.Errorf("talos: reading the node's identity: %w", err)
	}
	return model.MachineID(info.TypedSpec().UUID), nil
}
