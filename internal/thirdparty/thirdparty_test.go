// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package thirdparty

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// The opening sentences that identify each licence. Enough to classify, and
// written here rather than read from a module, so the table does not move when
// a dependency does.
const (
	mitText = "MIT License\n\nCopyright (c) 2020 Someone\n\nPermission is hereby granted, free of charge, to any person obtaining a copy\nof this software and associated documentation files (the \"Software\"), to deal"
	bsd3    = "Redistribution and use in source and binary forms, with or without modification, are permitted ... Neither the name of the copyright holder nor the names of its contributors may be used to endorse or promote products"
	bsd2    = "Redistribution and use in source and binary forms, with or without modification, are permitted provided that the following conditions are met"
	isc     = "Permission to use, copy, modify, and/or distribute this software for any purpose with or without fee is hereby granted, provided that the above copyright notice and this permission notice appear in all copies."
	zeroBSD = "Permission to use, copy, modify, and/or distribute this software for any purpose with or without fee is hereby granted.\n\nTHE SOFTWARE IS PROVIDED \"AS IS\""
	apache  = "                                 Apache License\n                           Version 2.0, January 2004"
	mpl     = "Mozilla Public License Version 2.0\n\n1.12. \"Secondary License\" means either the GNU General Public License, Version 2.0, the GNU Lesser General Public License, Version 2.1, the GNU Affero General Public License, Version 3.0"
	unlic   = "This is free and unencumbered software released into the public domain.\n\nAnyone is free to copy ... for any purpose, commercial or non-commercial, and by any means."
	ofl     = "This Font Software is licensed under the SIL Open Font License, Version 1.1.\n\nPermission is hereby granted, free of charge, to any person obtaining a copy of the Font Software"
)

func TestClassify(t *testing.T) {
	ok := []struct {
		name string
		text string
		want []License
	}{
		{"MIT", mitText, []License{MIT}},
		{"BSD-3", bsd3, []License{BSD3}},
		{"BSD-2", bsd2, []License{BSD2}},
		{"ISC", isc, []License{ISC}},
		{"0BSD", zeroBSD, []License{ZeroBSD}},
		{"Apache", apache, []License{Apache2}},
		// The MPL names the GNU licences as Secondary Licenses; that must not
		// read as a GPL text.
		{"MPL naming the GNU licences", mpl, []License{MPL2}},
		// Unlicense says "non-commercial" while granting commercial use.
		{"Unlicense", unlic, []License{Unlicense}},
		// OFL opens with MIT's words; it must not read as MIT too.
		{"OFL is not MIT", ofl, []License{OFL11}},
		{"two in one file", apache + "\n\n" + mitText, []License{Apache2, MIT}},
		{"curly quotes and wrapping", strings.ReplaceAll(mitText, " ", "\n  "), []License{MIT}},
	}
	for _, c := range ok {
		t.Run(c.name, func(t *testing.T) {
			got, err := Classify(c.text)
			if err != nil {
				t.Fatalf("Classify: %v", err)
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}

	refused := []struct{ name, text string }{
		{"GPL", "GNU GENERAL PUBLIC LICENSE\nVersion 3, 29 June 2007"},
		{"LGPL", "GNU LESSER GENERAL PUBLIC LICENSE Version 2.1"},
		{"AGPL", "GNU AFFERO GENERAL PUBLIC LICENSE Version 3"},
		{"MIT or GPL in one file", mitText + "\n\nAlternatively, the GNU General Public License version 2"},
		{"Commons Clause on MIT", mitText + "\n\n\"Commons Clause\" License Condition v1.0"},
		{"SSPL", "Server Side Public License VERSION 1"},
		{"BUSL", "Business Source License 1.1"},
		{"CC BY-NC", "Creative Commons Attribution-NonCommercial 4.0 International"},
		{"PolyForm", "PolyForm Noncommercial License 1.0.0"},
		{"unknown", "All rights reserved."},
		{"empty", ""},
	}
	for _, c := range refused {
		t.Run("refuses "+c.name, func(t *testing.T) {
			if got, err := Classify(c.text); err == nil {
				t.Fatalf("classified as %v, want an error", got)
			}
		})
	}
}

func TestFinish(t *testing.T) {
	saved := overrides
	t.Cleanup(func() { overrides = saved })
	overrides = fstest.MapFS{"overrides/ships-none.txt": {Data: []byte("Source: https://example.com/LICENSE\n\n" + mitText)}}

	t.Run("no licence file is refused", func(t *testing.T) {
		c := Component{Name: "nothing-here", Version: "1.0.0"}
		if err := finish(&c); err == nil {
			t.Fatal("a component without a licence file passed")
		}
	})
	t.Run("an override supplies the text of a package that ships none", func(t *testing.T) {
		c := Component{Name: "ships-none", Version: "1.0.0"}
		if err := finish(&c); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(c.Granted, []License{MIT}) || c.Supplied == "" {
			t.Fatalf("got %v supplied=%q", c.Granted, c.Supplied)
		}
		if !strings.Contains(c.Licenses[0].Text, "Source: https://example.com/LICENSE") {
			t.Fatal("the override does not name where its text came from")
		}
	})
	t.Run("an override is refused once the package ships its own licence", func(t *testing.T) {
		c := Component{Name: "ships-none", Version: "9.9.9", Licenses: []File{{Name: "LICENSE", Text: mitText}}}
		if err := finish(&c); err == nil {
			t.Fatal("a stale override was accepted")
		}
	})
	t.Run("a documentation licence is not a licence of the code", func(t *testing.T) {
		lic, notice := split([]File{{Name: "LICENSE.docs", Text: "Creative Commons"}, {Name: "NOTICE", Text: "n"}})
		if len(lic) != 0 || len(notice) != 1 {
			t.Fatalf("lic=%v notice=%v", lic, notice)
		}
	})
}

func TestMPLExhibitB(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The licence quotes the notice in its own text; that is not the notice
	// applied to anything.
	write("LICENSE", mpl+"\n\nExhibit B - \"Incompatible With Secondary Licenses\" Notice\n\n"+
		"This Source Code Form is \"Incompatible With Secondary Licenses\", as defined by the Mozilla Public License, v. 2.0.")
	write("a.go", "// This Source Code Form is subject to the terms of the Mozilla Public License, v. 2.0.\npackage a\n")
	c := Component{Name: "m", Version: "v1", Granted: []License{MPL2}}
	if err := mplCheck(&c, dir); err != nil {
		t.Fatalf("plain MPL-2.0 refused: %v", err)
	}

	write("b.go", "// This Source Code Form is \"Incompatible\n// With Secondary Licenses\", as defined by the Mozilla Public License, v. 2.0.\npackage a\n")
	if err := mplCheck(&c, dir); err == nil {
		t.Fatal("a file carrying Exhibit B was accepted")
	}
}

func TestWebComponents(t *testing.T) {
	manifest := func(pkgs ...webPackage) []byte {
		raw, err := json.Marshal(pkgs)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	pkg := func(name, text string) webPackage {
		p := webPackage{Dir: "node_modules/" + name, Name: name, Version: "1.0.0"}
		if text != "" {
			p.Files = append(p.Files, struct {
				Name string `json:"name"`
				Text string `json:"text"`
			}{"LICENSE", text})
		}
		return p
	}

	got, err := WebComponents(manifest(pkg("b", mitText), pkg("a", ofl)))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "a" || !slices.Equal(got[0].Granted, []License{OFL11}) {
		t.Fatalf("got %+v", got)
	}

	for name, m := range map[string][]byte{
		"no licence file":   manifest(pkg("bare", "")),
		"MPL in the bundle": manifest(pkg("m", mpl)),
		"GPL in the bundle": manifest(pkg("g", "GNU GENERAL PUBLIC LICENSE Version 3")),
		"empty manifest":    []byte("[]"),
	} {
		if _, err := WebComponents(m); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRenderPrintsSharedTextsOnce(t *testing.T) {
	cs := []Component{
		{Kind: "Go module", Name: "a", Version: "v1", Licenses: []File{{"LICENSE", apache}}, Granted: []License{Apache2}, Notices: []File{{"NOTICE", "Notice of a"}}},
		{Kind: "Go module", Name: "b", Version: "v2", Licenses: []File{{"LICENSE", apache + "\n"}}, Granted: []License{Apache2}},
		{Kind: "npm package", Name: "c", Version: "3", Licenses: []File{{"LICENSE", mitText}}, Granted: []License{MIT}},
	}
	out := Render(cs)
	if n := strings.Count(out, "Version 2.0, January 2004"); n != 1 {
		t.Fatalf("the shared Apache text appears %d times, want once", n)
	}
	for _, want := range []string{"Applies to: a v1, b v2", "Copyright (c) 2020 Someone", "==== NOTICE of a v1 ====", "Notice of a"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
}

// TestReleaseComponentsShippable is the gate on the real dependency graph: every
// module the two release binaries link, for the release platform, has a
// licence file this project recognises and may ship. A new dependency under an
// unknown or forbidden licence fails here, in `task test`, before anything is
// built from it. The web half is gated where its list exists, in the build
// (internal/thirdparty/cmd/notices).
func TestReleaseComponentsShippable(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command")
	}
	cs, err := GoComponents(context.Background(), GoOptions{
		GOOS: "linux", GOARCH: "arm64",
		Packages: []string{"./cmd/holzkube-managerd", "./cmd/holzkubectl"},
		Dir:      "../..",
	})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range cs {
		names = append(names, c.Name)
	}
	// Two that must be there, or the listing is listing something else.
	for _, want := range []string{"github.com/siderolabs/talos/pkg/machinery", "Go standard library and runtime"} {
		if !slices.Contains(names, want) {
			t.Errorf("%s is not among the %d components", want, len(cs))
		}
	}

	// A licence file below a module's root, beside code the binary links:
	// go-jose carries a fork of encoding/json with the Go Authors' BSD text
	// in its own folder. Reading only the module root misses it. (This was
	// kube-openapi's go-json-experiment until a newer kube-openapi dropped it.)
	const nestedModule = "github.com/go-jose/go-jose/v4"
	const nestedFile = "json/LICENSE"
	found := false
	for _, c := range cs {
		if c.Name != nestedModule {
			continue
		}
		for _, f := range c.Licenses {
			if f.Name == nestedFile {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("%s: %s is not among its licence files; a nested licence beside linked code must be collected", nestedModule, nestedFile)
	}
}

// TestNotLinkedIntoTheBinaries holds what the exemptions of this package in
// internal/processguard_test.go and internal/store/fsstore/permissions_test.go
// rest on: it is a build tool, and neither release binary contains it.
func TestNotLinkedIntoTheBinaries(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command")
	}
	for _, main := range []string{"./cmd/holzkube-managerd", "./cmd/holzkubectl"} {
		raw, err := goCmd(context.Background(), GoOptions{GOOS: "linux", GOARCH: "arm64", Dir: "../.."}, "list", "-deps", main)
		if err != nil {
			t.Fatal(err)
		}
		deps := strings.Fields(string(raw))
		if len(deps) < 50 {
			t.Fatalf("%s: only %d packages listed; this is not reading the dependency list", main, len(deps))
		}
		for _, d := range deps {
			if strings.HasPrefix(d, "github.com/holzcloud/holzkube-manager/internal/thirdparty") {
				t.Errorf("%s links %s; the build tool's exemptions from the process and file guards no longer hold", main, d)
			}
		}
	}
}
