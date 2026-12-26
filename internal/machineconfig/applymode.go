// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package machineconfig

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/talos"
)

// Which apply mode a change needs, computed rather than guessed.
//
// The modes offered here, and choosing wrong is not a failure that announces
// itself. What they do depends on the node's Talos version:
//
//   - `no-reboot` applies now. Up to v1.13 the node refuses it outright for a
//     change that needs a reboot; from v1.14 it takes any change, and one that
//     only a boot brings into effect waits without saying so.
//   - `reboot` applies and restarts. It exists up to v1.13 only: from v1.14 the
//     same is done by `staged` followed by a reboot of the node.
//   - `staged` writes the configuration for the *next* boot and changes
//     nothing now. A second staged apply silently replaces the first.
//   - `try` applies with a timer and rolls back when it runs out, whether or
//     not the node stayed reachable. It is what stands between a network change
//     and a node nobody can reach.
//
// The table below is a whitelist: a path that is not in it needs a reboot.
// That default is the conservative one -- it over-reports rather than
// under-reports -- and the alternative would be a config change that claims
// to take effect immediately and does not.

// Mode is a Talos apply mode.
type Mode string

const (
	// ModeNoReboot applies immediately without restarting the node.
	ModeNoReboot Mode = "no-reboot"

	// ModeReboot applies and restarts the node.
	ModeReboot Mode = "reboot"

	// ModeStaged writes the configuration for the next boot.
	ModeStaged Mode = "staged"

	// ModeTry applies with a rollback timer.
	ModeTry Mode = "try"
)

// TryTimeout is how long a `try` apply waits before rolling back.
//
// Sixty seconds is Talos's own default and is the number the UI counts down.
// It is a constant here rather than a setting, because the countdown on the
// screen and the timer on the node have to be the same number or the screen is
// lying about how long is left.
const TryTimeout = 60 * time.Second

// noRebootPaths are the configuration paths Talos applies without a restart.
//
// The list is a whitelist and anything not on it is reported as needing a
// reboot. It is curated and shipped in the binary, for the reason the
// compatibility matrix is: there is no machine-readable upstream source, and
// a wrong entry here is a change that reports success and does nothing.
//
// A prefix matches its children: `.machine.network` covers
// `.machine.network.interfaces[0].addresses`.
var noRebootPaths = []string{
	".debug",
	".cluster",
	".machine.time",
	".machine.network",
	".machine.sysctls",
	".machine.sysfs",
	".machine.logging",
	".machine.controlplane",
	".machine.kubelet",
	".machine.kernel",
	".machine.registries",
	".machine.nodeLabels",
	".machine.nodeAnnotations",
	".machine.nodeTaints",
	".machine.certSANs",
	".machine.pods",
	".machine.seccompProfiles",

	// Not the whole of .machine.features: these five are the ones a node
	// changes while running.
	".machine.features.kubernetesTalosAPIAccess",
	".machine.features.kubePrism",
	".machine.features.hostDNS",
	".machine.features.imageCache",
	".machine.features.nodeAddressSortAlgorithm",

	// The two authority fields a CA rotation writes. Talos applies
	// them by restarting the services that hold them -- apid and trustd -- and
	// `talosctl rotate-ca` rotates without rebooting anything, which is the
	// basis for these two entries. Without them the rotation's own applies
	// would be reported as needing a reboot, and a reboot per node per pass is
	// four reboots of every machine in the cluster for a change none of them
	// needs.
	".machine.ca",
	".machine.acceptedCAs",
}

// noRebootSince114 are the paths that apply while running from Talos v1.14 only.
var noRebootSince114 = []string{
	// The udev rules have a controller that rewrites them and reloads udevd.
	".machine.udev",
}

// bootOnlyPaths are accepted without a word by a no-reboot apply from Talos
// v1.14 and read at boot only: the environment of the services, and the files
// written by the boot sequence. They are named so the sentence can say so.
var bootOnlyPaths = []string{".machine.env", ".machine.files"}

// installPrefix is the path whose changes report success and do nothing until
// the next install or upgrade.
//
// It is singled out because it is the one case where Talos's answer is
// actively misleading: the apply succeeds, the node reports the new
// configuration, and the disk it would install to is unchanged until somebody
// runs an upgrade. An operator who read "applied" and walked away has a node
// that will surprise them months later.
const installPrefix = ".machine.install"

// networkPrefix is the path that can make a node unreachable.
const networkPrefix = ".machine.network"

// Verdict is what holzkube-manager says about a set of changed paths.
type Verdict struct {
	// Mode is the mode holzkube-manager recommends. It is a recommendation and not a
	// decision: the operator chooses, and the screen shows why.
	Mode Mode `json:"mode"`

	// RebootModeAvailable reports that the node's Talos has the `reboot` apply
	// mode (up to v1.13). Without it, a change that needs a boot is staged and
	// the node restarted afterwards.
	RebootModeAvailable bool `json:"reboot_mode_available"`

	// RebootRequired reports that at least one changed path is outside the
	// no-reboot whitelist.
	RebootRequired bool `json:"reboot_required"`

	// RebootPaths are the paths that force it, so the sentence "this needs a
	// reboot" can be followed by "because of this".
	RebootPaths []string `json:"reboot_paths,omitempty"`

	// InstallOnly are `.machine.install` paths: they will apply and do nothing
	// until the next install or upgrade.
	InstallOnly []string `json:"install_only,omitempty"`

	// NetworkPaths are `.machine.network` paths. When any are present, `try`
	// is recommended and TrySeconds is the countdown.
	NetworkPaths []string `json:"network_paths,omitempty"`
	TrySeconds   int      `json:"try_seconds,omitempty"`

	// Sentences are the whole verdict in words, in the order they should be
	// read. The screen renders these rather than re-deriving prose from the
	// flags, so the words and the flags cannot disagree.
	Sentences []string `json:"sentences"`
}

// ModeFor computes the apply mode a set of changed paths needs.
//
// paths are dotted, rooted at the document: `.machine.network.hostname`.
// It is the verdict for a node up to Talos v1.13; where the node's version is
// known, ModeForVersion is the one to ask.
func ModeFor(paths []string) Verdict { return ModeForVersion(paths, "") }

// ModeForVersion is ModeFor for a node running talosVersion.
func ModeForVersion(paths []string, talosVersion string) Verdict {
	v := Verdict{Mode: ModeNoReboot, RebootModeAvailable: !talos.NoRebootApplyMode(talosVersion)}

	for _, p := range paths {
		switch {
		case strings.HasPrefix(p, installPrefix):
			v.InstallOnly = append(v.InstallOnly, p)
		case strings.HasPrefix(p, networkPrefix):
			v.NetworkPaths = append(v.NetworkPaths, p)
		}

		if !noReboot(p) && (v.RebootModeAvailable || !under(p, noRebootSince114)) {
			v.RebootRequired = true
			v.RebootPaths = append(v.RebootPaths, p)
		}
	}

	sort.Strings(v.RebootPaths)
	sort.Strings(v.InstallOnly)
	sort.Strings(v.NetworkPaths)

	switch {
	case v.RebootRequired && v.RebootModeAvailable:
		v.Mode = ModeReboot
	case v.RebootRequired:
		v.Mode = ModeStaged
	case len(v.NetworkPaths) > 0:
		// A network change that is wrong makes the node unreachable, and an
		// unreachable node cannot be told to undo it. `try` is the only mode
		// that survives that mistake.
		v.Mode = ModeTry
		v.TrySeconds = int(TryTimeout / time.Second)
	default:
		v.Mode = ModeNoReboot
	}

	v.Sentences = sentencesFor(v, len(paths))
	return v
}

func noReboot(path string) bool {
	// `.machine.install` is *not* on the no-reboot list even though applying
	// it never restarts anything, because "no reboot needed" would read as
	// "takes effect now" -- and it does not. It is called out separately
	// instead.
	if strings.HasPrefix(path, installPrefix) {
		return false
	}
	return under(path, noRebootPaths)
}

// under reports whether path is one of the prefixes or a child of one.
func under(path string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool {
		return path == prefix || strings.HasPrefix(path, prefix+".") || strings.HasPrefix(path, prefix+"[")
	})
}

func sentencesFor(v Verdict, total int) []string {
	var out []string

	if total == 0 {
		return []string{"Nothing changes."}
	}

	switch v.Mode {
	case ModeNoReboot:
		out = append(out, "This applies immediately without restarting the node.")
	case ModeTry:
		out = append(out, fmt.Sprintf(
			"This changes the node's network. Try it first with the rollback timer: the node undoes the change by itself "+
				"after %d seconds, whether or not it stayed reachable, so a mistake costs a wait "+
				"and not the node. To keep the change, plan again and apply it in no-reboot mode.",
			v.TrySeconds))
	case ModeReboot:
		out = append(out, fmt.Sprintf(
			"This needs a reboot: %s %s outside what Talos can change while running.",
			joinPaths(v.RebootPaths),
			plural(len(v.RebootPaths), "is", "are")))
	case ModeStaged:
		out = append(out, fmt.Sprintf(
			"This takes effect only after a reboot: %s cannot be counted on to change while the "+
				"node runs. Talos 1.14 and later cannot apply and reboot in one step: apply it as "+
				"staged, then restart the node.",
			joinPaths(v.RebootPaths)))
		var quiet []string
		for _, p := range v.RebootPaths {
			if under(p, bootOnlyPaths) {
				quiet = append(quiet, p)
			}
		}
		if len(quiet) > 0 {
			out = append(out, fmt.Sprintf(
				"In no-reboot mode the node would accept %s without an error and still use the old "+
					"value until it boots.", joinPaths(quiet)))
		}
	}

	if len(v.InstallOnly) > 0 {
		out = append(out, fmt.Sprintf(
			"%s %s only at the next install or upgrade. The apply will report success and the "+
				"node's install settings will not change until then.",
			joinPaths(v.InstallOnly),
			plural(len(v.InstallOnly), "takes effect", "take effect")))
	}

	if len(v.NetworkPaths) > 0 && v.RebootRequired {
		out = append(out, "It also changes the network, so check the addresses carefully: "+
			"the reboot is what applies them, and there is no rollback timer on a reboot.")
	}

	return out
}

func joinPaths(paths []string) string {
	if len(paths) == 1 {
		return paths[0]
	}
	if len(paths) <= 3 {
		return strings.Join(paths[:len(paths)-1], ", ") + " and " + paths[len(paths)-1]
	}
	return fmt.Sprintf("%s and %d more", strings.Join(paths[:3], ", "), len(paths)-3)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// NoRebootPaths returns the whitelist of every supported version, so a test can walk it rather than
// restate it.
func NoRebootPaths() []string { return append([]string(nil), noRebootPaths...) }

// operatorPaths are the configuration paths an Operator may change. Everything
// else gives whoever changes it more than node settings, or has not been shown
// not to: code or files on the node as root, a manifest or an image for the
// cluster, secrets and trust roots, kernel settings. It is a list of what is
// allowed, so that a field a later Talos adds, or one nobody thought about, is
// an Admin's until somebody decides otherwise.
var operatorPaths = []string{
	".machine.network",
	".machine.time",
	".machine.certSANs",
	".machine.nodeLabels",
	".machine.nodeAnnotations",
	".machine.nodeTaints",
	".machine.kubelet.nodeIP",
}

// AdminOnlyPaths returns, sorted, the changed paths among paths that only an
// Admin may change: all those not at or below one of operatorPaths. A section
// added or removed as a whole is reported under its own path, so adding
// `.machine.kubelet` is an Admin's even when all it holds is nodeIP.
//
// The table above describes the first document, whose paths are rooted
// (`.machine...`). Every path without that dot is in another document (see
// Compare), and all of those are an Admin's: kubelet image and arguments,
// registry mirrors and trusted roots live there, and a list of kinds would be
// behind with every Talos release.
func AdminOnlyPaths(paths []string) []string {
	var out []string
	for _, p := range paths {
		allowed := false
		for _, prefix := range operatorPaths {
			if p == prefix || strings.HasPrefix(p, prefix+".") || strings.HasPrefix(p, prefix+"[") {
				allowed = true
				break
			}
		}
		if !allowed {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}
