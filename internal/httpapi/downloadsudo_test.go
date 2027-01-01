// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"encoding/json"
	"net/http"
	"testing"
)

// TestHandingOutCredentialsNeedsTheSudoWindow: a talosconfig, a kubeconfig, an
// etcd database and a support bundle work without this product once they are
// out, so a session cookie alone must not fetch them. A service-account token
// passes, as it does on every destructive route.
func TestHandingOutCredentialsNeedsTheSudoWindow(t *testing.T) {
	c := newInventoryHarness(t)
	cluster := c.adopt(t)
	id, _ := cluster["id"].(string)
	base := "/api/v1/clusters/" + id

	downloads := []string{
		base + "/talosconfig",
		base + "/kubeconfig",
		base + "/etcd/snapshot",
		base + "/backups/20270101T000000.000Z.scheduled.snapshot",
		base + "/support-bundle",
	}

	const probe = "/api/v1/auth/sudo"
	for _, path := range append([]string{probe}, downloads...) {
		resp, raw := c.do(t, http.MethodGet, path, nil)
		if resp.StatusCode != http.StatusPreconditionRequired {
			t.Errorf("%s without a sudo window: %d, want 428 (%.200s)", path, resp.StatusCode, raw)
			continue
		}
		if got := decodeProblem(t, resp, raw).Code; got != "sudo.required" {
			t.Errorf("%s: code %q, want sudo.required", path, got)
		}
	}

	c.openSudo(t)

	if resp, raw := c.do(t, http.MethodGet, probe, nil); resp.StatusCode != http.StatusNoContent {
		t.Errorf("the probe with an open window: %d (%s)", resp.StatusCode, raw)
	}
	if resp, raw := c.do(t, http.MethodGet, downloads[0], nil); resp.StatusCode != http.StatusOK {
		t.Errorf("the talosconfig with an open window: %d (%s)", resp.StatusCode, raw)
	}

	resp, raw := c.do(t, http.MethodPost, "/api/v1/service-accounts", map[string]string{
		"username": "backup-bot", "role": "admin",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("creating the service account: %d (%s)", resp.StatusCode, raw)
	}
	var created struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	token := &asClient{srv: c.srv.URL, client: c.srv.Client(), bearer: created.Token}
	for _, path := range downloads {
		got, body := token.status(t, http.MethodGet, path, nil)
		if got == http.StatusPreconditionRequired || got == http.StatusUnauthorized || got == http.StatusForbidden {
			t.Errorf("%s with a token: %d (%.200s)", path, got, body)
		}
	}
}
