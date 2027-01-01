// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

// Package tools holds no code. Its test runs tools/release-local.sh against a
// repository, a signing key and stub tools of its own.
package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

const passphrase = "throwaway-passphrase"

// release is one prepared run of the release script: a checkout with a copy of
// it, an origin to push the tag to, and stubs for everything that builds or
// publishes. The signing key is made here and thrown away with the directory;
// HOME points there too, so the maintainer's own key is not within reach.
type release struct {
	t    *testing.T
	dir  string
	repo string
	key  string
	env  []string
}

func newRelease(t *testing.T, keyPassphrase string) *release {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a bash script")
	}
	var path []string
	for _, tool := range []string{"bash", "git", "python3", "ssh-keygen", "ssh-agent", "ssh-add"} {
		found, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s is not installed here", tool)
		}
		path = append(path, filepath.Dir(found))
	}

	dir := t.TempDir()
	r := &release{t: t, dir: dir, repo: filepath.Join(dir, "repo"), key: filepath.Join(dir, "release-key")}
	stubs := filepath.Join(dir, "stubs")
	r.env = []string{
		"PATH=" + stubs + ":" + strings.Join(path, ":") + ":/usr/bin:/bin",
		"HOME=" + dir,
		"LC_ALL=C",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Author", "GIT_AUTHOR_EMAIL=author@example.org",
		"GIT_COMMITTER_NAME=Committer", "GIT_COMMITTER_EMAIL=committer@example.org",
		"HKM_RELEASE_KEY=" + r.key,
		"HKM_RELEASE_LOGS=" + filepath.Join(dir, "logs"),
		"HKM_REPO=example/example",
		"STUB_LOG=" + filepath.Join(dir, "stub-calls"),
	}

	r.run("ssh-keygen", "-q", "-t", "ed25519", "-N", keyPassphrase, "-C", "test", "-f", r.key)
	pub := strings.Fields(r.read(r.key + ".pub"))

	script, err := os.ReadFile("release-local.sh")
	if err != nil {
		t.Fatal(err)
	}
	r.write(filepath.Join(r.repo, "tools", "release-local.sh"), string(script), 0o755)
	r.write(filepath.Join(r.repo, "deploy", "holzkube-manager-update.sh"),
		"RELEASE_SIGNER_KEY='"+pub[0]+" "+pub[1]+"'\n", 0o644)
	r.write(filepath.Join(r.repo, "internal", "changelog", "changelog.json"), `[{"version":"v0.0.1"}]`, 0o644)
	r.write(filepath.Join(r.repo, ".github", "release-notes.py"), "print('notes')\n", 0o644)
	r.write(filepath.Join(r.repo, ".github", "verify-release.py"), "", 0o644)
	r.write(filepath.Join(r.repo, ".gitignore"), "dist/\n", 0o644)

	record := "#!/bin/sh\necho \"${0##*/} $*\" >> \"$STUB_LOG\"\n"
	for _, name := range []string{"task", "gh", "syft", "npm"} {
		r.write(filepath.Join(stubs, name), record, 0o755)
	}
	r.write(filepath.Join(stubs, "goreleaser"), record+
		"mkdir -p dist && echo sum > dist/checksums.txt && touch dist/a.tar.gz dist/a.sbom.json\n", 0o755)

	origin := filepath.Join(dir, "origin.git")
	r.run("git", "init", "-q", "--bare", origin)
	r.run("git", "init", "-q", r.repo)
	r.run("git", "-C", r.repo, "checkout", "-q", "-b", "main")
	r.run("git", "-C", r.repo, "add", "-A")
	r.run("git", "-C", r.repo, "commit", "-q", "-m", "start")
	r.run("git", "-C", r.repo, "remote", "add", "origin", origin)
	r.run("git", "-C", r.repo, "push", "-q", "origin", "main")
	return r
}

// run executes a preparing command in the run's environment.
func (r *release) run(name string, args ...string) {
	r.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env, cmd.Dir = r.env, r.dir
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

// release runs the script without a terminal and returns what it printed.
func (r *release) release() (string, error) {
	r.t.Helper()
	cmd := exec.Command("bash", "tools/release-local.sh", "v0.0.1")
	cmd.Env, cmd.Dir = r.env, r.repo
	// A session of its own has no controlling terminal, so nothing here can
	// stop to ask a person for a passphrase.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	r.t.Logf("release-local.sh:\n%s", out)
	return string(out), err
}

// askpass answers ssh's question for a passphrase with answer, as a person at
// the terminal would.
func (r *release) askpass(answer string) {
	r.t.Helper()
	path := filepath.Join(r.dir, "askpass")
	r.write(path, "#!/bin/sh\necho '"+answer+"'\n", 0o700)
	r.env = append(r.env, "SSH_ASKPASS="+path, "SSH_ASKPASS_REQUIRE=force")
}

// agent starts an ssh-agent holding the key.
func (r *release) agent() {
	r.t.Helper()
	// A socket's path has a low length limit, which a test directory exceeds.
	dir, err := os.MkdirTemp("/tmp", "hkm")
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "agent")
	agent := exec.Command("ssh-agent", "-D", "-a", sock)
	agent.Env = r.env
	if err := agent.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = agent.Process.Kill(); _ = agent.Wait() })
	for i := 0; ; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if i > 500 {
			r.t.Fatal("ssh-agent opened no socket")
		}
		time.Sleep(10 * time.Millisecond)
	}
	env := r.env
	r.env = append(append([]string{}, env...), "SSH_AUTH_SOCK="+sock)
	withAgent := r.env
	r.askpass(passphrase)
	r.run("ssh-add", r.key)
	// The run itself has the agent and nobody to ask.
	r.env = withAgent
}

func (r *release) write(path, content string, mode os.FileMode) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		r.t.Fatal(err)
	}
}

func (r *release) read(path string) string {
	r.t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		r.t.Fatal(err)
	}
	return string(data)
}

func (r *release) called(what string) bool {
	return strings.Contains(r.read(filepath.Join(r.dir, "stub-calls")), what)
}

func (r *release) tagged() bool {
	cmd := exec.Command("git", "-C", r.repo, "rev-parse", "-q", "--verify", "refs/tags/v0.0.1")
	cmd.Env = r.env
	return cmd.Run() == nil
}

func (r *release) wantReleased(out string, err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatalf("the release failed: %v\n%s", err, out)
	}
	if !r.called("gh release create v0.0.1") {
		r.t.Errorf("nothing was published:\n%s", out)
	}
	if !strings.Contains(r.read(filepath.Join(r.repo, "dist", "checksums.txt.sig")), "SSH SIGNATURE") {
		r.t.Errorf("checksums.txt carries no signature")
	}
}

// The subtests do not run in parallel: the script keeps the tag's notes in
// fixed files under /tmp.
func TestReleaseWithAPassphraseProtectedKey(t *testing.T) {
	t.Run("held by ssh-agent", func(t *testing.T) {
		r := newRelease(t, passphrase)
		r.agent()
		out, err := r.release()
		r.wantReleased(out, err)
	})

	t.Run("asked for when signing", func(t *testing.T) {
		r := newRelease(t, passphrase)
		r.askpass(passphrase)
		out, err := r.release()
		r.wantReleased(out, err)
	})

	t.Run("no agent and nobody to ask stops before the gates", func(t *testing.T) {
		r := newRelease(t, passphrase)
		out, err := r.release()
		if err == nil {
			t.Fatalf("the release went through:\n%s", out)
		}
		if !strings.Contains(out, "ssh-add") {
			t.Errorf("the refusal does not say how to load the key:\n%s", out)
		}
		if r.called("task ") || r.tagged() {
			t.Errorf("the run went on to the gates or the tag before refusing")
		}
	})

	t.Run("a wrong passphrase publishes nothing", func(t *testing.T) {
		r := newRelease(t, passphrase)
		r.askpass("not it")
		out, err := r.release()
		if err == nil {
			t.Fatalf("the release went through:\n%s", out)
		}
		if !strings.Contains(out, "signing checksums.txt failed") {
			t.Errorf("the failure is not explained:\n%s", out)
		}
		if r.called("gh release") || r.tagged() {
			t.Errorf("a release or its tag is left behind")
		}
	})

	t.Run("without a passphrase it releases and says so", func(t *testing.T) {
		r := newRelease(t, "")
		out, err := r.release()
		r.wantReleased(out, err)
		if !strings.Contains(out, "no passphrase") {
			t.Errorf("no warning about the unprotected key:\n%s", out)
		}
	})

	t.Run("another key than the trusted one is refused", func(t *testing.T) {
		r := newRelease(t, passphrase)
		r.askpass(passphrase)
		other := filepath.Join(r.dir, "other-key")
		r.run("ssh-keygen", "-q", "-t", "ed25519", "-N", passphrase, "-f", other)
		r.env = append(r.env, "HKM_RELEASE_KEY="+other)
		out, err := r.release()
		if err == nil || !strings.Contains(out, "does not match") {
			t.Errorf("want a refusal of the key, got %v:\n%s", err, out)
		}
		if r.called("task ") {
			t.Errorf("the gates ran with the wrong key")
		}
	})
}
