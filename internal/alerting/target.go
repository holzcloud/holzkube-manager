// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/holzcloud/holzkube-manager/internal/secretval"
)

// MaxURLLength is the longest address that is taken, in characters.
const MaxURLLength = 2048

// The whole of what is said about a refused address. None of them is built from
// the input: the address carries the token, and a refusal ends up in a response
// and in a log.
const (
	reasonEmpty   = "an address is required"
	reasonTooLong = "the address is longer than 2048 characters"
	reasonSpace   = "the address must not contain spaces or control characters"
	reasonForm    = "the address is not a well-formed URL"
	reasonScheme  = "the address must start with http:// or https://"
	reasonHost    = "the address must name a host"
	reasonPort    = "the port must be a number from 1 to 65535"
)

// URLError is a refused address. Reason is one of a fixed set of sentences.
type URLError struct{ Reason string }

func (e *URLError) Error() string { return "alerting: " + e.Reason }

// Target is the part of an address that may be shown: where it goes, and
// nothing of what lets somebody in there.
type Target struct {
	Scheme, Host, Port string

	// Plain is http: the token travels unencrypted.
	Plain bool

	// Loopback is localhost or a loopback address: it does not leave this
	// machine.
	Loopback bool
}

// ParseTarget checks the shape of an address, and only the shape. It resolves
// no name and opens no connection: a save that reached into the network would
// be a way to probe it. Private and loopback targets are what this is for, a
// service on the LAN or a script on the same machine.
//
// The error is a *URLError.
func ParseTarget(address secretval.Secret) (Target, error) {
	refused := func(reason string) (Target, error) { return Target{}, &URLError{Reason: reason} }

	raw := address.Reveal()
	switch {
	case raw == "":
		return refused(reasonEmpty)
	case utf8.RuneCountInString(raw) > MaxURLLength:
		return refused(reasonTooLong)
	case strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }):
		return refused(reasonSpace)
	}

	u, err := url.Parse(raw)
	if err != nil {
		// The parser's error quotes the whole address; it is dropped.
		return refused(reasonForm)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https", u.Opaque != "":
		return refused(reasonScheme)
	case u.Hostname() == "":
		return refused(reasonHost)
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return refused(reasonPort)
		}
	}

	return Target{
		Scheme:   u.Scheme,
		Host:     u.Hostname(),
		Port:     u.Port(),
		Plain:    u.Scheme == "http",
		Loopback: isLoopback(u.Hostname()),
	}, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// Display is scheme://host[:port]. It is put together from the parts, so a
// path, a query or a user name cannot come along.
//
// The brackets and the port are put on by hand. The guard on node addresses
// refuses net.JoinHostPort outside the Talos package, and an exemption would be
// a hole for the next call that looks similar. This is a string to show;
// nothing dials it.
func (t Target) Display() string {
	host := t.Host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if t.Port != "" {
		host += ":" + t.Port
	}
	return t.Scheme + "://" + host
}
