// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/auth"
	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/store/fsstore"
)

// TestADownloadOutlivesTheWriteTimeout: the server's write timeout is sized for
// a login, and a database of a few hundred megabytes over a slow link is not
// one.
func TestADownloadOutlivesTheWriteTimeout(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	st, err := fsstore.Open(dir)
	if err != nil {
		t.Fatalf("fsstore.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	au, err := auth.New(st, time.Hour)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}

	const timeout = 100 * time.Millisecond
	srv := httptest.NewUnstartedServer(httpapi.New(httpapi.Deps{
		Store: st,
		Auth:  au,
		Routes: []httpapi.Route{{
			Method: http.MethodGet, Pattern: "/api/v1/slow", Streaming: true,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(3 * timeout)
				_, _ = io.WriteString(w, "all of it")
				_ = http.NewResponseController(w).Flush()
			}),
		}},
		AllowedHosts: []string{"127.0.0.1"},
	}))
	srv.Config.WriteTimeout = timeout
	srv.Start()
	t.Cleanup(srv.Close)

	resp, err := srv.Client().Get(srv.URL + "/api/v1/slow")
	if err != nil {
		t.Fatalf("the download was cut off: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck // a test response
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "all of it" {
		t.Errorf("read %q, %v; want the whole body", body, err)
	}
}
