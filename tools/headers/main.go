// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

// Command headers puts the copyright header into every file that can carry one.
//
//	go run ./tools/headers          # add what is missing
//	go run ./tools/headers -check   # name what is missing and exit 1
//
// A file that cannot carry a comment, or must not (third-party files, byte
// fixtures, texts that are shown to visitors), is listed in exempt and covered
// by REUSE.toml instead. A kind of file this command does not know is an error,
// so that a new one is decided and not skipped.
//
// The files that carry the name and the mark are listed in brandFiles and get
// their own licence; the command writes and checks that too.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strings"
)

const (
	own = "2026 holzcloud.ch"
	// Both tags are split so that a license scanner does not read these lines
	// as declarations.
	copyrightTag = "SPDX-File" + "CopyrightText:"
	licenceTag   = "SPDX-License-" + "Identifier:"

	agpl = "AGPL-3.0-only"
	// brandOnly is a file that is nothing but name and mark.
	brandOnly = "LicenseRef-holzcloud-Brand"
	// brandMixed is AGPL code or a screenshot with the mark inside it.
	brandMixed = agpl + " AND " + brandOnly
)

// brandFiles is the one place that says which files carry the name and the mark.
// TRADEMARKS.md (what a fork replaces) and REUSE.toml (the files that carry no
// header) have to follow it; the tests beside this file hold them to it.
var brandFiles = map[string]string{
	"docs/brand/holzkube-mark.svg":    brandOnly,
	"docs/brand/banner.png":           brandMixed,
	"docs/brand/social.png":           brandOnly,
	"web/public/favicon.svg":          brandOnly,
	"web/public/apple-touch-icon.png": brandOnly,
	"web/public/icon-192.png":         brandOnly,
	"web/public/icon-512.png":         brandOnly,

	// The banner and these screenshots show the interface with the mark in it.
	"docs/screenshots/clusters.png":      brandMixed,
	"docs/screenshots/dashboard.png":     brandMixed,
	"docs/screenshots/node-hardware.png": brandMixed,
	"docs/screenshots/showcase.png":      brandMixed,
}

// shadcn reports whether a file started as output of the shadcn/ui registry,
// whose MIT notice (web/src/components/ui/LICENSE.md) travels with it.
func shadcn(p string) bool {
	if p == "web/src/lib/utils.ts" || p == "web/src/components/ui/LICENSE.md" {
		return true
	}
	return path.Dir(p) == "web/src/components/ui" && path.Ext(p) == ".tsx" &&
		!strings.HasSuffix(p, ".test.tsx")
}

// goyaml is the file that carries code transcribed from gopkg.in/yaml.v3; the
// file itself says which parts.
const goyaml = "internal/imagefactory/schematicid.go"

// expression is the licence a file's header has to name.
func expression(p string) string {
	if e, listed := brandFiles[p]; listed {
		return e
	}
	switch {
	case p == goyaml:
		return agpl + " AND Apache-2.0 AND MIT"
	case shadcn(p):
		return agpl + " AND MIT"
	case p == "CODE_OF_CONDUCT.md":
		return "CC-BY-4.0"
	}
	return agpl
}

// holders are the copyright lines of a file.
func holders(p string) []string {
	switch {
	case p == goyaml:
		return []string{"2011-2019 Canonical Ltd", "2006-2010 Kirill Simonov", own}
	case shadcn(p):
		return []string{"2023 shadcn", own}
	case p == "CODE_OF_CONDUCT.md":
		return []string{"Contributor Covenant contributors (https://www.contributor-covenant.org)", own}
	}
	return []string{own}
}

// exempt reports whether a file is covered by REUSE.toml instead of a header.
func exempt(p string) bool {
	base := path.Base(p)
	switch path.Ext(base) {
	case ".json", ".sum", ".png", ".txt":
		return true
	}
	switch {
	// Plain text with no comment form, licence texts, and byte fixtures.
	case base == "LICENSE", base == ".gitkeep", p == "NOTICE", p == "REUSE.toml",
		strings.HasPrefix(p, "LICENSES/"),
		strings.Contains("/"+p, "/testdata/") && path.Ext(base) != ".go":
		return true
	}
	return false
}

// header returns the header for a file, or false for an unknown kind.
func header(p, content, expr string) (string, bool) {
	var lines []string
	for _, h := range holders(p) {
		lines = append(lines, copyrightTag+" "+h)
	}
	lines = append(lines, licenceTag+" "+expr)
	line := func(mark string) string { return mark + " " + strings.Join(lines, "\n"+mark+" ") + "\n" }
	block := func(open, end string) string { return open + "\n" + strings.Join(lines, "\n") + "\n" + end + "\n" }
	base := path.Base(p)
	switch path.Ext(base) {
	case ".go", ".mod", ".ts", ".tsx", ".mjs":
		return line("//") + "\n", true
	case ".sql":
		return line("--") + "\n", true
	case ".css":
		return block("/*", "*/"), true
	case ".html":
		// A Go template comment leaves nothing in the page that is served.
		if strings.Contains(content, "{{") {
			return block("{{/*", "*/ -}}"), true
		}
		return block("<!--", "-->"), true
	case ".md", ".svg":
		return block("<!--", "-->"), true
	case ".yml", ".yaml", ".sh", ".py", ".toml", ".service", ".timer", ".conf", ".example", ".gitignore", ".dockerignore", ".path":
		return line("#"), true
	}
	if strings.HasPrefix(base, "Dockerfile") {
		return line("#"), true
	}
	return "", false
}

// insert puts the header at the top, but after a line that has to stay first.
func insert(content, h string) string {
	for _, first := range []string{"#!", "# syntax=", "<?xml", "<!doctype", "<!DOCTYPE", "---\n"} {
		if !strings.HasPrefix(content, first) {
			continue
		}
		end := strings.Index(content, "\n")
		if first == "---\n" {
			// Front matter ends at the second marker.
			end = strings.Index(content[4:], "\n---\n") + 8
		}
		if end >= 0 {
			return content[:end+1] + h + content[end+1:]
		}
	}
	return h + content
}

// has reports whether both lines stand near the top.
func has(content string) bool {
	head := content[:min(len(content), 1500)]
	return strings.Contains(head, copyrightTag) && strings.Contains(head, licenceTag)
}

// licenceSpan finds the expression of the first licence line near the top.
func licenceSpan(content string) (start, end int) {
	head := content[:min(len(content), 1500)]
	i := strings.Index(head, licenceTag)
	if i < 0 {
		return 0, 0
	}
	start = i + len(licenceTag)
	rest := content[start:]
	if n := strings.IndexByte(rest, '\n'); n >= 0 {
		rest = rest[:n]
	}
	// A header written as one line closes its comment behind the expression.
	for _, closer := range []string{"-->", "*/"} {
		rest, _, _ = strings.Cut(rest, closer)
	}
	start += len(rest) - len(strings.TrimLeft(rest, " \t"))
	return start, start + len(strings.TrimSpace(rest))
}

// review returns the content a file should have and what is wrong with the one
// it has. finding is empty for a file that is in order; content comes back
// unchanged where the command cannot put it right itself.
func review(p, content string) (fixed, finding string) {
	_, listed := brandFiles[p]
	want := expression(p)
	if has(content) {
		start, end := licenceSpan(content)
		switch got := content[start:end]; {
		case listed && got != want:
			return content[:start] + want + content[end:], "licence should be " + want
		case !listed && strings.Contains(got, brandOnly):
			return content, "carries " + brandOnly + " and is not listed in brandFiles"
		}
		return content, ""
	}
	h, ok := header(p, content, want)
	if !ok {
		return content, "unknown kind of file, decide it in tools/headers"
	}
	return insert(content, h), "no copyright header"
}

func main() {
	check := flag.Bool("check", false, "report missing or wrong headers without writing")
	flag.Parse()

	out, err := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "git ls-files:", err)
		os.Exit(1)
	}
	failed := 0
	for _, p := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() || exempt(p) {
			continue
		}
		raw, err := os.ReadFile(p) //nolint:gosec // the paths are the files git lists in this checkout
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fixed, finding := review(p, string(raw))
		switch {
		case finding == "":
		case *check || fixed == string(raw):
			fmt.Printf("%s: %s\n", p, finding)
			failed++
		default:
			if err := os.WriteFile(p, []byte(fixed), info.Mode().Perm()); err != nil { //nolint:gosec // the same paths, rewritten in place
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
	}
	if failed > 0 {
		os.Exit(1)
	}
}
