// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package updatestatus

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// curlRecorder stands in front of the curl stub: it writes down what is on the
// command line, which every user of the host can read while curl runs, and
// what arrives on standard input when the script asks curl to read headers
// from there.
const curlRecorder = `#!/usr/bin/env bash
printf '%s\n' "$*" >> "$HKM_STUB_FIXTURES/curl-argv"
for a in "$@"; do
  [[ $a == @- ]] && cat >> "$HKM_STUB_FIXTURES/curl-stdin"
done
exec "$(dirname "$0")/curl-stub" "$@"
`

func TestUpdateScriptKeepsTheTokenOffTheCommandLine(t *testing.T) {
	t.Parallel()
	requireUserNamespace(t)

	const token = "github_pat_test_not_a_real_token"
	e := newScriptEnv(t, fakeInstalled, true)
	e.write(filepath.Join(e.dir, "etc", "github-token"), token+"\n", 0o600)
	e.write(filepath.Join(e.stubs, "curl-stub"), curlStub, 0o755)
	e.write(filepath.Join(e.stubs, "curl"), curlRecorder, 0o755)
	if rc := e.run(true); rc != 0 {
		t.Fatalf("exit = %d, want 0", rc)
	}
	e.wantStatus(OutcomeUpdated, ptr(fakeRelease), ptr(fakeRelease))

	argv, err := os.ReadFile(filepath.Join(e.dir, "fixtures", "curl-argv"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(argv), token) {
		t.Errorf("the token is on curl's command line:\n%s", argv)
	}
	// The release list, the archive, checksums.txt and its signature each
	// still authenticate; the daemon's health check is never handed the token.
	stdin, err := os.ReadFile(filepath.Join(e.dir, "fixtures", "curl-stdin"))
	if err != nil {
		t.Fatalf("curl was given no header on standard input: %v", err)
	}
	github := 0
	for _, line := range strings.Split(string(argv), "\n") {
		switch {
		case strings.Contains(line, "api.github.com"):
			github++
			if !strings.Contains(line, "@-") {
				t.Errorf("a request to GitHub reads no header from standard input: %s", line)
			}
		case strings.Contains(line, testHealthURL) && strings.Contains(line, "@-"):
			t.Errorf("the health check is handed the token: %s", line)
		}
	}
	if got := strings.Count(string(stdin), "Authorization: Bearer "+token+"\n"); got != 4 || github != 4 {
		t.Errorf("%d requests to GitHub, %d of them with the token; want 4 and 4", github, got)
	}
}
