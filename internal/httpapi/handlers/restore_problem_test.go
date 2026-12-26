// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/upgrade"
)

// TestARestoreOntoEtcdDataIsAConflictThatSaysWhy: the refusal has its own code
// and carries the sentence that says what to do, rather than the generic
// validation answer.
func TestARestoreOntoEtcdDataIsAConflictThatSaysWhy(t *testing.T) {
	t.Parallel()

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/machines/m-1/etcd/restore", nil)
	writeUpgradeError(w, r, httpapi.Deps{}, upgrade.ErrEtcdDataPresent)

	body := w.Body.String()
	if w.Code != http.StatusConflict || !strings.Contains(body, httpapi.CodeEtcdDataPresent) ||
		!strings.Contains(body, "EPHEMERAL") {
		t.Errorf("answered %d %s", w.Code, body)
	}
}
