// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package updatestatus

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The signature on checksums.txt says that the release key signed these files,
// not for which release. Whoever can write to a release can therefore offer the
// files of an older, genuine one under a higher tag; the archive's name and the
// version the binary answers are what tie it to the tag.
func TestUpdateScriptBindsTheArchiveToTheReleaseNumber(t *testing.T) {
	t.Parallel()
	requireUserNamespace(t)

	const offered, old = "0.3.0", "0.0.9"

	wantRefused := func(t *testing.T, e *scriptEnv) {
		t.Helper()
		if rc := e.run(true); rc != 1 {
			t.Fatalf("exit = %d, want 1", rc)
		}
		if got := e.binVersion(); got != "holzkube-managerd "+fakeInstalled {
			t.Errorf("installed binary answers %q: an old release was installed as %s", got, offered)
		}
		if got := e.status().Outcome; got != OutcomeFailed {
			t.Errorf("outcome = %q, want %q", got, OutcomeFailed)
		}
	}

	t.Run("an old release's files under a newer tag", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.setRelease(fakeDaemon(old), true)
		e.write(filepath.Join(e.dir, "fixtures", "releases.json"), `[{"tag_name":"v`+offered+`","draft":false,"assets":[`+
			`{"id":11,"name":"holzkube-manager_`+old+`_linux_arm64.tar.gz"},`+
			`{"id":12,"name":"holzkube-manager_`+old+`_linux_amd64.tar.gz"},`+
			`{"id":13,"name":"checksums.txt"},{"id":14,"name":"checksums.txt.sig"}]}]`, 0o644)
		// The old release's own checksums.txt, with its genuine signature.
		archive, err := os.ReadFile(filepath.Join(e.dir, "fixtures", "archive.tar.gz"))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(archive)
		var lines strings.Builder
		for _, arch := range []string{"arm64", "amd64"} {
			lines.WriteString(hex.EncodeToString(sum[:]) + "  holzkube-manager_" + old + "_linux_" + arch + ".tar.gz\n")
		}
		e.write(filepath.Join(e.dir, "fixtures", "checksums.txt"), lines.String(), 0o644)
		e.sign()
		e.recordCalls()
		wantRefused(t, e)
		if e.countCalls("curl-urls", "/releases/assets/") != 0 {
			t.Errorf("the run downloaded an archive of another release")
		}
	})

	t.Run("a binary of another version under the right name", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.setRelease(fakeDaemon(old), true)
		e.setReleases("v" + offered)
		wantRefused(t, e)
	})
}
