// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

// Command holzkube-managerd is the holzkube-manager server: one binary that serves the embedded
// web UI over HTTPS and talks to Talos.
package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/audit"
	"github.com/holzcloud/holzkube-manager/internal/auth"
	"github.com/holzcloud/holzkube-manager/internal/auth/oidc"
	"github.com/holzcloud/holzkube-manager/internal/certwatch"
	"github.com/holzcloud/holzkube-manager/internal/config"
	"github.com/holzcloud/holzkube-manager/internal/configdrift"
	"github.com/holzcloud/holzkube-manager/internal/history"
	"github.com/holzcloud/holzkube-manager/internal/host"
	"github.com/holzcloud/holzkube-manager/internal/host/hostaction"
	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/httpapi/handlers"
	"github.com/holzcloud/holzkube-manager/internal/imagefactory"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/jobs"
	"github.com/holzcloud/holzkube-manager/internal/k8srelease"
	"github.com/holzcloud/holzkube-manager/internal/kube"
	"github.com/holzcloud/holzkube-manager/internal/machineconfig"
	"github.com/holzcloud/holzkube-manager/internal/metrics"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/nodestream"
	"github.com/holzcloud/holzkube-manager/internal/power"
	"github.com/holzcloud/holzkube-manager/internal/provision"
	"github.com/holzcloud/holzkube-manager/internal/rotateca"
	"github.com/holzcloud/holzkube-manager/internal/store"
	"github.com/holzcloud/holzkube-manager/internal/store/fsstore"
	"github.com/holzcloud/holzkube-manager/internal/store/migrate/backup"
	"github.com/holzcloud/holzkube-manager/internal/streamhub"
	"github.com/holzcloud/holzkube-manager/internal/support"
	"github.com/holzcloud/holzkube-manager/internal/talos"
	"github.com/holzcloud/holzkube-manager/internal/tlsx"
	"github.com/holzcloud/holzkube-manager/internal/upgrade"
)

const (
	readHeaderTimeout = 10 * time.Second
	shutdownGrace     = 10 * time.Second

	// The remaining server timeouts. MaxBytesReader caps how large a body may
	// be; nothing capped how long a caller could take to send one, so a client
	// dribbling a valid request a byte at a time held a connection and a
	// goroutine indefinitely, as did one that never read its response.
	//
	// readTimeout covers headers plus body. writeTimeout is generous because it
	// has to cover the slowest legitimate handler -- an argon2id verification
	// on a slow host, plus the rate limiter parking a login for up to
	// maxInlineDelay -- and cutting one of those off would look like a bug in
	// the login. idleTimeout bounds a kept-alive connection between requests.
	//
	// That argon2id-plus-rate-limiter reasoning is still true and is still a
	// reason this value cannot be small. It was never the whole of it, and the
	// sentence it never had is this one: writeTimeout must also cover the
	// largest upstream budget any handler declares, plus room for the handler's
	// own work after the last upstream call returns. The two Factory routes
	// declare theirs as CreateRouteBudget and AssetsRouteBudget in
	// internal/httpapi/handlers/schematics.go, and nothing anywhere added them
	// to this number -- which is how a route with a 60.000s worst case came to
	// meet a 60s response budget and flush a problem document to an expired
	// socket (`status=502 duration=1m0.002907792s`).
	//
	// 130s is derived from that: the smallest multiple of ten strictly greater
	// than CreateRouteBudget + budgetSlack = 125s, and comfortably above the
	// argon2id-plus-rate-limiter floor that produced the old 60s.
	//
	// cmd/holzkube-managerd/budget_test.go is the assertion that keeps the
	// numbers composed, and it fails in both directions. Whoever moves this
	// value goes to that table rather than moving it alone.
	readTimeout    = 30 * time.Second
	writeTimeout   = 130 * time.Second
	idleTimeout    = 120 * time.Second
	maxHeaderBytes = 1 << 16
)

// version is the release this binary was built from. goreleaser overwrites it
// through -ldflags -X main.version=...; a build straight from a working tree
// keeps "dev", which is the honest answer for one.
var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "holzkube-managerd:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	// The subcommands first. An invocation with no subcommand -- which is what
	// every existing systemd unit and Docker entrypoint does -- falls through
	// to the server below, so adding these changed nothing for anybody already
	// running one.
	if handled, err := dispatch(args); handled {
		if errors.Is(err, config.ErrHelp) {
			return nil
		}
		return err
	}

	// When this process started serving, for the host page's "Running for".
	// Taken before anything else so the figure is the process's
	// age, not the age of whatever finished initialising last.
	started := time.Now()

	// The level is behind a LevelVar because the level itself is configuration:
	// the logger has to exist before --log-level has been resolved.
	level := new(slog.LevelVar)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	cfg, err := config.Load(args)
	switch {
	case errors.Is(err, config.ErrHelp):
		config.Usage(os.Stdout)
		return nil
	case errors.Is(err, config.ErrVersion):
		fmt.Println("holzkube-managerd", version)
		return nil
	case err != nil:
		return err
	}
	level.Set(cfg.LogLevel)
	// Packages that log through the package-level slog functions -- the argon2id
	// calibration is one -- would otherwise write through a different handler at
	// a different level, and --log-level would be quietly true only of some of
	// the output.
	slog.SetDefault(logger)

	logger.Info("holzkube-manager starting", slog.String("version", version))
	// Every option, its effective value and where that value came from. A
	// misconfigured option is then visible here rather than in the failure it
	// eventually causes.
	cfg.LogEffective(logger)

	// Before anything is opened or created: plain HTTP is allowed only where the
	// listener cannot leave this machine. A refusal here is a start
	// failure with nothing written, not a surprise at the first request.
	if err := tlsx.LoopbackGuard(cfg.Listen, cfg.InsecureHTTP); err != nil {
		return err
	}

	if err := config.EnsureDir(cfg.DataDir); err != nil {
		return err
	}

	st, err := fsstore.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()

	auditLog, err := audit.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer auditLog.Close()

	// Verify the chain at startup rather than behind a button: a hash chain
	// nobody checks is theatre. Verify covers the current day's file and
	// the one rotated before it, and names the file the break is in -- which is
	// not necessarily today's. The verdict is passed to the handlers as an
	// immutable snapshot, so a break found here stays reported for the life of
	// the process instead of disappearing behind a later, luckier check.
	chainOK, chainFile, brokenLine, err := auditLog.Verify(context.Background())
	if err != nil {
		return fmt.Errorf("verify audit chain: %w", err)
	}
	if chainOK {
		chainFile = auditLog.CurrentFile()
	} else {
		logger.Error("audit hash chain does not verify",
			slog.String("file", chainFile),
			slog.Int("broken_at_line", brokenLine))
	}

	authSvc, err := auth.New(st, cfg.SessionLifetime)
	if err != nil {
		return err
	}

	// The Image Factory client. It holds no credentials and opens no
	// connection until a route asks it to, so constructing it here costs
	// nothing and a bad base URL is a start failure rather than a 502 the first
	// time an operator opens the images screen.
	//
	// The drift observer is where the Factory's schema additions become
	// visible. imagefactory decodes past a field it does not know rather than
	// refusing the response -- one additive upstream field used to take the
	// whole Images screen down -- so this line is the only thing that makes
	// such an addition something anybody finds out about.
	factory, err := imagefactory.New(cfg.ImageFactoryURL,
		imagefactory.WithDriftObserver(func(path, field string) {
			logger.Warn("the Image Factory answered with a field this build does not know",
				slog.String("path", path),
				slog.String("field", field),
				slog.String("effect", "the field was ignored and the rest of the response was used"))
		}))
	if err != nil {
		return err
	}

	// The transport mode. It is built here, at the composition root, because
	// this is the only place that has read the configuration -- and it is
	// carried into the handlers rather than consulted from a package variable,
	// so every future node call has to be handed the mode explicitly and none
	// of them can inherit the wrong one.
	talosMode := talos.Mode{DryRun: cfg.DryRun, AllowPreRelease: cfg.AllowPreRelease}

	// The transport. It is built here for the same reason the mode is: this is
	// the only place that has read the configuration, and a dialer constructed
	// inside a handler would be a second answer to "how do we reach a node"
	// that nothing keeps in step with the first.
	dialer := talos.NewDirectDialer(talos.ApidPort)

	// The inventory. Its supervisors are started after the store and the audit
	// log are open and before the server listens, so that the first request to
	// arrive finds an inventory that has already begun observing rather than
	// one that starts observing because somebody looked.
	inv := inventory.New(inventory.Deps{
		Store:  st,
		Dialer: dialer,
		Mode:   talosMode,
		Logger: logger,
	})
	defer inv.Close()

	// The stream fan-out and the readers that feed it.
	//
	// The hub is one reader per topic and a bounded ring buffer, so a browser
	// tab that stops reading loses events -- visibly, as a gap -- rather than
	// applying backpressure to a Talos node. The manager reference-counts the
	// readers, so four panels on one node's kubelet log are one follow stream
	// and not four.
	hub := streamhub.New()
	defer hub.Close()

	nodeStreams := nodestream.New(nodestream.Deps{
		Hub:    hub,
		Logger: logger,
		Open: func(ctx context.Context, id model.MachineID) (*talos.ClusterClient, error) {
			return inv.Connect(ctx, id)
		},
	})
	defer nodeStreams.Close()

	// The job engine. Node actions are jobs because they take minutes and can
	// be interrupted, and a record is the only thing that can say where one
	// was when the process died.
	engine := jobs.New(jobs.Deps{
		Store:  st,
		Logger: logger,
		Hub:    hub,
	})
	defer engine.Close()

	// The config domain, built here because the reboot job below clears its
	// "a staged configuration is waiting" memory: a reboot is what applies it.
	// It takes the same connector the jobs take, and the transport mode,
	// because whether this process may apply anything is a property of the
	// process rather than of the request.
	configSvc := machineconfig.New(machineconfig.Deps{
		Connect: func(ctx context.Context, id model.MachineID) (*talos.ClusterClient, error) {
			return inv.Connect(ctx, id)
		},
		Mode: talosMode,
	})

	jobs.RegisterNodeActions(engine, func(ctx context.Context, id model.MachineID) (*talos.ClusterClient, error) {
		return inv.Connect(ctx, id)
	}, jobs.AfterReboot(configSvc.ClearStaged))

	// The configuration drift watch: whether a node still has the configuration
	// it had when it was last known to be right. A read-only look, so it runs in
	// --dry-run too, like the certificate watch; what it keeps is a baseline per
	// node in the data directory, redacted before it is written.
	//
	// Built here, before provisioning, because the provisioning job is handed
	// its Forget: a machine that is reset and set up again under the same
	// identity must not be compared with the baseline of its old life. The
	// reader is the configuration service's, which hands out only the redacted
	// snapshot; the observer and the view are hung on the inventory just below,
	// where every client that applies a configuration comes from.
	drift := configdrift.New(configdrift.Deps{
		Clusters:    func(ctx context.Context) ([]model.Cluster, error) { return st.Clusters().List(ctx) },
		Machines:    inv.MachinesOf,
		AllMachines: func(ctx context.Context) ([]model.Machine, error) { return st.Machines().List(ctx) },
		Read:        configSvc.ReadSnapshot,
		Baselines:   st.ConfigBaselines(),
		Log:         func(msg string, args ...any) { logger.Info(msg, args...) },
	})
	// Every client the inventory gives out tells the watch when it sends this
	// daemon's own configuration to a node (config apply, a Kubernetes
	// upgrade, a CA rotation), so the watch does not report it as drift. The
	// view is what the cluster card and the metrics read.
	inv.SetApplyObserver(drift.ApplyObserver())
	inv.SetConfigDrift(drift.HealthFor)

	// The confirmation signing key is generated here and lives only in memory.
	// A confirmation that survived a restart would be a decision about a fleet
	// that may since have changed.
	confirmer, err := jobs.NewConfirmer()
	if err != nil {
		return err
	}

	// Provisioning: the wizard's reads, and the etcd bootstrap lease.
	//
	// The lease directory lives in the data directory rather than in /tmp or
	// in memory, and that is the whole of mechanism 2 and 3: a lease that did
	// not survive a restart would not be a lease, and an intent record that
	// did not survive a crash would not be a record of the one thing a crash
	// makes unknowable.
	bootstrapper, err := provision.NewBootstrapper(filepath.Join(cfg.DataDir, "bootstrap"))
	if err != nil {
		return err
	}

	// A machine in maintenance mode has no cluster PKI, so there is no chain to
	// verify. What the connection can be held to is the certificate's
	// fingerprint: provisioning requires one, and the transport refuses any
	// other certificate. Inspecting may go without. The fingerprint is the one
	// read from the machine over the network, so it is only as good as the
	// operator's comparison with the machine's console; MaintenanceWarning is
	// what the screen says about that.
	maintenanceCreds := func(fingerprint string) talos.Creds {
		return talos.Creds{
			Kind:        talos.CredMaintenance,
			Fingerprint: fingerprint,
			TLS: &tls.Config{
				InsecureSkipVerify: true, //nolint:gosec // maintenance mode has no PKI; see above
				MinVersion:         tls.VersionTLS12,
			},
		}
	}

	provisionSvc := provision.NewService(dialer, maintenanceCreds, inv.KnownAt, bootstrapper,
		inv.ControlPlaneCount, talosMode)

	provision.Register(engine, provision.Deps{
		// The old baseline of a machine goes right before the new configuration
		// is written to it. Inside the literal, like Drift below.
		ForgetConfig:     drift.Forget,
		CheckOwnership:   inv.CheckOwnership,
		Dialer:           dialer,
		Mode:             talosMode,
		MaintenanceCreds: maintenanceCreds,
		ClusterCreds:     inv.ClusterCreds,
		Secrets: func(ctx context.Context, id model.ClusterID) (model.ClusterSecrets, error) {
			return st.ClusterSecrets().Get(ctx, id)
		},
		Cluster: func(ctx context.Context, id model.ClusterID) (model.Cluster, error) {
			return st.Clusters().Get(ctx, id)
		},
		PatchBodies: func(ctx context.Context, ids []string) ([]string, error) {
			out := make([]string, 0, len(ids))
			for _, id := range ids {
				rec, err := st.Patches().Get(ctx, model.PatchID(id))
				if err != nil {
					return nil, err
				}
				if rec.Superseded {
					return nil, fmt.Errorf(
						"provision: patch %s version %d has been superseded; name the current version",
						rec.Name, rec.Version)
				}
				out = append(out, rec.Body)
			}
			return out, nil
		},
		// A machine that has come back as a cluster node is filed by the same
		// path an operator's manual add takes: it connects with the cluster's
		// credentials, reads the node's own facts, and records what the node
		// said. Writing the record from what the wizard was told instead would
		// be filing the plan rather than the machine.
		Record: func(ctx context.Context, cluster model.ClusterID, addr string, _ bool) error {
			_, err := inv.AddManual(ctx, cluster, addr)
			return err
		},
		// The cluster's own Kubernetes version, read off the nodes it already
		// has. A cluster with no observed node yet -- the very first one --
		// has no answer, and the job fails with that sentence rather than
		// generating a configuration at a version nobody chose.
		KubernetesVersion: inv.KubernetesVersion,
	})

	// Rolling upgrades and etcd management.
	//
	// The gate is built from the same connector everything else uses and from
	// the inventory's own control-plane list, because the question it answers
	// -- "does this cluster survive losing that node" -- is about every
	// control-plane node and not about the one being upgraded.
	upgradeDeps := upgrade.Deps{
		Connect: func(ctx context.Context, id model.MachineID) (*talos.ClusterClient, error) {
			return inv.Connect(ctx, id)
		},
		Machines: inv.MachinesOf,
		RoleOf: func(ctx context.Context, id model.MachineID) (model.MachineRole, error) {
			m, err := inv.Machine(ctx, id)
			if err != nil {
				return "", err
			}
			return m.Role, nil
		},
		Record: func(ctx context.Context, id model.MachineID) error {
			inv.Refresh(ctx, id)
			return nil
		},

		// The last step of a node removal. A machine that is already gone is
		// success, not failure: a resumed job must not fail on having done
		// its work.
		Forget: func(ctx context.Context, id model.MachineID) error {
			if err := inv.ForgetMachine(ctx, id); err != nil && !errors.Is(err, inventory.ErrNotFound) {
				return err
			}
			return nil
		},

		// Resolving an installer needs the Image Factory and the stored
		// schematic, and neither belongs to the upgrade package. It is wired
		// here, in the one place that holds both.
		ResolveInstaller: resolveInstaller(factory, st),
	}
	upgradeDeps.Gate = upgrade.NewGate(upgradeDeps.Connect, inv.ControlPlanesOf)
	upgradeDeps.AfterReboot = configSvc.ClearStaged
	// kube-proxy is the one part of a Kubernetes upgrade that lives in the
	// Kubernetes API rather than in a node's configuration.
	upgradeDeps.KubeProxy = func(ctx context.Context, cluster model.ClusterID, image string) (string, error) {
		kc, err := inv.KubeClient(ctx, cluster)
		if err != nil {
			return "", err
		}
		const ns, name = "kube-system", "kube-proxy"
		if err := kc.SetDaemonSetImage(ctx, ns, name, name, image); err != nil {
			if errors.Is(err, kube.ErrNoSuchDaemonSet) {
				return "", upgrade.ErrNoKubeProxy
			}
			return "", err
		}
		deadline := time.Now().Add(upgrade.ComponentBudget)
		for {
			r, err := kc.DaemonSetRolledOut(ctx, ns, name)
			if err == nil && r.Done {
				return fmt.Sprintf("kube-proxy runs %s on %d of %d node(s)", image, r.Available, r.Desired), nil
			}
			if time.Now().After(deadline) {
				return "", fmt.Errorf("upgrade: kube-proxy has not rolled out %s after %s (%d of %d updated, %d available)",
					image, upgrade.ComponentBudget, r.Updated, r.Desired, r.Available)
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(5 * time.Second):
			}
		}
	}

	// A node's removal drains it through the Kubernetes API before anything is
	// wiped. The client is fetched for every step that needs it and never held:
	// its certificate is good for an hour and the endpoint can move. A cluster
	// whose stored bundle has no Kubernetes authority comes back as
	// kube.ErrNoKubernetesAuthority, which makes cordon and drain a visible
	// skip; any other error stops the removal before it has changed anything.
	upgradeDeps.Kube = func(ctx context.Context, cluster model.ClusterID) (*kube.Client, error) {
		return inv.KubeClient(ctx, cluster)
	}

	upgradeDeps.DryRun = cfg.DryRun
	upgradeDeps.Restores = upgrade.NewRestoreStore(
		filepath.Join(cfg.DataDir, backup.EtcdRestoreDirName),
		upgrade.FileOps{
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
		},
	)

	// One store: it refuses a second snapshot of a cluster while one is being
	// taken, which two of them would not know about each other.
	snapshots := upgrade.NewSnapshotStore(
		filepath.Join(cfg.DataDir, backup.UpgradeSnapshotsDirName),
		upgrade.FileOps{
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
			FreeBytes:  fsstore.FreeBytes,
		},
		time.Now,
	)
	upgradeDeps.Snapshots = snapshots
	upgradeDeps.ClusterCA = func(ctx context.Context, cluster model.ClusterID) ([]byte, error) {
		sec, err := st.ClusterSecrets().Get(ctx, cluster)
		if err != nil {
			return nil, err
		}
		return sec.K8sCACrt, nil
	}
	upgradeDeps.ClusterLocked = inv.CheckLock
	upgrade.Register(engine, upgradeDeps)
	// Draining a node. The client is a function
	// rather than a value because a job outlives the request that submitted it
	// and the certificate this product mints lasts an hour: a resumed drain
	// gets a fresh one.
	kube.RegisterDrain(engine, kube.DrainDeps{
		Logger: logger,
		Client: func(ctx context.Context, cluster model.ClusterID) (*kube.Client, error) {
			return inv.KubeClient(ctx, cluster)
		},
	})

	// The power model (2026-09-26): stop, start, disable, enable and restart
	// for a cluster, a node and an app. It is built from what already exists
	// rather than beside it -- the inventory's connector and Kubernetes
	// client, the upgrade's etcd gate, this engine -- because every one of
	// those is a question this product already has one answer to.
	//
	// The waker is the real one only when this instance may change the fleet.
	// A magic packet is not a Talos call, so --dry-run's refusal in the
	// transport never sees it; without this a dry-run instance would refuse
	// every shutdown and still switch machines on.
	// The metrics history (2026-09-26): the last day of every chart, kept in
	// one file in the data directory so it survives a restart -- above all
	// the hourly update's. Opened after the store, whose startup sweep has
	// already removed a temporary this file's last write may have left.
	historyStore := history.Open(history.Path(cfg.DataDir), fsstore.ReadFile, fsstore.WriteFileAtomic, time.Now(), logger)

	var waker power.Waker = power.NetWaker{}
	if cfg.DryRun {
		waker = power.DryRunWaker{}
	}
	powerSvc := power.New(power.Deps{
		Store:  st,
		Logger: logger,
		Jobs:   engine,
		Connect: func(ctx context.Context, id model.MachineID) (*talos.ClusterClient, error) {
			return inv.Connect(ctx, id)
		},
		Kube: func(ctx context.Context, cluster model.ClusterID) (*kube.Client, error) {
			return inv.KubeClient(ctx, cluster)
		},
		Machines: inv.MachinesOf,
		Gate:     upgradeDeps.Gate,
		Waker:    waker,
		DryRun:   cfg.DryRun,
		// The restart in the power menu is how a staged configuration is applied.
		AfterReboot: configSvc.ClearStaged,
	})
	// Before Resume, like every registration: a stored power job whose kind
	// this engine did not know at resume would be parked instead of continued.
	powerSvc.Register(engine)

	// The certificate authority rotation. It is wired
	// from the same connector and inventory as the upgrade, and its pass 3 --
	// mint a certificate from the new authority, prove it, then keep it -- is
	// the inventory's own, because that ordering already exists there for the
	// renewal and must not be written twice.
	rotateca.Register(engine, rotateca.Deps{
		Store:    st,
		Logger:   logger,
		Connect:  inv.Connect,
		Machines: inv.MachinesOf,
		AdoptAuthority: func(ctx context.Context, cluster model.ClusterID, a rotateca.Authority) error {
			return inv.AdoptAuthority(ctx, cluster, a.Crt, a.Key)
		},
		Now: time.Now,
	})

	// Where the newest patch of each Kubernetes minor on the way is read: the
	// stable lists on dl.k8s.io, a read, so it runs in --dry-run too. The
	// address is the package's constant and nothing from the configuration:
	// there is no flag, no environment variable and no setting for it. Without
	// an answer a plan with steps on the way is blocked with a sentence; the
	// first release of a minor is never put in its place.
	k8sReleases, err := k8srelease.New(k8srelease.DefaultBaseURL)
	if err != nil {
		return fmt.Errorf("the lookup of Kubernetes releases: %w", err)
	}

	// The release list comes from the Image Factory, which is also where the
	// installer images come from -- so the versions offered and the versions
	// installable are the same set by construction rather than by agreement.
	upgradeSvc := upgrade.NewService(upgradeDeps, func(ctx context.Context) ([]string, error) {
		if factory == nil {
			return nil, errors.New("this instance was started without an Image Factory client")
		}
		return factory.Versions(ctx)
	}).WithKubernetesReleases(k8sReleases.Newest).WithSnapshots(snapshots)

	// The scheduled etcd snapshots: the job kind, the standing the overview
	// reads, and (further down, after Resume) the scheduler itself.
	upgradeSvc.RegisterBackups(engine)
	inv.SetBackupHealth(func(c model.Cluster, now time.Time) *model.BackupHealth {
		return upgradeSvc.BackupHealthFor(c, now)
	})

	// The certificates inside each cluster, read from its control-plane nodes.
	// A read-only look, so it runs in --dry-run too. The reader drops the
	// private keys Talos keeps beside the certificates before anything leaves
	// internal/talos.
	certWatch := certwatch.New(certwatch.Deps{
		Clusters:      func(ctx context.Context) ([]model.Cluster, error) { return st.Clusters().List(ctx) },
		ControlPlanes: inv.ControlPlanesOf,
		Read: func(ctx context.Context, id model.MachineID) ([]talos.Certificate, error) {
			cc, err := inv.Connect(ctx, id)
			if err != nil {
				return nil, err
			}
			defer func() { _ = cc.Close() }()
			return cc.Certificates(ctx)
		},
		Log: func(msg string, args ...any) { logger.Info(msg, args...) },
	})
	inv.SetCertificateHealth(certWatch.HealthFor)

	// The support-bundle collector. It uses the same connector, the same
	// inventory and the same audit reader everything else does -- a bundle
	// assembled from its own reads would be a bundle describing a cluster
	// nobody else sees.
	supportCollector := support.New(support.Deps{
		Connect: func(ctx context.Context, id model.MachineID) (*talos.ClusterClient, error) {
			return inv.Connect(ctx, id)
		},
		Machines:  inv.MachinesOf,
		Clusters:  func(ctx context.Context) ([]model.Cluster, error) { return st.Clusters().List(ctx) },
		AuditTail: support.AuditTailFrom(filepath.Join(cfg.DataDir, audit.DirName)),
		Instance: func() map[string]any {
			return map[string]any{
				"version":     version,
				"dry_run":     cfg.DryRun,
				"talos_range": talos.MinSupportedVersion + " to " + talos.MaxSupportedVersion,
				"prerelease":  cfg.AllowPreRelease,
				"taken_by":    "the running instance",
			}
		},
	})

	// The identity provider, if one is configured. New performs no network I/O:
	// discovery happens on first use, so that a provider which is down -- quite
	// possibly because it runs on the cluster this tool exists to repair --
	// cannot stop the process from starting and cannot take the local
	// break-glass account down with it.
	var provider *oidc.Provider
	if cfg.OIDCEnabled() {
		provider, err = oidc.New(cfg.OIDCIssuer, cfg.OIDCClientID, cfg.OIDCClientSecret)
		if err != nil {
			return err
		}
		logger.Info("identity provider configured",
			slog.String("issuer", cfg.OIDCIssuer),
			slog.String("client_id", cfg.OIDCClientID))
	}

	// The machine this process runs on, read through the root filesystem and
	// four syscalls. It opens nothing here: every read happens when the host
	// page asks.
	//
	// The data directory is made absolute here because the collector resolves
	// it against the root filesystem and the mount table, both of which name
	// absolute paths only.
	dataDirAbs, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("resolve the data directory %s: %w", cfg.DataDir, err)
	}
	rootFS := os.DirFS("/")

	// The host actions' one slot. This process only ever places a
	// one-line order in its data directory -- through fsstore, like every
	// other write there -- and reads back what the root helper recorded in its
	// own directory. It starts nothing: deploy/holzkube-manager-host.sh, run
	// by a root path unit, does the rest.
	//
	// Claim is what withdraws an order nobody picked up within 10 s, and any
	// order a previous process left. NewBox does the latter before it
	// returns, after fsstore.Open's sweep above has run, so a claim a killed
	// process left half done is already gone.
	hostActions := hostaction.NewBox(hostaction.Config{
		FS:      rootFS,
		DataDir: dataDirAbs,
		Place:   fsstore.PlaceNew,
		Claim:   fsstore.Claim,
		Now:     time.Now,
		DryRun:  cfg.DryRun,
		// A check record from before the last boot holds nothing back.
		SinceBoot: host.OS().BootTime,
		Logger:    logger,
	})
	defer hostActions.Close()

	hostCollector := host.New(host.Config{
		FS:  rootFS,
		Sys: host.OS(),
		Now: time.Now,
		// The same variable --version prints.
		Version:          version,
		Started:          started,
		DataDir:          dataDirAbs,
		UpdateStatusPath: cfg.UpdateStatusFile,
		Actions:          hostActions,
	})

	// Alerting: one webhook, told when something starts or stops needing
	// attention. It reads what the screens and the exporter read, and asks no
	// node itself. The setting lives on the settings record, what was told in
	// a file of its own in the data directory, both written through the store.
	// In --dry-run it is built and run like always and sends nothing.
	alerts := alerting.New(alerting.Deps{
		Machines: inv.Machines,
		Clusters: inv.Clusters,
		Records: func(ctx context.Context) (alerting.Records, error) {
			machines, err := st.Machines().List(ctx)
			if err != nil {
				return alerting.Records{}, err
			}
			clusters, err := st.Clusters().List(ctx)
			if err != nil {
				return alerting.Records{}, err
			}
			return alerting.Records{Machines: machines, Clusters: clusters}, nil
		},
		Jobs:      engine.List,
		Host:      hostCollector.Latest,
		Config:    alerting.NewSettingsConfig(st.Settings(), time.Now),
		StatePath: alerting.StatePath(cfg.DataDir),
		Read:      fsstore.ReadFile,
		Write:     fsstore.WriteFileAtomic,
		Sender:    alerting.NewSender(),
		DryRun:    cfg.DryRun,
		Log:       logger,
	})

	// The Prometheus export. It reads the same read model the API
	// serves rather than a second one of its own: a metric that disagreed with
	// the screen would send an operator looking for a fault in the cluster
	// that was actually a fault here.
	//
	// chainOK is captured by value on purpose. It is the startup verification
	// verdict, and that is the point: a break found at startup has to
	// stay reported, not stop being reported because nothing re-checked.
	metricsExporter := metrics.New(metrics.Deps{
		Machines: inv.Machines,
		Clusters: inv.Clusters,
		Jobs:     engine.List,
		Backups: func(ctx context.Context) ([]metrics.BackupStat, error) {
			clusters, err := st.Clusters().List(ctx)
			if err != nil {
				return nil, err
			}
			now := time.Now()
			out := make([]metrics.BackupStat, 0, len(clusters))
			for _, c := range clusters {
				h := upgradeSvc.BackupHealthFor(c, now)
				if h == nil {
					continue
				}
				out = append(out, metrics.BackupStatFrom(c.ID, *h))
			}
			return out, nil
		},
		AuditChainIntact: func() bool { return chainOK },
		// How the alerting channel stands, by kind and without a single name:
		// this page needs no session.
		Alerting: func() (metrics.ChannelStat, bool) {
			stat := alerts.ChannelStat(time.Now())
			open := make(map[string]int, len(stat.Open))
			for kind, n := range stat.Open {
				open[string(kind)] = n
			}
			age := -1.0
			if stat.LastDeliveryAge >= 0 {
				age = stat.LastDeliveryAge.Seconds()
			}
			return metrics.ChannelStat{
				Active:                 stat.Active,
				Open:                   open,
				LastDeliveryAgeSeconds: age,
				Failing:                stat.Failing,
			}, true
		},
	})

	deps := httpapi.Deps{
		Store:      st,
		Audit:      auditLog,
		Auth:       authSvc,
		Logger:     logger,
		SudoWindow: cfg.SudoWindow,
		// The same variable --version prints and the support bundle records,
		// so the number in the sidebar cannot disagree with either.
		Version: version,
		// Inside the literal for the reason above.
		SetupToken: firstRunToken(context.Background(), st, cfg, logger),
		// Inside the literal, deliberately. Deps is copied by value into each
		// …Routes(deps) call below, so a field assigned after this literal is
		// the zero value inside every handler closure -- a nil dependency with
		// no compile error and no failure until a request arrives. A dry-run
		// flag lost that way would be the worst instance of it: the endpoint
		// would report "live" while the transport refused everything, or the
		// reverse.
		Factory:     factory,
		TalosMode:   talosMode,
		Inventory:   inv,
		Hub:         hub,
		NodeStreams: nodeStreams,
		Jobs:        engine,
		Confirmer:   confirmer,
		Config:      configSvc,
		Drift:       drift,
		// Inside the literal like the rest: see above.
		Alerting:    alerts,
		Provision:   provisionSvc,
		Upgrade:     upgradeSvc,
		Power:       powerSvc,
		History:     historyStore,
		Support:     supportCollector,
		Metrics:     metricsExporter,
		Host:        hostCollector,
		HostActions: hostActions,
		// The per-cluster read-only lock, read by the route middleware rather
		// than by each handler. Inside the literal for the reason the
		// comment above states: Deps is copied by value into every …Routes
		// call below, and a lock function assigned afterwards would be nil in
		// every handler closure, with no compile error -- which is to say the
		// lock would silently not exist.
		ClusterLocked: func(r *http.Request, cluster string) error {
			return inv.CheckLock(r.Context(), model.ClusterID(cluster))
		},
		// Public strips the directory: this verdict is served by an endpoint
		// that answers before authentication, and chainFile is absolute. The
		// operator-facing copy of the path is the log line above, which stays
		// on this host.
		AuditChain: httpapi.ChainStatus{
			OK:           chainOK,
			BrokenAtLine: brokenLine,
			File:         chainFile,
		}.Public(),
		AllowedHosts:   allowedHosts(cfg),
		OIDC:           provider,
		IsSSOOnly:      ssoOnly(cfg),
		TrustedProxies: cfg.TrustedProxies,
		LocalSignInURL: localSignInIfEnabled(cfg),
		WallLinkValid: func(ctx context.Context, token, cluster string) bool {
			_, err := authSvc.AuthenticateWallLink(ctx, token, model.ClusterID(cluster))
			return err == nil
		},
	}

	// The route table is assembled by routeTable, which is the one place it is
	// written down.
	deps.Routes = routeTable(deps)

	// Start observing before the listener opens. A supervisor that only runs
	// while somebody is looking makes the dashboard slow exactly when it is
	// needed, and makes stale_since meaningless on the first load.
	if err := inv.Start(context.Background()); err != nil {
		return err
	}

	// The sampler behind the history. Started in --dry-run too, unlike the
	// keeper below: it only reads, and dry-run promises no changes, not no
	// reads. Stopped before the inventory closes -- this defer runs first --
	// and waited for, because its last act is writing the file, and a
	// shutdown that did not wait for that would lose the minute an update
	// restart is most likely to land in.
	sampler := history.NewSampler(history.SamplerDeps{
		History: historyStore,
		Logger:  logger,
		Inventory: func(ctx context.Context) ([]model.Machine, []model.Cluster, error) {
			machines, err := st.Machines().List(ctx)
			if err != nil {
				return nil, nil, err
			}
			clusters, err := st.Clusters().List(ctx)
			if err != nil {
				return nil, nil, err
			}
			return machines, clusters, nil
		},
		// The one reader of a node's temperatures and disks. Alerting only
		// listens to what was read for the charts; a second reader would ask
		// every node twice for the same figures.
		Hardware: func(ctx context.Context, id model.MachineID) (inventory.HardwareView, error) {
			view, err := inv.Hardware(ctx, id)
			alerts.ObserveHardware(id, view, err)
			return view, err
		},
		Host: hostCollector.Sample,
		Apps: history.KubeApps(func(ctx context.Context, cluster model.ClusterID) (*kube.Client, error) {
			return inv.KubeClient(ctx, cluster)
		}, time.Now),
	})
	sampleCtx, stopSampling := context.WithCancel(context.Background())
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		sampler.Run(sampleCtx)
	}()
	defer func() {
		stopSampling()
		<-sampled
	}()

	certCtx, stopCerts := context.WithCancel(context.Background())
	defer stopCerts()
	go certWatch.Run(certCtx, time.Minute)

	// The drift watch reads each node once shortly after start and then every
	// three hours. On a context derived from the background one and nothing
	// else: no deadline, so the loop is not ended by one, and no request, so it
	// is not ended by the end of one (the certificate watch ran on a context
	// with a deadline once and stopped without a word, quick task 261014-gl2).
	// Every read gets its own budget inside the watch. TestTheDaemonWiresTheDriftWatch
	// holds this.
	driftCtx, stopDrift := context.WithCancel(context.Background())
	defer stopDrift()
	go drift.Run(driftCtx, time.Minute)

	// The alerts, a first pass a minute after start so that the supervisors
	// have looked once. Same rule for the context as above: no deadline and no
	// request behind it. Every delivery attempt gets its own deadline in the
	// sender. TestTheDaemonWiresAlerting holds this.
	alertCtx, stopAlerts := context.WithCancel(context.Background())
	defer stopAlerts()
	go alerts.Run(alertCtx, time.Minute)

	// The keeper of disabled nodes: one that comes up anyway is cordoned and
	// said so in the log. Not in --dry-run, which promises to change nothing
	// -- and a cordon is a change the keeper would make on its own, with
	// nobody having pressed anything.
	keepCtx, stopKeeping := context.WithCancel(context.Background())
	defer stopKeeping()
	if !cfg.DryRun {
		go powerSvc.Keep(keepCtx, power.KeepEvery)
	}

	// Resume before the listener opens, so that a job interrupted by the last
	// shutdown is continued or parked before anybody can submit a second one
	// against the same cluster. This is the single most consequential call in
	// the startup sequence: it is where "a kill -9 never produces a doubled
	// side effect" is actually decided.
	if err := engine.Resume(context.Background()); err != nil {
		return err
	}

	// The snapshot schedule. Not in --dry-run, like the keeper: it submits jobs
	// on its own, with nobody having pressed anything. It starts after Resume
	// so that a snapshot job interrupted by the last shutdown is continued
	// before the scheduler can ask for another.
	backupCtx, stopBackups := context.WithCancel(context.Background())
	defer stopBackups()
	if !cfg.DryRun {
		backups := upgradeSvc.NewBackupScheduler(upgrade.BackupSchedulerDeps{
			Clusters: func(ctx context.Context) ([]model.Cluster, error) { return st.Clusters().List(ctx) },
			Log: func(msg string, args ...any) {
				logger.Info(msg, args...)
			},
		})
		go backups.Run(backupCtx)
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           httpapi.New(deps),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
	}

	if cfg.InsecureHTTP {
		logger.Warn("serving plain HTTP on loopback; session cookies are Secure and browsers will not send them",
			slog.String("url", "http://"+cfg.Listen))
	} else {
		tlsConfig, fingerprint, err := tlsx.Ensure(cfg)
		if err != nil {
			return err
		}
		srv.TLSConfig = tlsConfig
		// The operator will see a browser warning for a self-signed
		// certificate. Logging the fingerprint in the browser's own format is
		// what turns "click through it" into "compare it", which is the only
		// version of that step worth asking for.
		logger.Info("TLS certificate ready",
			slog.String("sha256_fingerprint", fingerprint),
			slog.String("url", "https://"+cfg.Listen))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		var serveErr error
		if cfg.InsecureHTTP {
			serveErr = srv.ListenAndServe()
		} else {
			serveErr = srv.ListenAndServeTLS("", "")
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

// allowedHosts is every Host header value this instance answers to.
//
// It closes DNS rebinding: without it, the CSRF preconditions are all
// self-referential, because a victim's browser resolving evil.example to the
// loopback sends a Host, an Origin and a Sec-Fetch-Site that agree with each
// other and name the attacker. See middleware.AllowHosts.
//
// The set is the bind address plus the loopback names, which is the same set
// tlsx puts in the certificate's SANs -- the two have to agree, or a host the
// certificate vouches for is one the server refuses.
// ssoOnly reports, for a Host header, whether the local password is refused
// there. It returns nil when no host is SSO-only, which lets the HTTP layer
// skip the check entirely rather than call a function that always says no.
func ssoOnly(cfg config.Config) func(string) bool {
	if len(cfg.SSOOnlyHosts) == 0 {
		return nil
	}
	return cfg.IsSSOOnly
}

func allowedHosts(cfg config.Config) []string {
	hosts := []string{"localhost", "127.0.0.1", "::1"}
	if h := tlsx.ListenHost(cfg.Listen); h != "" {
		hosts = append(hosts, h)
	}
	// The configured names are the ones nothing here can derive: a reverse
	// proxy's public hostname reaches this process in the Host header and
	// nowhere else.
	hosts = append(hosts, cfg.AllowedHosts...)
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		hosts = append(hosts, hostname)
		if !strings.Contains(hostname, ".") {
			// macOS reports a bare hostname while Bonjour resolves it with a
			// .local suffix, matching what tlsx puts in the SANs.
			hosts = append(hosts, hostname+".local")
		}
	}
	return hosts
}

// resolveInstaller builds the function an upgrade resolves its installer
// reference with.
//
// It replaced a string assembled from parts, which was wrong in three ways at
// once and silent about all of them: SecureBoot was not in it, the repository
// name was assumed rather than resolved, and the Factory host was hard-coded
// so an installation pointed at a private Factory upgraded nodes from the
// public one.
//
// The architecture comes from the stored schematic record and never from a
// constant. A schematic this installation does not hold is a refusal
// rather than a default: without it there is no architecture to ask about, and
// the reference that a default produced would be one nobody chose.
func resolveInstaller(factory *imagefactory.Client, st *fsstore.Store) upgrade.ResolveInstaller {
	return func(ctx context.Context, schematicID, version string, secureBoot bool) (string, error) {
		if factory == nil {
			return "", errors.New("this installation is not configured with an Image Factory, " +
				"so the installer for a schematic cannot be resolved")
		}

		rec, err := st.Schematics().Get(ctx, model.SchematicID(schematicID))
		if err != nil {
			return "", fmt.Errorf("this installation does not hold schematic %s, so the "+
				"architecture to resolve its installer for is unknown: %w", schematicID, err)
		}

		arch := imagefactory.Arch(rec.Arch)
		if !arch.Valid() {
			return "", fmt.Errorf("schematic %s names architecture %q, which is not one the "+
				"Image Factory builds assets for", schematicID, rec.Arch)
		}

		ref, _, err := factory.InstallerImage(ctx, imagefactory.AssetRequest{
			SchematicID: schematicID,
			Version:     version,
			Arch:        arch,
			Platform:    imagefactory.PlatformMetal,
			SecureBoot:  secureBoot,
		})
		return ref, err
	}
}

// routeTable assembles the whole HTTP surface, from each handler package's own
// Routes function.
//
// It is a function rather than an expression inside run() because it is not
// only main that needs the list: allowlist_test.go walks every route to assert
// that each audited action has an entry in the redaction allowlist, and a
// second copy of this list in the test was a second place to forget a route
// set. It already had been forgotten once -- the guard passed over a handler
// nobody had added to it, which is the exact shape of the failure it exists to
// catch.
//
// A new plan adds its routes in its handler file and adds one line here;
// router.go stays untouched.
func routeTable(deps httpapi.Deps) []httpapi.Route {
	return slices.Concat(
		handlers.SystemRoutes(deps),
		handlers.SetupRoutes(deps),
		handlers.AuthRoutes(deps),
		handlers.OIDCRoutes(deps),
		handlers.AccountRoutes(deps),
		handlers.UserRoutes(deps),
		handlers.WallLinkRoutes(deps),
		handlers.AuditRoutes(deps),
		handlers.SchematicRoutes(deps),
		handlers.InventoryRoutes(deps),
		handlers.LabelRoutes(deps),
		handlers.TemplateRoutes(deps),
		handlers.ScaleRoutes(deps),
		handlers.RotateRoutes(deps),
		handlers.AuthorityRoutes(deps),
		handlers.KubernetesRoutes(deps),
		handlers.StreamRoutes(deps),
		handlers.JobRoutes(deps),
		handlers.ConfigRoutes(deps),
		handlers.ConfigDriftRoutes(deps),
		handlers.AlertingRoutes(deps),
		handlers.ProvisionRoutes(deps),
		handlers.UpgradeRoutes(deps),
		handlers.PowerRoutes(deps),
		handlers.HistoryRoutes(deps),
		handlers.SupportRoutes(deps),
		handlers.MetricsRoutes(deps),
		handlers.HostRoutes(deps),
	)
}

// localSignInURL is the address an operator can use the local account on, when
// the one they are looking at refuses it.
//
// # Why it is derived and not configured
//
// The sign-in page on an SSO-only address says "the local account works on the
// local network" and left the operator to remember which address that was. The
// answer is already written down: the hosts this instance answers to, minus the
// ones declared SSO-only. Adding a setting for it would be a second place to
// keep in step with the first, and a link to an address this process does not
// answer on is worse than no link.
//
// # What is deliberately left out
//
// Loopback names. A link to https://localhost on the office PC or a phone points
// at that device, not at this one, and lands on a connection refused -- which
// reads as the product being broken rather than as the link being useless there.
//
// Nothing at all when every answered host is SSO-only, or when the only ones
// left are loopback. There is then no honest answer, and the sentence stands on
// its own as it did before.
func localSignInURL(cfg config.Config) func() string {
	scheme := "https"
	if cfg.InsecureHTTP {
		scheme = "http"
	}

	// In the order they are most likely to be reachable from elsewhere: a name
	// the operator wrote down, then the address this process binds.
	candidates := make([]string, 0, len(cfg.AllowedHosts)+1)
	candidates = append(candidates, cfg.AllowedHosts...)
	if h := tlsx.ListenHost(cfg.Listen); h != "" {
		candidates = append(candidates, h)
	}

	_, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		port = ""
	}

	found := ""
	for _, host := range candidates {
		if cfg.IsSSOOnly(host) || isLoopbackName(host) {
			continue
		}
		found = host
		break
	}
	if found == "" {
		return func() string { return "" }
	}

	url := scheme + "://" + bracketIfIPv6(found)
	if port != "" && port != defaultPortFor(scheme) {
		url += ":" + port
	}
	return func() string { return url }
}

func isLoopbackName(host string) bool {
	h := strings.ToLower(strings.Trim(config.NormalizeHost(host), "[]"))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// bracketIfIPv6 puts a literal address in the brackets a URL needs.
//
// Written here rather than with net.JoinHostPort, and the reason is the guard:
// TestNoAddressAboveTheSeam refuses that call anywhere outside internal/talos,
// because a machine is reached through a talos.Target and a Dialer and never
// through an address a caller assembled. This is the HTTP listener's own
// address and not a node's -- but the guard cannot tell those apart by reading
// source, and an exemption for this one would be an exemption for the next one
// that looked similar. Four lines here cost less than a hole in that rule.
func bracketIfIPv6(host string) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]"
	}
	return host
}

func defaultPortFor(scheme string) string {
	if scheme == "http" {
		return "80"
	}
	return "443"
}

// localSignInIfEnabled offers the local sign-in address only when the operator
// asked for it. The status that carries it answers before login, and the
// address is normally a LAN one.
func localSignInIfEnabled(cfg config.Config) func() string {
	if !cfg.ShowLocalSignIn {
		return func() string { return "" }
	}
	return localSignInURL(cfg)
}

// firstRunToken returns the token the setup wizard has to be given, or "".
//
// It is needed only while no account exists and the daemon listens beyond
// loopback: there, whoever loads the wizard first becomes the operator. It is
// written to the journal, which only the operator can read, and it is new on
// every start, so an old one in a log proves nothing.
func firstRunToken(ctx context.Context, st store.Store, cfg config.Config, logger *slog.Logger) string {
	if loopback, err := config.IsLoopback(cfg.Listen); err == nil && loopback {
		return ""
	}
	// A store that cannot be read fails closed: better a token nobody needs
	// than a wizard that is open when the question could not be answered.
	if users, err := st.Users().List(ctx); err == nil && model.HasPerson(users) {
		return ""
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	token := hex.EncodeToString(b[:])
	logger.Warn("no operator account exists yet: the setup wizard asks for this one-time token",
		slog.String("setup_token", token))
	return token
}
