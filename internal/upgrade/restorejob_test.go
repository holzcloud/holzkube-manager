// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade_test

import (
	"bytes"
	"context"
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

const (
	cp1 = model.MachineID("00000000-0000-4000-8000-000000000001")
	cp2 = model.MachineID("00000000-0000-4000-8000-000000000002")
	cp3 = model.MachineID("00000000-0000-4000-8000-000000000003")
	wk1 = model.MachineID("00000000-0000-4000-8000-000000000010")
)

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
		Remove:   fsstore.RemoveFile,
		ReadFile: fsstore.ReadFile,
		Open:     fsstore.OpenFile,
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
		RestoreBudget: 600 * time.Millisecond,
		RestorePoll:   10 * time.Millisecond,
	}
	r.svc = upgrade.NewService(r.deps, nil)

	r.snap = talossim.FakeSnapshot("yesterday")
	staged, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(r.snap), false)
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
	if _, err := svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(r.snap), false); !errors.Is(err, upgrade.ErrRestoreDryRun) {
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
			name == "not a database, without a hash")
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
		bytes.NewReader(append(bytes.Clone(copyOfDataDir), make([]byte, 4000)...)), true); !errors.Is(err, upgrade.ErrSnapshotCorrupt) {
		t.Errorf("a truncated copy with the check waived: %v, want a refusal", err)
	}

	staged, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(copyOfDataDir), true)
	if err != nil || staged.Hashed {
		t.Errorf("a data-directory copy with the check waived: %+v, %v", staged, err)
	}
}

func TestADataDirectoryCopyIsRestoredWithoutTheNodesCheck(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t, "")
	r.snap = talossim.FakeDataDirCopy("copied")
	staged, err := r.svc.StageRestoreSnapshot(t.Context(), restoreCluster, bytes.NewReader(r.snap), true)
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
