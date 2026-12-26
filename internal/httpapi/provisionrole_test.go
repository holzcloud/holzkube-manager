// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

// TestProvisioningAMachineIsForAdmins: the apply sends a machine configuration
// holding the cluster's CA private keys to an address the caller names, so
// whoever may apply can point it at a server of their own and keep the keys.
// The reads and the plan, which send nothing secret, stay an operator's.
func TestProvisioningAMachineIsForAdmins(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.setupAndLogin(t)
	if resp, raw := h.do(t, http.MethodPost, "/api/v1/auth/sudo",
		map[string]string{"password": testPass}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("sudo: %d (%s)", resp.StatusCode, raw)
	}
	if resp, raw := h.do(t, http.MethodPost, "/api/v1/users", map[string]string{
		"username": "operator-account", "password": newAccountPass, "role": string(model.RoleOperator),
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("creating the operator account: %d (%s)", resp.StatusCode, raw)
	}

	roleRefusal := func(got int, raw []byte) bool {
		return got == http.StatusForbidden && strings.Contains(string(raw), httpapi.CodeForbiddenRole)
	}
	body := map[string]any{"cluster": "x", "addr": "192.168.1.10"}

	op := h.asUser(t, "operator-account", newAccountPass)
	admin := h.asUser(t, testUser, testPass)
	for _, path := range []string{"/api/v1/provision/confirm", "/api/v1/provision/apply"} {
		if got, raw := op.status(t, http.MethodPost, path, body); !roleRefusal(got, raw) {
			t.Errorf("an operator's %s was not refused for its role: %d (%s)", path, got, raw)
		}
		if got, raw := admin.status(t, http.MethodPost, path, body); roleRefusal(got, raw) {
			t.Errorf("an admin's %s was refused for its role: %s", path, raw)
		}
	}
	if got, raw := op.status(t, http.MethodPost, "/api/v1/provision/plan", body); roleRefusal(got, raw) {
		t.Errorf("an operator may no longer plan a provisioning: %s", raw)
	}
}
