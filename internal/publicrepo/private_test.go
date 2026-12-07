// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package publicrepo

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// The other two tests read what files say. These read which files there are and
// which history they hang from: a private file with harmless words in it, or an
// older history merged back in, passes every text pattern.

// privatePath matches the files that belong to a maintainer's own checkout and
// never to the repository, at any depth.
var privatePath = regexp.MustCompile(`(^|/)(\.planning|\.gsd|\.claude)(/|$)|(^|/)(CLAUDE|CLAUDE\.local)\.md$`)

// firstCommit is the one commit this repository starts from. A second commit
// without a parent means history from somewhere else was brought in.
const firstCommit = "d25642e"

// everyRef is all branches and tags. The stash is left out: `git stash -u`
// keeps untracked files in a commit without a parent, and it is never pushed.
var everyRef = []string{"--exclude=refs/stash", "--all"}

func git(t *testing.T, args ...string) []string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", "../..", "-c", "core.quotePath=false"}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return strings.Fields(strings.ReplaceAll(string(out), " ", "\x01"))
}

func TestThePrivatePathPatternFindsWhatItIsFor(t *testing.T) {
	for _, p := range []string{"CLAUDE.md", "web/CLAUDE.md", ".claude/settings.json", ".gsd/x", "." + "planning/x"} {
		if !privatePath.MatchString(p) {
			t.Errorf("%q is not recognised as private", p)
		}
	}
	for _, p := range []string{"docs/guide.md", "internal/upgrade/plan.go", ".github/CODEOWNERS", "docs/claude.md.txt"} {
		if privatePath.MatchString(p) {
			t.Errorf("%q is taken for a private file", p)
		}
	}
}

func TestNoPrivateFileIsInTheTreeOrTheHistory(t *testing.T) {
	for _, p := range git(t, "ls-files") {
		if privatePath.MatchString(p) {
			t.Errorf("%s is tracked; it belongs to a local checkout only", p)
		}
	}
	log := append([]string{"log", "-m", "--name-only", "--no-renames", "--format="}, everyRef...)
	seen := map[string]bool{}
	for _, p := range git(t, log...) {
		if privatePath.MatchString(p) && !seen[p] {
			seen[p] = true
			t.Errorf("%s is in a commit; rewrite that commit before it is pushed", p)
		}
	}
}

func TestTheHistoryHasOneStart(t *testing.T) {
	if git(t, "rev-parse", "--is-shallow-repository")[0] == "true" {
		// A shallow clone has only the newest commits, so nothing here and
		// nothing in the history scans beside it would mean anything.
		if os.Getenv("CI") != "" {
			t.Fatal("shallow clone in CI: the checkout step needs fetch-depth: 0")
		}
		t.Skip("shallow clone: the history cannot be checked")
	}
	log := append([]string{"log", "--max-parents=0", "--format=%H"}, everyRef...)
	for _, root := range git(t, log...) {
		if !strings.HasPrefix(root, firstCommit) {
			t.Errorf("commit %.12s has no parent and is not the first commit of this repository; "+
				"history from elsewhere was brought in", root)
		}
	}
}
