// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talos

import (
	"errors"
	"testing"
)

// FuzzParseTalosconfig feeds the parser bytes an operator pastes or uploads.
// The only claim is that it answers with a value or an error and never panics;
// what a valid file means is the unit tests' business.
func FuzzParseTalosconfig(f *testing.F) {
	f.Add([]byte(""))
	f.Add([]byte("context: demo\ncontexts:\n  demo:\n    endpoints: [192.168.1.10]\n"))
	f.Add([]byte("{\"contexts\": null}"))
	f.Add([]byte("\x00\xff:::"))
	f.Fuzz(func(_ *testing.T, raw []byte) {
		_, _ = ParseTalosconfig(raw)
	})
}

// An empty context entry used to panic inside the machinery library. The input
// is the one the fuzzer found; it must now be a refusal like any other bad file.
func TestParseTalosconfigEmptyContextIsRefused(t *testing.T) {
	_, err := ParseTalosconfig([]byte("contexts:\n 0:"))
	if !errors.Is(err, ErrTalosconfigInvalid) {
		t.Fatalf("want ErrTalosconfigInvalid, got %v", err)
	}
}
