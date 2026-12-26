// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/kube"
)

// The refusal comes out of the transport wrapped in the client's own errors,
// and has to reach the screen as a refusal rather than as a cluster that did
// not answer.
func TestAKubernetesWriteRefusedByADryRunIsForbidden(t *testing.T) {
	t.Parallel()

	err := fmt.Errorf("kube: cordoning w-1: %w",
		&url.Error{Op: "Patch", URL: "https://homeserver:6443/api/v1/nodes/w-1", Err: kube.ErrDryRun})
	w := httptest.NewRecorder()
	writeKubernetesError(w, httptest.NewRequest(http.MethodPost, "/", nil), err)

	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), httpapi.CodeDryRun) {
		t.Errorf("%d %s, want 403 %s", w.Code, w.Body.String(), httpapi.CodeDryRun)
	}
}
