// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package machineconfig_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/machineconfig"
)

// What a node accepts depends on its Talos version, so these proofs plan against
// a simulated node of each kind and then do what the verdict says.

var changes = map[string]string{
	"sysctls":  "machine:\n  sysctls:\n    net.core.somaxconn: \"1024\"\n",
	"certSANs": ownPatch,
	"env":      "machine:\n  env:\n    HTTPS_PROXY: http://proxy.example.com:3128\n",
	"files":    "machine:\n  files:\n    - path: /var/etc/note\n      op: create\n      content: hello\n      permissions: 420\n",
	"udev":     "machine:\n  udev:\n    rules:\n      - 'SUBSYSTEM==\"drm\", KERNEL==\"renderD*\", GROUP=\"44\", MODE=\"0660\"'\n",
	"feature":  "machine:\n  features:\n    diskQuotaSupport: false\n",
}

func TestTheRecommendedModeIsOneTheNodeTakes(t *testing.T) {
	t.Parallel()

	// The changes that only a boot brings into effect, per version.
	boot := map[string]map[string]bool{
		"v1.12.6": {"env": true, "files": true, "udev": true, "feature": true},
		"v1.13.9": {"env": true, "files": true, "udev": true, "feature": true},
		"v1.14.8": {"env": true, "files": true, "feature": true},
		"v1.15.0": {"env": true, "files": true, "feature": true},
	}
	for version, needsBoot := range boot {
		for name, patch := range changes {
			t.Run(version+"/"+name, func(t *testing.T) {
				t.Parallel()
				n := newPlanNodeAt(t, version)
				svc := n.service()
				p := n.plan(svc, patch)

				if p.Verdict.RebootRequired != needsBoot[name] {
					t.Errorf("reboot required = %v, want %v: %v", p.Verdict.RebootRequired, needsBoot[name], p.Verdict.Sentences)
				}
				old := version < "v1.14"
				want := machineconfig.ModeNoReboot
				switch {
				case needsBoot[name] && old:
					want = machineconfig.ModeReboot
				case needsBoot[name]:
					want = machineconfig.ModeStaged
				}
				if p.Verdict.Mode != want {
					t.Errorf("mode = %q, want %q", p.Verdict.Mode, want)
				}
				raw, err := json.Marshal(p.Verdict)
				if err != nil {
					t.Fatal(err)
				}
				has := `"reboot_mode_available":false`
				if old {
					has = `"reboot_mode_available":true`
				}
				if !strings.Contains(string(raw), has) {
					t.Errorf("the verdict %s does not carry %s", raw, has)
				}
				if err := n.apply(svc, patch, p.Verdict.Mode, p.BaseDigest); err != nil {
					t.Errorf("the node refused the recommended mode %q: %v", p.Verdict.Mode, err)
				}
			})
		}
	}
}

func TestStagedThenRebootDoesWhatRebootModeDid(t *testing.T) {
	t.Parallel()

	n := newPlanNodeAt(t, "v1.15.0")
	svc := n.service()
	p := n.plan(svc, changes["env"])
	if err := n.apply(svc, changes["env"], machineconfig.ModeStaged, p.BaseDigest); err != nil {
		t.Fatalf("staged: %v", err)
	}
	if strings.Contains(n.raw(), "HTTPS_PROXY") {
		t.Fatal("a staged configuration is active before the reboot")
	}

	ctx, cancel := n.ctx()
	defer cancel()
	cc, err := n.client(ctx, "m1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cc.Close() }()
	if err := cc.Reboot(ctx); err != nil {
		t.Fatalf("reboot: %v", err)
	}
	if !strings.Contains(n.raw(), "HTTPS_PROXY") {
		t.Fatal("the staged configuration is not active after the reboot")
	}
}

func TestRebootModeIsRefusedInWordsOnANodeThatDroppedIt(t *testing.T) {
	t.Parallel()

	n := newPlanNodeAt(t, "v1.14.8")
	svc := n.service()
	p := n.plan(svc, ownPatch)
	err := n.apply(svc, ownPatch, machineconfig.ModeReboot, p.BaseDigest)
	if err == nil || !strings.Contains(err.Error(), "staged") {
		t.Fatalf("reboot mode on v1.14 returned %v, want a refusal that names staged", err)
	}
	if strings.Contains(n.raw(), "10.0.0.9") {
		t.Error("the refused patch is on the node")
	}
}

func TestTryIsSaidToRevertWhateverHappens(t *testing.T) {
	t.Parallel()

	v := machineconfig.ModeFor([]string{".machine.network.hostname"})
	text := strings.Join(v.Sentences, " ")
	if strings.Contains(text, "if the node becomes unreachable") || !strings.Contains(text, "whether or not") {
		t.Errorf("try reads %q; the node reverts it after the timeout in every case", text)
	}
}
