// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/model"
)

// TestBelowAdminTheFreeTextPlacesAreHidden: a password in a file or an
// environment variable is not something an Operator is given, by the view, by
// the plan or by the stored patch it came from.
func TestBelowAdminTheFreeTextPlacesAreHidden(t *testing.T) {
	h := newConfigHarness(t)
	id := h.adoptedMachine(t)
	h.openSudo(t)

	const planted = "planted-password-value"
	patch := "machine:\n  env:\n    APP_PASS: " + planted + "\n" +
		"  files:\n    - content: " + planted + "\n      permissions: 0o600\n      path: /var/tmp/app\n      op: create\n"

	resp, raw := h.do(t, http.MethodPost, "/api/v1/patches", map[string]any{"name": "app", "body": patch})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("patch: %d (%s)", resp.StatusCode, raw)
	}
	var saved struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("decode patch: %v", err)
	}
	stored := saved.ID

	if resp, raw := h.do(t, http.MethodPost, "/api/v1/users", map[string]string{
		"username": "operator-account", "password": newAccountPass, "role": string(model.RoleOperator),
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("creating the operator: %d (%s)", resp.StatusCode, raw)
	}
	op := h.asUser(t, "operator-account", newAccountPass)
	admin := &adminClient{h: h}

	plan := "/api/v1/machines/" + string(id) + "/config/plan"
	for _, call := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/v1/patches", nil},
		{http.MethodGet, "/api/v1/patches/" + stored, nil},
		{http.MethodPost, plan, map[string]any{"patch_ids": []string{stored}}},
	} {
		got, raw := op.status(t, call.method, call.path, call.body)
		if got != http.StatusOK {
			t.Fatalf("operator %s %s: %d (%s)", call.method, call.path, got, raw)
		}
		if strings.Contains(string(raw), planted) {
			t.Errorf("an operator's %s %s carries the planted value: %s", call.method, call.path, raw)
		}
		if _, raw := admin.status(t, call.method, call.path, call.body); !strings.Contains(string(raw), planted) {
			t.Errorf("an admin's %s %s lost the value: %s", call.method, call.path, raw)
		}
	}

	// The view shows what is on the node, so something has to get there first:
	// a sysctl applies without a reboot.
	h.unlockEverything(t)
	live := "machine:\n  sysctls:\n    example.option: password=" + planted + "\n"
	got, raw := admin.status(t, http.MethodPost, "/api/v1/machines/"+string(id)+"/config/apply", map[string]any{
		"cluster": h.onlyClusterID(t), "patches": []string{live}, "mode": "no-reboot",
		"base_digest": h.planDigest(t, id, live),
	})
	if got != http.StatusOK {
		t.Fatalf("admin apply: %d (%s)", got, raw)
	}
	view := "/api/v1/machines/" + string(id) + "/config"
	if _, raw := op.status(t, http.MethodGet, view, nil); strings.Contains(string(raw), planted) {
		t.Errorf("an operator's config view carries the planted value")
	}
	if _, raw := admin.status(t, http.MethodGet, view, nil); !strings.Contains(string(raw), planted) {
		t.Errorf("an admin's config view lost the value")
	}
}
