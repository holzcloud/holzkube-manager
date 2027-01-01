// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

// encoding/json matches a field name whatever its case, and takes the last of
// two. The audit log records the keys as they were sent. A body using both
// would be recorded as one thing and carried out as another.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestABodyWithInexactOrRepeatedFieldNamesIsRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.setupAndLogin(t)
	if resp, raw := h.do(t, http.MethodPost, "/api/v1/auth/sudo",
		map[string]string{"password": testPass}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("sudo: %d (%s)", resp.StatusCode, raw)
	}

	const account = `"username":"smuggled","password":"` + newAccountPass + `"`
	for name, body := range map[string]string{
		"another case":     `{` + account + `,"role":"reader","Role":"admin"}`,
		"only the capital": `{` + account + `,"Role":"admin"}`,
		"twice":            `{` + account + `,"role":"reader","role":"admin"}`,
	} {
		resp, raw := h.do(t, http.MethodPost, "/api/v1/users", json.RawMessage(body))
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d (%s), want 400", name, resp.StatusCode, raw)
		}
	}

	users, err := h.store.Users().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range users {
		if strings.EqualFold(u.Username, "smuggled") {
			t.Fatalf("an account was created with role %q from a refused body", u.Role)
		}
	}
}
