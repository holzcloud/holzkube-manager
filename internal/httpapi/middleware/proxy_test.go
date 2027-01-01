// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package middleware

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestTheClientBehindATrustedProxy(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24"), netip.MustParsePrefix("::1/128")}

	for name, tc := range map[string]struct {
		peer      string
		forwarded []string
		want      string
	}{
		"from the proxy":                {"10.0.0.2:5000", []string{"192.0.2.7"}, "192.0.2.7"},
		"what the caller wrote is left": {"10.0.0.2:5000", []string{"198.51.100.1, 192.0.2.7"}, "192.0.2.7"},
		"two proxies in a row":          {"10.0.0.2:5000", []string{"192.0.2.7", "10.0.0.3"}, "192.0.2.7"},
		"with a port":                   {"[::1]:5000", []string{"[2001:db8::5]:443"}, "2001:db8::5"},
		"not from the proxy":            {"192.168.1.10:5000", []string{"192.0.2.7"}, "192.168.1.10"},
		"no header":                     {"10.0.0.2:5000", nil, "10.0.0.2"},
		"nonsense":                      {"10.0.0.2:5000", []string{"192.0.2.7, unknown"}, "10.0.0.2"},
		"only proxies":                  {"10.0.0.2:5000", []string{"10.0.0.3"}, "10.0.0.2"},
	} {
		var got string
		h := TrustedProxy(trusted)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = ClientIP(r) }))
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = tc.peer
		for _, v := range tc.forwarded {
			r.Header.Add("X-Forwarded-For", v)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
		if got != tc.want {
			t.Errorf("%s: client = %q, want %q", name, got, tc.want)
		}
	}
}
