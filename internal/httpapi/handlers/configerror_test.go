// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/machineconfig"
)

// From Talos 1.14 there is no reboot apply mode. Asking for it is the caller's
// mistake, and the answer says what to do instead.
func TestARebootApplyOnTalos114IsAnsweredWithTheWayToDoIt(t *testing.T) {
	t.Parallel()

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/machines/m1/config/apply", nil)
	writeConfigError(w, r, httpapi.Deps{}, machineconfig.ErrNoRebootMode)

	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "staged mode") {
		t.Fatalf("answer: %d (%s), want 400 naming staged mode", w.Code, w.Body)
	}
}
