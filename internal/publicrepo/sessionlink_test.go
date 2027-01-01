// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package publicrepo

import (
	"errors"
	"os/exec"
	"regexp"
	"testing"
)

// A link to an assistant's working session is for the person who ran it, and a
// public repository shows it to everybody.
var sessionLink = regexp.MustCompile(`claude\.ai/code/session|(?m)^Claude-Session:`)

func TestTheSessionLinkPatternFindsWhatItIsFor(t *testing.T) {
	for _, s := range []string{"https://claude.ai/code/" + "session_01abc", "x\n" + "Claude-Session: y"} {
		if !sessionLink.MatchString(s) {
			t.Errorf("%q is not recognised", s)
		}
	}
	if sessionLink.MatchString("Co-Authored-By: Claude <noreply@anthropic.com>") {
		t.Error("the co-author line is taken for a session link")
	}
}

func TestNoSessionLinkIsPublished(t *testing.T) {
	for name, args := range map[string][]string{
		"a commit message": append([]string{"log", "--format=%B"}, everyRef...),
		"a tag message":    {"for-each-ref", "refs/tags", "--format=%(contents)"},
		"a tracked file":   {"grep", "-I", "-h", "-e", "claude.ai/code/" + "session", "-e", "^Claude-Session" + ":", "--", "."},
	} {
		out, err := exec.Command("git", append([]string{"-C", "../.."}, args...)...).Output()
		// git grep answers 1 when it finds nothing.
		var exit *exec.ExitError
		if args[0] == "grep" && errors.As(err, &exit) && exit.ExitCode() == 1 {
			continue
		}
		if err != nil {
			t.Fatalf("git %s: %v", args[0], err)
		}
		if sessionLink.Match(out) {
			t.Errorf("%s carries a session link; take it out before it is pushed", name)
		}
	}
}
