// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInsertKeepsTheFirstLine(t *testing.T) {
	for _, first := range []string{"#!/bin/sh\n", "# syntax=docker/dockerfile:1\n", "<!doctype html>\n", "---\nname: x\n---\n"} {
		got := insert(first+"rest\n", "H\n")
		if got != first+"H\nrest\n" {
			t.Errorf("insert(%q) = %q", first, got)
		}
	}
}

func TestAHeaderIsRecognised(t *testing.T) {
	for _, p := range []string{"a.go", "a.ts", "a.tsx", "a.sql", "a.css", "a.html", "a.md", "a.yml", "Dockerfile"} {
		h, ok := header(p, "", agpl)
		if !ok || !has(h) || strings.TrimSpace(h) == "" {
			t.Errorf("%s: header %q, ok %v", p, h, ok)
		}
	}
	if _, ok := header("a.unknown", "", agpl); ok {
		t.Error("an unknown kind got a header")
	}
}

func TestPlainTextFilesAreExempt(t *testing.T) {
	for _, p := range []string{"LICENSE", "NOTICE"} {
		if !exempt(p) {
			t.Errorf("%s: not exempt, and it has no comment form for a header", p)
		}
	}
}

const root = "../.."

// tag is split like in main.go, so that no scanner reads these lines.
const tag = "SPDX-License-" + "Identifier: "

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestEveryBrandFileExists(t *testing.T) {
	if len(brandFiles) == 0 {
		t.Fatal("brandFiles is empty")
	}
	for p, expr := range brandFiles {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(p))); err != nil {
			t.Errorf("%s is listed in brandFiles and is not there: %v", p, err)
		}
		if expr != brandOnly && expr != brandMixed {
			t.Errorf("%s: unknown expression %q", p, expr)
		}
	}
}

// A copy of the mark that nobody listed would be published under the AGPL and
// missed by whoever replaces the files in a fork.
func TestEveryCopyOfTheMarkIsListed(t *testing.T) {
	// Put together so that this file does not find itself.
	outline := "M100 52 " + "L146 75"
	out, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	found := 0
	for _, p := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p)))
		if err != nil || !strings.Contains(string(b), outline) {
			continue
		}
		found++
		if _, ok := brandFiles[p]; !ok {
			t.Errorf("%s draws the mark and is not listed in brandFiles", p)
		}
	}
	if found == 0 {
		t.Error("the outline of the mark was found nowhere, so this test checks nothing")
	}
}

func TestREUSEFollowsTheList(t *testing.T) {
	blocks := strings.Split(read(t, "REUSE.toml"), "[[annotations]]")
	for p, expr := range brandFiles {
		covered := false
		// Later entries win, so the last block naming the file decides.
		for _, block := range blocks {
			if strings.Contains(block, `"`+p+`"`) {
				covered = strings.Contains(block, `SPDX-License-Identifier = "`+expr+`"`) &&
					strings.Contains(block, `precedence = "override"`)
			}
		}
		if !covered {
			t.Errorf("REUSE.toml does not give %s the licence %q by its literal path", p, expr)
		}
	}
	read(t, "LICENSES/"+brandOnly+".txt")
}

func TestAListedFileGetsItsLicence(t *testing.T) {
	const p = "docs/brand/holzkube-mark.svg"
	before := "<!--\n" + copyrightTag + " " + own + "\n" + tag + "AGPL-3.0-only\n-->\n<svg>AGPL-3.0-only</svg>\n"
	fixed, finding := review(p, before)
	if want := strings.Replace(before, tag+"AGPL-3.0-only", tag+brandOnly, 1); fixed != want {
		t.Errorf("fixed = %q, want %q", fixed, want)
	}
	if finding != "licence should be "+brandOnly {
		t.Errorf("finding = %q", finding)
	}
	if again, finding := review(p, fixed); again != fixed || finding != "" {
		t.Errorf("a correct file changed: %q, finding %q", again, finding)
	}
	// Without a header it gets one that carries its expression.
	fixed, finding = review(p, "<svg/>\n")
	if !strings.Contains(fixed, tag+brandOnly+"\n") || finding != "no copyright header" {
		t.Errorf("fixed = %q, finding = %q", fixed, finding)
	}
}

func TestAnUnlistedFileMayNotCarryTheBrandLicence(t *testing.T) {
	before := "// " + copyrightTag + " " + own + "\n// " + tag + brandMixed + "\n"
	fixed, finding := review("some/file.go", before)
	if fixed != before || !strings.Contains(finding, "not listed in brandFiles") {
		t.Errorf("fixed = %q, finding = %q", fixed, finding)
	}
}

// TRADEMARKS.md is where a fork reads what to replace; a file missing from it
// would stay in the fork.
func TestTRADEMARKSListsEveryBrandFile(t *testing.T) {
	doc := read(t, "TRADEMARKS.md")
	for p := range brandFiles {
		if !strings.Contains(doc, "`"+p+"`") {
			t.Errorf("TRADEMARKS.md does not list %s", p)
		}
	}
}
