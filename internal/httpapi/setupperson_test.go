// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/model"
)

// A token minted on the machine before anybody ran the wizard leaves an account
// and nobody who can sign in. The wizard has to stay open.
func TestSetupIsStillOpenWhileThereIsNoPerson(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	if _, err := h.store.Users().Put(context.Background(), model.User{
		ID: "u-break-glass", Username: "break-glass", Kind: model.KindService,
		Role: model.RoleAdmin, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	_, raw := h.do(t, http.MethodGet, "/api/v1/system/status", nil)
	var status struct {
		SetupRequired bool `json:"setup_required"`
	}
	if err := json.Unmarshal(raw, &status); err != nil || !status.SetupRequired {
		t.Errorf("setup_required = false: %s", raw)
	}

	resp, raw := h.do(t, http.MethodPost, "/api/v1/setup",
		map[string]string{"username": "Break-Glass", "password": testPass})
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("a service account's name: %d (%s), want 409", resp.StatusCode, raw)
	}

	resp, raw = h.do(t, http.MethodPost, "/api/v1/setup",
		map[string]string{"username": testUser, "password": testPass})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup: %d (%s)", resp.StatusCode, raw)
	}
	resp, raw = h.do(t, http.MethodPost, "/api/v1/setup",
		map[string]string{"username": "second", "password": testPass})
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("setup twice: %d (%s)", resp.StatusCode, raw)
	}
}
