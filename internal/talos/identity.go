// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talos

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/siderolabs/talos/pkg/machinery/resources/hardware"
)

var (
	// ErrWrongMachine reports that the node at an address is not the machine
	// that was asked for.
	ErrWrongMachine = errors.New("talos: another machine answers at this address")

	// ErrUnverifiedMachine reports a node that answered and would not say who
	// it is. Nothing is done to it.
	ErrUnverifiedMachine = errors.New("talos: the node did not say which machine it is")
)

// verifyMachine reads the node's UUID and compares it with the target's.
func verifyMachine(ctx context.Context, c *ClusterClient) error {
	ctx, cancel := context.WithTimeout(ctx, ProbeDeadline)
	defer cancel()

	want := c.conn.target.Machine
	info, err := safe.StateGetByID[*hardware.SystemInformation](ctx, c.COSI(), hardware.SystemInformationID)
	if err != nil {
		return fmt.Errorf("%w (expected %s): %w", ErrUnverifiedMachine, want, err)
	}
	if got := info.TypedSpec().UUID; !strings.EqualFold(got, string(want)) {
		return fmt.Errorf("%w: it is %s, not %s. Nothing was done to it; refresh the cluster so "+
			"the addresses are read again", ErrWrongMachine, got, want)
	}
	return nil
}
