// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

// TestOnlyAnAdminRotatesTheAuthority: changing who a cluster trusts is an
// Admin's, whether by patch or by rotation.
func TestOnlyAnAdminRotatesTheAuthority(t *testing.T) {
	c := newJobHarness(t)
	cluster := c.adopt(t)
	id, _ := cluster["id"].(string)

	c.openSudo(t)
	if resp, raw := c.do(t, http.MethodPost, "/api/v1/users", map[string]string{
		"username": "operator-account", "password": newAccountPass, "role": string(model.RoleOperator),
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("creating the operator: %d (%s)", resp.StatusCode, raw)
	}
	op := c.asUser(t, "operator-account", newAccountPass)
	if got, raw := op.status(t, http.MethodPost, "/api/v1/auth/sudo",
		map[string]string{"password": newAccountPass}); got != http.StatusNoContent {
		t.Fatalf("operator sudo: %d (%s)", got, raw)
	}

	for path, body := range map[string]map[string]string{
		"/api/v1/clusters/" + id + "/authority/confirm": {"typed": "homelab"},
		"/api/v1/clusters/" + id + "/authority":         {"confirmation": "x"},
	} {
		got, raw := op.status(t, http.MethodPost, path, body)
		if got != http.StatusForbidden || !strings.Contains(string(raw), httpapi.CodeForbiddenRole) {
			t.Errorf("an operator's POST %s: %d (%s), want a refusal for the role", path, got, raw)
		}
	}
}
