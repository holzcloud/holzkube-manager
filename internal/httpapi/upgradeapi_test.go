// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"log/slog"
	"os"

	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store/fsstore"
	"github.com/holzcloud/holzkube-manager/internal/talos"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
	"github.com/holzcloud/holzkube-manager/internal/upgrade"
)

// The upgrade surface through the real router.
//
// What these are about is the shape of the answers, not the rolling upgrade
// itself: a plan that is blocked says why on the screen, a member list names
// hostnames, and the submission needs the same three gates every other
// destructive route needs.

type upgradeHarness struct {
	restoreDir string
	*inventoryHarness
	machine model.MachineID
}

func newUpgradeHarness(t *testing.T) *upgradeHarness {
	t.Helper()
	return newUpgradeHarnessWith(t, false)
}

// newUpgradeHarnessWith is newUpgradeHarness with the node's SecureBoot state
// chosen, because the installer an upgrade writes depends on it.
func newUpgradeHarnessWith(t *testing.T, secureBoot bool) *upgradeHarness {
	t.Helper()
	return newUpgradeHarnessOptions(t, upgradeHarnessOptions{SecureBoot: secureBoot})
}

// upgradeHarnessOptions is what a test may choose about the simulated node and
// the services around it. Every field's zero value is what the harness always
// did, so a test that sets none of them is unchanged.
type upgradeHarnessOptions struct {
	SecureBoot bool

	// InstallerUnresolved makes the stand-in Factory fail to resolve.
	InstallerUnresolved bool

	// KubeletImage sets the Kubernetes version the node reports (its tag). When
	// it is set the harness also refreshes the node, because without a refresh
	// the inventory's snapshot does not know the Kubernetes version at all.
	KubeletImage string

	// KubernetesReleases is the source of the newest patch of a minor; nil means
	// the service is built without one.
	KubernetesReleases upgrade.KubernetesReleaseSource

	// Config adds the configuration service and its routes, so an apply can
	// meet the jobs engine and the etcd gate this harness has.
	Config bool

	// BootTakes is the simulated node's, and Extra are more harness options.
	BootTakes time.Duration
	Extra     []harnessOpt
}

// withConfigIf is withConfig when on, and nothing otherwise.
func withConfigIf(on bool) harnessOpt {
	if !on {
		return func(*harnessConfig) {}
	}
	return withConfig()
}

func newUpgradeHarnessOptions(t *testing.T, opts upgradeHarnessOptions) *upgradeHarness {
	t.Helper()
	secureBoot := opts.SecureBoot

	cl, err := talossim.NewCluster("homelab", "https://192.168.1.41:6443")
	if err != nil {
		t.Fatalf("NewCluster: %v", err)
	}
	sim, err := talossim.New(talossim.Options{
		Hostname: "cp-1", Cluster: cl, ControlPlane: true, SecureBoot: secureBoot,
		KubeletImage: opts.KubeletImage, BootTakes: opts.BootTakes,
	})
	if err != nil {
		t.Fatalf("talossim.New: %v", err)
	}
	t.Cleanup(func() { _ = sim.Close() })

	var store *fsstore.Store
	restoreDir := t.TempDir()
	h := newHarness(t, append([]harnessOpt{
		withInventory(func(st *fsstore.Store) *inventory.Service {
			store = st
			return inventory.New(inventory.Deps{
				Store:  st,
				Dialer: talos.NewDirectDialer(sim.Port()),
				Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
			})
		}),
		withJobs(),
		withConfigIf(opts.Config),
		// Built inside newHarness, where the inventory already exists: the
		// upgrade service closes over it, and Deps is copied by value into
		// every route closure, so a service assigned afterwards would be nil
		// in every handler with no compile error.
		withUpgrade(func(h *harness) *upgrade.Service {
			deps := upgrade.Deps{
				Connect: func(ctx context.Context, id model.MachineID) (*talos.ClusterClient, error) {
					return h.inv.Connect(ctx, id)
				},
				Machines: h.inv.MachinesOf,
				Record: func(ctx context.Context, id model.MachineID) error {
					h.inv.Refresh(ctx, id)
					return nil
				},

				// A stand-in for the Factory resolution. It carries SecureBoot
				// into the name, which is the property these tests care about;
				// whether the real resolver picks the right repository is
				// internal/imagefactory's own test.
				ResolveInstaller: func(_ context.Context, schematicID, version string, secureBoot bool) (string, error) {
					if opts.InstallerUnresolved {
						return "", errors.New("the registry did not answer")
					}
					repo := "metal-installer"
					if secureBoot {
						repo += "-secureboot"
					}
					return "factory.example/" + repo + "/" + schematicID + ":" + version, nil
				},
			}
			deps.Restores = upgrade.NewRestoreStore(restoreDir, snapshotOps())
			deps.Snapshots = upgrade.NewSnapshotStore(t.TempDir(), snapshotOps(), time.Now)
			deps.ClusterCA = func(ctx context.Context, cluster model.ClusterID) ([]byte, error) {
				sec, err := store.ClusterSecrets().Get(ctx, cluster)
				if err != nil {
					return nil, err
				}
				return sec.K8sCACrt, nil
			}
			deps.ClusterLocked = h.inv.CheckLock
			deps.RestorePoll = 10 * time.Millisecond
			upgrade.Register(h.jobs, deps)
			deps.Gate = upgrade.NewGate(deps.Connect, h.inv.ControlPlanesOf)

			svc := upgrade.NewService(deps, func(context.Context) ([]string, error) {
				return []string{"v1.13.9", "v1.14.0", "v1.14.1", "v1.15.0-rc.1"}, nil
			}).WithSnapshots(deps.Snapshots)
			if opts.KubernetesReleases != nil {
				svc.WithKubernetesReleases(opts.KubernetesReleases)
			}
			svc.RegisterBackups(h.jobs)
			h.inv.SetBackupHealth(svc.BackupHealthFor)
			return svc
		}),
	}, opts.Extra...)...)

	resp, raw := h.do(t, http.MethodPost, "/api/v1/setup", map[string]string{
		"username": testUser, "password": testPass,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup: %d (%s)", resp.StatusCode, raw)
	}
	resp, raw = h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]string{
		"username": testUser, "password": testPass,
	})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("login: %d (%s)", resp.StatusCode, raw)
	}

	ih := &inventoryHarness{harness: h, sim: sim, cluster: cl}
	uh := &upgradeHarness{inventoryHarness: ih, machine: ih.adoptedMachine(t), restoreDir: restoreDir}

	// etcd has to be running for the health gate and the member list to have
	// anything to read. A node that was never bootstrapped refuses every Etcd*
	// RPC, which is a different test.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	cc, err := uh.inv.Connect(ctx, uh.machine)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer cc.Close() //nolint:errcheck // the fixture's verdict is the test's

	bootstrapCtx, cancelBootstrap, err := talos.WithClassDeadline(ctx, talos.MethodBootstrap)
	if err != nil {
		t.Fatalf("WithClassDeadline: %v", err)
	}
	defer cancelBootstrap()
	if err := cc.Bootstrap(bootstrapCtx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	// Without a refresh the snapshot has no Kubernetes version, and a
	// Kubernetes plan says so instead of planning. Only a test that chose the
	// kubelet image asks for it, so no other test's starting state changes.
	if opts.KubeletImage != "" {
		uh.inv.Refresh(ctx, uh.machine)
	}

	return uh
}

// clusterID is the cluster the harness adopted.
func (h *upgradeHarness) clusterID(t *testing.T) model.ClusterID {
	t.Helper()

	resp, raw := h.do(t, http.MethodGet, "/api/v1/clusters", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clusters: %d (%s)", resp.StatusCode, raw)
	}
	var list struct {
		Clusters []struct {
			ID string `json:"id"`
		} `json:"clusters"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode clusters: %v", err)
	}
	if len(list.Clusters) == 0 {
		t.Fatal("no cluster was adopted")
	}
	return model.ClusterID(list.Clusters[0].ID)
}

// TestTheReleaseListHasNoLatestAndNoPreReleases, at the API edge.
func TestTheReleaseListHasNoLatestAndNoPreReleases(t *testing.T) {
	t.Parallel()

	h := newUpgradeHarness(t)

	resp, raw := h.do(t, http.MethodGet, "/api/v1/upgrade/releases", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("releases: %d (%s)", resp.StatusCode, raw)
	}

	var body struct {
		Releases []string `json:"releases"`
		Notice   string   `json:"notice"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}

	for _, r := range body.Releases {
		if strings.Contains(r, "rc") || strings.Contains(r, "beta") || strings.Contains(r, "alpha") {
			t.Errorf("the release list offers the pre-release %s", r)
		}
		if r == "latest" {
			t.Error("the release list offers 'latest'")
		}
	}
	if len(body.Releases) == 0 {
		t.Fatal("the release list is empty; the filter dropped everything")
	}
	if !strings.Contains(body.Notice, "latest") {
		t.Errorf("the notice does not explain why there is no latest: %q", body.Notice)
	}
}

// TestAPlanSaysWhatItWouldDoToEveryNode.
//
// A plan that only said "upgrade the cluster" would be a plan whose refusals
// arrive one at a time, minutes apart, in the middle of a rolling operation.
func TestAPlanSaysWhatItWouldDoToEveryNode(t *testing.T) {
	t.Parallel()

	h := newUpgradeHarness(t)

	resp, raw := h.do(t, http.MethodPost,
		"/api/v1/clusters/"+string(h.clusterID(t))+"/upgrade/plan",
		map[string]any{"to": "v1.14.0"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plan: %d (%s)", resp.StatusCode, raw)
	}

	var plan upgrade.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("decode plan: %v", err)
	}

	if len(plan.Nodes) == 0 {
		t.Fatal("the plan walks no nodes")
	}
	for _, n := range plan.Nodes {
		if n.Skipped || n.Blocked {
			continue
		}
		// The provisioning preview's sibling: the installer this node's upgrade
		// will use, shown per node, because two nodes in one cluster can have
		// been built from different schematics.
		if n.Installer == "" {
			t.Errorf("%s has no installer reference in the plan", n.Machine)
		}
		if n.SchematicSentence == "" {
			t.Errorf("%s carries no statement about its schematic", n.Machine)
		}
	}

	// The etcd gate's preview. The field name says it is a preview, because the
	// gate that decides runs inside each node's step.
	if plan.Gate.Input.Voting == 0 && plan.Gate.Reason == "" {
		t.Error("the plan carries neither a gate verdict nor a reason")
	}

	// The compatibility check, evaluated against the version this run installs.
	if plan.Strand.Sentence == "" {
		t.Error("the plan carries no compatibility statement")
	}
}

// TestAPlanThatWouldStrandTheClusterIsBlockedOnTheScreen checks the
// compatibility verdict.
//
// Blocked, and on the screen -- not discovered by a job three nodes in.
func TestAPlanThatWouldStrandTheClusterIsBlockedOnTheScreen(t *testing.T) {
	t.Parallel()

	h := newUpgradeHarness(t)

	// The simulated cluster runs a recent Kubernetes, so upgrading Talos
	// *down* the compatibility table is what strands it. v1.12 supports
	// Kubernetes up to 1.33 and the simulator reports 1.34.
	resp, raw := h.do(t, http.MethodPost,
		"/api/v1/clusters/"+string(h.clusterID(t))+"/upgrade/plan",
		map[string]any{"to": "v1.12.3"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plan: %d (%s)", resp.StatusCode, raw)
	}

	var plan upgrade.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("decode plan: %v", err)
	}
	if !plan.Blocked {
		t.Fatalf("a plan that would take Kubernetes out of support was not blocked: %+v", plan.Strand)
	}
	if plan.BlockReason == "" {
		t.Error("the block carries no reason")
	}
}

// TestSubmittingABlockedUpgradeIsRefused pins that the screen's block is not
// advisory: the server rebuilds the plan and refuses.
func TestSubmittingABlockedUpgradeIsRefused(t *testing.T) {
	t.Parallel()

	h := newUpgradeHarness(t)

	resp, raw := h.do(t, http.MethodPost, "/api/v1/auth/sudo", map[string]string{"password": testPass})
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		t.Fatalf("sudo: %d (%s)", resp.StatusCode, raw)
	}

	// An imported cluster is adopted read-only, so the lock refuses
	// this before the upgrade's own checks get a look. Opening it is what an
	// operator does, and doing it here is what makes this test about the
	// upgrade's refusal rather than about the lock's.
	cluster := h.clusterID(t)
	resp, raw = h.do(t, http.MethodPost, "/api/v1/clusters/"+string(cluster)+"/lock",
		map[string]any{"locked": false})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unlock: %d (%s)", resp.StatusCode, raw)
	}

	// The snapshot first: without one the start is refused for that, and this
	// test is about the plan's block.
	h.takeSnapshot(t, cluster)

	resp, raw = h.do(t, http.MethodPost,
		"/api/v1/clusters/"+string(cluster)+"/upgrade",
		map[string]any{"to": "v1.12.3", "confirmation": "anything"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("a blocked upgrade answered %d (%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "upgrade-blocked") {
		t.Errorf("the refusal does not carry the upgrade-blocked code: %s", raw)
	}
}

func (h *upgradeHarness) takeSnapshot(t *testing.T, cluster model.ClusterID) {
	t.Helper()
	resp, raw := h.do(t, http.MethodPost, "/api/v1/clusters/"+string(cluster)+"/upgrade/snapshot", map[string]any{})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("take the safety snapshot: %d (%s)", resp.StatusCode, raw)
	}
}

// A Talos upgrade is not started, and not even confirmed, without a fresh
// etcd snapshot taken by this instance. This is the server's rule and not the
// screen's: the request below is the one the screen sends.
func TestATalosUpgradeCannotStartWithoutAFreshSnapshot(t *testing.T) {
	t.Parallel()

	h := newUpgradeHarness(t)
	resp, raw := h.do(t, http.MethodPost, "/api/v1/auth/sudo", map[string]string{"password": testPass})
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		t.Fatalf("sudo: %d (%s)", resp.StatusCode, raw)
	}
	cluster := h.clusterID(t)
	resp, raw = h.do(t, http.MethodPost, "/api/v1/clusters/"+string(cluster)+"/lock", map[string]any{"locked": false})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unlock: %d (%s)", resp.StatusCode, raw)
	}
	base := "/api/v1/clusters/" + string(cluster)

	// Nothing taken yet: the state says so, and both the confirmation and the
	// start are refused with the snapshot's own code.
	resp, raw = h.do(t, http.MethodGet, base+"/upgrade/snapshot", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"present":false`) {
		t.Fatalf("the state of no snapshot: %d (%s)", resp.StatusCode, raw)
	}
	for _, c := range []struct {
		path, name string
		body       map[string]any
	}{
		{base + "/upgrade/confirm", "confirm",
			map[string]any{"kind": "cluster.upgrade-talos", "to": "v1.14.1", "typed": "homelab"}},
		{base + "/upgrade", "start", map[string]any{"to": "v1.14.1", "confirmation": "x"}},
	} {
		resp, raw = h.do(t, http.MethodPost, c.path, c.body)
		if resp.StatusCode != http.StatusConflict || !strings.Contains(string(raw), "snapshot-required") {
			t.Fatalf("%s without a snapshot answered %d (%s), want 409 conflict.snapshot-required",
				c.name, resp.StatusCode, raw)
		}
	}

	// A Kubernetes upgrade is not Talos' etcd-quorum risk and is not held by
	// this rule: it must not answer with the snapshot's code.
	resp, raw = h.do(t, http.MethodPost, base+"/upgrade/kubernetes",
		map[string]any{"to": "v1.35.0", "confirmation": "x"})
	if strings.Contains(string(raw), "snapshot-required") {
		t.Fatalf("a Kubernetes upgrade was held for a snapshot: %d (%s)", resp.StatusCode, raw)
	}

	// After taking one the same request gets past the snapshot gate.
	h.takeSnapshot(t, cluster)
	resp, raw = h.do(t, http.MethodGet, base+"/upgrade/snapshot", nil)
	if !strings.Contains(string(raw), `"fresh":true`) {
		t.Fatalf("the state after taking one: %d (%s)", resp.StatusCode, raw)
	}
	resp, raw = h.do(t, http.MethodPost, base+"/upgrade/confirm",
		map[string]any{"kind": "cluster.upgrade-talos", "to": "v1.14.1", "typed": "homelab"})
	if strings.Contains(string(raw), "snapshot-required") {
		t.Fatalf("a fresh snapshot did not lift the refusal: %d (%s)", resp.StatusCode, raw)
	}
}

func TestTheUpdateCheckNamesTheNextRunAndStartsNothing(t *testing.T) {
	t.Parallel()

	h := newUpgradeHarness(t)
	resp, raw := h.do(t, http.MethodGet, "/api/v1/upgrade/talos/check", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("check: %d (%s)", resp.StatusCode, raw)
	}
	var body struct {
		Clusters []struct {
			Name      string   `json:"name"`
			Current   []string `json:"current"`
			Available bool     `json:"available"`
			Next      string   `json:"next"`
		} `json:"clusters"`
		Notice string `json:"notice"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, raw)
	}
	if len(body.Clusters) != 1 || body.Clusters[0].Name != "homelab" {
		t.Fatalf("clusters = %+v", body.Clusters)
	}
	if body.Notice == "" {
		t.Error("the answer does not say what it is")
	}
	c := body.Clusters[0]
	if c.Available && c.Next == "" {
		t.Errorf("an update is available and no next run is named: %+v", c)
	}
}

// TestTheMemberListNamesHostnames, at the API edge.
func TestTheMemberListNamesHostnames(t *testing.T) {
	t.Parallel()

	h := newUpgradeHarness(t)

	resp, raw := h.do(t, http.MethodGet,
		"/api/v1/clusters/"+string(h.clusterID(t))+"/etcd/members", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("members: %d (%s)", resp.StatusCode, raw)
	}

	var list upgrade.MemberList
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(list.Members) == 0 {
		t.Fatal("the membership is empty")
	}
	for _, m := range list.Members {
		if !strings.Contains(m.Name, "cp-1") {
			t.Errorf("member %q is not named by hostname", m.Name)
		}
	}
	if list.Sentence == "" {
		t.Error("the list carries no statement of what its member count means")
	}
}

// TestLockingANodeNeedsAReasonAndSurvivesTheNodeBeingDown: a node lock needs a
// reason and can be set on a node that is down.
//
// The lock is holzkube-manager's own note about what it should not do. It has
// to be writable on a node that is not answering, because that is precisely
// when somebody wants to set one.
func TestLockingANodeNeedsAReasonAndSurvivesTheNodeBeingDown(t *testing.T) {
	t.Parallel()

	h := newUpgradeHarness(t)

	// No reason: refused, because a lock nobody can explain is a lock the next
	// person clears because it is in the way.
	resp, raw := h.do(t, http.MethodPost,
		"/api/v1/machines/"+string(h.machine)+"/lock", map[string]any{"locked": true})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a lock with no reason answered %d (%s)", resp.StatusCode, raw)
	}

	// No verdict at all: also refused. A missing field is not "unlock".
	resp, raw = h.do(t, http.MethodPost,
		"/api/v1/machines/"+string(h.machine)+"/lock", map[string]any{"reason": "why"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a lock with no verdict answered %d (%s)", resp.StatusCode, raw)
	}

	// The node is closed, so it is not answering at all -- and the lock still
	// works, which is the point.
	_ = h.sim.Close()

	resp, raw = h.do(t, http.MethodPost,
		"/api/v1/machines/"+string(h.machine)+"/lock",
		map[string]any{"locked": true, "reason": "the database on this one moves first"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("locking a node that is down answered %d (%s)", resp.StatusCode, raw)
	}

	var view struct {
		Locked     bool   `json:"locked"`
		LockReason string `json:"lock_reason"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !view.Locked || view.LockReason == "" {
		t.Fatalf("the lock did not take: %+v", view)
	}
}

// TestUpgradingASecureBootNodeDoesNotTakeSecureBootAway.
//
// The defect this replaced: the installer reference an upgrade wrote was
// assembled as "factory.talos.dev/installer/<id>:<version>" for every node,
// with no SecureBoot in it. The ordinary installer does not produce a
// SecureBoot node, so upgrading one with it took SecureBoot away from a
// machine that had it -- on a path an operator runs against a cluster they
// depend on, and with nothing in the result saying so. A fresh provision that
// dropped SecureBoot produced a node that never had it; this took it from a
// node that did.
//
// The plan now reads how each node actually booted, from the node, and carries
// the resolved reference into the job.
func TestUpgradingASecureBootNodeDoesNotTakeSecureBootAway(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		secureBoot bool
	}{
		{"a SecureBoot node", true},
		{"an ordinary node", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUpgradeHarnessWith(t, tc.secureBoot)

			resp, raw := h.do(t, http.MethodPost,
				"/api/v1/clusters/"+string(h.clusterID(t))+"/upgrade/plan",
				map[string]any{"to": "v1.14.0"})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("plan: %d (%s)", resp.StatusCode, raw)
			}

			var plan struct {
				Nodes []struct {
					Installer  string `json:"installer"`
					SecureBoot bool   `json:"secureboot"`
					Blocked    bool   `json:"blocked"`
					Reason     string `json:"block_reason"`
				} `json:"nodes"`
			}
			if err := json.Unmarshal(raw, &plan); err != nil {
				t.Fatalf("decode plan: %v", err)
			}
			if len(plan.Nodes) == 0 {
				t.Fatalf("the plan names no nodes: %s", raw)
			}

			for _, n := range plan.Nodes {
				if n.Blocked {
					t.Fatalf("the node is blocked: %s", n.Reason)
				}
				if n.SecureBoot != tc.secureBoot {
					t.Errorf("the plan reports secureboot=%v for a node that booted %v",
						n.SecureBoot, tc.secureBoot)
				}
				if strings.Contains(n.Installer, "secureboot") != tc.secureBoot {
					t.Errorf("a node that booted secureboot=%v is upgraded with %q",
						tc.secureBoot, n.Installer)
				}
			}
		})
	}
}

// TestAnUnresolvedInstallerBlocksWithAReasonTrueForEveryTalosVersion: the
// ordinary installer takes SecureBoot away only up to v1.13, and the sentence
// an operator reads has to say so.
func TestAnUnresolvedInstallerBlocksWithAReasonTrueForEveryTalosVersion(t *testing.T) {
	t.Parallel()

	h := newUpgradeHarnessOptions(t, upgradeHarnessOptions{SecureBoot: true, InstallerUnresolved: true})

	resp, raw := h.do(t, http.MethodPost,
		"/api/v1/clusters/"+string(h.clusterID(t))+"/upgrade/plan",
		map[string]any{"to": "v1.14.0"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plan: %d (%s)", resp.StatusCode, raw)
	}
	for _, want := range []string{"Up to Talos 1.13", "From 1.14", "self-hosted"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the block reason does not say %q: %s", want, raw)
		}
	}
}

// snapshotOps is the data directory's own primitives, the ones main hands the
// upgrade service.
func snapshotOps() upgrade.FileOps {
	return upgrade.FileOps{
		WriteStream: fsstore.WriteStreamAtomic,
		List: func(dir string) ([]upgrade.DirFile, error) {
			entries, err := fsstore.ListDir(dir)
			out := make([]upgrade.DirFile, 0, len(entries))
			for _, e := range entries {
				out = append(out, upgrade.DirFile{Name: e.Name, Size: e.Size, IsDir: e.IsDir})
			}
			return out, err
		},
		Remove:     fsstore.RemoveFile,
		TempPrefix: fsstore.TempPrefix,
		ReadFile:   fsstore.ReadFile,
		Open:       fsstore.OpenFile,
	}
}

// fakeKubernetesReleases is a source of newest patches that writes down every
// question it is asked, so a test can say what was asked and how often.
type fakeKubernetesReleases struct {
	mu    sync.Mutex
	asked [][]int
	reply map[int]string
	err   error
}

func (f *fakeKubernetesReleases) source() upgrade.KubernetesReleaseSource {
	return func(_ context.Context, minors []int) (map[int]string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.asked = append(f.asked, append([]int(nil), minors...))
		if f.err != nil {
			return nil, f.err
		}
		return f.reply, nil
	}
}

func (f *fakeKubernetesReleases) questions() [][]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]int(nil), f.asked...)
}

// TestTheKubernetesPlanRouteNamesTheNewestPatchOfTheMinorOnTheWay goes through
// the real router and the simulated node: a cluster on Kubernetes 1.32, asked
// for 1.34.1, is told to pass through the newest 1.33 the source names, and not
// through 1.33.0.
func TestTheKubernetesPlanRouteNamesTheNewestPatchOfTheMinorOnTheWay(t *testing.T) {
	t.Parallel()

	src := &fakeKubernetesReleases{reply: map[int]string{33: "v1.33.7"}}
	h := newUpgradeHarnessOptions(t, upgradeHarnessOptions{
		KubeletImage:       "ghcr.io/siderolabs/kubelet:v1.32.4",
		KubernetesReleases: src.source(),
	})

	resp, raw := h.do(t, http.MethodPost,
		"/api/v1/clusters/"+string(h.clusterID(t))+"/upgrade/kubernetes/plan",
		map[string]any{"to": "v1.34.1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plan: %d (%s)", resp.StatusCode, raw)
	}

	var plan upgrade.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("decode plan: %v (%s)", err, raw)
	}
	if plan.Blocked {
		t.Fatalf("the plan is blocked: %s", plan.BlockReason)
	}
	if len(plan.Chain) != 2 {
		t.Fatalf("the chain has %d step(s), want 2: %+v (%s)", len(plan.Chain), plan.Chain, raw)
	}
	first, last := plan.Chain[0], plan.Chain[1]
	if first.To.Major != 1 || first.To.Minor != 33 || first.To.Patch != 7 {
		t.Errorf("the step on the way is %s, want v1.33.7", first.To)
	}
	if !strings.Contains(first.Why, "on the way") {
		t.Errorf("the step on the way does not say so: %q", first.Why)
	}
	if last.To.String() != "v1.34.1" {
		t.Errorf("the last step is %s, want the target v1.34.1", last.To)
	}

	got := src.questions()
	if len(got) != 1 || len(got[0]) != 1 || got[0][0] != 33 {
		t.Errorf("the source was asked %v, want exactly one question about [33]", got)
	}
}

// TestAKubernetesPlanWhoseLookupFailedIsBlockedOnTheScreen: when the newest
// patch of the minor on the way cannot be found, the plan says so and carries
// no chain, and nothing in it is the first release of that minor.
func TestAKubernetesPlanWhoseLookupFailedIsBlockedOnTheScreen(t *testing.T) {
	t.Parallel()

	src := &fakeKubernetesReleases{err: errors.New("dl.example.com: connection refused")}
	h := newUpgradeHarnessOptions(t, upgradeHarnessOptions{
		KubeletImage:       "ghcr.io/siderolabs/kubelet:v1.32.4",
		KubernetesReleases: src.source(),
	})

	resp, raw := h.do(t, http.MethodPost,
		"/api/v1/clusters/"+string(h.clusterID(t))+"/upgrade/kubernetes/plan",
		map[string]any{"to": "v1.34.1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plan: %d (%s)", resp.StatusCode, raw)
	}
	var plan upgrade.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("decode plan: %v (%s)", err, raw)
	}
	if !plan.Blocked {
		t.Fatalf("a plan whose lookup failed was not blocked: %s", raw)
	}
	if len(plan.Chain) != 0 {
		t.Errorf("a blocked plan carries a chain: %+v", plan.Chain)
	}
	if !strings.Contains(plan.BlockReason, "newest patch") || !strings.Contains(plan.BlockReason, "connection refused") {
		t.Errorf("the block does not say what could not be found and why: %q", plan.BlockReason)
	}
}

// TestSubmittingAKubernetesUpgradeWhoseLookupFailedIsRefused: the block is the
// server's and not only the screen's. Submitting, and asking for the token to
// submit, both rebuild the plan and refuse with the same sentence.
func TestSubmittingAKubernetesUpgradeWhoseLookupFailedIsRefused(t *testing.T) {
	t.Parallel()

	src := &fakeKubernetesReleases{err: errors.New("dl.example.com: connection refused")}
	h := newUpgradeHarnessOptions(t, upgradeHarnessOptions{
		KubeletImage:       "ghcr.io/siderolabs/kubelet:v1.32.4",
		KubernetesReleases: src.source(),
	})

	resp, raw := h.do(t, http.MethodPost, "/api/v1/auth/sudo", map[string]string{"password": testPass})
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		t.Fatalf("sudo: %d (%s)", resp.StatusCode, raw)
	}
	cluster := h.clusterID(t)
	resp, raw = h.do(t, http.MethodPost, "/api/v1/clusters/"+string(cluster)+"/lock",
		map[string]any{"locked": false})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unlock: %d (%s)", resp.StatusCode, raw)
	}
	base := "/api/v1/clusters/" + string(cluster)

	// A Kubernetes upgrade needs no snapshot, so nothing is taken here.
	for _, c := range []struct {
		name, path string
		body       map[string]any
	}{
		{"submit", base + "/upgrade/kubernetes", map[string]any{"to": "v1.34.1", "confirmation": "anything"}},
		{"confirm", base + "/upgrade/confirm",
			map[string]any{"kind": upgrade.JobKindKubernetesUpgrade, "to": "v1.34.1", "typed": "homelab"}},
	} {
		resp, raw = h.do(t, http.MethodPost, c.path, c.body)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("%s with a failed lookup answered %d (%s), want 409", c.name, resp.StatusCode, raw)
		}
		if !strings.Contains(string(raw), "upgrade-blocked") {
			t.Errorf("%s: the refusal does not carry the upgrade-blocked code: %s", c.name, raw)
		}
		if !strings.Contains(string(raw), "newest patch") {
			t.Errorf("%s: the refusal does not carry the sentence about the newest patch: %s", c.name, raw)
		}
	}
}
