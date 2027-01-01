// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/httpapi/handlers"
)

// TestABrokenOffDownloadDoesNotLookLikeAWholeFile: once bytes have gone out,
// the only honest end is one the client reports as a failure.
func TestABrokenOffDownloadDoesNotLookLikeAWholeFile(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.StreamDownload(w, r, httpapi.Deps{}, func(out io.Writer) error {
			_, _ = io.WriteString(out, "half a database")
			_ = http.NewResponseController(w).Flush()
			return errors.New("the node went away")
		}, func(err error) { http.Error(w, err.Error(), http.StatusBadGateway) })
	}))
	t.Cleanup(srv.Close)

	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck // a test response
	if body, err := io.ReadAll(resp.Body); err == nil {
		t.Errorf("the download ended cleanly with %q", body)
	}
}

// TestADownloadThatNeverStartedIsAProblem: before the first byte the status is
// still free to say what happened.
func TestADownloadThatNeverStartedIsAProblem(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Disposition", "attachment")
	handlers.StreamDownload(rec, httptest.NewRequest(http.MethodGet, "/", nil), httpapi.Deps{},
		func(io.Writer) error { return errors.New("no node answered") },
		func(error) { rec.WriteHeader(http.StatusBadGateway) })
	if rec.Code != http.StatusBadGateway || rec.Header().Get("Content-Disposition") != "" {
		t.Errorf("status %d, disposition %q", rec.Code, rec.Header().Get("Content-Disposition"))
	}
}
