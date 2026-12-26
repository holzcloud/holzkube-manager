// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
)

// The automated etcd restore through the real router: what one confirmation
// opens, and what it does not.

func (h *upgradeHarness) upload(t *testing.T, cluster model.ClusterID, body []byte) (*http.Response, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		h.srv.URL+"/api/v1/clusters/"+string(cluster)+"/etcd/restore-snapshot", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Holzkube-Manager-CSRF", "1")
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, raw
}

func TestAnAutomatedRestoreNeedsItsOwnTypedConfirmation(t *testing.T) {
	t.Parallel()
	h := newUpgradeHarnessOptions(t, upgradeHarnessOptions{BootTakes: time.Minute})
	cluster := h.clusterID(t)
	base := "/api/v1/clusters/" + string(cluster) + "/etcd/"

	resp, raw := h.do(t, http.MethodPost, "/api/v1/auth/sudo", map[string]string{"password": testPass})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("sudo: %d (%s)", resp.StatusCode, raw)
	}
	h.unlockEverything(t)
	resp, raw = h.do(t, http.MethodGet, "/api/v1/clusters", nil)
	var clusters struct {
		Clusters []struct {
			Name string `json:"name"`
		} `json:"clusters"`
	}
	if err := json.Unmarshal(raw, &clusters); err != nil || len(clusters.Clusters) != 1 {
		t.Fatalf("clusters: %d %v (%s)", resp.StatusCode, err, raw)
	}
	name := clusters.Clusters[0].Name

	resp, raw = h.upload(t, cluster, []byte("not a snapshot"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("uploading junk: %d (%s)", resp.StatusCode, raw)
	}
	resp, raw = h.upload(t, cluster, talossim.FakeSnapshot("api"))
	var staged struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(raw, &staged); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("upload: %d %v (%s)", resp.StatusCode, err, raw)
	}

	nodes := []string{string(h.machine)}
	ask := func(typed string, nodes []string) map[string]any {
		return map[string]any{"snapshot": staged.SHA256, "target": h.machine, "nodes": nodes, "typed": typed}
	}
	for what, body := range map[string]map[string]any{
		"no name typed":  ask("", nodes),
		"the wrong name": ask(name+"x", nodes),
		"no node named":  ask(name, nil),
		"an extra node":  ask(name, append([]string{"other"}, nodes...)),
	} {
		if resp, raw = h.do(t, http.MethodPost, base+"restore-confirm", body); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("confirm with %s: %d (%s)", what, resp.StatusCode, raw)
		}
	}

	confirm := func() string {
		resp, raw := h.do(t, http.MethodPost, base+"restore-confirm", ask(name, nodes))
		var c struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(raw, &c); err != nil || c.Token == "" {
			t.Fatalf("confirm: %d %v (%s)", resp.StatusCode, err, raw)
		}
		return c.Token
	}
	run := func(snapshot, token string) (int, []byte) {
		resp, raw := h.do(t, http.MethodPost, base+"restore-run", map[string]any{
			"snapshot": snapshot, "target": h.machine, "nodes": nodes, "confirmation": token,
		})
		return resp.StatusCode, raw
	}

	// A confirmation for one snapshot does not start another.
	token := confirm()
	resp, raw = h.upload(t, cluster, talossim.FakeSnapshot("another"))
	var other struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(raw, &other); err != nil || other.SHA256 == "" {
		t.Fatalf("second upload: %d (%s)", resp.StatusCode, raw)
	}
	if code, raw := run(other.SHA256, token); code != http.StatusForbidden {
		t.Errorf("another snapshot under the same confirmation: %d (%s)", code, raw)
	}
	if n := h.sim.Node(); n.Resets != 0 {
		t.Fatalf("the node was reset %d times before anything was confirmed", n.Resets)
	}

	// The second upload replaced the first file; put it back.
	h.upload(t, cluster, talossim.FakeSnapshot("api"))
	token = confirm()
	code, raw := run(staged.SHA256, token)
	if code != http.StatusAccepted {
		t.Fatalf("run: %d (%s)", code, raw)
	}
	var accepted struct {
		Job model.Job `json:"job"`
	}
	if err := json.Unmarshal(raw, &accepted); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		resp, raw = h.do(t, http.MethodGet, "/api/v1/jobs/"+string(accepted.Job.ID), nil)
		var got model.Job
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("job: %d %v (%s)", resp.StatusCode, err, raw)
		}
		if got.State.Terminal() {
			if got.State != model.JobSucceeded {
				t.Fatalf("the job ended %s: %s", got.State, raw)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the job is still %s", got.State)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// One typed confirmation, one wipe.
	if code, raw := run(staged.SHA256, token); code != http.StatusForbidden {
		t.Errorf("the same confirmation again: %d (%s)", code, raw)
	}
	if n := h.sim.Node(); n.Resets != 1 {
		t.Errorf("the node was reset %d times, want 1", n.Resets)
	}
}

func TestEveryAutomatedRestoreRouteRefusesADryRun(t *testing.T) {
	t.Parallel()
	h := newUpgradeHarnessOptions(t, upgradeHarnessOptions{Extra: []harnessOpt{withDryRun()}})
	cluster := h.clusterID(t)
	base := "/api/v1/clusters/" + string(cluster) + "/etcd/"
	resp, raw := h.do(t, http.MethodPost, "/api/v1/auth/sudo", map[string]string{"password": testPass})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("sudo: %d (%s)", resp.StatusCode, raw)
	}
	h.unlockEverything(t)

	resp, raw = h.upload(t, cluster, talossim.FakeSnapshot("api"))
	if p := decodeProblem(t, resp, raw); p.Code != "forbidden.dry-run" {
		t.Errorf("upload on a dry run: %d (%s)", resp.StatusCode, raw)
	}
	for _, route := range []string{"restore-plan", "restore-confirm", "restore-run", "restore-settle"} {
		resp, raw = h.do(t, http.MethodPost, base+route, map[string]any{})
		if p := decodeProblem(t, resp, raw); p.Code != "forbidden.dry-run" {
			t.Errorf("%s on a dry run: %d (%s)", route, resp.StatusCode, raw)
		}
	}
}

// Every route of the automated restore, and the upload of the manual one, is
// for administrators.
func TestAnOperatorCannotTouchTheEtcdRestore(t *testing.T) {
	t.Parallel()
	h := newUpgradeHarness(t)
	cluster := h.clusterID(t)
	base := "/api/v1/clusters/" + string(cluster) + "/etcd/"

	resp, raw := h.do(t, http.MethodPost, "/api/v1/auth/sudo", map[string]string{"password": testPass})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("sudo: %d (%s)", resp.StatusCode, raw)
	}
	h.unlockEverything(t)
	resp, raw = h.do(t, http.MethodPost, "/api/v1/users", map[string]string{
		"username": "operator-account", "password": newAccountPass, "role": string(model.RoleOperator),
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create the operator: %d (%s)", resp.StatusCode, raw)
	}
	resp, raw = h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]string{
		"username": "operator-account", "password": newAccountPass,
	})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("login as the operator: %d (%s)", resp.StatusCode, raw)
	}

	for _, route := range []string{"restore-plan", "restore-confirm", "restore-run", "restore-settle"} {
		if resp, raw = h.do(t, http.MethodPost, base+route, map[string]any{}); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s as an operator: %d (%s)", route, resp.StatusCode, raw)
		}
	}
	if resp, raw = h.upload(t, cluster, talossim.FakeSnapshot("api")); resp.StatusCode != http.StatusForbidden {
		t.Errorf("upload as an operator: %d (%s)", resp.StatusCode, raw)
	}
}
