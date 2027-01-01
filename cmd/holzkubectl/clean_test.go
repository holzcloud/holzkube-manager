// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"net/http"
	"strings"
	"testing"
	"unicode"
)

// hostile is a hostname as a tampered node could report it: an escape sequence
// that erases the screen, a newline with a forged row, a carriage return, an
// 8-bit escape introducer and a direction override. Written as JSON escapes.
const hostile = `x\u001b[2J\nforged-row\trunning\rover\u009b31m\u202etxt`

// onlyLayout fails on any character a terminal would act on, beyond the line
// breaks this tool prints itself.
func onlyLayout(t *testing.T, what, out string) {
	t.Helper()
	for _, r := range out {
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			t.Errorf("%s carries %U to the terminal: %q", what, r, out)
			return
		}
	}
}

// TestNothingTheServerSaysReachesTheTerminalAsAControlCharacter.
func TestNothingTheServerSaysReachesTheTerminalAsAControlCharacter(t *testing.T) {
	instance(t, answer(`{"machines":[
		{"id":"m-1","cluster":"`+hostile+`","role":"worker","stage":"running",
		 "labels":{"`+hostile+`":"`+hostile+`"},
		 "hostname":{"value":"`+hostile+`","available":true},
		 "addr":{"available":false,"unavailable_reason":"`+hostile+`"},
		 "talos_version":{"value":"v1.13.9","available":true}}
	]}`))

	out, err := capture(t, "nodes")
	if err != nil {
		t.Fatalf("nodes: %v", err)
	}
	onlyLayout(t, "the node table", out)
	if got := strings.Count(out, "\n"); got != 2 {
		t.Errorf("one node is a header and one row, got %d lines:\n%q", got, out)
	}
}

func TestARefusalAndADownloadedFileAreCleanedToo(t *testing.T) {
	instance(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/kubeconfig") {
			_, _ = w.Write([]byte("apiVersion: v1\r\nname: a\x1b]0;title\a\n\tkeep: tab\n"))
			return
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"detail":"` + hostile + `","code":"conflict.x"}`))
	}))

	out, err := capture(t, "kubeconfig", "c-1")
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	if want := "apiVersion: v1\nname: a?]0;title?\n\tkeep: tab\n"; out != want {
		t.Errorf("the file came out as %q, want %q", out, want)
	}

	_, err = capture(t, "clusters")
	if err == nil {
		t.Fatal("the refusal was not reported")
	}
	onlyLayout(t, "the refusal", err.Error())
}

// TestJSONIsTheServersAnswer: a script reads it, and --json promises no opinion
// of this tool's about its bytes.
func TestJSONIsTheServersAnswer(t *testing.T) {
	const body = `{"machines":[{"id":"` + hostile + `"}]}` + "\n"
	instance(t, answer(body))

	out, err := capture(t, "nodes", "--json")
	if err != nil {
		t.Fatalf("nodes --json: %v", err)
	}
	if out != body {
		t.Errorf("--json changed the answer: %q", out)
	}
}
