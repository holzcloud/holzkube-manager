// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package middleware

import (
	"context"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

type forwardedKey struct{}

// TrustedProxy takes the client's address from X-Forwarded-For when the
// connection comes from one of the named proxies, so that ClientIP -- and with
// it every limit and the audit log -- tells apart the people behind it.
//
// It is nil, and the header is never read, when no proxy is named: without one
// the header is whatever the caller chose. With one, only what the proxy itself
// appended counts: the entries are read from the right, past the proxies named
// here, and the first other address is the client. A caller can put anything to
// the left of it, and that is never reached.
func TrustedProxy(trusted []netip.Prefix) Middleware {
	if len(trusted) == 0 {
		return nil
	}
	named := func(a netip.Addr) bool {
		return slices.ContainsFunc(trusted, func(p netip.Prefix) bool { return p.Contains(a) })
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			peer, ok := parseHop(r.RemoteAddr)
			if ok && named(peer) {
				hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
				for i := len(hops) - 1; i >= 0; i-- {
					hop, ok := parseHop(strings.TrimSpace(hops[i]))
					if !ok {
						break
					}
					if !named(hop) {
						r = r.WithContext(context.WithValue(r.Context(), forwardedKey{}, hop.String()))
						break
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ForwardedClient is the client address a trusted proxy named, if one did.
func ForwardedClient(r *http.Request) (string, bool) {
	ip, ok := r.Context().Value(forwardedKey{}).(string)
	return ip, ok
}

// parseHop reads an address with or without a port or brackets.
func parseHop(s string) (netip.Addr, bool) {
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap(), true
	}
	a, err := netip.ParseAddr(strings.Trim(s, "[]"))
	return a.Unmap(), err == nil
}
