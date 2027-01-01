// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package publicrepo

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A value is public wherever git carries it, not only in files and commit
// messages: the author and committer of a commit, and the message and tagger
// of an annotated tag, are all pushed with it. Each case plants a value in one
// of them, in a repository of its own, and asks the history scan to find it.
func TestTheHistoryScanReadsWhatGitCarries(t *testing.T) {
	t.Parallel()
	const planted = "planted@example.com"
	banned := map[string]bool{hashOf(planted): true}

	identity := []string{
		"GIT_AUTHOR_NAME=Author", "GIT_AUTHOR_EMAIL=author@example.org",
		"GIT_COMMITTER_NAME=Committer", "GIT_COMMITTER_EMAIL=committer@example.org",
	}
	for name, tc := range map[string]struct {
		commitEnv []string
		tagEnv    []string
		tagNote   string
	}{
		"author mail":    {commitEnv: []string{"GIT_AUTHOR_EMAIL=" + planted}},
		"author name":    {commitEnv: []string{"GIT_AUTHOR_NAME=" + planted}},
		"committer mail": {commitEnv: []string{"GIT_COMMITTER_EMAIL=" + planted}},
		"committer name": {commitEnv: []string{"GIT_COMMITTER_NAME=" + planted}},
		"tag message":    {tagNote: "cut by " + planted},
		"tagger mail":    {tagEnv: []string{"GIT_COMMITTER_EMAIL=" + planted}, tagNote: "a release"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			run := func(env []string, args ...string) {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
				cmd.Env = append(append(os.Environ(),
					"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
					"GIT_DIR="+filepath.Join(dir, ".git"), "GIT_WORK_TREE="+dir), append(identity, env...)...)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			run(nil, "init", "-q")
			run(tc.commitEnv, "commit", "-q", "--allow-empty", "-m", "a change")
			if tc.tagNote != "" {
				run(tc.tagEnv, "tag", "-a", "v1.0.0", "-m", tc.tagNote)
			}

			findings, _, err := scanHistory(dir, banned)
			if err != nil {
				t.Fatal(err)
			}
			if len(findings) == 0 {
				t.Errorf("a value in the %s was not found", name)
			}
		})
	}
}
