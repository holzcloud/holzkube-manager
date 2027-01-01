// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/jobs"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talos"
	"github.com/holzcloud/holzkube-manager/internal/upgrade"
)

// Upgrades and etcd management.
//
// The route that is not here is the one worth naming: there is no
// `POST /api/v1/clusters/{id}/upgrade?version=latest`. "Latest" is a promise
// this server cannot keep -- the newest release may be two minors away, Talos
// does not support skipping a minor, and an endpoint that quietly did two
// upgrades in a row would do the second against a cluster nobody looked at.
// What replaces it is a plan route that returns the chain.

// UpgradeReadRouteBudget bounds the plan.
//
// A plan connects to every node in the cluster and reads its schematic, plus
// the health gate's three reads against every control-plane node. It is the
// most expensive read in this product, and it is a read: nothing it does
// changes a node.
const UpgradeReadRouteBudget = 120 * time.Second

// EtcdRouteBudget bounds the etcd reads and the member removal. Each is one
// connection and one or two fast calls.
const EtcdRouteBudget = 45 * time.Second

func upgradeConfigured(d httpapi.Deps) *httpapi.Problem {
	if d.Upgrade == nil {
		return httpapi.Upstream("upstream.upgrade-unavailable",
			"This instance was started without the upgrade service.")
	}
	return nil
}

// UpgradeRoutes serves the rolling upgrades and etcd management, and the
// scheduled etcd snapshots.
func UpgradeRoutes(d httpapi.Deps) []httpapi.Route {
	// The restore and the member removal hold their cluster's lease while
	// they run; see JobKindExclusive.
	registerExclusive(d.Jobs)

	return append(append(upgradeRoutes(d), etcdRestoreRoutes(d)...), backupRoutes(d)...)
}

func upgradeRoutes(d httpapi.Deps) []httpapi.Route {
	return []httpapi.Route{
		{
			Method:          http.MethodGet,
			Pattern:         "/api/v1/upgrade/releases",
			RequiresSession: true,
			MinRole:         model.RoleReader,
			Handler:         handler(upgradeReleases(d)),
		},
		{
			// Is there a newer Talos than each cluster runs? Reads the
			// inventory and the Image Factory's release list, no node, and
			// starts nothing.
			Method:          http.MethodGet,
			Pattern:         "/api/v1/upgrade/talos/check",
			RequiresSession: true,
			MinRole:         model.RoleReader,
			Handler:         handler(talosUpdateCheck(d)),
		},
		{
			Method:          http.MethodGet,
			Pattern:         "/api/v1/clusters/{id}/upgrade/snapshot",
			RequiresSession: true,
			MinRole:         model.RoleReader,
			Handler:         handler(safetySnapshotState(d)),
		},
		{
			// Takes the etcd snapshot a Talos upgrade may not start without
			// and keeps it in the data directory. The file never leaves the
			// server, which is why an operator may ask for it where the
			// download of a snapshot is for admins.
			Method:          http.MethodPost,
			Pattern:         "/api/v1/clusters/{id}/upgrade/snapshot",
			RequiresSession: true,
			MinRole:         model.RoleOperator,
			Action:          "upgrade.snapshot",
			ClusterScope:    clusterFromPathID,
			Handler:         handler(takeSafetySnapshot(d)),
		},
		{
			// A read that touches every node. POST because it carries the
			// target version and the cluster; nothing on any node changes.
			Method:          http.MethodPost,
			Pattern:         "/api/v1/clusters/{id}/upgrade/plan",
			RequiresSession: true,
			MinRole:         model.RoleOperator,
			Action:          "upgrade.plan",
			Handler:         handler(upgradePlan(d, false)),
		},
		{
			Method:          http.MethodPost,
			Pattern:         "/api/v1/clusters/{id}/upgrade/kubernetes/plan",
			RequiresSession: true,
			MinRole:         model.RoleOperator,
			Action:          "upgrade.plan-kubernetes",
			Handler:         handler(upgradePlan(d, true)),
		},
		{
			Method:          http.MethodPost,
			Pattern:         "/api/v1/clusters/{id}/upgrade",
			RequiresSession: true,
			MinRole:         model.RoleOperator,
			Destructive:     true,
			Action:          "upgrade.talos",
			ClusterScope:    clusterFromPathID,
			Handler:         handler(submitUpgrade(d, upgrade.JobKindTalosUpgrade)),
		},
		{
			Method:          http.MethodPost,
			Pattern:         "/api/v1/clusters/{id}/upgrade/kubernetes",
			RequiresSession: true,
			MinRole:         model.RoleOperator,
			Destructive:     true,
			Action:          "upgrade.kubernetes",
			ClusterScope:    clusterFromPathID,
			Handler:         handler(submitUpgrade(d, upgrade.JobKindKubernetesUpgrade)),
		},
		{
			Method:          http.MethodPost,
			Pattern:         "/api/v1/clusters/{id}/upgrade/confirm",
			RequiresSession: true,
			MinRole:         model.RoleOperator,
			Action:          "upgrade.confirm",
			Handler:         handler(confirmUpgrade(d)),
		},
		{
			Method:          http.MethodGet,
			Pattern:         "/api/v1/clusters/{id}/etcd/members",
			RequiresSession: true,
			MinRole:         model.RoleReader,
			Handler:         handler(etcdMembers(d)),
		},
		{
			Method:          http.MethodDelete,
			Pattern:         "/api/v1/clusters/{id}/etcd/members/{member}",
			RequiresSession: true,
			MinRole:         model.RoleOperator,
			Destructive:     true,
			Action:          "etcd.remove-member",
			ClusterScope:    clusterFromPathID,
			Handler:         handler(removeEtcdMember(d)),
		},
		{
			// The snapshot streams bytes rather than JSON, and it is marked
			// Streaming so the middleware chain does not buffer a multi-
			// gigabyte database in memory on the way out.
			Method:          http.MethodGet,
			Pattern:         "/api/v1/clusters/{id}/etcd/snapshot",
			RequiresSession: true,
			MinRole:         model.RoleAdmin,
			AuditRead:       true,
			SudoToRead:      true,
			Streaming:       true,
			Action:          "etcd.snapshot",
			Handler:         handler(etcdSnapshot(d)),
		},
		{
			// The restore receives a stream rather than writing one, which is
			// why it is not marked Streaming: that flag is about the response,
			// and this route's response is a small JSON body. What it does
			// need is the process-wide read deadline cleared, and the handler
			// does that with http.ResponseController for the same reason the
			// SSE route clears the write one.
			//
			// Destructive, and it is the most destructive route in this
			// product: everything written since the snapshot is gone.
			Method:          http.MethodPost,
			Pattern:         "/api/v1/machines/{id}/etcd/restore",
			RequiresSession: true,
			MinRole:         model.RoleAdmin,
			Destructive:     true,
			Action:          "etcd.restore",
			BytesBody:       true,
			// The most destructive route in the product used to be the one
			// the read-only lock did not see: it is a machine route, and it
			// declared no cluster. The cluster is the machine's, read from
			// the inventory as the other machine routes do (d02b14f).
			ClusterScope: machineClusterFromPath(d),
			Handler:      handler(etcdRestore(d)),
		},
		{
			Method:          http.MethodPost,
			Pattern:         "/api/v1/machines/{id}/lock",
			RequiresSession: true,
			MinRole:         model.RoleOperator,
			Action:          "machine.lock",
			Handler:         handler(lockMachine(d)),
		},
		{
			Method:          http.MethodPost,
			Pattern:         "/api/v1/machines/{id}/remove-from-cluster",
			RequiresSession: true,
			MinRole:         model.RoleOperator,
			Destructive:     true,
			Action:          ActionRemoveFromCluster,
			ClusterScope:    clusterFromBody,
			Handler:         handler(removeNodeFromCluster(d)),
		},
	}
}

func upgradeReleases(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := upgradeConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}

		ctx, cancel := budgetedContext(r, EtcdRouteBudget)
		defer cancel()

		releases, err := d.Upgrade.Releases(ctx)
		if err != nil {
			writeUpgradeError(w, r, d, err)
			return
		}

		out := make([]string, 0, len(releases))
		for _, v := range releases {
			out = append(out, v.String())
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"releases": out,
			// Said here rather than only in the UI, because it is a statement
			// about what this list is: pre-releases are filtered and there is
			// no "latest".
			"notice": "Pre-releases are not offered: an upgrade chain that routed a cluster " +
				"through a release candidate would route it through software its own project " +
				"does not call finished. There is no 'latest' either -- a target more than one " +
				"minor away is several runs, and the plan names each of them.",
		})
	}
}

func upgradePlan(d httpapi.Deps, kubernetes bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := upgradeConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}

		var body struct {
			To string `json:"to"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			httpapi.WriteProblem(w, r, decodeProblem(err))
			return
		}
		if strings.TrimSpace(body.To) == "" {
			httpapi.WriteProblem(w, r, httpapi.Validation("Name the version to upgrade to.",
				httpapi.FieldError{Field: "to", Reason: "is required"}))
			return
		}

		ctx, cancel := budgetedContext(r, UpgradeReadRouteBudget)
		defer cancel()

		cluster := model.ClusterID(r.PathValue("id"))

		var (
			plan upgrade.Plan
			err  error
		)
		if kubernetes {
			plan, err = d.Upgrade.PlanKubernetes(ctx, cluster, body.To)
		} else {
			plan, err = d.Upgrade.PlanTalos(ctx, cluster, body.To)
		}
		if err != nil {
			writeUpgradeError(w, r, d, err)
			return
		}
		writeJSON(w, http.StatusOK, plan)
	}
}

// confirmUpgrade issues a token for exactly this run.
//
// What is typed is the **cluster's name**. A rolling upgrade is not about one
// machine -- there is no single hostname to type -- and the thing being put at
// risk is the cluster, so the cluster is what the operator names.
func confirmUpgrade(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := upgradeConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}
		if p := jobsConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}
		if p := inventoryConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}

		var body struct {
			Kind  string `json:"kind"`
			To    string `json:"to"`
			Typed string `json:"typed"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			httpapi.WriteProblem(w, r, decodeProblem(err))
			return
		}

		cluster := model.ClusterID(r.PathValue("id"))
		view, err := d.Inventory.Cluster(r.Context(), cluster)
		if err != nil {
			writeInventoryError(w, r, d, err)
			return
		}
		if strings.TrimSpace(body.Typed) != view.Name {
			httpapi.WriteProblem(w, r, httpapi.Validation(
				"Type the cluster's name exactly to confirm. A rolling upgrade is not about one "+
					"machine, so there is no hostname to type -- what is at risk is the cluster.",
				httpapi.FieldError{Field: "typed", Reason: "does not match the cluster name"}))
			return
		}

		kind, ok := upgradeKind(body.Kind)
		if !ok {
			httpapi.WriteProblem(w, r, httpapi.Validation(
				fmt.Sprintf("%q is not an upgrade kind; it is %q or %q.",
					body.Kind, upgrade.JobKindTalosUpgrade, upgrade.JobKindKubernetesUpgrade)))
			return
		}

		// Before the plan is even built: the answer does not depend on it, and
		// the operator should not type a cluster name to be told afterwards.
		if problem := requireSnapshot(d, kind, cluster); problem != nil {
			httpapi.WriteProblem(w, r, problem)
			return
		}

		ctx, cancel := budgetedContext(r, UpgradeReadRouteBudget)
		defer cancel()

		params, problem := upgradeParams(ctx, d, cluster, kind, body.To)
		if problem != nil {
			httpapi.WriteProblem(w, r, problem)
			return
		}

		token, expires := d.Confirmer.Issue(jobs.Intent{
			Action:  string(kind),
			Machine: string(cluster),
			Params:  params,
		})

		writeJSON(w, http.StatusOK, map[string]any{
			"token":   token,
			"expires": expires.Format(time.RFC3339),
			"action":  string(kind),
			"params":  params,
		})
	}
}

func submitUpgrade(d httpapi.Deps, kind model.JobKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := upgradeConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}
		if p := jobsConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}

		var body struct {
			To           string `json:"to"`
			Confirmation string `json:"confirmation"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			httpapi.WriteProblem(w, r, decodeProblem(err))
			return
		}

		cluster := model.ClusterID(r.PathValue("id"))

		// Checked again here and not only at the confirmation: the token can
		// outlive the hour, and a client can call this route without ever
		// having been to the confirmation.
		if problem := requireSnapshot(d, kind, cluster); problem != nil {
			httpapi.WriteProblem(w, r, problem)
			return
		}

		ctx, cancel := budgetedContext(r, UpgradeReadRouteBudget)
		defer cancel()

		// The plan is rebuilt here rather than taken from the client. What the
		// job walks has to be what the server just checked -- a client that
		// posted its own node list would be posting a list that was true when
		// the screen rendered.
		params, problem := upgradeParams(ctx, d, cluster, kind, body.To)
		if problem != nil {
			httpapi.WriteProblem(w, r, problem)
			return
		}

		if err := d.Confirmer.Check(body.Confirmation, jobs.Intent{
			Action:  string(kind),
			Machine: string(cluster),
			Params:  params,
		}); err != nil {
			writeJobError(w, r, d, err)
			return
		}

		actor := ""
		if u, ok := d.Auth.CurrentUser(r.Context()); ok {
			actor = u.Username
		}

		j, err := d.Jobs.Submit(r.Context(), model.Job{
			Kind:    kind,
			Cluster: cluster,
			Params:  params,
			Actor:   actor,
		})
		if err != nil {
			writeJobError(w, r, d, err)
			return
		}

		w.Header().Set("Location", "/api/v1/jobs/"+string(j.ID))
		writeJSON(w, http.StatusAccepted, map[string]any{
			"job":   j,
			"topic": string(jobs.Topic(j.ID)),
		})
	}
}

// talosUpdateCheck answers "is there a newer Talos" for every cluster at once.
func talosUpdateCheck(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := upgradeConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}
		if p := inventoryConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}

		ctx, cancel := budgetedContext(r, EtcdRouteBudget)
		defer cancel()

		clusters, err := d.Inventory.Clusters(ctx)
		if err != nil {
			writeInventoryError(w, r, d, err)
			return
		}

		checks := make([]upgrade.UpdateCheck, 0, len(clusters))
		for _, c := range clusters {
			check, cerr := d.Upgrade.CheckTalos(ctx, c.ID, c.Name)
			if cerr != nil {
				writeUpgradeError(w, r, d, cerr)
				return
			}
			checks = append(checks, check)
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"checked_at": time.Now().UTC().Format(time.RFC3339),
			"clusters":   checks,
			"notice": "The versions are what each node last reported, compared with the newest stable " +
				"release this installation can install and read. Nothing here changes a node: an " +
				"update is planned, confirmed with a fresh etcd snapshot and started on the " +
				"Upgrades screen.",
		})
	}
}

func safetySnapshotState(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := upgradeConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}
		snap, err := d.Upgrade.SafetySnapshotOf(model.ClusterID(r.PathValue("id")))
		if err != nil && !errors.Is(err, upgrade.ErrNoSnapshotStore) {
			writeUpgradeError(w, r, d, err)
			return
		}
		// No store is a state worth showing rather than an error: the screen
		// says there is nowhere to keep one, and the start stays refused.
		writeJSON(w, http.StatusOK, map[string]any{
			"snapshot":  snap,
			"available": err == nil,
		})
	}
}

func takeSafetySnapshot(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := upgradeConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}

		// No total deadline: the snapshot is a stream of an etcd database, and
		// how long it takes is how large that database is. The route is not
		// marked Streaming -- its response is a small JSON document -- so the
		// handler clears the write deadline the way the restore clears the
		// read one.
		rc := http.NewResponseController(w)
		_ = rc.SetWriteDeadline(time.Time{})

		snap, err := d.Upgrade.TakeSafetySnapshot(r.Context(), model.ClusterID(r.PathValue("id")))
		if err != nil {
			writeUpgradeError(w, r, d, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"snapshot": snap, "available": true})
	}
}

// requireSnapshot refuses a Talos upgrade that has no fresh snapshot behind it.
func requireSnapshot(d httpapi.Deps, kind model.JobKind, cluster model.ClusterID) *httpapi.Problem {
	if kind != upgrade.JobKindTalosUpgrade {
		return nil
	}
	err := d.Upgrade.RequireSafetySnapshot(cluster)
	if err == nil {
		return nil
	}
	return &httpapi.Problem{
		Type:   httpapi.TypeConflict,
		Title:  "Take an etcd snapshot first",
		Status: http.StatusConflict,
		Detail: err.Error(),
		Code:   httpapi.CodeSnapshotRequired,
	}
}

// upgradeParams builds the job parameters from a freshly computed plan, and
// refuses if that plan is blocked.
//
// Both the confirmation route and the submit route go through it, which is
// what makes the token and the run describe the same thing: a token issued
// against one plan and a run built from another would be a confirmation of
// something that did not happen.
func upgradeParams(
	ctx context.Context,
	d httpapi.Deps,
	cluster model.ClusterID,
	kind model.JobKind,
	to string,
) (map[string]string, *httpapi.Problem) {
	var (
		plan upgrade.Plan
		err  error
	)
	if kind == upgrade.JobKindKubernetesUpgrade {
		plan, err = d.Upgrade.PlanKubernetes(ctx, cluster, to)
	} else {
		plan, err = d.Upgrade.PlanTalos(ctx, cluster, to)
	}
	if err != nil {
		return nil, httpapi.Validation(err.Error())
	}
	if plan.Blocked {
		return nil, &httpapi.Problem{
			Type:   httpapi.TypeConflict,
			Title:  "This upgrade is blocked",
			Status: http.StatusConflict,
			Detail: plan.BlockReason,
			Code:   httpapi.CodeUpgradeBlocked,
		}
	}

	req := upgrade.RequestFor(plan)
	if len(req.Machines) == 0 {
		return nil, httpapi.Validation("Every node in this cluster is locked, so this run would " +
			"walk nothing. Unlock at least one node.")
	}
	return req.Params(), nil
}

func etcdMembers(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := upgradeConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}

		ctx, cancel := budgetedContext(r, EtcdRouteBudget)
		defer cancel()

		list, err := d.Upgrade.EtcdMembers(ctx, model.ClusterID(r.PathValue("id")))
		if err != nil {
			writeUpgradeError(w, r, d, err)
			return
		}
		writeJSON(w, http.StatusOK, list)
	}
}

func removeEtcdMember(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := upgradeConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}

		ctx, cancel := budgetedContext(r, EtcdRouteBudget)
		defer cancel()

		cluster := model.ClusterID(r.PathValue("id"))

		// Membership changes while an upgrade walks the control plane are how
		// its gate's last answer stops being true; the lease keeps them apart.
		release, err := holdCluster(ctx, d, cluster, "etcd.remove-member", "")
		if err != nil {
			writeJobError(w, r, d, err)
			return
		}
		defer release()

		err = d.Upgrade.RemoveEtcdMember(ctx, cluster, r.PathValue("member"))
		if err != nil {
			writeUpgradeError(w, r, d, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func etcdSnapshot(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := upgradeConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}

		cluster := model.ClusterID(r.PathValue("id"))

		// The headers go out before the first byte is read from the node,
		// which means a failure part-way through arrives as a truncated body
		// rather than as a problem document. That is unavoidable for a stream
		// and it is why the byte count matters: a caller must check the length
		// against Content-Length or check the file, and the notice says so.
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition",
			fmt.Sprintf("attachment; filename=%q", "etcd-"+string(cluster)+".snapshot"))
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Holzkube-Snapshot-Notice", "an incomplete download is a truncated file, not an error page")

		if _, err := d.Upgrade.Snapshot(r.Context(), cluster, w); err != nil {
			// Nothing was written yet only if the failure was the call itself.
			// Writing a problem document after bytes have gone out would
			// append JSON to a database file.
			if rw, ok := w.(interface{ Written() bool }); !ok || !rw.Written() {
				writeUpgradeError(w, r, d, err)
			}
			return
		}
	}
}

// RestoreConfirmationField names the query parameter carrying the typed
// confirmation.
//
// It is the node's own UUID and not a word, and that is the difference from
// every other typed confirmation in this product. The others ask "did you mean
// to do this"; this one asks "did you mean to do it *here*", because a restore
// aimed at the wrong control-plane node is not a slower version of the right
// one -- it makes that node's data the cluster's and discards the rest.
const RestoreConfirmationField = "machine"

func etcdRestore(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := upgradeConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}

		id := model.MachineID(r.PathValue("id"))

		// The confirmation and the flag ride in the query string rather than
		// in a JSON envelope, because the body is the snapshot. Wrapping a
		// multi-gigabyte database in base64 inside JSON to carry two small
		// values next to it would cost a third of its size on the wire and all
		// of it in memory.
		if got := r.URL.Query().Get(RestoreConfirmationField); got != string(id) {
			httpapi.WriteProblem(w, r, httpapi.Validation(
				"Restoring replaces this cluster's etcd. Confirm by naming the node the snapshot "+
					"will be restored onto -- a restore aimed at the wrong node makes that node's "+
					"data the cluster's and discards the rest.",
				httpapi.FieldError{
					Field:  RestoreConfirmationField,
					Reason: "must be the machine id in the path",
				}))
			return
		}

		// The read deadline, cleared for this request only. readTimeout bounds
		// how long a whole request body may take to arrive, and an etcd
		// database is as large as it is; leaving it in place would make this
		// route work in a test and fail on any cluster worth restoring.
		if err := http.NewResponseController(w).SetReadDeadline(time.Time{}); err != nil {
			httpapi.WriteInternal(w, r, d.Logger, fmt.Errorf("clearing the read deadline: %w", err))
			return
		}

		// The restore replaces the cluster's etcd; nothing else may run on
		// that cluster meanwhile, and nothing may start. No etcd gate: a
		// restore is what is done when etcd is already lost, and the gate
		// would refuse exactly then.
		var cluster model.ClusterID
		if d.Inventory != nil {
			c, err := d.Inventory.ClusterOfMachine(r.Context(), id)
			if err != nil && !errors.Is(err, inventory.ErrNotFound) {
				httpapi.WriteInternal(w, r, d.Logger, err)
				return
			}
			cluster = c
		}
		release, err := holdCluster(r.Context(), d, cluster, "etcd.restore", id)
		if err != nil {
			writeJobError(w, r, d, err)
			return
		}
		defer release()

		n, err := d.Upgrade.Restore(r.Context(), id,
			r.Body, r.URL.Query().Get("skip_hash_check") == "true")
		if err != nil {
			if errors.Is(err, upgrade.ErrEtcdDataPresent) {
				// Refused with the body unread. Drain it, or a browser still
				// sending a large snapshot sees a reset instead of the reason.
				_, _ = io.Copy(io.Discard, r.Body)
			}
			writeUpgradeError(w, r, d, err)
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"uploaded_bytes": n,
			"notice":         talos.RestoreNotice,
		})
	}
}

func lockMachine(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := inventoryConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}

		var body struct {
			Locked *bool  `json:"locked"`
			Reason string `json:"reason"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			httpapi.WriteProblem(w, r, decodeProblem(err))
			return
		}
		if body.Locked == nil {
			httpapi.WriteProblem(w, r, httpapi.Validation("Say whether to lock or unlock.",
				httpapi.FieldError{Field: "locked", Reason: "is required"}))
			return
		}
		if *body.Locked && strings.TrimSpace(body.Reason) == "" {
			httpapi.WriteProblem(w, r, httpapi.Validation(
				"Say why this node is locked. A lock nobody can explain is a lock the next person "+
					"clears because it is in the way.",
				httpapi.FieldError{Field: "reason", Reason: "is required when locking"}))
			return
		}

		m, err := d.Inventory.SetMachineLock(r.Context(),
			model.MachineID(r.PathValue("id")), *body.Locked, strings.TrimSpace(body.Reason))
		if err != nil {
			writeInventoryError(w, r, d, err)
			return
		}
		writeJSON(w, http.StatusOK, m)
	}
}

func removeNodeFromCluster(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p := upgradeConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}
		if p := jobsConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}
		if p := inventoryConfigured(d); p != nil {
			httpapi.WriteProblem(w, r, p)
			return
		}

		var body struct {
			Cluster      string `json:"cluster"`
			Confirmation string `json:"confirmation"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			httpapi.WriteProblem(w, r, decodeProblem(err))
			return
		}

		id := model.MachineID(r.PathValue("id"))

		// The record and not the view: what follows decides whether this node
		// may be removed, and a decision reading a shape assembled for a
		// screen is a decision one layout change away from being wrong.
		m, err := d.Inventory.MachineRecord(r.Context(), id)
		if err != nil {
			writeInventoryError(w, r, d, err)
			return
		}

		if err := d.Confirmer.Check(body.Confirmation, jobs.Intent{
			Action:  ActionRemoveFromCluster,
			Machine: string(id),
			Params:  map[string]string{"cluster": body.Cluster},
		}); err != nil {
			writeJobError(w, r, d, err)
			return
		}

		// The cluster the lock middleware checked is the one in the body, and
		// the cluster the job takes its lease on is the machine's. They must
		// be the same cluster, or a read-only lock on one could be walked
		// around by naming it in the body of a request about another.
		if m.Cluster == "" {
			httpapi.WriteProblem(w, r, httpapi.Validation(
				"This machine belongs to no cluster, so there is nothing to remove it from."))
			return
		}
		if body.Cluster != string(m.Cluster) {
			httpapi.WriteProblem(w, r, httpapi.Validation(
				"The cluster in the request is not the cluster this machine belongs to.",
				httpapi.FieldError{Field: "cluster", Reason: "does not match the machine's cluster"}))
			return
		}

		// The quorum rule runs here, in the request, so that a refusal is an
		// immediate 409 and not a job that fails a moment later. It runs again
		// inside the job's leave step: the job starts after this check, and the
		// cluster can change in between.
		ctx, cancel := budgetedContext(r, EtcdRouteBudget)
		defer cancel()
		if err := d.Upgrade.PreflightRemoval(ctx, m); err != nil {
			writeUpgradeError(w, r, d, err)
			return
		}

		actor := ""
		if u, ok := d.Auth.CurrentUser(r.Context()); ok {
			actor = u.Username
		}

		// A job and not a call: leaving etcd, waiting for the raft to settle,
		// wiping and forgetting must survive the client going away and the
		// daemon restarting, and they hold the cluster's lease so they cannot
		// run beside an upgrade. Submit refuses with 409 when the
		// lease is taken.
		j, err := d.Jobs.Submit(r.Context(), model.Job{
			Kind:    model.JobRemoveFromCluster,
			Cluster: m.Cluster,
			Machine: id,
			Params:  upgrade.RemovalParams(m),
			Actor:   actor,
		})
		if err != nil {
			writeJobError(w, r, d, err)
			return
		}

		// 202: accepted, not done. The forget -- out of the inventory, so a
		// wiped node is not left in the list looking like one that is down --
		// is the job's last step.
		w.Header().Set("Location", "/api/v1/jobs/"+string(j.ID))
		writeJSON(w, http.StatusAccepted, map[string]any{
			"job":    j,
			"topic":  string(jobs.Topic(j.ID)),
			"notice": upgrade.RemoveNodeNotice,
		})
	}
}

// clusterFromPathID reads the cluster the lock middleware protects off the
// path's {id}.
func clusterFromPathID(r *http.Request) (string, error) {
	return r.PathValue("id"), nil
}

func upgradeKind(s string) (model.JobKind, bool) {
	switch model.JobKind(s) {
	case upgrade.JobKindTalosUpgrade:
		return upgrade.JobKindTalosUpgrade, true
	case upgrade.JobKindKubernetesUpgrade:
		return upgrade.JobKindKubernetesUpgrade, true
	}
	return "", false
}

// writeUpgradeError maps this domain's refusals onto the taxonomy.
func writeUpgradeError(w http.ResponseWriter, r *http.Request, d httpapi.Deps, err error) {
	switch {
	case errors.Is(err, upgrade.ErrWouldStrand):
		httpapi.WriteProblem(w, r, &httpapi.Problem{
			Type:   httpapi.TypeConflict,
			Title:  "This upgrade would strand the cluster",
			Status: http.StatusConflict,
			Detail: err.Error(),
			Code:   httpapi.CodeWouldStrand,
		})
	case errors.Is(err, upgrade.ErrEtcdDataPresent):
		httpapi.WriteProblem(w, r, &httpapi.Problem{
			Type:   httpapi.TypeConflict,
			Title:  "This node still has etcd data",
			Status: http.StatusConflict,
			Detail: err.Error(),
			Code:   httpapi.CodeEtcdDataPresent,
		})
	case errors.Is(err, upgrade.ErrSnapshotInProgress):
		httpapi.WriteProblem(w, r, &httpapi.Problem{
			Type:   httpapi.TypeConflict,
			Title:  "A snapshot is already being taken",
			Status: http.StatusConflict,
			Detail: err.Error() + ". Wait for it; it counts as soon as it is done.",
			Code:   httpapi.CodeSnapshotInProgress,
		})
	case errors.Is(err, upgrade.ErrNoSnapshotStore):
		httpapi.WriteProblem(w, r, httpapi.Upstream("upstream.upgrade-unavailable", err.Error()))
	case errors.Is(err, upgrade.ErrNoPath):
		httpapi.WriteProblem(w, r, httpapi.Validation(err.Error()))
	case errors.Is(err, upgrade.ErrLastVotingMember):
		httpapi.WriteProblem(w, r, &httpapi.Problem{
			Type:   httpapi.TypeConflict,
			Title:  "That is the last voting member this cluster can spare",
			Status: http.StatusConflict,
			Detail: err.Error(),
			Code:   httpapi.CodeLastVotingMember,
		})
	case errors.Is(err, upgrade.ErrUnknownSchematic):
		httpapi.WriteProblem(w, r, &httpapi.Problem{
			Type:   httpapi.TypeConflict,
			Title:  "This node's Image Factory schematic is not known",
			Status: http.StatusConflict,
			Detail: err.Error(),
			Code:   httpapi.CodeUnknownSchematic,
		})
	case errors.Is(err, upgrade.ErrNotUpgraded):
		httpapi.WriteProblem(w, r, &httpapi.Problem{
			Type:   httpapi.TypeConflict,
			Title:  "The node is not running what was installed",
			Status: http.StatusConflict,
			Detail: err.Error(),
			Code:   httpapi.CodeNotUpgraded,
		})
	default:
		if code, ok := upstreamNodeCode(err); ok {
			httpapi.WriteProblem(w, r, httpapi.Upstream(code, err.Error()))
			return
		}

		// A node that answered and refused is not an internal error, and it is
		// not an upstream availability problem either -- KindRejected has no
		// upstream code for exactly that reason. On this domain's routes it
		// almost always means one thing: etcd is not running on the node that
		// was asked. Letting it fall through to internal.unexpected would put
		// a refusal with a perfectly good explanation into an archive that
		// keeps it forever with no detail at all.
		if kind, ok := talos.ErrorKindOf(err); ok && kind == talos.KindRejected {
			httpapi.WriteProblem(w, r, &httpapi.Problem{
				Type:   httpapi.TypeConflict,
				Title:  "The node refused this",
				Status: http.StatusConflict,
				Detail: err.Error(),
				Code:   httpapi.CodeNodeRefused,
			})
			return
		}

		if strings.HasPrefix(err.Error(), "upgrade: ") {
			httpapi.WriteProblem(w, r, httpapi.Validation(err.Error()))
			return
		}
		httpapi.WriteInternal(w, r, d.Logger, err)
	}
}
