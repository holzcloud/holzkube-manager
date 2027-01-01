// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"context"
	"net/http"
	"net/netip"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/audit"
)

// Behind a reverse proxy everybody arrives from one address. Named as trusted,
// the proxy's X-Forwarded-For tells them apart; unnamed, the header is whatever
// the caller chose and is ignored.
func TestForwardedAddressesCountOnlyFromATrustedProxy(t *testing.T) {
	t.Parallel()

	from := func(forwarded string) reqOpt {
		return func(r *http.Request) { r.Header.Set("X-Forwarded-For", forwarded) }
	}
	for name, tc := range map[string]struct {
		trusted        []netip.Prefix
		wantSource     string
		othersStillGet bool
	}{
		"no proxy named": {wantSource: "127.0.0.1"},
		"proxy named": {
			trusted:    []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
			wantSource: "192.0.2.7", othersStillGet: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, withTrustedProxies(tc.trusted...))
			h.setupAndLogin(t)

			// The first entry is what a caller can write itself; the proxy
			// appends the last one.
			const stranger = "198.51.100.1, 192.0.2.7"
			limited := false
			for range 60 {
				resp, _ := h.do(t, http.MethodPost, "/api/v1/setup", map[string]string{}, from(stranger))
				if resp.StatusCode == http.StatusTooManyRequests {
					limited = true
					break
				}
			}
			if !limited {
				t.Fatal("the stranger was never limited")
			}
			resp, _ := h.do(t, http.MethodPost, "/api/v1/setup", map[string]string{}, from("192.0.2.99"))
			if got := resp.StatusCode != http.StatusTooManyRequests; got != tc.othersStillGet {
				t.Errorf("another client was served = %v, want %v", got, tc.othersStillGet)
			}

			page, err := h.logger.Query(context.Background(), audit.Filter{Action: "setup.create", Limit: 1000})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, rec := range page.Items {
				found = found || rec.SrcIP == tc.wantSource
				if rec.SrcIP == "198.51.100.1" {
					t.Fatal("the entry the caller wrote itself was believed")
				}
			}
			if !found {
				t.Errorf("no record from %s", tc.wantSource)
			}
		})
	}
}
