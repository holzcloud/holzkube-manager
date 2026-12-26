// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade_test

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/jobs"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store/fsstore"
	"github.com/holzcloud/holzkube-manager/internal/talos"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
	"github.com/holzcloud/holzkube-manager/internal/upgrade"
)

// The automated etcd restore against three simulated control-plane nodes and a
// worker sharing one etcd ring.

const restoreCluster = model.ClusterID("homelab")

var (
	cp1 = model.MachineID(talossim.NodeUUID("cp-1"))
	cp2 = model.MachineID(talossim.NodeUUID("cp-2"))
	cp3 = model.MachineID(talossim.NodeUUID("cp-3"))
	wk1 = model.MachineID(talossim.NodeUUID("w-1"))
)

func testCA(name string) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte(name)})
}

// ourSnapshot is one taken from this cluster with its three members.
func ourSnapshot(content string) []byte {
	return talossim.WithSnapshotHash(talossim.FakeDatabase(talossim.SnapshotContent{
		Content: content, KubernetesCA: testCA("ours"), Members: []string{"cp-1", "cp-2", "cp-3"},
	}))
}

type restoreRig struct {
	t     *testing.T
	st    *fsstore.Store
	dir   string
	deps  upgrade.Deps
	svc   *upgrade.Service
	ring  *talossim.EtcdRing
	sims  map[model.MachineID]*talossim.Server
	snap  []byte
	sha   string
	mu    sync.Mutex
	mach  []model.Machine
	down  map[model.MachineID]func() bool
	jobID int
}

func restoreFileOps() upgrade.FileOps {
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

func newRestoreRig(t *testing.T, etcdVolume string) *restoreRig {
	t.Helper()

	cl, err := talossim.NewCluster("homelab", "https://192.168.1.10:6443")
	if err != nil {
		t.Fatalf("NewCluster: %v", err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := fsstore.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	r := &restoreRig{
		t: t, st: st, dir: filepath.Join(dir, "etcd-restore"),
		ring: talossim.NewEtcdRing(),
		sims: map[model.MachineID]*talossim.Server{},
		down: map[model.MachineID]func() bool{},
	}
	for _, n := range []struct {
		id   model.MachineID
		host string
		cp   bool
	}{{cp1, "cp-1", true}, {cp2, "cp-2", true}, {cp3, "cp-3", true}, {wk1, "w-1", false}} {
		opts := talossim.Options{
			Hostname: n.host, Cluster: cl, ControlPlane: n.cp,
			// A boot time visibly later than the one before a reset.
			BootTakes: time.Minute, EtcdVolume: etcdVolume,
		}
		role := model.RoleWorker
		if n.cp {
			role = model.RoleControlPlane
			opts.Bootstrapped, opts.EtcdRing = true, r.ring
		}
		sim, err := talossim.New(opts)
		if err != nil {
			t.Fatalf("talossim.New(%s): %v", n.host, err)
		}
		t.Cleanup(func() { _ = sim.Close() })
		r.sims[n.id] = sim
		r.mach = append(r.mach, model.Machine{ID: n.id, Cluster: restoreCluster, Role: role, Hostname: n.host})
	}

	r.deps = upgrade.Deps{
		ResolveInstaller: func(context.Context, string, string, bool) (string, error) { return "", nil },
		Connect: func(ctx context.Context, id model.MachineID) (*talos.ClusterClient, error) {
			r.mu.Lock()
			sim, down := r.sims[id], r.down[id]
			r.mu.Unlock()
			if sim == nil || (down != nil && down()) {
				return nil, errors.New("the node does not answer")
			}
			return talos.NewClusterClient(ctx, sim.Dialer(), talos.Target{
				Cluster: restoreCluster, Machine: id, Addr: sim.Host(),
			}, sim.ClientCreds(), talos.Mode{})
		},
		Machines: func(context.Context, model.ClusterID) ([]model.Machine, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return slices.Clone(r.mach), nil
		},
		Restores:      upgrade.NewRestoreStore(r.dir, restoreFileOps()),
		Snapshots:     upgrade.NewSnapshotStore(filepath.Join(dir, "upgrade-snapshots"), restoreFileOps(), nil),
		ClusterCA:     func(context.Context, model.ClusterID) ([]byte, error) { return testCA("ours"), nil },
		RestoreBudget: 600 * time.Millisecond,
		RestorePoll:   10 * time.Millisecond,
	}
	r.svc = upgrade.NewService(r.deps, nil)

	r.snap = ourSnapshot("yesterday")
	staged, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(r.snap), false, false)
	if err != nil {
		t.Fatalf("StageRestoreSnapshot: %v", err)
	}
	r.sha = staged.SHA256
	return r
}

func (r *restoreRig) setDown(id model.MachineID, down func() bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.down[id] = down
}

func (r *restoreRig) node(id model.MachineID) talossim.NodeState { return r.sims[id].Node() }

// job is a restore onto cp-1 as it would be submitted now.
func (r *restoreRig) job() model.Job {
	r.t.Helper()
	plan, err := r.svc.PlanRestore(r.t.Context(), restoreCluster, r.sha, cp1)
	if err != nil {
		r.t.Fatalf("PlanRestore: %v", err)
	}
	r.jobID++
	j := model.Job{
		ID: model.JobID("job-" + string(rune('a'+r.jobID))), Kind: upgrade.JobKindEtcdRestore,
		Cluster: restoreCluster, Params: plan.Params(),
	}
	steps := r.steps(j)
	for _, s := range steps {
		j.Steps = append(j.Steps, model.JobStep{Name: s.Name, StartedAt: time.Now()})
	}
	return j
}

func (r *restoreRig) steps(j model.Job) []jobs.Step {
	r.t.Helper()
	steps, err := upgrade.RestoreSteps(r.deps, j)
	if err != nil {
		r.t.Fatalf("RestoreSteps: %v", err)
	}
	return steps
}

const (
	stepCheck = iota
	stepWipe
	stepWaitEmpty
	stepRecover
	stepHealthy
)

func (r *restoreRig) do(j *model.Job, step int) error {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), 30*time.Second)
	defer cancel()
	j.Current = step
	return r.steps(*j)[step].Do(ctx, j)
}

func (r *restoreRig) must(j *model.Job, steps ...int) {
	r.t.Helper()
	for _, s := range steps {
		if err := r.do(j, s); err != nil {
			r.t.Fatalf("step %d: %v", s, err)
		}
	}
}

// run submits a job to a real engine and waits for its end.
func (r *restoreRig) run() model.Job {
	r.t.Helper()
	engine := jobs.New(jobs.Deps{Store: r.st, Logger: slog.New(slog.DiscardHandler)})
	r.t.Cleanup(func() { _ = engine.Close() })
	upgrade.Register(engine, r.deps)

	params := r.job().Params
	j, err := engine.Submit(r.t.Context(), model.Job{
		Kind: upgrade.JobKindEtcdRestore, Cluster: restoreCluster, Params: params,
	})
	if err != nil {
		r.t.Fatalf("Submit: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		got, err := engine.Get(r.t.Context(), j.ID)
		if err != nil {
			r.t.Fatal(err)
		}
		if got.State.Terminal() {
			return got
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("the job is still %s", got.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func failure(j model.Job) string {
	for _, s := range j.Steps {
		if s.State == model.StepFailed {
			return s.Name + ": " + s.Detail
		}
	}
	return ""
}

// untouched fails when any node was reset or asked to recover.
func (r *restoreRig) untouched() {
	r.t.Helper()
	for id := range r.sims {
		n := r.node(id)
		if n.Resets != 0 || n.RecoverCalls != 0 {
			r.t.Errorf("%s: %d resets and %d uploads, want none", n.Hostname, n.Resets, n.RecoverCalls)
		}
	}
}

func TestAnAutomatedRestoreWipesEveryControlPlaneAndRestoresOne(t *testing.T) {
	t.Parallel()

	for layout, want := range map[string][]string{
		"":                           {"EPHEMERAL"},
		talossim.EtcdVolumeDirectory: {"EPHEMERAL"},
		talossim.EtcdVolumePartition: {"EPHEMERAL", "ETCD"},
	} {
		t.Run("etcd volume "+layout, func(t *testing.T) {
			t.Parallel()
			r := newRestoreRig(t, layout)

			j := r.run()
			if j.State != model.JobSucceeded {
				t.Fatalf("the job ended %s: %s", j.State, failure(j))
			}
			for _, id := range []model.MachineID{cp1, cp2, cp3} {
				n := r.node(id)
				if n.Resets != 1 || !slices.Equal(n.WipedPartitions, want) {
					t.Errorf("%s: %d resets wiping %v, want one wiping %v", n.Hostname, n.Resets, n.WipedPartitions, want)
				}
				if !n.Bootstrapped || len(n.WipedUserDisks) != 0 {
					t.Errorf("%s: bootstrapped %v, user disks wiped %v", n.Hostname, n.Bootstrapped, n.WipedUserDisks)
				}
			}
			if !bytes.Equal(r.node(cp1).RecoveredFrom, r.snap) {
				t.Error("cp-1 did not restore the uploaded snapshot")
			}
			if n := r.node(wk1); n.Resets != 0 {
				t.Errorf("the worker was reset %d times", n.Resets)
			}
			// Settled: a later restore may wipe again.
			if _, err := os.Stat(filepath.Join(r.dir, string(restoreCluster), "record.json")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the record of a restore that succeeded is still there: %v", err)
			}
		})
	}
}

// The guards before a wipe. Each of these is a world in which nothing may be
// reset.

func TestNoRestoreIsPlannedWhileAControlPlaneNodeDoesNotAnswer(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	r.setDown(cp3, func() bool { return true })

	_, err := r.svc.PlanRestore(t.Context(), restoreCluster, r.sha, cp1)
	if !errors.Is(err, upgrade.ErrRestoreRefused) || !strings.Contains(err.Error(), "has to answer") {
		t.Fatalf("PlanRestore: %v, want a refusal", err)
	}
	r.untouched()
}

func TestANodeThatStopsAnsweringBeforeTheWipeStopsEveryWipe(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	j := r.job()
	r.must(&j, stepCheck)

	r.setDown(cp3, func() bool { return true })
	if err := r.do(&j, stepWipe); err == nil {
		t.Fatal("the wipe went ahead with a node that does not answer")
	}
	r.untouched()
}

func TestAChangedControlPlaneStopsTheWipe(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	j := r.job()
	r.must(&j, stepCheck)

	r.mu.Lock()
	r.mach = r.mach[1:] // cp-1 is no longer in the inventory
	r.mu.Unlock()
	if err := r.do(&j, stepWipe); !errors.Is(err, upgrade.ErrRestoreRefused) {
		t.Fatalf("wipe: %v, want a refusal", err)
	}
	r.untouched()
}

func TestADamagedStoredSnapshotStopsTheWipe(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	j := r.job()
	r.must(&j, stepCheck)

	path := filepath.Join(r.dir, string(restoreCluster), "snapshot-"+r.sha+".db")
	if err := os.WriteFile(path, talossim.FakeSnapshot("something else"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.do(&j, stepWipe); !errors.Is(err, upgrade.ErrSnapshotCorrupt) {
		t.Fatalf("wipe: %v, want the damaged snapshot", err)
	}
	if _, err := r.svc.PlanRestore(t.Context(), restoreCluster, r.sha, cp1); !errors.Is(err, upgrade.ErrSnapshotCorrupt) {
		t.Errorf("PlanRestore: %v, want the damaged snapshot", err)
	}
	r.untouched()
}

func TestALockedNodeAWorkerTargetAndAnUnknownControlPlaneRefuse(t *testing.T) {
	t.Parallel()

	t.Run("locked", func(t *testing.T) {
		t.Parallel()
		r := newRestoreRig(t, "")
		r.mach[2].Locked = true
		if _, err := r.svc.PlanRestore(t.Context(), restoreCluster, r.sha, cp1); !errors.Is(err, upgrade.ErrRestoreRefused) ||
			!strings.Contains(err.Error(), "is locked") {
			t.Errorf("PlanRestore: %v", err)
		}
	})
	t.Run("locked after the check", func(t *testing.T) {
		t.Parallel()
		r := newRestoreRig(t, "")
		j := r.job()
		r.must(&j, stepCheck)
		r.mu.Lock()
		r.mach[2].Locked = true
		r.mu.Unlock()
		if err := r.do(&j, stepWipe); err == nil {
			t.Error("a node locked after the check was wiped")
		}
		r.untouched()
	})
	t.Run("worker target", func(t *testing.T) {
		t.Parallel()
		r := newRestoreRig(t, "")
		if _, err := r.svc.PlanRestore(t.Context(), restoreCluster, r.sha, wk1); !errors.Is(err, upgrade.ErrRestoreRefused) {
			t.Errorf("PlanRestore onto a worker: %v", err)
		}
	})
	t.Run("a discovered control-plane node that is not in the inventory", func(t *testing.T) {
		t.Parallel()
		r := newRestoreRig(t, "")
		if err := r.sims[cp1].AddMember(t.Context(), talossim.MemberFixture{
			ID: "cp-9", Hostname: "cp-9", ControlPlane: true,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.svc.PlanRestore(t.Context(), restoreCluster, r.sha, cp1); !errors.Is(err, upgrade.ErrRestoreRefused) ||
			!strings.Contains(err.Error(), "cp-9") {
			t.Errorf("PlanRestore: %v", err)
		}
	})
	t.Run("an etcd member that is not in the inventory", func(t *testing.T) {
		t.Parallel()
		r := newRestoreRig(t, "")
		r.mach = []model.Machine{r.mach[0], r.mach[1], r.mach[3]} // cp-3 was never adopted
		if _, err := r.svc.PlanRestore(t.Context(), restoreCluster, r.sha, cp1); !errors.Is(err, upgrade.ErrRestoreRefused) ||
			!strings.Contains(err.Error(), "cp-3") {
			t.Errorf("PlanRestore: %v", err)
		}
	})
}

func TestADryRunRestoresNothing(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	j := r.job()
	r.must(&j, stepCheck)

	r.deps.DryRun = true
	svc := upgrade.NewService(r.deps, nil)
	if _, err := svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(r.snap), false, false); !errors.Is(err, upgrade.ErrRestoreDryRun) {
		t.Errorf("StageRestoreSnapshot: %v", err)
	}
	if _, err := svc.PlanRestore(t.Context(), restoreCluster, r.sha, cp1); !errors.Is(err, upgrade.ErrRestoreDryRun) {
		t.Errorf("PlanRestore: %v", err)
	}
	if err := svc.SettleRestore(restoreCluster); !errors.Is(err, upgrade.ErrRestoreDryRun) {
		t.Errorf("SettleRestore: %v", err)
	}
	for _, step := range []int{stepCheck, stepWipe, stepRecover} {
		if err := r.do(&j, step); !errors.Is(err, upgrade.ErrRestoreDryRun) {
			t.Errorf("step %d: %v, want the dry-run refusal", step, err)
		}
	}
	r.untouched()
}

func TestOnlyAWholeSnapshotIsStored(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")

	whole := talossim.FakeSnapshot("x")
	damaged := bytes.Clone(whole)
	damaged[100] ^= 1
	copyOfDataDir := talossim.FakeDataDirCopy("x")

	for name, body := range map[string][]byte{
		"empty":                          {},
		"not a database":                 bytes.Repeat([]byte("a"), 8224),
		"not a database, without a hash": bytes.Repeat([]byte("a"), 8192),
		"truncated":                      whole[:len(whole)-100],
		"damaged":                        damaged,
		"no hash, not waived":            copyOfDataDir,
	} {
		_, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(body),
			name == "not a database, without a hash", false)
		if !errors.Is(err, upgrade.ErrSnapshotCorrupt) && !errors.Is(err, upgrade.ErrEmptySnapshot) {
			t.Errorf("%s: %v, want a refusal", name, err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(r.dir, string(restoreCluster)))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "snapshot-"+r.sha+".db" {
		t.Errorf("after the refused uploads the directory holds %v", entries)
	}

	// Waiving the hash does not waive the length: half a copy is still refused.
	if _, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster,
		bytes.NewReader(append(bytes.Clone(copyOfDataDir), make([]byte, 4000)...)), true, false); !errors.Is(err, upgrade.ErrSnapshotCorrupt) {
		t.Errorf("a truncated copy with the check waived: %v, want a refusal", err)
	}

	staged, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(copyOfDataDir), true, false)
	if err != nil || staged.Hashed {
		t.Errorf("a data-directory copy with the check waived: %+v, %v", staged, err)
	}
}

func TestADataDirectoryCopyIsRestoredWithoutTheNodesCheck(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	r.snap = talossim.FakeDataDirCopy("copied")
	staged, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(r.snap), true, false)
	if err != nil {
		t.Fatal(err)
	}
	r.sha = staged.SHA256

	if j := r.run(); j.State != model.JobSucceeded {
		t.Fatalf("the job ended %s: %s", j.State, failure(j))
	}
	if !bytes.Equal(r.node(cp1).RecoveredFrom, r.snap) {
		t.Error("cp-1 did not restore the copy")
	}
}

// What a real node does not tell the caller: a reset and a recovery are both
// accepted before they happen.

func TestAResetThatDidNotHappenStopsBeforeTheSnapshotIsSent(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	r.sims[cp2].SetResetIgnored(true)

	j := r.run()
	if j.State != model.JobFailed || !strings.Contains(failure(j), "cp-2") ||
		!strings.Contains(failure(j), "start the restore again") {
		t.Fatalf("the job ended %s: %s", j.State, failure(j))
	}
	for _, id := range []model.MachineID{cp1, cp2, cp3} {
		if n := r.node(id); n.RecoverCalls != 0 {
			t.Errorf("%s was sent the snapshot", n.Hostname)
		}
	}

	// The next run wipes only what still has data.
	r.sims[cp2].SetResetIgnored(false)
	if j := r.run(); j.State != model.JobSucceeded {
		t.Fatalf("the second run ended %s: %s", j.State, failure(j))
	}
	for id, want := range map[model.MachineID]int{cp1: 1, cp2: 2, cp3: 1} {
		if n := r.node(id); n.Resets != want {
			t.Errorf("%s was reset %d times, want %d", n.Hostname, n.Resets, want)
		}
	}
}

func TestAnEmptyNodeThatHasNotRebootedYetIsWaitedFor(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	r.sims[cp2].SetRebootHeld(true)
	j := r.job()
	r.must(&j, stepCheck, stepWipe)

	if err := r.do(&j, stepWaitEmpty); err == nil || !strings.Contains(err.Error(), "cp-2 has not rebooted") {
		t.Errorf("wait: %v", err)
	}
	// Nor is the snapshot sent to a cluster with a node about to go down.
	if err := r.do(&j, stepRecover); err == nil {
		t.Error("the snapshot was sent before cp-2 rebooted")
	}
	if n := r.node(cp1); n.RecoverCalls != 0 {
		t.Error("cp-1 was sent the snapshot")
	}
}

func TestARepeatedWipeStepDoesNotResetANodeTwice(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	// Still going down: accepted, and the data still there.
	r.sims[cp2].SetResetIgnored(true)
	j := r.job()
	r.must(&j, stepCheck, stepWipe, stepWipe)
	for _, id := range []model.MachineID{cp1, cp2, cp3} {
		if n := r.node(id); n.Resets != 1 {
			t.Errorf("%s was reset %d times, want 1", n.Hostname, n.Resets)
		}
	}
}

func TestNothingIsWipedAfterARecoveryWasSent(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	r.sims[cp1].SetRecoveryFails(true)

	j := r.run()
	if j.State != model.JobFailed || !strings.Contains(failure(j), "No node will be wiped") {
		t.Fatalf("the job ended %s: %s", j.State, failure(j))
	}
	if n := r.node(cp1); n.RecoverCalls != 1 || n.BootstrapCalls != 1 {
		t.Errorf("cp-1: %d uploads, %d recoveries", n.RecoverCalls, n.BootstrapCalls)
	}

	// cp-2 has etcd data again. Neither a new plan nor the wipe step of a job
	// confirmed before that may touch it.
	later := r.job()
	r.must(&later, stepCheck)
	r.bootstrap(cp2)
	if err := r.do(&later, stepWipe); err == nil || !strings.Contains(err.Error(), "not wiped again") {
		t.Errorf("wipe after a recovery was sent: %v", err)
	}
	if _, err := r.svc.PlanRestore(t.Context(), restoreCluster, r.sha, cp1); !errors.Is(err, upgrade.ErrRestoreRefused) {
		t.Errorf("PlanRestore after a recovery was sent: %v", err)
	}
	if n := r.node(cp2); n.Resets != 1 {
		t.Errorf("cp-2 was reset %d times, want 1", n.Resets)
	}

	// Settled by an administrator, a restore may wipe again.
	if err := r.svc.SettleRestore(restoreCluster); err != nil {
		t.Fatal(err)
	}
	r.sims[cp1].SetRecoveryFails(false)
	if j := r.run(); j.State != model.JobSucceeded {
		t.Fatalf("after settling: %s: %s", j.State, failure(j))
	}
	if n := r.node(cp2); n.Resets != 2 {
		t.Errorf("cp-2 was reset %d times, want 2", n.Resets)
	}
}

func TestAfterAFailedRecoveryTheNextRunOnlySendsTheSnapshot(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	r.sims[cp1].SetRecoveryFails(true)
	if j := r.run(); j.State != model.JobFailed {
		t.Fatalf("the job ended %s", j.State)
	}

	r.sims[cp1].SetRecoveryFails(false)
	if j := r.run(); j.State != model.JobSucceeded {
		t.Fatalf("the second run ended %s: %s", j.State, failure(j))
	}
	for _, id := range []model.MachineID{cp1, cp2, cp3} {
		if n := r.node(id); n.Resets != 1 {
			t.Errorf("%s was reset %d times, want 1", n.Hostname, n.Resets)
		}
	}
}

// bootstrap gives a node etcd data, as joining an old cluster would.
func (r *restoreRig) bootstrap(id model.MachineID) {
	r.t.Helper()
	cc, err := r.deps.Connect(r.t.Context(), id)
	if err != nil {
		r.t.Fatal(err)
	}
	defer cc.Close() //nolint:errcheck // the test's verdict is its own
	ctx, cancel, err := talos.WithClassDeadline(r.t.Context(), talos.MethodBootstrap)
	if err != nil {
		r.t.Fatal(err)
	}
	defer cancel()
	if err := cc.Bootstrap(ctx); err != nil {
		r.t.Fatal(err)
	}
}

func TestANodeThatGotItsDataBackIsNotRecoveredAround(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	j := r.job()
	r.must(&j, stepCheck, stepWipe, stepWaitEmpty)

	r.bootstrap(cp3)
	if err := r.do(&j, stepRecover); err == nil || !strings.Contains(err.Error(), "no snapshot was sent") {
		t.Fatalf("recover: %v", err)
	}
	if n := r.node(cp1); n.RecoverCalls != 0 {
		t.Error("the snapshot was sent with a node still holding etcd data")
	}
}

func TestAnInterruptedRecoveryIsNotSentTwice(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	r.sims[cp1].SetRecoveryFails(true)
	j := r.job()
	r.must(&j, stepCheck, stepWipe, stepWaitEmpty)

	happened := r.steps(j)[stepRecover].Happened
	if ok, err := happened(t.Context(), &j); ok || err != nil {
		t.Fatalf("before anything was sent: %v, %v", ok, err)
	}
	r.must(&j, stepRecover)

	// Sent, and no data yet: it may still be restoring, so a person decides.
	if ok, err := happened(t.Context(), &j); ok || err == nil {
		t.Errorf("after sending, with no data: %v, %v, want an error that parks the job", ok, err)
	}
	if err := r.do(&j, stepRecover); err == nil || !strings.Contains(err.Error(), "does not send a second") {
		t.Errorf("a second recovery: %v", err)
	}
	if n := r.node(cp1); n.BootstrapCalls != 1 {
		t.Errorf("%d recoveries asked for, want 1", n.BootstrapCalls)
	}
}

func TestARecoveryRefusedWhileTheNodeStartsIsAskedAgain(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	r.sims[cp1].SetRecoveryNotReady(3)
	if j := r.run(); j.State != model.JobSucceeded {
		t.Fatalf("the job ended %s: %s", j.State, failure(j))
	}
}

func TestAClusterThatDoesNotComeBackWholeIsNotARestore(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	// cp-3 stops answering once the snapshot has been sent.
	r.setDown(cp3, func() bool { return r.node(cp1).BootstrapCalls > 0 })

	j := r.run()
	if j.State != model.JobFailed || !strings.Contains(failure(j), "cp-3") {
		t.Fatalf("the job ended %s: %s", j.State, failure(j))
	}
	if _, err := os.Stat(filepath.Join(r.dir, string(restoreCluster), "record.json")); err != nil {
		t.Errorf("the record of an unfinished restore is gone: %v", err)
	}
}

// A second restore goes to the node the first one went to.
func TestAfterARecoveryOnlyTheSameNodeIsRestoredOnto(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	r.sims[cp1].SetRecoveryFails(true)
	other := r.job()
	other.Params["target"] = string(cp2)
	if j := r.run(); j.State != model.JobFailed {
		t.Fatalf("the job ended %s", j.State)
	}

	_, err := r.svc.PlanRestore(t.Context(), restoreCluster, r.sha, cp2)
	if !errors.Is(err, upgrade.ErrRestoreRefused) || !strings.Contains(err.Error(), "two clusters") {
		t.Errorf("PlanRestore onto a second node: %v", err)
	}
	if err := r.do(&other, stepRecover); err == nil || !strings.Contains(err.Error(), "another node") {
		t.Errorf("the recover step onto a second node: %v", err)
	}
	if n := r.node(cp2); n.RecoverCalls != 0 {
		t.Error("the snapshot was sent to a second node")
	}
}

func TestASnapshotIsNotUploadedOverARecoveryThatMayStillRun(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	r.deps.RestoreBudget = time.Hour
	r.sims[cp1].SetRecoveryFails(true)
	first := r.job()
	r.must(&first, stepCheck, stepWipe, stepWaitEmpty, stepRecover)

	second := r.job()
	// The node booted after the wipe and before the recovery was sent.
	r.must(&second, stepCheck, stepWipe, stepWaitEmpty)
	if err := r.do(&second, stepRecover); err == nil || !strings.Contains(err.Error(), "may still be running") {
		t.Errorf("recover: %v", err)
	}
	if n := r.node(cp1); n.RecoverCalls != 1 {
		t.Errorf("%d uploads, want 1", n.RecoverCalls)
	}
}

// restoreCopies are the copies of etcd a restore has kept.
func (r *restoreRig) restoreCopies() int {
	r.t.Helper()
	all, err := r.deps.Snapshots.List(restoreCluster)
	if err != nil {
		r.t.Fatal(err)
	}
	n := 0
	for _, s := range all {
		if s.Kind == upgrade.SnapshotKindRestore {
			n++
		}
	}
	return n
}

func TestTheEtcdOfNowIsKeptBeforeItIsWiped(t *testing.T) {
	t.Parallel()

	t.Run("kept", func(t *testing.T) {
		t.Parallel()
		r := newRestoreRig(t, "")
		plan, err := r.svc.PlanRestore(t.Context(), restoreCluster, r.sha, cp1)
		if err != nil {
			t.Fatal(err)
		}
		if !plan.EtcdAnswers || !strings.Contains(strings.Join(plan.Warnings, " "), "still answers") {
			t.Errorf("the plan of a healthy cluster: %+v", plan)
		}
		if j := r.run(); j.State != model.JobSucceeded {
			t.Fatalf("%s: %s", j.State, failure(j))
		}
		if n := r.restoreCopies(); n != 1 {
			t.Errorf("%d copies kept, want 1", n)
		}
		// It is the state that was rolled back, not a fresh snapshot.
		if latest, err := r.deps.Snapshots.Latest(restoreCluster); err != nil || latest.Present {
			t.Errorf("the copy counts for an upgrade: %+v %v", latest, err)
		}
	})
	for name, world := range map[string]func(r *restoreRig){
		"etcd answers and gives no snapshot": func(r *restoreRig) {
			for _, id := range []model.MachineID{cp1, cp2, cp3} {
				r.sims[id].SetEtcdQuorum(false)
			}
		},
		"nowhere to keep it": func(r *restoreRig) { r.deps.Snapshots = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRestoreRig(t, "")
			world(r)
			j := r.job()
			r.must(&j, stepCheck)
			if err := r.do(&j, stepWipe); err == nil {
				t.Error("wiped without a copy")
			}
			r.untouched()
		})
	}
	t.Run("etcd stops answering after the confirmation", func(t *testing.T) {
		t.Parallel()
		r := newRestoreRig(t, "")
		j := r.job()
		r.must(&j, stepCheck)
		for _, id := range []model.MachineID{cp1, cp2, cp3} {
			r.sims[id].SetEtcdSilent(true)
		}
		if err := r.do(&j, stepWipe); err == nil || !strings.Contains(err.Error(), "does not now") {
			t.Errorf("wipe: %v", err)
		}
		r.untouched()
	})
}

func TestASnapshotOfAnotherClusterIsNotTakenIn(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	foreign := talossim.WithSnapshotHash(talossim.FakeDatabase(talossim.SnapshotContent{
		Content: "theirs", KubernetesCA: testCA("theirs"),
	}))

	_, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(foreign), false, false)
	if !errors.Is(err, upgrade.ErrRestoreRefused) || !strings.Contains(err.Error(), "another cluster") {
		t.Fatalf("StageRestoreSnapshot: %v", err)
	}
	staged, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(foreign), false, true)
	if err != nil || staged.Cluster != "other" {
		t.Fatalf("with the override: %+v %v", staged, err)
	}
	plan, err := r.svc.PlanRestore(t.Context(), restoreCluster, staged.SHA256, cp1)
	if err != nil || len(plan.Acknowledge) != 1 || !strings.Contains(plan.Acknowledge[0], "certificate authority") {
		t.Errorf("the plan has to make it be acknowledged: %+v %v", plan.Acknowledge, err)
	}

	unknown, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster,
		bytes.NewReader(talossim.FakeSnapshot("nothing says")), false, false)
	if err != nil || unknown.Cluster != "unknown" {
		t.Fatalf("one that says nothing: %+v %v", unknown, err)
	}
	plan, err = r.svc.PlanRestore(t.Context(), restoreCluster, unknown.SHA256, cp1)
	if err != nil || !strings.Contains(strings.Join(plan.Warnings, " "), "which cluster") {
		t.Errorf("warnings: %+v %v", plan.Warnings, err)
	}
}

// A copy of a data directory carries no hash, so the database itself is read.
func TestADamagedCopyIsRefusedWithoutAHash(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	whole := talossim.FakeDataDirCopy("x")

	zeroed := bytes.Clone(whole)
	clear(zeroed[2*4096 : 3*4096])
	noMeta := bytes.Clone(whole)
	clear(noMeta[:2*4096])
	notEtcd := bytes.Replace(whole, []byte("key\x00\x00\x00\x00"), []byte("kex\x00\x00\x00\x00"), 1)

	// A meta page changed after its checksum was written, in both copies.
	badMeta := bytes.Clone(whole)
	badMeta[64]++
	badMeta[4096+64]++
	// The root page saying it is another one.
	misplaced := bytes.Clone(whole)
	misplaced[2*4096] = 3

	for name, body := range map[string][]byte{
		"meta checksums wrong": badMeta,
		"a misplaced page":     misplaced,
		// Whole pages gone, so that no length gives it away.
		"truncated at a page":  whole[:len(whole)-2*4096],
		"a page zeroed":        zeroed,
		"both meta pages gone": noMeta,
		"not an etcd database": notEtcd,
	} {
		_, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(body), true, false)
		if !errors.Is(err, upgrade.ErrSnapshotCorrupt) {
			t.Errorf("%s: %v, want a refusal", name, err)
		}
	}
}

func TestANodeNobodyCanSeeStopsOrHasToBeNamed(t *testing.T) {
	t.Parallel()

	t.Run("a machine of unknown role", func(t *testing.T) {
		t.Parallel()
		r := newRestoreRig(t, "")
		r.mach = append(r.mach, model.Machine{ID: "x", Cluster: restoreCluster, Hostname: "cp-4"})
		if _, err := r.svc.PlanRestore(t.Context(), restoreCluster, r.sha, cp1); !errors.Is(err, upgrade.ErrRestoreRefused) ||
			!strings.Contains(err.Error(), "cp-4") {
			t.Errorf("PlanRestore: %v", err)
		}
	})
	t.Run("a member only the snapshot knows", func(t *testing.T) {
		t.Parallel()
		r := newRestoreRig(t, "")
		old := talossim.WithSnapshotHash(talossim.FakeDatabase(talossim.SnapshotContent{
			Content: "old", KubernetesCA: testCA("ours"), Members: []string{"cp-1", "cp-9"},
		}))
		staged, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(old), false, false)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := r.svc.PlanRestore(t.Context(), restoreCluster, staged.SHA256, cp1)
		if err != nil || len(plan.Acknowledge) != 1 || !strings.Contains(plan.Acknowledge[0], "cp-9") {
			t.Fatalf("acknowledge: %+v %v", plan.Acknowledge, err)
		}
		// A job confirmed without it stops before the wipe.
		r.sha = staged.SHA256
		j := r.job()
		j.Params["acknowledged"] = ""
		if err := r.do(&j, stepCheck); !errors.Is(err, upgrade.ErrRestoreRefused) {
			t.Errorf("check: %v", err)
		}
	})
}

func TestAJobResumedAfterARestartWipesNothing(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	j := r.job()
	r.must(&j, stepCheck)

	r.deps.Restores = upgrade.NewRestoreStore(r.dir, restoreFileOps()) // the next process
	if err := r.do(&j, stepWipe); err == nil || !strings.Contains(err.Error(), "restarted") {
		t.Errorf("wipe: %v", err)
	}
	r.untouched()
}

func TestAClusterLockedInTheMeantimeStopsTheJob(t *testing.T) {
	t.Parallel()
	locked := func(context.Context, model.ClusterID) error { return errors.New("the cluster is locked") }

	t.Run("before the wipe", func(t *testing.T) {
		t.Parallel()
		r := newRestoreRig(t, "")
		j := r.job()
		r.must(&j, stepCheck)
		r.deps.ClusterLocked = locked
		if err := r.do(&j, stepWipe); err == nil {
			t.Error("wiped a locked cluster")
		}
		r.untouched()
	})
	t.Run("before the recovery", func(t *testing.T) {
		t.Parallel()
		r := newRestoreRig(t, "")
		j := r.job()
		r.must(&j, stepCheck, stepWipe, stepWaitEmpty)
		r.deps.ClusterLocked = locked
		if err := r.do(&j, stepRecover); err == nil {
			t.Error("recovered a locked cluster")
		}
		if n := r.node(cp1); n.RecoverCalls != 0 {
			t.Error("the snapshot was sent")
		}
	})
}

func TestAnAddressThatIsAnotherMachineNowIsNotWiped(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	j := r.job()
	r.must(&j, stepCheck)

	r.mu.Lock()
	r.sims[cp3] = r.sims[wk1] // the worker has cp-3's address now
	r.mu.Unlock()
	if err := r.do(&j, stepWipe); err == nil || !strings.Contains(err.Error(), "another machine") {
		t.Errorf("wipe: %v", err)
	}
	for id, sim := range r.sims {
		if n := sim.Node(); n.Resets != 0 {
			t.Errorf("%s was reset", id)
		}
	}
}

func TestAFailureAfterTheRecoverySaysWhichNodesToReboot(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	r.sims[cp1].SetRecoveryFails(true)
	j := r.run()
	if !strings.Contains(failure(j), "reboot each of them (talosctl -n <node> reboot): cp-2, cp-3.") {
		t.Errorf("the failure says: %s", failure(j))
	}
}

func (r *restoreRig) stored() []string {
	r.t.Helper()
	entries, err := os.ReadDir(filepath.Join(r.dir, string(restoreCluster)))
	if err != nil {
		r.t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestStoredSnapshotsGoWhenTheyAreNotNeeded(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	dir := filepath.Join(r.dir, string(restoreCluster))
	for _, stale := range []string{"incoming", fsstore.TempPrefix + "left-over"} {
		if err := os.WriteFile(filepath.Join(dir, stale), []byte("half"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(r.snap), false, false); err != nil {
		t.Fatal(err)
	}
	if got := r.stored(); len(got) != 1 {
		t.Errorf("after an upload: %v", got)
	}

	if j := r.run(); j.State != model.JobSucceeded {
		t.Fatalf("%s: %s", j.State, failure(j))
	}
	if got := r.stored(); len(got) != 0 {
		t.Errorf("after a restore that succeeded: %v", got)
	}

	if _, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(r.snap), false, false); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.ForgetRestoreData(restoreCluster); err != nil {
		t.Fatal(err)
	}
	if got := r.stored(); len(got) != 0 || r.restoreCopies() != 0 {
		t.Errorf("after forgetting the cluster: %v and %d copies", got, r.restoreCopies())
	}
}

func TestTheWipeToTheRecoveryCannotBeCancelled(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	var got []bool
	for _, s := range r.steps(r.job()) {
		got = append(got, s.NoCancel)
	}
	if want := []bool{false, true, true, true, false}; !slices.Equal(got, want) {
		t.Errorf("steps that cannot be cancelled: %v, want %v", got, want)
	}
}
