// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The sender refuses link-local and unspecified addresses at dial time and
// still reaches loopback and the LAN.
func TestSenderDialRefusesLinkLocal(t *testing.T) {
	t.Parallel()

	for addr, blocked := range map[string]bool{
		"169.254.169.254:80":          true,
		"[fe80::1]:80":                true,
		"0.0.0.0:80":                  true,
		"[::ffff:169.254.169.254]:80": true,
		"127.0.0.1:80":                false,
		"192.168.1.10:80":             false,
		"[::1]:80":                    false,
	} {
		err := refuseMetadataRanges("tcp", addr, nil)
		if (err != nil) != blocked {
			t.Errorf("refuseMetadataRanges(%q) = %v, blocked want %v", addr, err, blocked)
		}
	}
}

// The client built for the daemon still reaches a loopback server. That a
// link-local dial is refused is TestSenderDialRefusesLinkLocal's job: this
// request fails offline whether or not the guard is there.
func TestNewClientCarriesTheDialGuard(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()

	c := newClient()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("loopback request failed: %v", err)
	}
	_ = resp.Body.Close()

	req, _ = http.NewRequestWithContext(context.Background(), http.MethodGet, "http://169.254.169.254/", nil)
	if _, err := c.Do(req); err == nil {
		t.Error("a link-local request was not refused")
	}
}
