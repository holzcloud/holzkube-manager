// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/httpapi/handlers"
)

// The metrics export names the fleet and when its certificates end. On the
// SSO-only name, the one published behind a reverse proxy, it must not answer;
// a scraper on the LAN uses another name and still gets it.
func TestMetricsIsHiddenOnTheSSOOnlyHost(t *testing.T) {
	d := httpapi.Deps{IsSSOOnly: func(host string) bool { return host == "manager.example.com" }}
	routes := handlers.MetricsRoutes(d)
	if len(routes) != 1 {
		t.Fatalf("MetricsRoutes returned %d routes, want 1", len(routes))
	}

	for _, tc := range []struct {
		host string
		want int
	}{
		{"manager.example.com", http.StatusNotFound},
		// No Metrics wired in this test, so the LAN name reaches the handler
		// and gets its own answer instead of the 404.
		{"192.168.1.10:8443", http.StatusServiceUnavailable},
	} {
		r := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		r.Host = tc.host
		r.RemoteAddr = "192.168.1.50:51000"
		w := httptest.NewRecorder()
		routes[0].Handler.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("Host %q: status %d, want %d", tc.host, w.Code, tc.want)
		}
	}
}
