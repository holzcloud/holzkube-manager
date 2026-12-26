// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talos

import (
	"context"
	"errors"
	"fmt"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"io"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/client"
)

// The upgrade RPCs.
//
// An upgrade is the only operation in this product that replaces a running
// system while it is running, and the shape of the API says so: it is a
// **stream**, not a call that returns when the work is done. The node writes
// the installer's own output and then stops answering, because it is
// rebooting into what it just wrote.
//
// That is why nothing here waits for a node to come back. The stream ending is
// not the upgrade succeeding -- it is the node leaving. What decides whether
// an upgrade worked is a separate read, afterwards, against the node's own
// report of what it is running.

// LifecycleService is the service the streaming upgrade lives on.
//
// It is separate from MachineService because Talos v1.13 moved install and
// upgrade onto it. The deprecated MachineService.Upgrade is called only for a
// node that does not have this service -- see UpgradeLegacy.
const lifecycleService = "/machine.LifecycleService/"

// imageService is where Talos v1.13 moved the image calls.
const imageService = "/machine.ImageService/"

// MethodLifecycleUpgrade and MethodImagePull are the two calls an upgrade
// makes, named here so the deadline class table can carry them.
const (
	MethodLifecycleUpgrade = lifecycleService + "Upgrade"
	MethodImagePull        = imageService + "Pull"
	MethodLegacyUpgrade    = machineService + "Upgrade"
)

// UpgradeProgress is one line of the node's own account of an upgrade.
type UpgradeProgress struct {
	// Message is a line the installer wrote. It is the node's text, not this
	// package's: an upgrade that fails fails inside the installer, and
	// paraphrasing it would remove the only thing that says why.
	Message string

	// ExitCode is set on the final message, and only there. A non-zero one is
	// the installer refusing, which is a different thing from the stream
	// breaking because the node rebooted.
	ExitCode int32
	Exited   bool
}

// UpgradeStream is a running upgrade.
//
// It carries the same release obligation as LogStream and for the same reason:
// the deadline context the stream interceptor derives is released by Close and,
// absent an error, by nothing else.
type UpgradeStream struct {
	s      machine.LifecycleService_UpgradeClient
	cancel context.CancelFunc
}

// installerStore is the containerd the installer image is pulled into and run
// from: the system namespace behind the CRI driver, which is what talosctl uses
// unless told otherwise. Pull and Upgrade must name the same one, or the node
// does not find what it has just pulled. A node with SELinux enforcing refuses
// this store for an upgrade and says so; its in-memory containerd is not
// supported here.
func installerStore() *common.ContainerdInstance {
	return &common.ContainerdInstance{
		Driver:    common.ContainerDriver_CRI,
		Namespace: common.ContainerdNamespace_NS_SYSTEM,
	}
}

// ImagePull pulls an image into the node's containerd.
//
// It is a separate call from Upgrade because the upgrade API requires it: the
// request names an image **that is already on the node**, and the reason is
// worth keeping rather than hiding behind a convenience wrapper. Pulling is
// where a wrong installer reference, an unreachable registry or a schematic
// that does not exist fails -- and it fails while the node is still running
// the system it is running. Failing there costs nothing. Failing after the
// upgrade has started costs the node.
func (c *ClusterClient) ImagePull(ctx context.Context, ref string) error {
	return c.pull(ctx, installerStore(), ref)
}

// ImagePullCRI pulls an image into the namespace the kubelet's container
// runtime uses, which is where the control-plane static pods and kube-proxy
// run from. ImagePull puts an image into the system namespace, where Talos's
// own containers -- the installer, the kubelet -- run. A Kubernetes upgrade
// needs both, and pulling a static pod's image into the system namespace
// would leave the runtime that starts the pod to download it again.
func (c *ClusterClient) ImagePullCRI(ctx context.Context, ref string) error {
	return c.pull(ctx, &common.ContainerdInstance{
		Driver:    common.ContainerDriver_CRI,
		Namespace: common.ContainerdNamespace_NS_CRI,
	}, ref)
}

// pull asks ImageService for the image and waits for the node to be done with
// it. Talos 1.12 has no ImageService and answers Unimplemented, and only then
// is the older unary call made; it is deprecated and goes in Talos 1.18.
func (c *ClusterClient) pull(ctx context.Context, into *common.ContainerdInstance, ref string) error {
	s, err := c.conn.c.ImageService().Pull(ctx, &machine.ImageServicePullRequest{
		Containerd: into,
		ImageRef:   ref,
	})
	for err == nil {
		// The messages are progress and, last, the resolved name. Neither is
		// needed: what is asked is whether the stream ended well.
		_, err = s.Recv()
	}
	switch {
	case errors.Is(err, io.EOF):
		return nil
	case status.Code(err) == codes.Unimplemented:
		return c.conn.c.ImagePull(ctx, into.GetNamespace(), ref) //nolint:staticcheck // Talos 1.12 only
	default:
		return err
	}
}

// Upgrade starts an upgrade and returns the node's own output as it arrives.
//
// It uses LifecycleService rather than the deprecated MachineService.Upgrade,
// which is the supported one and also the only one that streams. The
// difference is not cosmetic: the unary one returns as soon as the node has
// accepted the request, so everything the installer says afterwards -- which
// is everything that says what went wrong -- is lost.
//
// The image must already be on the node. See ImagePull.
//
// It runs the installer and does not restart the node: the caller calls Reboot
// once the installer has exited zero, as talosctl does.
//
// The caller must Close the returned stream.
func (c *ClusterClient) Upgrade(ctx context.Context, ref string) (*UpgradeStream, error) {
	if ref == "" {
		return nil, errors.New("talos: an upgrade must name the installer image to upgrade to; " +
			"there is no default, and a default would be this build's opinion about a node's future")
	}

	streamCtx, cancel := context.WithCancel(ctx)

	s, err := c.conn.c.LifecycleService().Upgrade(streamCtx, &machine.LifecycleServiceUpgradeRequest{
		Containerd: installerStore(),
		Source:     &machine.InstallArtifactsSource{ImageName: ref},
	})
	if err != nil {
		cancel()
		return nil, err
	}
	return &UpgradeStream{s: s, cancel: cancel}, nil
}

// UpgradeLegacy is the upgrade of a node without LifecycleService, which is
// Talos 1.12 (the stream of Upgrade then fails with codes.Unimplemented). The
// node answers, then installs and restarts on its own: the caller must not
// reboot it. It is deprecated and goes in Talos 1.18.
func (c *ClusterClient) UpgradeLegacy(ctx context.Context, ref string) error {
	_, err := c.conn.c.UpgradeWithOptions(ctx, client.WithUpgradeImage(ref)) //nolint:staticcheck // Talos 1.12 only
	return err
}

// Recv returns the next line of the upgrade's output.
//
// io.EOF ends the stream. It is **not** proof the upgrade succeeded: a node
// that is rebooting into the system it just wrote stops answering, and that
// looks the same from here. The answer to that is the version check after the
// reboot, a separate read against the node afterwards.
func (u *UpgradeStream) Recv() (UpgradeProgress, error) {
	msg, err := u.s.Recv()
	if err != nil {
		return UpgradeProgress{}, err
	}

	progress := msg.GetProgress()
	switch r := progress.GetResponse().(type) {
	case *machine.LifecycleServiceInstallProgress_Message:
		return UpgradeProgress{Message: r.Message}, nil
	case *machine.LifecycleServiceInstallProgress_ExitCode:
		return UpgradeProgress{ExitCode: r.ExitCode, Exited: true}, nil
	default:
		// A message shape this build does not know. Reported as an empty line
		// rather than dropped: a stream that silently skips what it cannot
		// read is a stream whose output is not the node's output.
		return UpgradeProgress{}, nil
	}
}

// Close releases the stream.
func (u *UpgradeStream) Close() error {
	u.cancel()
	return nil
}

// Drain reads an upgrade stream to its end, handing each line to onLine.
//
// It exists because every caller wants the same thing and the same three
// endings, and getting the third one wrong is the failure this whole file is
// about:
//
//   - io.EOF, the end of the stream. Success is the exit code zero before it,
//     which the caller has to see in onLine.
//   - a non-zero exit code, which is the installer refusing. That is a
//     failure, and the node is still running what it was running.
//   - any other error, which is the connection going away mid-upgrade or a
//     node without this service. It is reported as it came.
func (u *UpgradeStream) Drain(onLine func(UpgradeProgress)) error {
	for {
		p, err := u.Recv()
		switch {
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return err
		}

		if onLine != nil {
			onLine(p)
		}
		if p.Exited && p.ExitCode != 0 {
			return fmt.Errorf("talos: the installer exited with status %d; the node is still "+
				"running the system it was running", p.ExitCode)
		}
	}
}
