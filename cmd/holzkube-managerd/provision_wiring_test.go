// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// TestProvisioningIsHandedTheProcessMode: the zero Mode is the live one, so a
// daemon that leaves it out of provision.Deps builds clean and writes
// configurations to machines under --dry-run.
func TestProvisioningIsHandedTheProcessMode(t *testing.T) {
	t.Parallel()

	const file = "main.go"
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parsing %s: %v", file, err)
	}
	prov := importName(t, f, "github.com/holzcloud/holzkube-manager/internal/provision", file)

	modes := literalFields(f, prov, "Deps", "Mode")
	if len(modes) != 1 {
		t.Fatalf("the %s.Deps literal sets Mode %d times, want once", prov, len(modes))
	}
	if id, ok := modes[0].(*ast.Ident); !ok || id.Name != "talosMode" {
		t.Errorf("Mode in the %s.Deps literal is not talosMode, the mode built from the flags", prov)
	}
}
