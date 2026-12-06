// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package publicrepo

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The project is planned in a private repository. Until 2026-12-04 the source
// pointed into it everywhere -- "ledger 137", "(D-06)", "13-REVIEW-3 WR-02",
// ".planning/WINDOWS.md" -- and a public reader met hundreds of references to
// documents nobody outside can open. They were rewritten so each sentence says
// its reason itself. This test keeps it that way, in the tree and in every
// commit message: a reason goes into the code in words, its identifier stays
// in the planning.
//
// This file names the patterns and is the one file the tree scan skips.
const planningGuardFile = "internal/publicrepo/planning_test.go"

var planningRefs = []struct {
	what string
	re   *regexp.Regexp
}{
	{"a path into the planning checkout", regexp.MustCompile(`\.` + `planning/`)},
	{"a ledger entry", regexp.MustCompile(`(?i)\b` + `ledger(?: entry| entries)? \d`)},
	{"a review, plan or UI document ID", regexp.MustCompile(`\b\d{2}-(?:` + `REVIEW|UI-SPEC|UI-REVIEW|SECURITY|CONTEXT|UAT|VERIFICATION)\b`)},
	{"a decision ID", regexp.MustCompile(`\b` + `D-\d{2}\b`)},
	{"a requirement ID", regexp.MustCompile(`\b(?:` + `UPG|PROV|INV|FACT|OPS|TRANS|JOB|HMON|HACT|CFG|FOUND|VERS|MOB|STREAM|DRIFT|DRAIN|V2-[A-Z]+)-\d{2}\b`)},
	{"a project-plan phase", regexp.MustCompile(`\b[Pp]` + `hase \d+\b`)},
	{"a planning document", regexp.MustCompile(`\b(?:` + `HANDOVER|PITFALLS|ROADMAP|UI-SPEC)\b|\b(?:PROJECT|STATE|REQUIREMENTS|MILESTONES?|WINDOWS|STACK|RESEARCH|ARCHITECTURE|PATTERNS)` + `\.md\b`)},
}

// planningRef names the first planning reference in line, or "".
func planningRef(line string) string {
	for _, p := range planningRefs {
		if p.re.MatchString(line) {
			return p.what
		}
	}
	return ""
}

func TestThePlanningPatternsFindWhatTheyAreFor(t *testing.T) {
	hits := []string{
		"see ." + "planning/WINDOWS.md",
		"recorded as led" + "ger 137",
		"(13-" + "REVIEW-3 WR-02)",
		"the marking (" + "D-06)",
		"as INV" + "-08 requires",
		"Phase" + " 13 adds it",
		"PITFALLS" + " P11",
		"RESEARCH" + ".md says",
	}
	for _, h := range hits {
		if planningRef(h) == "" {
			t.Errorf("%q is not recognised as a planning reference", h)
		}
	}
	misses := []string{
		"the pod phase is Running",
		"released 2026-10-15, retried for 30-60 s",
		"SHA-256 over UTF-8",
		"github.com/holzcloud/holzkube-manager",
	}
	for _, m := range misses {
		if w := planningRef(m); w != "" {
			t.Errorf("%q is taken for %s", m, w)
		}
	}
}

func TestNoPlanningReferenceIsInTheTree(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	listed, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	checked := 0
	for _, name := range strings.Split(string(listed), "\x00") {
		if name == "" || name == planningGuardFile || name == "go.sum" || strings.HasSuffix(name, "package-lock.json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		checked++
		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for n := 1; scanner.Scan(); n++ {
			if what := planningRef(scanner.Text()); what != "" {
				t.Errorf("%s:%d points into the private planning (%s); say the reason in words instead", name, n, what)
			}
		}
	}
	if checked < 100 {
		t.Fatalf("checked only %d files; the walk is not seeing the repository", checked)
	}
}

func TestNoPlanningReferenceIsInACommitMessage(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("git", "-C", root, "log", "--all", "--format=@@COMMIT %h%n%B").Output()
	if err != nil {
		t.Fatalf("git log: %v", err)
	}
	commit := ""
	for _, line := range strings.Split(string(out), "\n") {
		if after, ok := strings.CutPrefix(line, "@@COMMIT "); ok {
			commit = after
			continue
		}
		if what := planningRef(line); what != "" {
			t.Errorf("commit %s: its message points into the private planning (%s)", commit, what)
		}
	}
}
