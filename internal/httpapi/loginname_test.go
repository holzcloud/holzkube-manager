// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/audit"
)

// A password typed into the username box is a sign-in like any other, and the
// log is never emptied. Only a name that is an account is written down.
func TestOnlyAKnownUsernameIsWrittenForASignIn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.setupAndLogin(t)

	const typed = "hunter2-hunter2-hunter2"
	for _, name := range []string{typed, strings.ToUpper(testUser)} {
		h.do(t, http.MethodPost, "/api/v1/auth/login",
			map[string]string{"username": name, "password": "not-the-password"})
	}

	page, err := h.logger.Query(context.Background(), audit.Filter{Action: "auth.login"})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[any]bool{}
	for _, rec := range page.Items {
		seen[rec.Params["username"]] = true
	}
	if seen[typed] {
		t.Error("what was typed as the username is in the log")
	}
	if !seen[audit.RedactedMarker] || !seen[strings.ToUpper(testUser)] {
		t.Errorf("usernames in the log: %v", seen)
	}
}
