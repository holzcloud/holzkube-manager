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

// TestOnlyAnAdminRemovesACustomResourceDefinition: removing one removes every
// object of that kind in every namespace.
func TestOnlyAnAdminRemovesACustomResourceDefinition(t *testing.T) {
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

	// Unlocked, so that what refuses below is the role and not the lock.
	if resp, raw := c.do(t, http.MethodPost, "/api/v1/clusters/"+id+"/lock",
		map[string]bool{"locked": false}); resp.StatusCode != http.StatusOK {
		t.Fatalf("unlock: %d (%s)", resp.StatusCode, raw)
	}

	path := "/api/v1/clusters/" + id + "/kubernetes/delete"
	crd := map[string]string{
		"api_version": "apiextensions.k8s.io/v1",
		"kind":        "CustomResourceDefinition",
		"name":        "widgets.example.com",
	}
	got, raw := op.status(t, http.MethodPost, path, crd)
	if got != http.StatusForbidden || !strings.Contains(string(raw), httpapi.CodeForbiddenRole) {
		t.Errorf("an operator removing a definition: %d (%s), want a refusal for the role", got, raw)
	}
}
