// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package main

import "testing"

// The token is a bearer credential, so plain http is refused except to this
// machine.
func TestNewClientRefusesPlainHTTPOffLoopback(t *testing.T) {
	t.Parallel()

	for url, ok := range map[string]bool{
		"https://homeserver.example.com": true,
		"http://localhost:8443":          true,
		"http://127.0.0.1:8443":          true,
		"http://192.168.1.10:8443":       false,
		"http://homeserver.example.com":  false,
		"ftp://homeserver.example.com":   false,
		"homeserver.example.com":         false,
	} {
		_, err := NewClient(Config{URL: url, Token: "t"})
		if (err == nil) != ok {
			t.Errorf("NewClient(%q): err = %v, want accepted = %v", url, err, ok)
		}
	}
}
