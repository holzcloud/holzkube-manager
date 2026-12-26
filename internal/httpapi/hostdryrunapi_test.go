// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"net/http"
	"testing"
	"testing/fstest"

	"github.com/holzcloud/holzkube-manager/internal/host"
	"github.com/holzcloud/holzkube-manager/internal/host/hostaction"
	"github.com/holzcloud/holzkube-manager/internal/httpapi"
)

// Refused at the confirmation, before a hostname is typed for nothing, and at
// the action.
func TestHostActionsAreRefusedInADryRun(t *testing.T) {
	t.Parallel()

	fsys, _ := installedHelperFS(t)
	sys := hostSys{uname: host.Uname{Nodename: "example-host"}}
	h := newHarness(t,
		withDryRun(),
		withHostActions(func(dataDir string) *hostaction.Box {
			return hostaction.NewBox(hostaction.Config{FS: fsys, DataDir: dataDir})
		}),
		withHostOver(func(box *hostaction.Box) *host.Collector {
			return host.New(host.Config{FS: fstest.MapFS{}, Sys: sys, Actions: box})
		}),
	)
	h.setupAndLogin(t)
	if resp, raw := h.do(t, http.MethodPost, "/api/v1/auth/sudo",
		map[string]string{"password": testPass}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("sudo: %d (%s)", resp.StatusCode, raw)
	}

	for _, a := range []hostaction.Action{hostaction.Reboot, hostaction.Poweroff, hostaction.RestartService, hostaction.Update} {
		for path, body := range map[string]map[string]string{
			"/api/v1/host/confirm":              {"action": "host." + string(a), "typed": "example-host"},
			"/api/v1/host/actions/" + string(a): {"confirmation": "x"},
		} {
			resp, raw := h.do(t, http.MethodPost, path, body)
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s: %d, want 403 (%s)", a, path, resp.StatusCode, raw)
				continue
			}
			if p := decodeProblem(t, resp, raw); p.Code != httpapi.CodeDryRun {
				t.Errorf("%s %s: code %q, want %q", a, path, p.Code, httpapi.CodeDryRun)
			}
		}
	}
}
