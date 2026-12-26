// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"
)

// The snapshot upload of a restore sends a file, and was refused by the
// cross-site check for its content type before it reached the handler.
func TestASnapshotUploadPassesTheCrossSiteCheck(t *testing.T) {
	t.Parallel()
	h := newUpgradeHarness(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		h.srv.URL+"/api/v1/machines/"+string(h.machine)+"/etcd/restore?machine=wrong", bytes.NewReader([]byte("x")))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Holzkube-Manager-CSRF", "1")
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if bytes.Contains(raw, []byte("csrf.")) {
		t.Errorf("the upload was refused as cross-site: %d (%s)", resp.StatusCode, raw)
	}
}
