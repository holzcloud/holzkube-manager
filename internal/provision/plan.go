// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/diskencryption"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talos"
)

// What the wizard shows before anything is written, and what it refuses.

// ErrWrongMachine reports that the machine at an address is not the one the
// plan was made for.
//
// It is the last check before the configuration is applied, and it is the one
// that matters most: hitting the wrong machine wipes it. Between the operator
// reading a wizard and clicking apply, a DHCP lease can move and a machine can
// reboot into something else.
var ErrWrongMachine = errors.New("provision: the machine at this address is not the one this plan is for")

// ErrNotInMaintenance reports a machine that is not waiting for a
// configuration.
var ErrNotInMaintenance = errors.New("provision: the machine at this address is not in maintenance mode")

// Candidate is everything the wizard shows about a machine before the apply.
type Candidate struct {
	Addr string          `json:"addr"`
	UUID model.MachineID `json:"uuid"`

	TalosVersion string `json:"talos_version"`
	Hostname     string `json:"hostname,omitempty"`

	// Fingerprint is what this machine presented. See MaintenanceWarning for
	// what it is and is not worth.
	Fingerprint string `json:"fingerprint,omitempty"`

	// MACs and Disks are how a person tells one identical mini-PC from
	// another. The UUID is the key holzkube-manager uses; the MAC is the one an
	// operator can read off a label.
	MACs  []string `json:"macs,omitempty"`
	Disks []Disk   `json:"disks"`

	// Warnings are the things that are true of this machine right now and will
	// otherwise produce a failure that looks like something else.
	Warnings []string `json:"warnings,omitempty"`
}

// Disk is one candidate install target, with everything the picker shows.
type Disk struct {
	Device     string `json:"device"`
	Size       uint64 `json:"size"`
	PrettySize string `json:"pretty_size,omitempty"`
	Model      string `json:"model,omitempty"`
	Serial     string `json:"serial,omitempty"`
	Transport  string `json:"transport,omitempty"`

	// System marks the disk Talos is or would be installed on. It is shown
	// rather than pre-selected: on a machine that has been installed before,
	// choosing it is the ordinary thing and on a fresh one it means nothing.
	System bool `json:"system"`
}

// Inspect reads a machine in maintenance mode.
func Inspect(
	ctx context.Context, d talos.Dialer, addr string, creds talos.Creds, mode talos.Mode,
) (Candidate, error) {
	target := talos.Target{Machine: model.MachineID("candidate:" + addr), Addr: addr}

	mc, err := talos.NewMaintenanceClient(ctx, d, target, creds, mode)
	if err != nil {
		return Candidate{}, err
	}
	defer mc.Close() //nolint:errcheck // the inspection's verdict is its own

	facts, err := mc.NodeFacts(ctx)
	if err != nil {
		return Candidate{}, err
	}

	c := Candidate{
		Addr:         addr,
		UUID:         facts.UUID,
		TalosVersion: facts.TalosVersion,
		Hostname:     facts.Hostname,
	}
	for _, link := range facts.Links {
		if link.HardwareAddr != "" && link.Kind != "loopback" {
			c.MACs = append(c.MACs, link.HardwareAddr)
		}
	}

	version, err := mc.Version(ctx)
	if err == nil && version != "" {
		c.TalosVersion = version
	}

	disks, err := mc.Disks(ctx)
	if err != nil {
		return Candidate{}, err
	}
	for _, d := range disks {
		c.Disks = append(c.Disks, Disk{
			Device:     d.Device,
			Size:       d.Size,
			PrettySize: prettySize(d.Size),
			Model:      d.Model,
			Serial:     d.Serial,
			Transport:  d.Type,
			System:     d.System,
		})
	}

	if fp, err := talos.ServerFingerprint(ctx, d, target); err == nil {
		c.Fingerprint = fp
	}

	// The two warnings that are about how this machine boots rather than about
	// anything holzkube-manager does, and that each produce a failure that looks like
	// something else.
	c.Warnings = append(c.Warnings, ShadowedISOWarning, NoDHCPWarning)

	for _, d := range c.Disks {
		if d.System {
			c.Warnings = append(c.Warnings, fmt.Sprintf(
				"%s is marked as this machine's system disk, which means Talos has been installed "+
					"on it before. Installing to it replaces that installation.", d.Device))
		}
	}

	return c, nil
}

// Request is a provisioning plan as the operator assembled it.
type Request struct {
	Addr string          `json:"addr"`
	UUID model.MachineID `json:"uuid"`

	Cluster      model.ClusterID `json:"cluster"`
	ControlPlane bool            `json:"control_plane"`

	// InstallDisk is the device Talos installs to, e.g. "/dev/nvme0n1".
	InstallDisk string `json:"install_disk"`

	// SchematicID is the Image Factory schematic. It is the *same* id as the
	// ISO the machine booted, and `.machine.install.image` is built from it --
	// see InstallImage for why that is not optional.
	SchematicID string `json:"schematic_id"`

	// TalosVersion is the version to install, and the version the install
	// image is built for.
	TalosVersion string `json:"talos_version"`

	// Fingerprint pins the machine's certificate. A plan without it is refused.
	Fingerprint string `json:"fingerprint,omitempty"`

	// Hostname is what the node will call itself.
	Hostname string `json:"hostname,omitempty"`

	// PatchIDs are stored patches applied to the generated configuration.
	PatchIDs []string `json:"patch_ids,omitempty"`

	// Encryption, when set, encrypts the node's system volumes at install.
	//
	// At install, and only then: Talos encrypts a system volume when the
	// volume is empty, so this is the one moment in a machine's life when the
	// answer can still be yes. A node that is already installed cannot be
	// encrypted by changing its configuration -- it keeps its plaintext
	// partitions and reports nothing -- which is why this lives on the
	// provisioning request rather than anywhere a running node can be reached.
	Encryption *diskencryption.Request `json:"encryption,omitempty"`

	// SecureBoot says the machine booted the SecureBoot variant of its
	// schematic.
	//
	// A schematic id does not carry it: one id resolves under
	// `metal-installer` and under `metal-installer-secureboot`, picked by
	// repository name alone -- two different images up to v1.13, one signed
	// image on the public Factory from v1.14. The only party who knows which
	// variant booted is whoever wrote the USB stick, and this is their answer.
	SecureBoot bool `json:"secureboot,omitempty"`

	// InstallerImage is the exact reference `.machine.install.image` gets.
	//
	// It is **resolved** rather than built, by the Image Factory client, and
	// carried on the request so that the reference an operator confirmed is
	// the reference that gets written. It replaced a hand-assembled string
	// that was wrong in three ways at once, each of them silent:
	//
	//   - it never carried SecureBoot, so up to v1.13 a machine booted from a
	//     SecureBoot ISO installed a system that is not SecureBoot. Those
	//     versions require the SecureBoot installer for that -- it carries the
	//     signed UKI and systemd-boot, and no machine-config flag substitutes
	//     for it.
	//   - it hard-coded the legacy `installer` repository rather than asking
	//     which name answers. internal/imagefactory keeps an ordered candidate
	//     list precisely because the answer varies, and warns when it had to
	//     fall back.
	//   - it hard-coded `factory.talos.dev`, so an installation pointed at a
	//     private Factory with --image-factory provisioned nodes that pull
	//     their installer from the public one.
	InstallerImage string `json:"installer_image,omitempty"`
}

// Validate checks a request against the cluster it is for.
//
// controlPlaneCount is how many control-plane nodes the cluster already has,
// so the even-count warning can be about the cluster as it will be rather than
// as it is.
func (r Request) Validate(controlPlaneCount int) (warnings []string, err error) {
	if r.Addr == "" {
		return nil, errors.New("provision: name the machine's address")
	}
	if r.UUID == "" {
		return nil, errors.New("provision: the plan must name the machine's UUID; " +
			"it is what the check immediately before the apply compares against")
	}
	if strings.TrimSpace(r.Fingerprint) == "" {
		return nil, errors.New("provision: the plan must carry the fingerprint of the machine's " +
			"certificate. The configuration holds the cluster's CA keys, and without it they " +
			"would be sent to whatever answers at the address")
	}
	if r.Cluster == "" {
		return nil, errors.New("provision: name the cluster this machine joins")
	}
	if r.InstallerImage == "" {
		return nil, errors.New("provision: the plan carries no installer reference. It is " +
			"resolved against the Image Factory rather than assembled here, and a request that " +
			"reaches this point without one would install whatever a default produced")
	}
	if r.InstallDisk == "" {
		return nil, errors.New("provision: choose the disk Talos installs to")
	}
	if r.TalosVersion == "" {
		return nil, errors.New("provision: name the Talos version to install")
	}
	if r.SchematicID == "" {
		// Not fatal: a machine booted from a stock ISO has no schematic, and
		// refusing would make the ordinary case impossible. But it is said out
		// loud, because the consequence arrives later and looks like something
		// else.
		warnings = append(warnings, "This plan names no Image Factory schematic, so the installed "+
			"system will be stock Talos. If the machine booted from an ISO with system extensions, "+
			"those extensions will not be on the installed system.")
	}

	if r.ControlPlane {
		after := controlPlaneCount + 1
		if after%2 == 0 {
			warnings = append(warnings, fmt.Sprintf(
				"This would make %d control-plane nodes. etcd needs an odd number to have a "+
					"quorum -- 1, 3 or 5 -- and an even number gives you the failure tolerance of "+
					"the odd number below it while costing an extra machine.", after))
		}
	}

	if r.Encryption != nil && r.Encryption.Enabled() {
		if err := r.Encryption.Validate(r.SecureBoot); err != nil {
			return nil, err
		}
		// Not a refusal. Encrypting one system volume and not the other is a
		// choice an operator can mean, and the sentence says which one is left
		// in the clear -- but it belongs on the confirmation screen rather
		// than only in a field somebody ticked two steps earlier.
		if !r.Encryption.State || !r.Encryption.Ephemeral {
			warnings = append(warnings, r.Encryption.Sentence())
		}
	}

	return warnings, nil
}

// InstallImage builds an installer reference by hand.
//
// **It is wrong in three ways, and neither provisioning nor upgrade uses it.**
// Both carry a reference resolved by imagefactory.Client.InstallerImage, which
// asks which repository name answers, carries SecureBoot, and builds against the
// Factory this installation was configured with.
//
// The three:
//
//   - **SecureBoot is not in it.** Up to v1.13, upgrading a SecureBoot node
//     with the ordinary installer produces a node that is no longer SecureBoot;
//     no machine-config flag substitutes for the SecureBoot installer. From
//     v1.14 the public Factory serves one signed image under both names, but a
//     self-hosted one may not.
//   - **The repository name is assumed**, not resolved. internal/imagefactory
//     keeps an ordered candidate list because which name answers varies, and
//     it warns when it falls back. Measured against the public Factory on
//     2026-09-14 at v1.13.9, the assumed legacy name and the preferred one
//     resolve to the same digest -- so this half was a latent risk rather than
//     an observed wrong image at that version. The names are not guaranteed to
//     agree, which is the whole reason the resolver exists.
//   - **The Factory host is hard-coded**, so it names the public Factory
//     whatever this installation was configured with.
func InstallImage(schematicID, talosVersion string) string {
	if schematicID == "" {
		return StockInstaller(talosVersion)
	}
	return "factory.talos.dev/installer/" + schematicID + ":" + talosVersion
}

// StockInstaller is the reference for a machine that was not built from an
// Image Factory schematic.
//
// It is the one case where there is nothing to resolve: no schematic means no
// Factory repository, and Talos's own published installer is the answer. Every
// other case goes through imagefactory.Client.InstallerImage, which asks which
// repository name answers rather than assuming one, carries SecureBoot, and
// builds the reference against the Factory this installation was actually
// configured with.
func StockInstaller(talosVersion string) string {
	return "ghcr.io/siderolabs/installer:" + talosVersion
}

// VerifyMachine is the identity check immediately before the write.
//
// It reconnects, reads the UUID, and refuses if it is not the one the plan
// names. The reconnection is the point -- checking against the identity read
// during the wizard would be checking a memory rather than the machine.
func VerifyMachine(
	ctx context.Context, d talos.Dialer, addr string, want model.MachineID, creds talos.Creds, mode talos.Mode,
) error {
	target := talos.Target{Machine: model.MachineID("verify:" + addr), Addr: addr}

	mc, err := talos.NewMaintenanceClient(ctx, d, target, creds, mode)
	if err != nil {
		return err
	}
	defer mc.Close() //nolint:errcheck // the verdict is the read's

	facts, err := mc.NodeFacts(ctx)
	if err != nil {
		return err
	}

	if facts.UUID != want {
		return fmt.Errorf("%w: %s answers with UUID %s, and this plan is for %s. "+
			"Nothing has been written. A DHCP lease moving between two machines produces exactly "+
			"this, and applying anyway would wipe the wrong one",
			ErrWrongMachine, addr, facts.UUID, want)
	}
	return nil
}

// ReappearBudget is how long a machine is expected to take between accepting
// its configuration and answering as a cluster node.
//
// It is an expectation and not a timeout: the probe below reports elapsed time
// against it rather than failing at it, because a machine that takes longer
// than expected has not failed, it is slow -- and the operator needs to know
// which.
//
// The number is an estimate rather than a measurement, and it is written here
// rather than guessed at each call site so that replacing it with a measured
// one is one edit.
const ReappearBudget = 8 * time.Minute

// ReappearState is one of the three answers the probe can give.
type ReappearState string

const (
	// ReappearInstalling is the machine still doing what it was told: it does
	// not answer, and it has not been longer than expected.
	ReappearInstalling ReappearState = "installing"

	// ReappearOverdue is the machine still not answering past the budget.
	// It is not a failure -- an install on a slow disk takes longer -- but it
	// is the moment an operator should look at the console.
	ReappearOverdue ReappearState = "overdue"

	// ReappearBack is the machine answering as a configured node.
	ReappearBack ReappearState = "back"

	// ReappearStillMaintenance is the machine answering and still in
	// maintenance mode, which means the configuration did not take.
	//
	// It is its own state because it is the one outcome that will never
	// resolve itself by waiting, and a progress display that showed it as
	// "installing" would wait forever.
	ReappearStillMaintenance ReappearState = "still-in-maintenance"
)

// Reappearance is the probe's answer.
//
// It is a state plus two numbers rather than a spinner, on purpose: a spinner
// says "something is happening" and cannot say "this has taken twice as long as
// it should".
type Reappearance struct {
	State   ReappearState `json:"state"`
	Elapsed time.Duration `json:"elapsed_seconds"`
	Budget  time.Duration `json:"budget_seconds"`

	// Sentence is what the screen says, including the two numbers.
	Sentence string `json:"sentence"`
}

// Probe asks whether a machine has come back, and how long it has been.
func Probe(
	ctx context.Context,
	d talos.Dialer,
	addr string,
	uuid model.MachineID,
	clusterCreds talos.Creds,
	maintenanceCreds talos.Creds,
	since time.Time,
	mode talos.Mode,
) Reappearance {
	elapsed := time.Since(since)
	r := Reappearance{Elapsed: elapsed, Budget: ReappearBudget}

	target := talos.Target{Cluster: "", Machine: uuid, Addr: addr, VerifyMachine: true}

	// The cluster credentials first: answering under them is the outcome that
	// was wanted, and asking about it first means the good case is not behind
	// a probe that is expected to fail.
	probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	if cc, err := talos.NewClusterClient(probeCtx, d, target, clusterCreds, mode); err == nil {
		defer cc.Close() //nolint:errcheck // the probe's verdict is its own
		if _, err := cc.Probe(probeCtx); err == nil {
			r.State = ReappearBack
			r.Sentence = fmt.Sprintf("The machine is answering as a cluster node, %s after it "+
				"accepted its configuration.", round(elapsed))
			return r
		}
	}

	// Still in maintenance mode? That never resolves itself by waiting.
	if mc, err := talos.NewMaintenanceClient(probeCtx, d, target, maintenanceCreds, mode); err == nil {
		defer mc.Close() //nolint:errcheck // as above
		if _, err := mc.Version(probeCtx); err == nil {
			r.State = ReappearStillMaintenance
			r.Sentence = "The machine is answering, and it is still in maintenance mode. " +
				"The configuration did not take. Waiting will not change that."
			return r
		}
	}

	if elapsed > ReappearBudget {
		r.State = ReappearOverdue
		r.Sentence = fmt.Sprintf(
			"The machine has not answered for %s. An install usually takes about %s. "+
				"It has not failed -- a slow disk takes longer -- but this is the point at which "+
				"the machine's own console is worth looking at.",
			round(elapsed), round(ReappearBudget))
		return r
	}

	r.State = ReappearInstalling
	r.Sentence = fmt.Sprintf("Installing. %s elapsed of about %s expected.",
		round(elapsed), round(ReappearBudget))
	return r
}

// CNINotice explains the NotReady a fresh cluster shows.
//
// A node that has installed, joined and is running Talos correctly reports
// Kubernetes as NotReady until a CNI is installed. It is the normal state of a
// freshly provisioned cluster, it lasts until somebody applies a network
// plugin, and shown in red it is the single most common reason to think a
// working provisioning run failed.
const CNINotice = "Talos is healthy and Kubernetes reports NotReady. Before a CNI (a network " +
	"plugin such as Cilium or Flannel) is installed, that is what a correctly provisioned node " +
	"looks like -- the kubelet is running and has no pod network yet. It is not a failure of this " +
	"provisioning run."

func round(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

// prettySize renders a byte count the way Talos does.
func prettySize(n uint64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "kMGTPE"[exp])
}
