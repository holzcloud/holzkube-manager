// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/audit"
	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/httpapi/middleware"
	"github.com/holzcloud/holzkube-manager/internal/jobs"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/upgrade"
)

// The automated etcd restore: upload, plan, confirm, run. All of it is for
// administrators, and none of it does anything on a dry run.

func etcdRestoreRoutes(d httpapi.Deps) []httpapi.Route {
	route := func(path, action string, destructive bool, h http.HandlerFunc) httpapi.Route {
		return httpapi.Route{
			Method:          http.MethodPost,
			Pattern:         "/api/v1/clusters/{id}/etcd/" + path,
			RequiresSession: true,
			MinRole:         model.RoleAdmin,
			Destructive:     destructive,
			Action:          action,
			ClusterScope:    clusterFromPathID,
			Handler:         handler(etcdRestoreGuard(d, h)),
		}
	}
	upload := route("restore-snapshot", "etcd.restore-snapshot", false, stageRestoreSnapshot(d))
	upload.BytesBody = true
	return []httpapi.Route{
		upload,
		route("restore-plan", "etcd.restore-plan", false, planEtcdRestore(d)),
		route("restore-confirm", "etcd.restore-confirm", false, confirmEtcdRestore(d)),
		route("restore-run", "etcd.restore-run", true, runEtcdRestore(d)),
		route("restore-settle", "etcd.restore-settle", true, settleEtcdRestore(d)),
	}
}

// etcdRestoreGuard refuses a dry run before anything else is looked at.
func etcdRestoreGuard(d httpapi.Deps, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for _, p := range []*httpapi.Problem{upgradeConfigured(d), jobsConfigured(d), inventoryConfigured(d)} {
			if p != nil {
				httpapi.WriteProblem(w, r, p)
				return
			}
		}
		if d.TalosMode.DryRun {
			writeRestoreError(w, r, d, upgrade.ErrRestoreDryRun)
			return
		}
		next(w, r)
	}
}

func writeRestoreError(w http.ResponseWriter, r *http.Request, d httpapi.Deps, err error) {
	switch {
	case errors.Is(err, upgrade.ErrRestoreDryRun):
		httpapi.WriteProblem(w, r, httpapi.Forbidden(httpapi.CodeDryRun, err.Error()))
	case errors.Is(err, upgrade.ErrSnapshotCorrupt), errors.Is(err, upgrade.ErrEmptySnapshot):
		httpapi.WriteProblem(w, r, httpapi.Validation(err.Error()))
	case errors.Is(err, upgrade.ErrRestoreRefused):
		httpapi.WriteProblem(w, r, httpapi.Conflict(httpapi.CodeRestoreRefused, err.Error()))
	default:
		writeUpgradeError(w, r, d, err)
	}
}

func stageRestoreSnapshot(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// The body is a database; see etcdRestore for why the read deadline is
		// cleared.
		if err := http.NewResponseController(w).SetReadDeadline(time.Time{}); err != nil {
			httpapi.WriteInternal(w, r, d.Logger, fmt.Errorf("clearing the read deadline: %w", err))
			return
		}
		cluster := model.ClusterID(r.PathValue("id"))
		// Held, so that two uploads do not write one file and none prunes
		// under a restore that is running.
		release, err := holdCluster(r.Context(), d, cluster, "etcd.restore-snapshot", "")
		if err != nil {
			writeJobError(w, r, d, err)
			return
		}
		defer release()
		unhashed := r.URL.Query().Get("skip_hash_check") == "true"
		other := r.URL.Query().Get("other_cluster") == "true"
		staged, err := d.Upgrade.StageRestoreSnapshot(r.Context(), cluster, r.Body, unhashed, other)
		if err != nil {
			writeRestoreError(w, r, d, err)
			return
		}
		if err := recordStoredSnapshot(d, r, cluster, staged, unhashed, other); err != nil {
			httpapi.WriteInternal(w, r, d.Logger, fmt.Errorf("recording the upload: %w", err))
			return
		}
		writeJSON(w, http.StatusOK, staged)
	}
}

// recordStoredSnapshot writes down which file was taken in and which checks
// were waived for it. The route's own record cannot: it is written before the
// body, which is the database, has been read.
func recordStoredSnapshot(
	d httpapi.Deps, r *http.Request, cluster model.ClusterID,
	staged upgrade.StagedSnapshot, unhashed, other bool,
) error {
	if d.Audit == nil {
		return errors.New("the audit log is not configured")
	}
	const action = "etcd.restore-snapshot-stored"
	params := audit.Params(action, map[string]any{
		"cluster": string(cluster), "sha256": staged.SHA256, "hashed": staged.Hashed,
		"skip_hash_check": unhashed, "other_cluster": other, "belongs": staged.Cluster,
	})
	params[middleware.RequestIDParam] = middleware.RequestIDFromContext(r.Context())
	actor := ""
	if u, ok := d.Auth.CurrentUser(r.Context()); ok {
		actor = u.Username
	}
	seq, err := d.Audit.Attempt(r.Context(), audit.Record{
		Actor: actor, SrcIP: middleware.ClientIP(r), Action: action, Params: params,
		ClusterID: string(cluster),
		MachineID: audit.TargetFromPath(r.Pattern, r.PathValue).MachineID,
	})
	if err != nil {
		return err
	}
	return d.Audit.Outcome(r.Context(), seq, audit.OutcomeSuccess, nil)
}

type etcdRestoreBody struct {
	Snapshot     string   `json:"snapshot"`
	Target       string   `json:"target"`
	Nodes        []string `json:"nodes"`
	Typed        string   `json:"typed"`
	Acknowledged []string `json:"acknowledged"`
	Confirmation string   `json:"confirmation"`
}

// restorePlanFor reads the body and plans from it. The plan is built from the
// cluster as it is now, every time: what is confirmed and what runs are both
// compared against it.
func restorePlanFor(
	ctx context.Context, w http.ResponseWriter, r *http.Request, d httpapi.Deps,
) (etcdRestoreBody, upgrade.RestorePlan, bool) {
	var body etcdRestoreBody
	if err := decodeJSON(w, r, &body); err != nil {
		httpapi.WriteProblem(w, r, decodeProblem(err))
		return body, upgrade.RestorePlan{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, UpgradeReadRouteBudget)
	defer cancel()
	plan, err := d.Upgrade.PlanRestore(ctx, model.ClusterID(r.PathValue("id")),
		body.Snapshot, model.MachineID(body.Target))
	if err != nil {
		writeRestoreError(w, r, d, err)
		return body, upgrade.RestorePlan{}, false
	}
	return body, plan, true
}

// sameNodes refuses a request whose node list is not the cluster's control
// plane: the administrator confirms the nodes they were shown.
func sameNodes(w http.ResponseWriter, r *http.Request, listed []string, plan upgrade.RestorePlan) bool {
	got := slices.Clone(listed)
	slices.Sort(got)
	want := make([]string, 0, len(plan.Nodes))
	for _, id := range plan.NodeIDs() {
		want = append(want, string(id))
	}
	if slices.Equal(got, want) {
		return true
	}
	httpapi.WriteProblem(w, r, httpapi.Validation(
		"The nodes named are not this cluster's control-plane nodes. Every one of them is wiped, so "+
			"every one of them has to be named.",
		httpapi.FieldError{Field: "nodes", Reason: "must be exactly the control-plane nodes"}))
	return false
}

// acknowledged refuses a confirmation that does not name what the plan asks
// the administrator to name.
func acknowledged(w http.ResponseWriter, r *http.Request, listed []string, plan upgrade.RestorePlan) bool {
	got := slices.Clone(listed)
	slices.Sort(got)
	if slices.Equal(got, plan.Acknowledge) {
		return true
	}
	httpapi.WriteProblem(w, r, httpapi.Validation(
		"Acknowledge each point of the plan: "+strings.Join(plan.Acknowledge, "; "),
		httpapi.FieldError{Field: "acknowledged", Reason: "must be exactly what the plan lists"}))
	return false
}

func restoreIntent(plan upgrade.RestorePlan) jobs.Intent {
	return jobs.Intent{
		Action:  string(upgrade.JobKindEtcdRestore),
		Machine: string(plan.Cluster),
		Params:  plan.Params(),
	}
}

// typedCluster checks that the cluster's name was typed.
func typedCluster(w http.ResponseWriter, r *http.Request, d httpapi.Deps, typed string) bool {
	view, err := d.Inventory.Cluster(r.Context(), model.ClusterID(r.PathValue("id")))
	if err != nil {
		writeInventoryError(w, r, d, err)
		return false
	}
	if strings.TrimSpace(typed) != view.Name {
		httpapi.WriteProblem(w, r, httpapi.Validation(
			"Type the cluster's name exactly to confirm.",
			httpapi.FieldError{Field: "typed", Reason: "does not match the cluster name"}))
		return false
	}
	return true
}

func planEtcdRestore(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, plan, ok := restorePlanFor(r.Context(), w, r, d); ok {
			writeJSON(w, http.StatusOK, plan)
		}
	}
}

func confirmEtcdRestore(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, plan, ok := restorePlanFor(r.Context(), w, r, d)
		if !ok || !typedCluster(w, r, d, body.Typed) || !sameNodes(w, r, body.Nodes, plan) ||
			!acknowledged(w, r, body.Acknowledged, plan) {
			return
		}
		// Single use: one typed confirmation starts one wipe.
		token, expires := d.Confirmer.IssueOnce(restoreIntent(plan))
		writeJSON(w, http.StatusOK, map[string]any{
			"token":   token,
			"expires": expires.Format(time.RFC3339),
		})
	}
}

func runEtcdRestore(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, plan, ok := restorePlanFor(r.Context(), w, r, d)
		if !ok || !sameNodes(w, r, body.Nodes, plan) {
			return
		}
		if err := d.Confirmer.CheckOnce(body.Confirmation, restoreIntent(plan)); err != nil {
			writeJobError(w, r, d, err)
			return
		}

		actor := ""
		if u, ok := d.Auth.CurrentUser(r.Context()); ok {
			actor = u.Username
		}
		j, err := d.Jobs.Submit(r.Context(), model.Job{
			Kind:    upgrade.JobKindEtcdRestore,
			Cluster: plan.Cluster,
			Params:  plan.Params(),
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

func settleEtcdRestore(d httpapi.Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body etcdRestoreBody
		if err := decodeJSON(w, r, &body); err != nil {
			httpapi.WriteProblem(w, r, decodeProblem(err))
			return
		}
		if !typedCluster(w, r, d, body.Typed) {
			return
		}
		cluster := model.ClusterID(r.PathValue("id"))
		release, err := holdCluster(r.Context(), d, cluster, "etcd.restore-settle", "")
		if err != nil {
			writeJobError(w, r, d, err)
			return
		}
		defer release()
		if err := d.Upgrade.SettleRestore(cluster); err != nil {
			writeRestoreError(w, r, d, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
