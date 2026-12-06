// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

// Package thirdparty builds THIRD_PARTY_NOTICES.txt, the notices of every
// third-party component the release binaries contain, and refuses to build it
// when a component's licence is unknown or not one this project may ship.
//
// holzkube-manager is AGPL-3.0-only, and the licences of what it compiles in --
// MIT, BSD, ISC, Apache-2.0, MPL-2.0 for the Go modules; the same plus 0BSD,
// Unlicense and OFL-1.1 for the web bundle -- all ask one thing of a binary
// distribution: that the copyright notice and the licence text, and for
// Apache-2.0 the NOTICE file, travel with it. Before 2026-11-30 the archives
// carried LICENSE and nothing else, and the minifier strips every licence
// comment from the bundle, so every release fell short of that.
//
// The classification reads the licence text, never package metadata: a
// package.json "license" field or a go.mod says nothing a court would read, and
// the text is what is reproduced. A text this file does not recognise is an
// error rather than a guess, which is the point: something that is not provably
// fine does not ship.
package thirdparty

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// License is an SPDX identifier of a licence this project may ship.
type License string

// The licences a component of the release may carry. Each is compatible with
// AGPL-3.0-only for the use made of it here: compiled in (Go), bundled
// (JavaScript, CSS) or embedded as a file (fonts).
const (
	MIT       License = "MIT"
	BSD2      License = "BSD-2-Clause"
	BSD3      License = "BSD-3-Clause"
	ISC       License = "ISC"
	ZeroBSD   License = "0BSD"
	Apache2   License = "Apache-2.0"
	MPL2      License = "MPL-2.0"
	Unlicense License = "Unlicense"
	OFL11     License = "OFL-1.1"
)

// forbidden are phrases of licences that may not be compiled into an
// AGPL-3.0-only program, or not be shipped at all. A text that carries one is
// refused even when it also carries a permitted licence: "MIT OR GPL-2.0" in one
// file is a decision for a person, not for a substring match.
//
// The GNU family is checked separately, because the MPL-2.0 text itself names
// the GNU licences as its "Secondary Licenses".
var forbidden = []string{
	"commons clause",
	"server side public license",
	"business source license",
	"polyform",
	"elastic license",
	"attribution-noncommercial",
	"for non-commercial purposes only",
	"noncommercial use only",
	"non-commercial use only",
}

var gnu = []string{
	"gnu general public license",
	"gnu lesser general public license",
	"gnu library general public license",
	"gnu affero general public license",
}

var space = regexp.MustCompile(`\s+`)

func normalize(text string) string {
	r := strings.NewReplacer("“", `"`, "”", `"`, "‘", "'", "’", "'", " ", " ")
	return space.ReplaceAllString(strings.ToLower(r.Replace(text)), " ")
}

// Classify names the licences a licence file's text grants, or fails.
//
// It fails on a text that grants nothing it recognises, and on a text that
// names a licence this project may not ship. Several results mean the file
// carries several licences, all of which apply (yaml's LICENSE is Apache-2.0
// and MIT, for parts of the code each).
func Classify(text string) ([]License, error) {
	t := normalize(text)

	for _, f := range forbidden {
		if strings.Contains(t, f) {
			return nil, fmt.Errorf("the text names %q, which may not ship in this project", f)
		}
	}

	var out []License
	mpl := strings.Contains(t, "mozilla public license") && strings.Contains(t, "version 2.0")
	if mpl {
		out = append(out, MPL2)
	} else {
		for _, g := range gnu {
			if strings.Contains(t, g) {
				return nil, fmt.Errorf("the text is %s, which may not be compiled into this program", g)
			}
		}
	}

	if strings.Contains(t, "apache license") && strings.Contains(t, "version 2.0") {
		out = append(out, Apache2)
	}
	// "of this software", because OFL-1.1 opens with the same words and goes on
	// "of the Font Software": without it every font reads as MIT as well.
	if strings.Contains(t, "permission is hereby granted, free of charge, to any person obtaining a copy of this software") {
		out = append(out, MIT)
	}
	if strings.Contains(t, "redistribution and use in source and binary forms") {
		if strings.Contains(t, "neither the name") || strings.Contains(t, "endorse or promote") {
			out = append(out, BSD3)
		} else {
			out = append(out, BSD2)
		}
	}
	if strings.Contains(t, "permission to use, copy, modify, and/or distribute this software for any purpose") ||
		strings.Contains(t, "permission to use, copy, modify, and distribute this software for any purpose") {
		if strings.Contains(t, "provided that the above copyright notice") {
			out = append(out, ISC)
		} else {
			out = append(out, ZeroBSD)
		}
	}
	if strings.Contains(t, "this is free and unencumbered software released into the public domain") {
		out = append(out, Unlicense)
	}
	if strings.Contains(t, "sil open font license") && strings.Contains(t, "version 1.1") {
		out = append(out, OFL11)
	}

	if len(out) == 0 {
		return nil, fmt.Errorf("the text is no licence this project recognises")
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// mplIncompatible is the notice of MPL-2.0 Exhibit B. A file that carries it
// may not be combined with a GNU-licensed work, which is exactly what this
// program is; the licence text itself only quotes it, so the licence file is
// never searched for it, only the sources.
const mplIncompatible = "this source code form is \"incompatible with secondary licenses\""

// commentMarker is what starts a comment line in the languages a module
// carries. A header wrapped over two comment lines puts one in the middle of
// the phrase, which would otherwise hide it.
var commentMarker = regexp.MustCompile(`(?m)^[ \t]*(//+|#+|/?\*+/?|--|;+)`)

// MPLIncompatible reports whether a source file carries the Exhibit B notice.
func MPLIncompatible(text string) bool {
	return strings.Contains(normalize(commentMarker.ReplaceAllString(text, " ")), mplIncompatible)
}
