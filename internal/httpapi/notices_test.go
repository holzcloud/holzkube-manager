// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/httpapi"
)

// TestBinaryServesThirdPartyNotices holds the other end of
// internal/thirdparty: the notices are only delivered with the binary if the
// file is in the bundle go:embed took in, and the UI's "Licences" link
// (web/src/components/SourceNotice.tsx) points at this path. A build that ran
// vite but skipped the generator produces a binary without them and fails here.
//
// The setup redirect must not swallow it either: somebody who has not created
// an account yet is as entitled to the notices as anybody.
func TestBinaryServesThirdPartyNotices(t *testing.T) {
	t.Parallel()
	h := httpapi.SPAHandler(func(*http.Request) bool { return true })

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/THIRD_PARTY_NOTICES.txt", nil))
	// The status alone proves nothing: a missing file falls through to the
	// SPA shell, which answers 200 with index.html. The type is what tells the
	// file from the shell.
	if ct := rec.Header().Get("Content-Type"); rec.Code != http.StatusOK || !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("GET /THIRD_PARTY_NOTICES.txt: %d %q, want 200 text/plain; the generator did not run before go build",
			rec.Code, ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Third-party notices for holzkube-manager",
		"github.com/siderolabs/talos/pkg/machinery",
		"Go standard library and runtime",
		"npm package    react ",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the notices do not mention %q", want)
		}
	}

	// The generator's input is consumed, not shipped.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/third-party-web.json", nil))
	// Again by type: the shell answers 200 for a path that is not there.
	if ct := rec.Header().Get("Content-Type"); strings.HasPrefix(ct, "application/json") {
		t.Error("the bundler's package list is still in the bundle")
	}
}
