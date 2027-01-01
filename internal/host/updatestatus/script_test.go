// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package updatestatus

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The update script is tested by running it, not by reading it. Every case
// runs a copy of deploy/holzkube-manager-update.sh in a temporary directory
// against stub curl, systemctl, journalctl and sleep, with every path it
// touches pointed into that directory through its HOLZKUBE_MANAGER_*
// overrides, and then parses whatever status file it left with the daemon's
// own Read. One test therefore holds both halves: the writer writes what the
// reader accepts, and the reader's refusal would fail the writer's test.
//
// A copy, never the repository file: after a healthy update the script
// replaces readlink -f "$0" with the copy from the archive (Pitfall 10).

const (
	fakeInstalled = "0.1.0"
	fakeRelease   = "0.2.0"
	testHealthURL = "https://health.invalid/api/v1/system/status"
)

// scriptEnv is one prepared run: the script copy, its stubs and fixtures, and
// the paths the script is pointed at.
type scriptEnv struct {
	t         *testing.T
	dir       string
	script    string
	stubs     string
	bin       string
	previous  string
	statusDir string
	extra     []string
	// flock is the real flock(1), which the stub of that name hands every
	// call to; empty when this host has none, and then there is no stub.
	flock string
}

func requireScriptTools(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skipf("the update script targets Linux hosts (GNU install, sha256sum); this is %s", runtime.GOOS)
	}
	for _, tool := range []string{"bash", "python3", "tar", "sha256sum", "ssh-keygen"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed here; the update script needs it", tool)
		}
	}
}

// newScriptEnv prepares a run with the installed binary at version installed.
// checksumOK false writes a wrong sha256 into checksums.txt.
func newScriptEnv(t *testing.T, installed string, checksumOK bool) *scriptEnv {
	t.Helper()
	requireScriptTools(t)

	dir := t.TempDir()
	e := &scriptEnv{
		t:         t,
		dir:       dir,
		script:    filepath.Join(dir, "holzkube-manager-update.sh"),
		stubs:     filepath.Join(dir, "stubs"),
		bin:       filepath.Join(dir, "usr-local-bin", "holzkube-managerd"),
		previous:  filepath.Join(dir, "usr-local-lib", "holzkube-managerd.previous"),
		statusDir: filepath.Join(dir, "status"),
	}

	src, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "holzkube-manager-update.sh"))
	if err != nil {
		t.Fatalf("read the update script: %v", err)
	}
	// A script without these overrides would read the host's configuration
	// and binary, and as root would try to replace the real one. Refuse to
	// run it at all rather than trust the sandbox to stop it.
	for _, override := range []string{
		"HOLZKUBE_MANAGER_UPDATE_CONF", "HOLZKUBE_MANAGER_BIN", "HOLZKUBE_MANAGER_PREVIOUS",
		"HOLZKUBE_MANAGER_TOKEN_FILE", "HOLZKUBE_MANAGER_HEALTH_URL", "HOLZKUBE_MANAGER_UPDATE_STATUS_DIR",
	} {
		if !strings.Contains(string(src), override) {
			t.Fatalf("the update script does not honour %s; running it here would touch the host's own paths", override)
		}
	}
	e.write(e.script, string(src), 0o755)

	e.write(e.bin, fakeDaemon(installed), 0o755)
	if err := os.Mkdir(e.statusDir, 0o755); err != nil {
		t.Fatal(err)
	}

	e.setRelease(fakeDaemon(fakeRelease), checksumOK)
	e.write(filepath.Join(dir, "fixtures", "releases.json"), `[{"tag_name":"v`+fakeRelease+`","draft":false,"prerelease":true,"assets":[`+
		otherAssets(fakeRelease)+
		`{"id":11,"name":"holzkube-manager_`+fakeRelease+`_linux_arm64.tar.gz"},`+
		`{"id":12,"name":"holzkube-manager_`+fakeRelease+`_linux_amd64.tar.gz"},`+
		`{"id":13,"name":"checksums.txt"},{"id":14,"name":"checksums.txt.sig"}]}]`, 0o644)

	e.write(filepath.Join(e.stubs, "curl"), curlStub, 0o755)
	e.write(filepath.Join(e.stubs, "systemctl"), systemctlStub, 0o755)
	e.write(filepath.Join(e.stubs, "journalctl"), "#!/usr/bin/env bash\nexit 0\n", 0o755)
	e.write(filepath.Join(e.stubs, "sleep"),
		"#!/usr/bin/env bash\nif [[ -n ${HKM_STUB_SLEEP_BLOCK:-} ]]; then touch \"$HKM_STUB_SLEEP_BLOCK\"; exec /bin/sleep 60; fi\nexit 0\n", 0o755)
	if flockPath, err := exec.LookPath("flock"); err == nil {
		e.flock = flockPath
		e.write(filepath.Join(e.stubs, "flock"), flockStub, 0o755)
	}
	return e
}

// otherAssets is what a real release carries besides the daemon archives and
// checksums.txt: an SBOM beside every archive, and holzkubectl's archive. They
// come first in the list, so a selector that took the first asset whose name
// merely contained "linux_<arch>.tar.gz" would pick one of them. The curl stub
// serves none of these ids, so a run that downloads one of them fails.
func otherAssets(version string) string {
	return `{"id":21,"name":"holzkube-manager_` + version + `_linux_arm64.tar.gz.sbom.json"},` +
		`{"id":22,"name":"holzkube-manager_` + version + `_linux_amd64.tar.gz.sbom.json"},` +
		`{"id":23,"name":"holzkubectl_` + version + `_linux_arm64.tar.gz"},` +
		`{"id":24,"name":"holzkubectl_` + version + `_linux_arm64.tar.gz.sbom.json"},`
}

// setRelease puts daemon into the release archive the curl stub serves. The
// release is listed with both architectures, so the test passes on the Pi and
// on an amd64 runner alike. checksumOK false writes a wrong sha256.
func (e *scriptEnv) setRelease(daemon string, checksumOK bool) {
	e.t.Helper()
	e.setReleaseWith(daemon, "", checksumOK)
}

// setReleaseWith is setRelease with an update script in the archive too.
func (e *scriptEnv) setReleaseWith(daemon, script string, checksumOK bool) {
	e.t.Helper()
	archive := releaseArchiveWith(e.t, daemon, script)
	e.write(filepath.Join(e.dir, "fixtures", "archive.tar.gz"), string(archive), 0o644)
	sum := sha256.Sum256(archive)
	hexSum := hex.EncodeToString(sum[:])
	if !checksumOK {
		hexSum = strings.Repeat("0", 64)
	}
	e.write(filepath.Join(e.dir, "fixtures", "checksums.txt"),
		hexSum+"  holzkube-manager_"+fakeRelease+"_linux_arm64.tar.gz\n"+
			hexSum+"  holzkube-manager_"+fakeRelease+"_linux_amd64.tar.gz\n", 0o644)
	e.sign()
}

// sign signs the checksums.txt the curl stub serves, the way the release
// signs it: ssh-keygen -Y sign in the namespace the script verifies. The key
// is the test's own, and the script is pointed at its public half through
// HOLZKUBE_MANAGER_RELEASE_SIGNERS, so the key embedded for production is
// never what a test depends on.
func (e *scriptEnv) sign() {
	e.t.Helper()
	e.signWith(e.keyPath())
}

// keyPath is this run's signing key, made on first use.
func (e *scriptEnv) keyPath() string {
	e.t.Helper()
	key := filepath.Join(e.dir, "release-key")
	if _, err := os.Stat(key); err == nil {
		return key
	}
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "test", "-f", key).CombinedOutput(); err != nil {
		e.t.Fatalf("ssh-keygen: %v\n%s", err, out)
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		e.t.Fatal(err)
	}
	fields := strings.Fields(string(pub))
	e.write(filepath.Join(e.dir, "signers"), "holzkube-manager-release "+fields[0]+" "+fields[1]+"\n", 0o644)
	return key
}

// signWith signs fixtures/checksums.txt with the given key.
func (e *scriptEnv) signWith(key string) {
	e.t.Helper()
	sums := filepath.Join(e.dir, "fixtures", "checksums.txt")
	_ = os.Remove(sums + ".sig")
	if out, err := exec.Command("ssh-keygen", "-Y", "sign", "-q", "-f", key, "-n", "holzkube-manager-release", sums).CombinedOutput(); err != nil {
		e.t.Fatalf("ssh-keygen -Y sign: %v\n%s", err, out)
	}
}

// setReleases replaces the release list the curl stub serves with one
// published release per tag, in the order given (GitHub lists by creation
// date, which is not version order). Every one carries the same assets (ids
// 11-13), so the archive set by setRelease is what any of them downloads; a
// draft is given as "draft:v0.9.0".
func (e *scriptEnv) setReleases(tags ...string) {
	e.t.Helper()
	var parts []string
	for _, tag := range tags {
		draft := "false"
		if strings.HasPrefix(tag, "draft:") {
			draft, tag = "true", strings.TrimPrefix(tag, "draft:")
		}
		v := strings.TrimPrefix(tag, "v")
		parts = append(parts, `{"tag_name":"`+tag+`","draft":`+draft+`,"prerelease":true,"assets":[`+
			otherAssets(v)+
			`{"id":11,"name":"holzkube-manager_`+v+`_linux_arm64.tar.gz"},`+
			`{"id":12,"name":"holzkube-manager_`+v+`_linux_amd64.tar.gz"},`+
			`{"id":13,"name":"checksums.txt"},{"id":14,"name":"checksums.txt.sig"}]}`)
	}
	e.write(filepath.Join(e.dir, "fixtures", "releases.json"), "["+strings.Join(parts, ",")+"]", 0o644)
	// checksums.txt must name the archives of these tags.
	archive, err := os.ReadFile(filepath.Join(e.dir, "fixtures", "archive.tar.gz"))
	if err != nil {
		e.t.Fatal(err)
	}
	sum := sha256.Sum256(archive)
	var lines string
	for _, tag := range tags {
		v := strings.TrimPrefix(strings.TrimPrefix(tag, "draft:"), "v")
		for _, a := range []string{"arm64", "amd64"} {
			lines += hex.EncodeToString(sum[:]) + "  holzkube-manager_" + v + "_linux_" + a + ".tar.gz\n"
		}
	}
	e.write(filepath.Join(e.dir, "fixtures", "checksums.txt"), lines, 0o644)
	e.sign()
}

// countCalls is how many lines of the stub log named by name contain substr.
func (e *scriptEnv) countCalls(name, substr string) int {
	e.t.Helper()
	data, err := os.ReadFile(filepath.Join(e.dir, name))
	if err != nil {
		return 0
	}
	n := 0
	for _, l := range strings.Split(string(data), "\n") {
		if strings.Contains(l, substr) {
			n++
		}
	}
	return n
}

func (e *scriptEnv) write(path, content string, mode os.FileMode) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		e.t.Fatal(err)
	}
}

// env is the whole environment of a run: nothing from the test process
// leaks in, so the host's own REPO, TMP or token never reach the script.
func (e *scriptEnv) env() []string {
	return append([]string{
		"PATH=" + e.stubs + ":/usr/local/bin:/usr/bin:/bin",
		"HOME=" + e.dir,
		"LC_ALL=C",
		"HKM_STUB_FIXTURES=" + filepath.Join(e.dir, "fixtures"),
		"HKM_STUB_HEALTH_URL=" + testHealthURL,
		"HOLZKUBE_MANAGER_UPDATE_CONF=" + filepath.Join(e.dir, "etc", "update.conf"),
		"HOLZKUBE_MANAGER_BIN=" + e.bin,
		"HOLZKUBE_MANAGER_PREVIOUS=" + e.previous,
		"HOLZKUBE_MANAGER_TOKEN_FILE=" + filepath.Join(e.dir, "etc", "github-token"),
		"HOLZKUBE_MANAGER_HEALTH_URL=" + testHealthURL,
		"HOLZKUBE_MANAGER_UPDATE_STATUS_DIR=" + e.statusDir,
		"HOLZKUBE_MANAGER_RELEASE_SIGNERS=" + filepath.Join(e.dir, "signers"),
		"HKM_STUB_FLOCK_REAL=" + e.flock,
	}, e.extra...)
}

// run executes the script copy and returns its exit code, read from the
// process itself.
func (e *scriptEnv) run(asRoot bool, args ...string) int {
	e.t.Helper()
	var cmd *exec.Cmd
	if asRoot {
		cmd = exec.Command("unshare", append([]string{"--user", "--map-root-user", "bash", e.script}, args...)...)
	} else {
		cmd = exec.Command("bash", append([]string{e.script}, args...)...)
	}
	cmd.Env = e.env()
	cmd.Dir = e.dir
	out, err := cmd.CombinedOutput()
	e.t.Logf("update script %v (root=%v):\n%s", args, asRoot, out)
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		e.t.Fatalf("run the update script: %v", err)
	}
	return exitErr.ExitCode()
}

// runOutput is run that also returns what the script printed.
func (e *scriptEnv) runOutput(asRoot bool, args ...string) (string, int) {
	e.t.Helper()
	var cmd *exec.Cmd
	if asRoot {
		cmd = exec.Command("unshare", append([]string{"--user", "--map-root-user", "bash", e.script}, args...)...)
	} else {
		cmd = exec.Command("bash", append([]string{e.script}, args...)...)
	}
	cmd.Env = e.env()
	cmd.Dir = e.dir
	out, err := cmd.CombinedOutput()
	e.t.Logf("update script %v (root=%v):\n%s", args, asRoot, out)
	if err == nil {
		return string(out), 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		e.t.Fatalf("run the update script: %v", err)
	}
	return string(out), exitErr.ExitCode()
}

// runReadOnly runs the script as root in a user and mount namespace of its
// own in which each of ro is bind-mounted read-only onto itself -- what
// ProtectSystem=strict does to every path a unit's ReadWritePaths= does not
// name: open(2) and access(2) answer EROFS there, for root too.
func (e *scriptEnv) runReadOnly(ro []string, args ...string) (string, int) {
	e.t.Helper()
	const prog = `set -e
n=$1; shift
for ((i = 0; i < n; i++)); do
  mount --bind "$1" "$1"
  mount -o remount,bind,ro "$1"
  shift
done
exec bash "$@"`
	argv := append([]string{"--user", "--map-root-user", "--mount", "bash", "-c", prog, "_", strconv.Itoa(len(ro))}, ro...)
	argv = append(argv, e.script)
	argv = append(argv, args...)
	cmd := exec.Command("unshare", argv...)
	cmd.Env = e.env()
	cmd.Dir = e.dir
	out, err := cmd.CombinedOutput()
	e.t.Logf("update script %v (root=true, read-only %v):\n%s", args, ro, out)
	if err == nil {
		return string(out), 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		e.t.Fatalf("run the update script: %v", err)
	}
	return string(out), exitErr.ExitCode()
}

// requireReadOnlyMounts skips when this host cannot bind-mount read-only in
// an unprivileged user and mount namespace, naming what unshare said.
func requireReadOnlyMounts(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	out, err := exec.Command("unshare", "--user", "--map-root-user", "--mount", "bash", "-c",
		`mount --bind "$1" "$1" && mount -o remount,bind,ro "$1" && ! touch "$1/x" 2>/dev/null`, "_", dir).CombinedOutput()
	if err != nil {
		t.Skipf("no read-only bind mount in a user namespace here: %v: %s", err, out)
	}
}

// wantRefusedBeforeDownload asserts a run that refused before it touched
// anything: the installed binary unchanged, no previous copy kept, GitHub
// never asked, and no restart. It needs recordCalls before the run.
func (e *scriptEnv) wantRefusedBeforeDownload(installed string) {
	e.t.Helper()
	if got := e.binVersion(); got != "holzkube-managerd "+installed {
		e.t.Errorf("installed binary answers %q, want %q", got, "holzkube-managerd "+installed)
	}
	if _, err := os.Lstat(e.previous); !errors.Is(err, os.ErrNotExist) {
		e.t.Errorf("%s exists (%v): the run kept a previous binary", e.previous, err)
	}
	if urls, err := os.ReadFile(filepath.Join(e.dir, "curl-urls")); err == nil && strings.Contains(string(urls), "/repos/") {
		e.t.Errorf("the run asked GitHub before it refused:\n%s", urls)
	}
	if calls, err := os.ReadFile(filepath.Join(e.dir, "systemctl-calls")); err == nil && strings.Contains(string(calls), "restart") {
		e.t.Errorf("the run restarted the service:\n%s", calls)
	}
}

// runSignalled starts the script, waits until a stub has created ready, and
// sends sig to the whole process group -- as systemctl stop does to the unit's
// cgroup and a terminal does on Ctrl-C. It returns the exit code, -1 when the
// script died of the signal itself.
func (e *scriptEnv) runSignalled(asRoot bool, ready string, sig syscall.Signal, args ...string) int {
	e.t.Helper()
	var cmd *exec.Cmd
	if asRoot {
		cmd = exec.Command("unshare", append([]string{"--user", "--map-root-user", "bash", e.script}, args...)...)
	} else {
		cmd = exec.Command("bash", append([]string{e.script}, args...)...)
	}
	cmd.Env = e.env()
	cmd.Dir = e.dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A blocking stub that outlived the signal would hold the output pipe
	// for its whole sleep; Wait gives up on the pipe after this instead.
	cmd.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		e.t.Fatalf("start the update script: %v", err)
	}
	pgid := cmd.Process.Pid
	defer func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) }()

	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			_ = cmd.Wait()
			e.t.Fatalf("the script never reached the blocking stub:\n%s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(-pgid, sig); err != nil {
		e.t.Fatalf("send %v: %v", sig, err)
	}
	err := cmd.Wait()
	e.t.Logf("update script %v (root=%v, %v):\n%s", args, asRoot, sig, out.String())
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		e.t.Fatalf("run the update script: %v", err)
	}
	return exitErr.ExitCode()
}

// status parses what the script recorded, with the daemon's reader.
func (e *scriptEnv) status() Status {
	e.t.Helper()
	path := filepath.Join(e.statusDir, "status.json")
	info, err := os.Stat(path)
	if err != nil {
		e.t.Fatalf("the script recorded no status: %v", err)
	}
	if info.Mode().Perm() != 0o644 {
		e.t.Errorf("status.json mode = %o, want 0644", info.Mode().Perm())
	}
	s, err := Read(os.DirFS(e.statusDir), "/status.json")
	if err != nil {
		e.t.Fatalf("the daemon's reader refuses what the script wrote: %v", err)
	}
	if s.CheckedAt.IsZero() {
		e.t.Errorf("checked_at is zero")
	}
	leftovers, _ := filepath.Glob(filepath.Join(e.statusDir, ".status.*"))
	if len(leftovers) != 0 {
		e.t.Errorf("temporary files left in the status directory: %v", leftovers)
	}
	return s
}

func (e *scriptEnv) wantStatus(outcome string, installed, latest *string) {
	e.t.Helper()
	s := e.status()
	if s.Outcome != outcome {
		e.t.Errorf("outcome = %q, want %q", s.Outcome, outcome)
	}
	if !samePtr(s.Installed, installed) {
		e.t.Errorf("installed = %s, want %s", show(s.Installed), show(installed))
	}
	if !samePtr(s.Latest, latest) {
		e.t.Errorf("latest = %s, want %s", show(s.Latest), show(latest))
	}
}

func (e *scriptEnv) wantNoStatus(dir string) {
	e.t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		e.t.Fatalf("read %s: %v", dir, err)
	}
	for _, entry := range entries {
		if entry.Name() == "status.json" || strings.HasPrefix(entry.Name(), ".status.") {
			e.t.Errorf("%s holds %s; this run must record nothing", dir, entry.Name())
		}
	}
}

// recordCalls points the curl and systemctl stubs at logs in the run's
// directory, so a test can ask afterwards what the script asked for.
func (e *scriptEnv) recordCalls() {
	e.t.Helper()
	e.extra = append(e.extra,
		"HKM_STUB_URLS="+filepath.Join(e.dir, "curl-urls"),
		"HKM_STUB_SYSTEMCTL_LOG="+filepath.Join(e.dir, "systemctl-calls"))
}

// wantInstalledNothing asserts what --check promises: the installed
// binary answers the version it had, no copy of it was kept as the previous
// one, the release list is the only URL asked for -- no asset, no checksum
// file, no health check -- and systemctl was never called. It needs
// recordCalls before the run.
func (e *scriptEnv) wantInstalledNothing(installed string) {
	e.t.Helper()
	if got := e.binVersion(); got != "holzkube-managerd "+installed {
		e.t.Errorf("installed binary answers %q, want %q: the check replaced it", got, "holzkube-managerd "+installed)
	}
	if _, err := os.Lstat(e.previous); !errors.Is(err, os.ErrNotExist) {
		e.t.Errorf("%s exists (%v): the check kept a previous binary, as only an install does", e.previous, err)
	}
	urls, err := os.ReadFile(filepath.Join(e.dir, "curl-urls"))
	if err != nil {
		e.t.Fatalf("the curl stub recorded no URL -- the check never asked for the release list, or recordCalls was not set: %v", err)
	}
	for _, u := range strings.Fields(string(urls)) {
		if !strings.HasSuffix(u, "/releases?per_page=20") {
			e.t.Errorf("the check asked for %s; it may ask for the release list and nothing else", u)
		}
	}
	if calls, err := os.ReadFile(filepath.Join(e.dir, "systemctl-calls")); err == nil {
		e.t.Errorf("the check called systemctl:\n%s", calls)
	} else if !errors.Is(err, os.ErrNotExist) {
		e.t.Fatal(err)
	}
}

// badVersion is what the status directory remembers as not healthy; empty
// when it remembers nothing.
func (e *scriptEnv) badVersion() string {
	e.t.Helper()
	data, err := os.ReadFile(filepath.Join(e.statusDir, "bad-version"))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

// binVersion is what the installed binary answers now.
func (e *scriptEnv) binVersion() string {
	e.t.Helper()
	out, err := exec.Command(e.bin, "--version").Output()
	if err != nil {
		e.t.Fatalf("%s --version: %v", e.bin, err)
	}
	return strings.TrimSpace(string(out))
}

func fakeDaemon(version string) string {
	return "#!/bin/sh\necho \"holzkube-managerd " + version + "\"\n"
}

// releaseArchiveWith is the release archive with daemon as holzkube-managerd
// and, unless script is empty, deploy/holzkube-manager-update.sh with that
// content -- as a real release carries it, and as the script replaces itself
// from.
func releaseArchiveWith(t *testing.T, daemon, script string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := [][2]string{{"holzkube-managerd", daemon}}
	if script != "" {
		files = append(files, [2]string{"deploy/holzkube-manager-update.sh", script})
	}
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f[0], Mode: 0o755, Size: int64(len(f[1])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// curlStub answers the four kinds of request the script makes: the release
// list, an asset download (-o), and the health check. HKM_STUB_LIST_FAIL and
// HKM_STUB_HEALTHY steer it; HKM_STUB_PWD, when set, names a file each call
// appends the directory it was run in to, and HKM_STUB_URLS one each call
// appends the URL it was asked for to. HKM_STUB_LIST_BLOCK names a file the
// release-list request creates before it blocks, so a test can tell when to
// send its signal.
//
// HKM_STUB_LIST_GATE and HKM_STUB_HEALTH_GATE hold a run at the release list
// or at the health check until the test opens the gate: the request creates
// GATE.ready, waits until the file GATE exists (at most 30 s, then it fails),
// and then answers as usual. Two runs started with different gates can so be
// stopped exactly where they would overlap. The health gate holds only a
// health check after a restart (the systemctl stub arms it): the one the
// script asks before it touches anything is not the one a test waits for.
const curlStub = `#!/usr/bin/env bash
[[ -n ${HKM_STUB_PWD:-} ]] && pwd >> "$HKM_STUB_PWD"
gate() {
  touch "$1.ready"
  for _ in $(seq 1 600); do [[ -e $1 ]] && return 0; /bin/sleep 0.05; done
  echo "curl stub: gate $1 never opened" >&2; exit 28
}
out="" url=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    -o) out=$2; shift 2 ;;
    -H|--max-time) shift 2 ;;
    http*) url=$1; shift ;;
    *) shift ;;
  esac
done
[[ -n ${HKM_STUB_URLS:-} ]] && printf '%s\n' "$url" >> "$HKM_STUB_URLS"
case "$url" in
  */releases\?per_page=20)
    if [[ -n ${HKM_STUB_LIST_BLOCK:-} ]]; then touch "$HKM_STUB_LIST_BLOCK"; exec /bin/sleep 60; fi
    [[ -n ${HKM_STUB_LIST_GATE:-} ]] && gate "$HKM_STUB_LIST_GATE"
    [[ ${HKM_STUB_LIST_FAIL:-0} == 1 ]] && { echo '{"message":"stub: unavailable"}'; exit 22; }
    cat "$HKM_STUB_FIXTURES/releases.json" ;;
  */releases/assets/11|*/releases/assets/12) cp "$HKM_STUB_FIXTURES/archive.tar.gz" "$out" ;;
  */releases/assets/13) cp "$HKM_STUB_FIXTURES/checksums.txt" "$out" ;;
  */releases/assets/14) cp "$HKM_STUB_FIXTURES/checksums.txt.sig" "$out" ;;
  "$HKM_STUB_HEALTH_URL")
    [[ -n ${HKM_STUB_HEALTH_GATE:-} && -e $HKM_STUB_HEALTH_GATE.armed ]] && gate "$HKM_STUB_HEALTH_GATE"
    [[ ${HKM_STUB_HEALTHY:-1} == 1 ]] || exit 7
    # HKM_STUB_HEALTH_ALTERNATE=1: answers on the 1st, 3rd, 5th ... call and
    # fails on the others, so never two healthy answers in a row.
    if [[ ${HKM_STUB_HEALTH_ALTERNATE:-0} == 1 ]]; then
      echo x >> "$HKM_STUB_FIXTURES/.health-calls"
      [[ $(( $(wc -l < "$HKM_STUB_FIXTURES/.health-calls") % 2 )) -eq 1 ]] || exit 7
    fi
    # HKM_STUB_BUSY=1: the daemon says a job is executing, in the spelling
    # its status route uses (internal/httpapi, TestTheStatusRouteSaysWhenAJobIsExecuting).
    if [[ ${HKM_STUB_BUSY:-0} == 1 ]]; then
      echo '{"setup_required":false,"audit_chain":{"ok":true},"busy":true,"oidc_enabled":false}'
    else
      echo '{"setup_required":false,"audit_chain":{"ok":true},"busy":false,"oidc_enabled":false}'
    fi ;;
  *) echo "curl stub: unexpected URL $url" >&2; exit 2 ;;
esac
`

// flockStub is flock(1) itself, run through a stub so a test can tell when a
// run has asked for the lock: HKM_STUB_FLOCK_LOG, when set, names a file each
// call appends its argv to before it hands over. exec keeps the descriptor the
// script locks. HKM_STUB_FLOCK_FAIL, when set, is the exit code every call
// ends with instead, as flock(1) ends on an error of its own rather than a
// held lock (71 is its EX_OSERR).
const flockStub = `#!/usr/bin/env bash
[[ -n ${HKM_STUB_FLOCK_LOG:-} ]] && printf '%s\n' "$*" >> "$HKM_STUB_FLOCK_LOG"
[[ -n ${HKM_STUB_FLOCK_FAIL:-} ]] && exit "$HKM_STUB_FLOCK_FAIL"
exec "$HKM_STUB_FLOCK_REAL" "$@"
`

// systemctlStub answers restart, is-active and the two properties the script
// reads with show; HKM_STUB_SYSTEMCTL_LOG, when set, names a file each call
// appends its argv to.
//
// By default the daemon's unit is the reference one: loaded, and its
// ExecStart= runs HOLZKUBE_MANAGER_BIN, the binary the script replaces.
// HKM_STUB_LOAD_STATE and HKM_STUB_EXEC_PATH say otherwise (an empty
// HKM_STUB_EXEC_PATH is a unit without ExecStart=, and two paths in it, space
// separated, a unit with two). is-active answers
// HKM_STUB_HEALTHY after a restart; before one, HKM_STUB_ACTIVE when it is
// set -- the daemon as the script finds it, before it touches anything.
// HKM_STUB_RESTART_FAIL=all fails every restart, =second only the second (the
// roll back's), as systemctl does when the start job fails.
const systemctlStub = `#!/usr/bin/env bash
[[ -n ${HKM_STUB_SYSTEMCTL_LOG:-} ]] && printf '%s\n' "$*" >> "$HKM_STUB_SYSTEMCTL_LOG"
case "$1" in
  restart)
    touch "$HKM_STUB_FIXTURES/.restarted"
    echo x >> "$HKM_STUB_FIXTURES/.restarts"
    [[ -n ${HKM_STUB_HEALTH_GATE:-} ]] && touch "$HKM_STUB_HEALTH_GATE.armed"
    n=$(wc -l < "$HKM_STUB_FIXTURES/.restarts")
    case ${HKM_STUB_RESTART_FAIL:-} in
      all) echo "Job for $2 failed." >&2; exit 1 ;;
      second) [[ $n -eq 2 ]] && { echo "Job for $2 failed." >&2; exit 1; } ;;
    esac
    exit 0 ;;
  is-active)
    active=${HKM_STUB_HEALTHY:-1}
    [[ -e $HKM_STUB_FIXTURES/.restarted ]] || active=${HKM_STUB_ACTIVE:-$active}
    [[ $active == 1 ]] && exit 0; exit 3 ;;
  show)
    # Every -p NAME is answered, one line each, as NAME=value unless --value.
    props=() prev="" valueonly=0
    for a in "$@"; do
      [[ $a == --value ]] && valueonly=1
      [[ $prev == -p ]] && props+=("$a")
      prev=$a
    done
    for prop in "${props[@]}"; do
      case $prop in
        LoadState) v=${HKM_STUB_LOAD_STATE-loaded} ;;
        ExecStart)
          v=""
          for p in ${HKM_STUB_EXEC_PATH-$HOLZKUBE_MANAGER_BIN}; do
            v+=$(printf '{ path=%s ; argv[]=%s ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }' "$p" "$p")$'\n'
          done
          v=${v%$'\n'} ;;
        # HKM_STUB_PID_CHANGE=1: the service restarts between every two
        # questions, as a crash-looping unit does (a new PID each time).
        MainPID)
          v=4242
          if [[ ${HKM_STUB_PID_CHANGE:-0} == 1 ]]; then
            echo x >> "$HKM_STUB_FIXTURES/.pids"; v=$((4242 + $(wc -l < "$HKM_STUB_FIXTURES/.pids")))
          fi ;;
        NRestarts) v=0 ;;
        *) echo "systemctl stub: unexpected property $prop" >&2; exit 1 ;;
      esac
      if [[ $valueonly == 1 ]]; then printf '%s\n' "$v"; else printf '%s=%s\n' "$prop" "$v"; fi
    done
    exit 0 ;;
  *) exit 0 ;;
esac
`

func TestUpdateScript(t *testing.T) {
	t.Parallel()
	requireScriptTools(t)

	t.Run("syntax", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		if out, err := exec.Command("bash", "-n", e.script).CombinedOutput(); err != nil {
			t.Fatalf("bash -n: %v\n%s", err, out)
		}
	})

	t.Run("check current", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeRelease, true)
		if rc := e.run(false, "--check"); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		e.wantStatus(OutcomeCurrent, ptr(fakeRelease), ptr(fakeRelease))
	})

	t.Run("check available", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.recordCalls()
		if rc := e.run(false, "--check"); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		e.wantStatus(OutcomeAvailable, ptr(fakeInstalled), ptr(fakeRelease))
		e.wantInstalledNothing(fakeInstalled)
	})

	t.Run("check with the release list unreadable", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.extra = append(e.extra, "HKM_STUB_LIST_FAIL=1")
		if rc := e.run(false, "--check"); rc != 1 {
			t.Fatalf("exit = %d, want 1", rc)
		}
		e.wantStatus(OutcomeFailed, ptr(fakeInstalled), nil)
	})

	t.Run("check with the status directory not writable", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("running as root: a 0555 directory is still writable, so this case cannot be set up")
		}
		e := newScriptEnv(t, fakeInstalled, true)
		if err := os.Chmod(e.statusDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(e.statusDir, 0o755) })
		if rc := e.run(false, "--check"); rc != 0 {
			t.Fatalf("exit = %d, want 0 -- the same as with a writable directory", rc)
		}
		e.wantNoStatus(e.statusDir)
	})

	t.Run("check with python3 failing on the status write", func(t *testing.T) {
		t.Parallel()
		python, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("python3 missing")
		}
		e := newScriptEnv(t, fakeInstalled, true)
		// python3 stays itself for the release list (python3 -c) and fails
		// for the status write (python3 - with the program on stdin). The
		// options before the program are skipped, whichever they are.
		e.write(filepath.Join(e.stubs, "python3"),
			"#!/usr/bin/env bash\nfor a in \"$@\"; do case $a in -) exit 1 ;; -c) break ;; esac; done\nexec "+python+" \"$@\"\n", 0o755)
		if rc := e.run(false, "--check"); rc != 0 {
			t.Fatalf("exit = %d, want 0 -- recording the status must never change the exit code", rc)
		}
		e.wantNoStatus(e.statusDir)
	})

	// The script runs as root, and an operator runs it from wherever
	// the shell happens to be. python3 - and python3 -c put the current
	// directory first on sys.path and read PYTHONPATH, so a json.py or
	// datetime.py another user left there would run as root. Both places get
	// one here, each leaving a mark when imported; the script must import
	// neither, and nothing it runs may run in the caller's directory.
	t.Run("python3 imports nothing from the caller's directory or PYTHONPATH", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		marker := filepath.Join(e.dir, "hijacked")
		pylib := filepath.Join(e.dir, "pylib")
		for where, dir := range map[string]string{"cwd": e.dir, "PYTHONPATH": pylib} {
			for _, mod := range []string{"json", "datetime"} {
				e.write(filepath.Join(dir, mod+".py"),
					"open("+pyQuote(marker)+", 'a').write("+pyQuote(where+" "+mod+"\n")+")\n", 0o644)
			}
		}
		pwdLog := filepath.Join(e.dir, "curl-pwd")
		e.extra = append(e.extra, "PYTHONPATH="+pylib, "HKM_STUB_PWD="+pwdLog)
		rc := e.run(false, "--check")
		if got, err := os.ReadFile(marker); err == nil {
			t.Errorf("the script imported planted modules:\n%s", got)
		}
		if rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		e.wantStatus(OutcomeAvailable, ptr(fakeInstalled), ptr(fakeRelease))
		pwds, err := os.ReadFile(pwdLog)
		if err != nil {
			t.Fatalf("curl stub recorded no directory: %v", err)
		}
		for _, d := range strings.Fields(string(pwds)) {
			if d != "/" {
				t.Errorf("curl ran in %s, want / -- not the caller's directory", d)
			}
		}
	})

	// A run ended by a signal is a failed run, and says so. Before the
	// signal traps, the EXIT trap saw $? = 0, recorded nothing, and the page
	// kept showing the previous run as if it were the latest.
	for _, tc := range []struct {
		sig  syscall.Signal
		code int
	}{{syscall.SIGTERM, 143}, {syscall.SIGINT, 130}, {syscall.SIGHUP, 129}} {
		t.Run("check ended by "+tc.sig.String()+" records failed", func(t *testing.T) {
			t.Parallel()
			e := newScriptEnv(t, fakeInstalled, true)
			ready := filepath.Join(e.dir, "list-requested")
			e.extra = append(e.extra, "HKM_STUB_LIST_BLOCK="+ready)
			rc := e.runSignalled(false, ready, tc.sig, "--check")
			e.wantStatus(OutcomeFailed, ptr(fakeInstalled), nil)
			if rc != tc.code {
				t.Errorf("exit = %d, want %d", rc, tc.code)
			}
		})
	}

	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"help", []string{"--help"}, 0},
		{"rollback refused without root", []string{"--rollback"}, 1},
		{"update refused without root", nil, 1},
		{"unknown option", []string{"--bogus"}, 1},
	} {
		t.Run(tc.name+" records nothing", func(t *testing.T) {
			t.Parallel()
			e := newScriptEnv(t, fakeInstalled, true)
			if rc := e.run(false, tc.args...); rc != tc.want {
				t.Fatalf("exit = %d, want %d", rc, tc.want)
			}
			e.wantNoStatus(e.statusDir)
		})
	}
}

// requireUserNamespace skips when an unprivileged user namespace cannot be
// made here, naming what unshare said. On the Pi it was measured working, so
// there this test runs.
func requireUserNamespace(t *testing.T) {
	t.Helper()
	requireScriptTools(t)
	if _, err := exec.LookPath("unshare"); err != nil {
		t.Skip("unshare (util-linux) is not installed")
	}
	out, err := exec.Command("unshare", "--user", "--map-root-user", "id", "-u").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "0" {
		t.Skipf("no unprivileged user namespace here: %v: %s", err, out)
	}
}

func TestUpdateScriptAsRoot(t *testing.T) {
	t.Parallel()
	requireUserNamespace(t)

	t.Run("healthy update", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		// Absent: the script creates it, root-owned 0755.
		if err := os.Remove(e.statusDir); err != nil {
			t.Fatal(err)
		}
		if rc := e.run(true); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		info, err := os.Stat(e.statusDir)
		if err != nil {
			t.Fatalf("status directory not created: %v", err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Errorf("status directory mode = %o, want 0755", info.Mode().Perm())
		}
		e.wantStatus(OutcomeUpdated, ptr(fakeRelease), ptr(fakeRelease))
		if got := e.binVersion(); got != "holzkube-managerd "+fakeRelease {
			t.Errorf("installed binary answers %q, want the release's", got)
		}
	})

	// The check unit runs --check as root (holzkube-manager-update-check.service),
	// where nothing but the script itself would stop an install: with a newer
	// release there, the check installs nothing, as root.
	//
	// Fault injected and seen red: the exit 0 that ends the check removed.
	t.Run("check installs nothing, as root", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.recordCalls()
		if rc := e.run(true, "--check"); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		e.wantStatus(OutcomeAvailable, ptr(fakeInstalled), ptr(fakeRelease))
		e.wantInstalledNothing(fakeInstalled)
	})

	t.Run("already current", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeRelease, true)
		if rc := e.run(true); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		e.wantStatus(OutcomeCurrent, ptr(fakeRelease), ptr(fakeRelease))
	})

	t.Run("unhealthy after restart rolls back", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.extra = append(e.extra, "HKM_STUB_HEALTHY=0")
		if rc := e.run(true); rc != 1 {
			t.Fatalf("exit = %d, want 1", rc)
		}
		e.wantStatus(OutcomeRolledBack, ptr(fakeInstalled), ptr(fakeRelease))
		if got := e.binVersion(); got != "holzkube-managerd "+fakeInstalled {
			t.Errorf("installed binary answers %q, want the previous one back", got)
		}
	})

	// What is recorded as installed is what is on disk when the run
	// ends, and a run that cannot say what that is has not "updated". Each of
	// these used to record a version from before the run, or a null the
	// daemon's own reader refuses for anything but failed.
	t.Run("killed in the health loop records the binary it left installed", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		ready := filepath.Join(e.dir, "health-wait")
		e.extra = append(e.extra, "HKM_STUB_HEALTHY=0", "HKM_STUB_SLEEP_BLOCK="+ready)
		rc := e.runSignalled(true, ready, syscall.SIGTERM)
		// The new binary is in place and nothing rolled it back.
		e.wantStatus(OutcomeFailed, ptr(fakeRelease), ptr(fakeRelease))
		if got := e.binVersion(); got != "holzkube-managerd "+fakeRelease {
			t.Errorf("installed binary answers %q; the case assumes the kill came after the install", got)
		}
		if rc != 143 {
			t.Errorf("exit = %d, want 143", rc)
		}
	})

	t.Run("an update whose binary cannot say its version is failed", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		// Answers from the download directory, where the script checks it
		// before installing, and not once installed.
		e.setRelease("#!/bin/sh\ncase \"$0\" in */usr-local-bin/*) exit 1 ;; esac\n"+
			"echo \"holzkube-managerd "+fakeRelease+"\"\n", true)
		rc := e.run(true)
		e.wantStatus(OutcomeFailed, nil, ptr(fakeRelease))
		// The exit code stays the update's, whose health check passed; only
		// the record is downgraded.
		if rc != 0 {
			t.Errorf("exit = %d, want 0", rc)
		}
	})

	t.Run("rollback with no binary before the run records the one rolled back to", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		if err := os.Remove(e.bin); err != nil {
			t.Fatal(err)
		}
		e.write(e.previous, fakeDaemon("0.0.9"), 0o755)
		e.extra = append(e.extra, "HKM_STUB_HEALTHY=0")
		if rc := e.run(true); rc != 1 {
			t.Fatalf("exit = %d, want 1", rc)
		}
		e.wantStatus(OutcomeRolledBack, ptr("0.0.9"), ptr(fakeRelease))
	})

	t.Run("checksum mismatch", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, false)
		if rc := e.run(true); rc != 1 {
			t.Fatalf("exit = %d, want 1", rc)
		}
		e.wantStatus(OutcomeFailed, ptr(fakeInstalled), ptr(fakeRelease))
		if got := e.binVersion(); got != "holzkube-managerd "+fakeInstalled {
			t.Errorf("installed binary answers %q, want it untouched", got)
		}
	})

	// The signature is what stops a release whose assets someone with write
	// access to GitHub replaced: a checksum from the same release proves
	// nothing, a signature from a key that is not on GitHub does.
	for _, tc := range []struct {
		name   string
		tamper func(t *testing.T, e *scriptEnv)
	}{
		{"checksums changed after signing", func(t *testing.T, e *scriptEnv) {
			// The attacker swaps the archive and rewrites its checksum;
			// the old signature no longer covers the file.
			sums := filepath.Join(e.dir, "fixtures", "checksums.txt")
			b, err := os.ReadFile(sums)
			if err != nil {
				t.Fatal(err)
			}
			e.write(sums, string(b)+"# tampered\n", 0o644)
		}},
		{"signed by another key", func(t *testing.T, e *scriptEnv) {
			other := filepath.Join(e.dir, "other-key")
			if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", other).CombinedOutput(); err != nil {
				t.Fatalf("ssh-keygen: %v\n%s", err, out)
			}
			e.signWith(other)
		}},
		{"no signature in the release", func(t *testing.T, e *scriptEnv) {
			rel := filepath.Join(e.dir, "fixtures", "releases.json")
			b, err := os.ReadFile(rel)
			if err != nil {
				t.Fatal(err)
			}
			e.write(rel, strings.ReplaceAll(string(b), `,{"id":14,"name":"checksums.txt.sig"}`, ""), 0o644)
		}},
	} {
		t.Run("refuses: "+tc.name, func(t *testing.T) {
			t.Parallel()
			e := newScriptEnv(t, fakeInstalled, true)
			tc.tamper(t, e)
			if rc := e.run(true); rc != 1 {
				t.Fatalf("exit = %d, want 1", rc)
			}
			e.wantStatus(OutcomeFailed, ptr(fakeInstalled), ptr(fakeRelease))
			if got := e.binVersion(); got != "holzkube-managerd "+fakeInstalled {
				t.Errorf("installed binary answers %q, want it untouched", got)
			}
		})
	}

	// The script replaces $BIN and restarts $SERVICE, and
	// "updated" or "current" is true only where $SERVICE runs $BIN and
	// answers at $HEALTH_URL. On any other host the run used to install a
	// binary nobody starts and then record "current" every hour, or record
	// "updated" for a process still running the old one, or roll back every
	// hour. It now refuses before it downloads anything, records failed, and
	// says why. A --check only looks and is not asked (it calls no systemctl).
	for _, tc := range []struct {
		name      string
		installed string
		env       []string
		says      string
	}{
		{"no daemon unit", fakeInstalled, []string{"HKM_STUB_LOAD_STATE=not-found"}, "LoadState=not-found"},
		{"no daemon unit, the binary already the newest", fakeRelease, []string{"HKM_STUB_LOAD_STATE=not-found"}, "LoadState=not-found"},
		{"a masked daemon unit", fakeInstalled, []string{"HKM_STUB_LOAD_STATE=masked"}, "LoadState=masked"},
		{"a daemon unit that runs another binary", fakeInstalled, []string{"HKM_STUB_EXEC_PATH=/opt/holzkube-manager/holzkube-managerd"}, "/opt/holzkube-manager/holzkube-managerd"},
		{"a daemon unit without ExecStart", fakeInstalled, []string{"HKM_STUB_EXEC_PATH="}, "nicht genau ein ExecStart="},
		{"a daemon unit with two ExecStart", fakeInstalled, []string{"HKM_STUB_EXEC_PATH=/bin/true /bin/true"}, "nicht genau ein ExecStart="},
		{"a running daemon that does not answer at the health URL", fakeInstalled, []string{"HKM_STUB_ACTIVE=1", "HKM_STUB_HEALTHY=0"}, testHealthURL},
	} {
		t.Run(tc.name+" is refused before the download and recorded failed", func(t *testing.T) {
			t.Parallel()
			e := newScriptEnv(t, tc.installed, true)
			e.recordCalls()
			e.extra = append(e.extra, tc.env...)
			out, rc := e.runOutput(true)
			if rc != 1 {
				t.Errorf("exit = %d, want 1", rc)
			}
			e.wantStatus(OutcomeFailed, ptr(tc.installed), nil)
			e.wantRefusedBeforeDownload(tc.installed)
			if !strings.Contains(out, tc.says) {
				t.Errorf("the refusal does not name %q:\n%s", tc.says, out)
			}
		})
	}

	// The same layout reached through a link: the unit runs a path that
	// resolves to $BIN, so the restart runs what the script installed.
	t.Run("a daemon unit that runs a link to the binary updates", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		link := filepath.Join(e.dir, "opt", "holzkube-managerd")
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(e.bin, link); err != nil {
			t.Fatal(err)
		}
		e.extra = append(e.extra, "HKM_STUB_EXEC_PATH="+link)
		if rc := e.run(true); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		e.wantStatus(OutcomeUpdated, ptr(fakeRelease), ptr(fakeRelease))
	})

	// A failed systemctl restart after the install used
	// to end the run right there, under set -e: no health check, no roll
	// back, the new binary under the old process, recorded as installed --
	// and from the next hour on "current". A failed restart now goes the way
	// a failed health check goes: back to the previous binary. Here the old
	// process still answers, which is what made the next hour's "current"
	// look true.
	t.Run("a failed restart rolls back, even with the old process answering", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.recordCalls()
		e.extra = append(e.extra, "HKM_STUB_RESTART_FAIL=all")
		if rc := e.run(true); rc != 1 {
			t.Errorf("exit = %d, want 1", rc)
		}
		e.wantStatus(OutcomeRolledBack, ptr(fakeInstalled), ptr(fakeRelease))
		if got := e.binVersion(); got != "holzkube-managerd "+fakeInstalled {
			t.Errorf("installed binary answers %q, want the previous one back", got)
		}
		calls, err := os.ReadFile(filepath.Join(e.dir, "systemctl-calls"))
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(calls), "restart "); n != 2 {
			t.Errorf("systemctl restart called %d times, want 2 (the install's and the roll back's):\n%s", n, calls)
		}
	})

	// The roll back's own restart failing does not skip what it records: the
	// previous binary is back on disk, and the run says it rolled back.
	t.Run("a roll back whose restart fails still records rolled-back", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.extra = append(e.extra, "HKM_STUB_HEALTHY=0", "HKM_STUB_RESTART_FAIL=second")
		if rc := e.run(true); rc != 1 {
			t.Errorf("exit = %d, want 1", rc)
		}
		e.wantStatus(OutcomeRolledBack, ptr(fakeInstalled), ptr(fakeRelease))
		if got := e.binVersion(); got != "holzkube-managerd "+fakeInstalled {
			t.Errorf("installed binary answers %q, want the previous one back", got)
		}
	})

	// A daemon that is not running is not asked at the health URL before the
	// update: the update may be what brings it back, and the health check
	// after the restart decides.
	t.Run("a stopped daemon is updated and checked after the restart", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.extra = append(e.extra, "HKM_STUB_ACTIVE=0")
		if rc := e.run(true); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		e.wantStatus(OutcomeUpdated, ptr(fakeRelease), ptr(fakeRelease))
	})

	// --rollback takes the lock like any run that changes something and
	// records "rolled-back" (it used to leave status.json at the previous
	// run, so the Host page showed an older state than the disk).
	t.Run("rollback records rolled-back", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.write(e.previous, fakeDaemon("0.0.9"), 0o755)
		if rc := e.run(true, "--rollback"); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		e.wantStatus(OutcomeRolledBack, ptr("0.0.9"), ptr("0.0.9"))
		if got := e.binVersion(); got != "holzkube-managerd 0.0.9" {
			t.Errorf("installed binary answers %q, want the previous one", got)
		}
	})

	t.Run("rollback takes the lock", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		if e.flock == "" {
			t.Skip("no flock here")
		}
		e.write(e.previous, fakeDaemon("0.0.9"), 0o755)
		flockLog := filepath.Join(e.dir, "flock-log")
		e.extra = append(e.extra, "HKM_STUB_FLOCK_LOG="+flockLog)
		if rc := e.run(true, "--rollback"); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		if data, _ := os.ReadFile(flockLog); !strings.Contains(string(data), "9") {
			t.Errorf("--rollback never asked for the lock; flock calls: %q", data)
		}
	})

	// After a rollback the version it left is remembered, or the next hourly
	// run would install it again.
	t.Run("rollback marks the version it left as bad", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.write(e.previous, fakeDaemon("0.0.9"), 0o755)
		if rc := e.run(true, "--rollback"); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		if got := e.badVersion(); got != fakeInstalled {
			t.Errorf("bad-version = %q, want %q", got, fakeInstalled)
		}
	})

	// A second --rollback finds the good version installed already. Marking
	// it would replace the memory of the bad one, and the next hourly run
	// would install that release again.
	t.Run("a second rollback keeps the bad version remembered", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeRelease, true)
		e.write(e.previous, fakeDaemon(fakeInstalled), 0o755)
		for range 2 {
			if rc := e.run(true, "--rollback"); rc != 0 {
				t.Fatalf("--rollback exit = %d, want 0", rc)
			}
		}
		if got := e.badVersion(); got != fakeRelease {
			t.Errorf("bad-version = %q, want %q", got, fakeRelease)
		}
		if rc := e.run(true); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		if got := e.binVersion(); got != "holzkube-managerd "+fakeInstalled {
			t.Errorf("installed binary answers %q: the release that was rolled back is installed again", got)
		}
	})

	t.Run("status directory is a symlink", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		target := filepath.Join(e.dir, "elsewhere")
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(e.statusDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, e.statusDir); err != nil {
			t.Fatal(err)
		}
		if rc := e.run(true); rc != 0 {
			t.Fatalf("exit = %d, want 0 -- the refusal to record must not fail the update", rc)
		}
		e.wantNoStatus(target)
	})

	// Owned by root is not enough. A root-owned directory others can
	// write to lets them swap mktemp's file for a symlink before root writes
	// it -- with the sticky bit too, since the swapped file would be theirs.
	// Inside the user namespace the test's own directory is root's.
	for _, mode := range []os.FileMode{0o777, 0o775, 0o757, 0o777 | os.ModeSticky} {
		t.Run("status directory root-owned but mode "+mode.String(), func(t *testing.T) {
			t.Parallel()
			e := newScriptEnv(t, fakeInstalled, true)
			if err := os.Chmod(e.statusDir, mode); err != nil {
				t.Fatal(err)
			}
			if rc := e.run(true, "--check"); rc != 0 {
				t.Fatalf("exit = %d, want 0 -- the refusal to record must not fail the run", rc)
			}
			e.wantNoStatus(e.statusDir)
		})
	}

	// /tmp belongs to the host's root, which a user namespace maps to the
	// overflow uid: from inside, it is a directory root does not own.
	// holzkube-manager-update.service may write only the
	// default paths (ReadWritePaths=, ProtectSystem=strict). An update.conf
	// that moves one of them elsewhere gets EROFS there, as root. A status
	// directory that cannot be written used to be dropped without a word --
	// no record and no lock -- and an install directory to fail half-way.
	// Each now ends the run before it looks, naming the directory.
	t.Run("read-only paths", func(t *testing.T) {
		t.Parallel()
		requireReadOnlyMounts(t)

		t.Run("a status directory root cannot write fails before it looks", func(t *testing.T) {
			t.Parallel()
			for _, args := range [][]string{nil, {"--check"}} {
				e := newScriptEnv(t, fakeInstalled, true)
				e.recordCalls()
				out, rc := e.runReadOnly([]string{e.statusDir}, args...)
				if rc != 1 {
					t.Errorf("%v: exit = %d, want 1", args, rc)
				}
				if !strings.Contains(out, e.statusDir) || !strings.Contains(out, "nicht schreibbar") {
					t.Errorf("%v: the run does not say it cannot write %s:\n%s", args, e.statusDir, out)
				}
				e.wantNoStatus(e.statusDir)
				e.wantInstalledNothingAtAll(fakeInstalled)
			}
		})

		t.Run("a status directory root cannot create fails before it looks", func(t *testing.T) {
			t.Parallel()
			e := newScriptEnv(t, fakeInstalled, true)
			e.recordCalls()
			parent := filepath.Join(e.dir, "var-lib")
			if err := os.Mkdir(parent, 0o755); err != nil {
				t.Fatal(err)
			}
			e.statusDir = filepath.Join(parent, "holzkube-manager-update")
			out, rc := e.runReadOnly([]string{parent})
			if rc != 1 {
				t.Errorf("exit = %d, want 1", rc)
			}
			if !strings.Contains(out, e.statusDir) {
				t.Errorf("the run does not name %s:\n%s", e.statusDir, out)
			}
			e.wantInstalledNothingAtAll(fakeInstalled)
		})

		for _, tc := range []struct {
			name string
			ro   func(e *scriptEnv) string
		}{
			{"the binary's directory", func(e *scriptEnv) string { return filepath.Dir(e.bin) }},
			{"the previous binary's directory", func(e *scriptEnv) string {
				d := filepath.Dir(e.previous)
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
				return d
			}},
			{"the previous binary's parent, with its directory missing", func(e *scriptEnv) string {
				parent := filepath.Join(e.dir, "usr-local")
				e.previous = filepath.Join(parent, "lib-holzkube-manager", "holzkube-managerd.previous")
				if err := os.Mkdir(parent, 0o755); err != nil {
					t.Fatal(err)
				}
				return parent
			}},
		} {
			t.Run(tc.name+" read-only is refused before the download", func(t *testing.T) {
				t.Parallel()
				e := newScriptEnv(t, fakeInstalled, true)
				e.recordCalls()
				ro := tc.ro(e)
				out, rc := e.runReadOnly([]string{ro})
				if rc != 1 {
					t.Errorf("exit = %d, want 1", rc)
				}
				e.wantStatus(OutcomeFailed, ptr(fakeInstalled), nil)
				e.wantRefusedBeforeDownload(fakeInstalled)
				if !strings.Contains(out, "nicht schreibbar") {
					t.Errorf("the refusal does not say what it cannot write:\n%s", out)
				}
			})
		}

		// The script replaces itself after a healthy update. A directory it
		// cannot write does not turn that update into a failure: the daemon
		// is updated and healthy, and the old script stays.
		t.Run("a script that cannot replace itself still records updated", func(t *testing.T) {
			t.Parallel()
			e := newScriptEnv(t, fakeInstalled, true)
			sbin := filepath.Join(e.dir, "sbin")
			old, err := os.ReadFile(e.script)
			if err != nil {
				t.Fatal(err)
			}
			e.script = filepath.Join(sbin, "holzkube-manager-update")
			e.write(e.script, string(old), 0o755)
			e.setReleaseWith(fakeDaemon(fakeRelease), string(old)+"# newer\n", true)
			out, rc := e.runReadOnly([]string{sbin})
			if rc != 0 {
				t.Errorf("exit = %d, want 0", rc)
			}
			e.wantStatus(OutcomeUpdated, ptr(fakeRelease), ptr(fakeRelease))
			if got, _ := os.ReadFile(e.script); string(got) != string(old) {
				t.Errorf("the script changed in a read-only directory")
			}
			if !strings.Contains(out, "WARNUNG") {
				t.Errorf("the run does not say it kept the old script:\n%s", out)
			}
		})
	})

	// The same with the directory writable: the archive's script replaces
	// this one after the healthy update (the control for the case above).
	t.Run("a healthy update replaces the script from the archive", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		old, err := os.ReadFile(e.script)
		if err != nil {
			t.Fatal(err)
		}
		e.setReleaseWith(fakeDaemon(fakeRelease), string(old)+"# newer\n", true)
		if rc := e.run(true); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		e.wantStatus(OutcomeUpdated, ptr(fakeRelease), ptr(fakeRelease))
		if got, _ := os.ReadFile(e.script); string(got) != string(old)+"# newer\n" {
			t.Errorf("the script was not replaced from the archive")
		}
	})

	t.Run("status directory owned by another uid", func(t *testing.T) {
		const foreign = "/tmp"
		planted := filepath.Join(foreign, "status.json")
		if _, err := os.Lstat(planted); err == nil {
			t.Skipf("%s already exists; this case needs it absent to tell whether the script wrote it", planted)
		}
		before, _ := filepath.Glob(filepath.Join(foreign, ".status.*"))

		e := newScriptEnv(t, fakeInstalled, true)
		e.statusDir = foreign
		rc := e.run(true, "--check")

		if _, err := os.Lstat(planted); err == nil {
			_ = os.Remove(planted)
			t.Errorf("the script wrote %s into a directory root does not own", planted)
		}
		after, _ := filepath.Glob(filepath.Join(foreign, ".status.*"))
		if len(after) > len(before) {
			t.Errorf("the script left temporary files in %s: %v", foreign, after)
		}
		if rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
	})
}

// background is a run of the script the test does not wait for at once, so
// that a second run can be started beside it.
type background struct {
	t    *testing.T
	name string
	cmd  *exec.Cmd
	out  bytes.Buffer
	done chan struct{}
	rc   int
}

// start runs the script copy with the run's environment plus extra, in a
// process group of its own, and returns at once. Whatever is still running
// when the test ends is killed, group and all.
func (e *scriptEnv) start(name string, asRoot bool, extra []string, args ...string) *background {
	e.t.Helper()
	var cmd *exec.Cmd
	if asRoot {
		cmd = exec.Command("unshare", append([]string{"--user", "--map-root-user", "bash", e.script}, args...)...)
	} else {
		cmd = exec.Command("bash", append([]string{e.script}, args...)...)
	}
	cmd.Env = append(e.env(), extra...)
	cmd.Dir = e.dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 5 * time.Second
	b := &background{t: e.t, name: name, cmd: cmd, done: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = &b.out, &b.out
	if err := cmd.Start(); err != nil {
		e.t.Fatalf("start the %s: %v", name, err)
	}
	pgid := cmd.Process.Pid
	go func() {
		defer close(b.done)
		err := cmd.Wait()
		var exitErr *exec.ExitError
		switch {
		case err == nil:
			b.rc = 0
		case errors.As(err, &exitErr):
			b.rc = exitErr.ExitCode()
		default:
			b.rc = -2
		}
	}()
	e.t.Cleanup(func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-b.done
	})
	return b
}

func (b *background) exited() bool {
	select {
	case <-b.done:
		return true
	default:
		return false
	}
}

// wait returns the run's exit code, read from the process itself, and fails
// the test if it has not ended within 30 s.
func (b *background) wait() int {
	b.t.Helper()
	select {
	case <-b.done:
	case <-time.After(30 * time.Second):
		b.t.Fatalf("the %s has not ended after 30 s", b.name)
	}
	b.t.Logf("%s (exit %d):\n%s", b.name, b.rc, b.out.String())
	return b.rc
}

// waitUntil polls cond for up to 20 s and fails the test with what when it
// never holds.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("waited 20 s for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// holdLock takes the lock the script takes, from the test process, and keeps
// it until the test ends: a run beside it then finds it held.
func (e *scriptEnv) holdLock() {
	e.t.Helper()
	f, err := os.OpenFile(filepath.Join(e.statusDir, ".lock"), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = f.Close() })
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		e.t.Fatalf("take the lock: %v", err)
	}
}

// A check (holzkube-manager-update-check.service) and the
// hourly update (holzkube-manager-update.service) run the same script, and
// nothing ordered them. Every run that may record takes one lock in the
// status directory first, waits a bounded time for it, and gives up without
// recording when it stays held. These cases run two copies of the script
// against one set of stand-ins, as root, and stop one where the other would
// overlap it.
func TestUpdateScriptRunsOneAtATime(t *testing.T) {
	t.Parallel()
	requireUserNamespace(t)
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock (util-linux) is not installed; the script runs unlocked then")
	}

	// The race the review describes: a check that looked before the update
	// installed, and recorded after it, overwrote "updated" with "available"
	// -- for a release that was by then installed.
	t.Run("an update waits for a running check", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		gate := filepath.Join(e.dir, "list-gate")
		check := e.start("check", true, []string{"HKM_STUB_LIST_GATE=" + gate}, "--check")
		waitUntil(t, "the check to ask for the release list", func() bool { return exists(gate+".ready") || check.exited() })

		asked := filepath.Join(e.dir, "update-asked-for-the-lock")
		update := e.start("update", true, []string{"HKM_STUB_FLOCK_LOG=" + asked})
		waitUntil(t, "the update to ask for the lock or end", func() bool { return exists(asked) || update.exited() })
		if update.exited() {
			t.Errorf("the update ended while a check was looking; it must wait for it")
		}
		e.write(gate, "", 0o644)

		if rc := check.wait(); rc != 0 {
			t.Errorf("check exit = %d, want 0", rc)
		}
		if rc := update.wait(); rc != 0 {
			t.Errorf("update exit = %d, want 0", rc)
		}
		e.wantStatus(OutcomeUpdated, ptr(fakeRelease), ptr(fakeRelease))
		if got := e.binVersion(); got != "holzkube-managerd "+fakeRelease {
			t.Errorf("installed binary answers %q, want the release's", got)
		}
		info, err := os.Lstat(filepath.Join(e.statusDir, ".lock"))
		if err != nil {
			t.Fatalf("no lock file: %v", err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Errorf("lock file mode = %v, want a regular file 0600: the daemon's user could otherwise hold it", info.Mode())
		}
	})

	// The other order: the update has installed and waits for the service to
	// come up healthy; a check started then waits until it has recorded.
	t.Run("a check waits for a running update", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		gate := filepath.Join(e.dir, "health-gate")
		update := e.start("update", true, []string{"HKM_STUB_HEALTH_GATE=" + gate})
		waitUntil(t, "the update to reach its health check", func() bool { return exists(gate+".ready") || update.exited() })

		asked := filepath.Join(e.dir, "check-asked-for-the-lock")
		check := e.start("check", true, []string{"HKM_STUB_FLOCK_LOG=" + asked}, "--check")
		waitUntil(t, "the check to ask for the lock or end", func() bool { return exists(asked) || check.exited() })
		if check.exited() {
			t.Errorf("the check ended while an update was installing; it must wait for it")
		}
		e.write(gate, "", 0o644)

		if rc := update.wait(); rc != 0 {
			t.Errorf("update exit = %d, want 0", rc)
		}
		if rc := check.wait(); rc != 0 {
			t.Errorf("check exit = %d, want 0", rc)
		}
		// The check looked after the install, so it found it current.
		e.wantStatus(OutcomeCurrent, ptr(fakeRelease), ptr(fakeRelease))
	})

	// Held beyond the wait: the run gives up, says why, and records nothing --
	// the holder records, and a record written beside it is the race.
	for _, tc := range []struct {
		name, article string
		args          []string
	}{{"check", "a", []string{"--check"}}, {"update", "an", nil}} {
		t.Run(tc.article+" "+tc.name+" gives up on a held lock and records nothing", func(t *testing.T) {
			t.Parallel()
			e := newScriptEnv(t, fakeInstalled, true)
			e.recordCalls()
			before := `{"checked_at": "2026-09-28T09:00:12Z", "installed": "0.1.0", "latest": "0.1.0", "outcome": "current"}` + "\n"
			e.write(filepath.Join(e.statusDir, "status.json"), before, 0o644)
			e.holdLock()
			run := e.start(tc.name, true, []string{"HOLZKUBE_MANAGER_UPDATE_LOCK_WAIT=1"}, tc.args...)
			if rc := run.wait(); rc != 1 {
				t.Errorf("exit = %d, want 1", rc)
			}
			if out := run.out.String(); !strings.Contains(out, "ein anderer Lauf") {
				t.Errorf("the run does not say another run holds the lock:\n%s", out)
			}
			if got, err := os.ReadFile(filepath.Join(e.statusDir, "status.json")); err != nil || string(got) != before {
				t.Errorf("status.json = %q (%v), want it untouched: %q", got, err, before)
			}
			e.wantInstalledNothingAtAll(fakeInstalled)
		})
	}

	// flock(1) failing for a reason of its own is not a held lock. The run
	// goes ahead unlocked, as it did before there was a lock, rather than wait
	// and give up every hour: the hourly update must not stop on the lock.
	t.Run("an update whose flock fails goes ahead unlocked", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		run := e.start("update", true, []string{"HKM_STUB_FLOCK_FAIL=71", "HOLZKUBE_MANAGER_UPDATE_LOCK_WAIT=1"})
		if rc := run.wait(); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		if out := run.out.String(); !strings.Contains(out, "ohne Sperre") {
			t.Errorf("the run does not say it went ahead unlocked:\n%s", out)
		}
		e.wantStatus(OutcomeUpdated, ptr(fakeRelease), ptr(fakeRelease))
	})

	// A lock is the kernel's, on an open file: it ends with the last process
	// holding it. A run killed outright -- SIGKILL to the whole group, as
	// systemd's last step does -- leaves the file behind and no lock, and the
	// next run goes ahead at once.
	t.Run("a run killed while holding the lock does not hold the next", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		ready := filepath.Join(e.dir, "list-requested")
		e.extra = append(e.extra, "HKM_STUB_LIST_BLOCK="+ready)
		_ = e.runSignalled(true, ready, syscall.SIGKILL, "--check")
		if !exists(filepath.Join(e.statusDir, ".lock")) {
			t.Fatalf("the killed run left no lock file; this case needs one to show it does not hold the next run")
		}
		e.extra = []string{"HOLZKUBE_MANAGER_UPDATE_LOCK_WAIT=5"}
		if rc := e.run(true, "--check"); rc != 0 {
			t.Fatalf("exit = %d, want 0: a dead run's lock held this one", rc)
		}
		e.wantStatus(OutcomeAvailable, ptr(fakeInstalled), ptr(fakeRelease))
	})
}

// wantInstalledNothingAtAll is wantInstalledNothing for a run that gave up
// before it looked: not even the release list was asked for.
func (e *scriptEnv) wantInstalledNothingAtAll(installed string) {
	e.t.Helper()
	if got := e.binVersion(); got != "holzkube-managerd "+installed {
		e.t.Errorf("installed binary answers %q, want %q", got, "holzkube-managerd "+installed)
	}
	if _, err := os.Lstat(e.previous); !errors.Is(err, os.ErrNotExist) {
		e.t.Errorf("%s exists (%v): the run kept a previous binary", e.previous, err)
	}
	if urls, err := os.ReadFile(filepath.Join(e.dir, "curl-urls")); err == nil {
		e.t.Errorf("the run asked curl for:\n%s", urls)
	}
	if calls, err := os.ReadFile(filepath.Join(e.dir, "systemctl-calls")); err == nil {
		e.t.Errorf("the run called systemctl:\n%s", calls)
	}
}

// pyQuote is s as a Python string literal.
func pyQuote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`).Replace(s) + "'"
}

// TestUpdateScriptWaitsForARunningJob is the hourly update meeting a daemon
// that is in the middle of something.
//
// The restart an update ends with interrupts whatever job is executing: an
// upgrade stops on the node it happened to be on. The daemon says so under the
// health URL ("busy":true), and the run then installs nothing and asks again
// next hour -- for a day at most, because a job that hangs must not hold off
// the update that repairs it.
//
// Fault injected and seen red, for each of the four: the `if ... && busy` block
// removed (the first installs), `$FORCE -eq 0` removed from it (the second
// installs nothing), the age comparison turned into `true` (the third installs
// nothing), and clear_deferred removed (the fourth keeps the file).
func TestUpdateScriptWaitsForARunningJob(t *testing.T) {
	t.Parallel()
	requireUserNamespace(t)

	deferredSince := func(e *scriptEnv) string {
		data, err := os.ReadFile(filepath.Join(e.statusDir, "deferred-since"))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(data))
	}

	t.Run("a busy daemon is not restarted", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.recordCalls()
		e.extra = append(e.extra, "HKM_STUB_BUSY=1")
		out, rc := e.runOutput(true)
		if rc != 0 {
			t.Fatalf("exit = %d, want 0: waiting is not a failure\n%s", rc, out)
		}
		e.wantStatus(OutcomeAvailable, ptr(fakeInstalled), ptr(fakeRelease))
		if got := e.binVersion(); got != "holzkube-managerd "+fakeInstalled {
			t.Errorf("installed binary answers %q: the run replaced it under a running job", got)
		}
		if n := e.countCalls("systemctl-calls", "restart"); n != 0 {
			t.Errorf("systemctl restart was called %d time(s) while the daemon was executing a job", n)
		}
		if n := e.countCalls("curl-urls", "/releases/assets/"); n != 0 {
			t.Errorf("the run downloaded %d asset(s) it was not going to install", n)
		}
		if deferredSince(e) == "" {
			t.Error("the run did not write down since when it has been waiting; it would wait for ever")
		}
		if !strings.Contains(out, "--force") {
			t.Errorf("the run does not say how to install anyway:\n%s", out)
		}
	})

	t.Run("--force installs past a busy daemon", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.extra = append(e.extra, "HKM_STUB_BUSY=1")
		if rc := e.run(true, "--force"); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		e.wantStatus(OutcomeUpdated, ptr(fakeRelease), ptr(fakeRelease))
	})

	t.Run("a daemon busy for more than a day is updated anyway", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.extra = append(e.extra, "HKM_STUB_BUSY=1")
		twoDaysAgo := time.Now().Add(-48 * time.Hour).Unix()
		e.write(filepath.Join(e.statusDir, "deferred-since"), strconv.FormatInt(twoDaysAgo, 10)+"\n", 0o644)
		if rc := e.run(true); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		e.wantStatus(OutcomeUpdated, ptr(fakeRelease), ptr(fakeRelease))
		if got := deferredSince(e); got != "" {
			t.Errorf("deferred-since still says %q after the install", got)
		}
	})

	t.Run("an idle daemon is updated and the wait is forgotten", func(t *testing.T) {
		t.Parallel()
		e := newScriptEnv(t, fakeInstalled, true)
		e.write(filepath.Join(e.statusDir, "deferred-since"), strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10)+"\n", 0o644)
		if rc := e.run(true); rc != 0 {
			t.Fatalf("exit = %d, want 0", rc)
		}
		e.wantStatus(OutcomeUpdated, ptr(fakeRelease), ptr(fakeRelease))
		if got := deferredSince(e); got != "" {
			t.Errorf("deferred-since still says %q: the next busy hour would count from a wait that is over", got)
		}
	})
}
