// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

// Package publicrepo holds no code. Its test keeps the identifiers of the one
// real installation out of a repository anybody can read.
//
// The repository went public on 2026-09-03 after a commit took the host's LAN
// address, its name and its public name out of the tree. Two weeks later they
// were all back -- in tests, in notes, in agent instructions -- because a
// session working against the real cluster wrote down what it saw, and nothing
// stopped it. On 2026-09-26 they came out again, from the history too, and this
// test is what keeps them out.
//
// The forbidden values are listed as SHA-256 hashes, never as text: a list of
// them in plain text would itself be the leak, and a failure message here is
// printed into a public CI log, so it names the file, the line and the hash
// and never the value. The hashes of short values (an IPv4 address) can be
// reversed by trying them all; what the hash buys is that the value is not in
// the tree for a search engine or a casual reader, not that it is secret.
//
// To add one: sha256 of the value in lower case, e.g.
//
//	printf '%s' 'host.example.org' | sha256sum
package publicrepo

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// forbidden are the hashes of the installation's host names, public name,
// addresses, mail addresses, one MAC and the home directories that turned up
// in paths.
var forbidden = map[string]bool{
	"6f00653d74f8b04d975a502c2fd194bb89c20475e141fd24fc214a8f98b56022": true,
	"c45b6f8506266b58afd6b6a2421b82292d5afd5a17f0582af51dc5a258491e16": true,
	"5c3f49ad4047e860f36902c367e7369adede7f9624638150fd53090985b9cb75": true,
	"832d8e61d63506301b5c9866bf0c13ada114311dac8a429eb81dd6dcc1c16112": true,
	"f914f9591cc76287eba6d693580e6c9db0367f38861003ff3aac325258d7a3e8": true,
	"e4176a883e1489aebe884251d01d2059e4f3e2b0eea17aa67e81b321575cce4c": true,
	"1592c3952e233b3a08f6d0e45954cf44248b0e35feb984622f1128a5785c393e": true,
	"1f06968bec4ba6f122172d9ae1ecd0adade2a34b9b7042cc6fffd186a5e9df7c": true,
	"ac5651b2d6b17937d2fe506f7fe8de83ae6919aa9b356bf7da6f8f3c456a6f11": true,
	"94a291e5e946398d0cb4a0bb3a6e3376c4b095f97022f30a906237923cca059f": true,
	"f4b498c3e2341152c7f1cce9994028c1d8460473b3ad8bd6623138342edeb04a": true,
	"dfe0bb9af542f87fb2c6ff9097d65da309ec319f9e95edb1cff26ebf08b27fc5": true,
	"d2ea9f9397b6d90809580075e62c220c2c763d34875748fe9f717899eab5979a": true,
	// A node of the cluster itself, found 2026-10-03 as the placeholder of the
	// import form, in the tree and in every release.
	"b3461db8f04ddc5aee82622dab12ea01f2fdc2c1b2932417a8de806c1e66281d": true,
	// The host names' common prefix on its own: a comment quoting how a name
	// broke across lines carries the prefix and never the whole name.
	"584c01d0704b9d8911e5ebf08cdb20114b4d02781f5799b947882ea0f6004d39": true,
	// Seen 2026-11-26 in the operator's SSH configuration and the production
	// journal: the second host of the installation, and the machine ID of a
	// node of the real cluster (Talos machine UUIDs are per machine and stable).
	"a86a19f697da3b51004df75e9a78dded8a3119f03e4052f6fb7b370299597c32": true,
	"650d8f5c2c9ca7a4de574993528ff2a92cb139538b432589d44ac99e12f0f25f": true,
	// A second node of the real cluster, same source, same day.
	"143119b1bceb06f6008c048a681331d07186d3e3a70ccecc276e190ab1b37914": true,
	// The MAC of a device on the operator's LAN, read from the production
	// host's neighbour table on 2026-11-26.
	"b4dd84de345dc7bdc1286e108621dbcb5fec632a7b278a55c4c8d8386f75531f": true,
	// The production host's name, confirmed by the operator on 2026-12-04
	// after it had stood in the demo fixtures and tests as if invented; its
	// siblings and its prefix on its own, for the same reason as above.
	"6a71d3c5a236bd6d946adb9e17bba6115d62b671481e83251c6cf27ba36c8493": true,
	"22e3b60f7320d35c5b84517ca32e303abeffb9eb9d6d065ae71ef7677c81a370": true,
	"f7c1473f414b18921c43cdacd2de11e3dc402fe4595b7f753da31f88c27c3de6": true,
	"b581fcbd115525617ac7d50411552f3d05c6cb7cec2ca090d123669b443ce3b7": true,
}

// The shapes a value is cut out of a line in. A dotted name is also tried
// with each leading label removed, so a subdomain of a forbidden name is
// caught too.
var (
	mailShape   = regexp.MustCompile(`[a-z0-9._%+-]+@[a-z0-9-]+(?:\.[a-z0-9-]+)+`)
	dottedShape = regexp.MustCompile(`[a-z0-9-]+(?:\.[a-z0-9-]+)+`)
	wordShape   = regexp.MustCompile(`[a-z0-9]+(?:-[a-z0-9]+)*`)
	macShape    = regexp.MustCompile(`[0-9a-f]{2}(?::[0-9a-f]{2}){5}`)
	homeShape   = regexp.MustCompile(`/(?:users|home)/[a-z0-9_-]+`)
	ipv6Shape   = regexp.MustCompile(`[0-9a-f]{0,4}(?::[0-9a-f]{0,4}){2,7}`)
)

// macInAddress is the MAC an IPv6 address was derived from, or "" when it was
// not. An interface that builds its link-local address the EUI-64 way spells
// its MAC out inside it: the universal bit flipped and ff:fe in the middle. A
// guard that only knows the colon-separated form lets that one through.
func macInAddress(s string) string {
	ip := net.ParseIP(s)
	if ip == nil || ip.To4() != nil || ip[11] != 0xff || ip[12] != 0xfe {
		return ""
	}
	return net.HardwareAddr{ip[8] ^ 2, ip[9], ip[10], ip[13], ip[14], ip[15]}.String()
}

// candidates is every value on a line that could be one of the forbidden ones.
// Backslashes go first: a test that matches a name with a regular expression
// writes its dots as \. and would otherwise carry the name past every shape.
func candidates(line string) []string {
	line = strings.ToLower(strings.ReplaceAll(line, `\`, ""))
	var out []string
	for _, re := range []*regexp.Regexp{mailShape, wordShape, macShape, homeShape} {
		out = append(out, re.FindAllString(line, -1)...)
	}
	for _, address := range ipv6Shape.FindAllString(line, -1) {
		if mac := macInAddress(address); mac != "" {
			out = append(out, mac)
		}
	}
	for _, name := range dottedShape.FindAllString(line, -1) {
		for {
			out = append(out, name)
			dot := strings.IndexByte(name, '.')
			if dot < 0 {
				break
			}
			name = name[dot+1:]
		}
	}
	return out
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestTheShapesFindWhatTheyAreFor(t *testing.T) {
	line := `see https://a.manager.example.org:8443, mail me@example.org, 02:00:00:00:00:01 at 10.0.0.30/24 on srv-a-01 in /Users/op/x, /as you@example\.net/, /10\.0\.0\.31/, fe80::ff:fe00:2/64`
	want := []string{"manager.example.org", "me@example.org", "02:00:00:00:00:01", "10.0.0.30", "srv-a-01", "/users/op", "you@example.net", "10.0.0.31", "02:00:00:00:00:02"}
	got := map[string]bool{}
	for _, c := range candidates(line) {
		got[c] = true
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("candidates(%q) does not include %q", line, w)
		}
	}
}

func TestNoIdentifierOfTheRealInstallationIsInTheTree(t *testing.T) {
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
		if name == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			// Listed by git and gone from the disk: deleted in the working
			// tree and not yet committed. Nothing there to leak.
			continue
		}
		if bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		checked++
		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for n := 1; scanner.Scan(); n++ {
			for _, c := range candidates(scanner.Text()) {
				if h := hashOf(c); forbidden[h] {
					t.Errorf("%s:%d carries an identifier of the real installation (sha256 %s); "+
						"replace it with a documentation value such as 192.168.1.10, "+
						"homeserver or example.com", name, n, h[:12])
				}
			}
		}
		if err := scanner.Err(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if checked < 100 {
		t.Fatalf("checked only %d files; the walk is not seeing the repository", checked)
	}
}

// TestNoIdentifierOfTheRealInstallationIsInTheHistory scans every commit, on
// every branch and tag: author, committer, message and every line a commit
// touched, and every tag's name, tagger and message.
//
// The tree test above is not enough, and the repository learned that twice. A
// value that was committed and removed in the next commit is gone from the
// tree and is still a git clone away, and "take it out" is a commit that
// leaves it there. On 2026-10-03 the history of main still carried all of
// them, 26 commits deep, a week after the identifiers had "come out"; the
// history was rewritten then, and this is what keeps it clean.
func TestNoIdentifierOfTheRealInstallationIsInTheHistory(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	findings, lines, err := scanHistory(root, forbidden)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		t.Errorf("%s carries an identifier of the real installation (sha256 %s) in its %s; "+
			"it is in the history for good once pushed -- amend the commit, or make the "+
			"tag again, before it leaves this machine", f.object, f.hash[:12], f.where)
	}
	if lines < 1000 {
		t.Fatalf("scanned only %d lines of history; the log is not seeing the repository", lines)
	}
}

// finding is one forbidden value in the history of a repository.
type finding struct {
	object, where, hash string
}

// scanHistory reads every commit of every ref in root and reports each value
// whose hash is in banned, once per object. It also counts the lines it read.
func scanHistory(root string, banned map[string]bool) ([]finding, int, error) {
	var out []finding
	lines := 0
	reported := map[string]bool{}
	// read runs one git command whose output marks the start of each object
	// with a line "@@OBJECT <hash> ...".
	read := func(kind, where string, args ...string) error {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		pipe, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("git %s: %w", args[0], err)
		}
		scanner := bufio.NewScanner(pipe)
		scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		object := kind + " ?"
		for scanner.Scan() {
			line := scanner.Text()
			if rest, ok := strings.CutPrefix(line, "@@OBJECT "); ok {
				object = kind + " " + strings.Fields(rest)[0]
			}
			lines++
			for _, c := range candidates(line) {
				if h := hashOf(c); banned[h] && !reported[object+h] {
					reported[object+h] = true
					out = append(out, finding{object, where, h})
				}
			}
		}
		if err := scanner.Err(); err != nil {
			return fmt.Errorf("reading git %s: %w", args[0], err)
		}
		if err := cmd.Wait(); err != nil {
			return fmt.Errorf("git %s: %w", args[0], err)
		}
		return nil
	}
	if err := read("commit", "author, committer, message or in a line it touched",
		"log", "--all", "-p", "--no-color", "--format=@@OBJECT %h %s%n%an %ae%n%cn %ce%n%b"); err != nil {
		return nil, 0, err
	}
	// An annotated tag is an object of its own, with a tagger and a message no
	// log prints. It is named by its hash: its name may be the leak.
	if err := read("tag", "name, tagger or message",
		"for-each-ref", "refs/tags",
		"--format=@@OBJECT %(objectname:short)%0a%(refname:short)%0a%(taggername) %(taggeremail)%0a%(contents)"); err != nil {
		return nil, 0, err
	}
	return out, lines, nil
}
