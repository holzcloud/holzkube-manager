// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
)

// What the documentation claims about alerts, held against it. Prose nobody
// reads again goes stale by itself, and here a stale sentence is one an operator
// relies on: that a message would come, or that none ever does.

// repoFile reads a file of the repository, named from its root.
func repoFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(name)))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(data)
}

// flat is the text in lower case on one line, so that a sentence is found
// wherever it happens to wrap.
func flat(s string) string { return strings.Join(strings.Fields(strings.ToLower(s)), " ") }

// section is what stands under a heading of the second level, up to the next.
func section(t *testing.T, name, heading string) string {
	t.Helper()
	_, rest, found := strings.Cut(repoFile(t, name), "\n## "+heading+"\n")
	if !found {
		t.Fatalf("%s has no section %q", name, "## "+heading)
	}
	body, _, _ := strings.Cut(rest, "\n## ")
	return body
}

// sources are the files under dir with one of the endings, tests left out.
func sources(t *testing.T, dir string, endings ...string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join("..", "..", filepath.FromSlash(dir)))
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.Contains(name, "_test.") || strings.Contains(name, ".test.") {
			continue
		}
		for _, ending := range endings {
			if strings.HasSuffix(name, ending) {
				out = append(out, dir+"/"+name)
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("no sources under %s: this test would pass on nothing", dir)
	}
	return out
}

func TestTheDocumentationSaysWhatTheProductDoes(t *testing.T) {
	t.Parallel()
	documents := []string{"README.md", "docs/guide.md", "docs/api-contract.md"}

	t.Run("no document says the product never alerts", func(t *testing.T) {
		t.Parallel()
		for _, name := range append([]string{"internal/metrics/metrics.go", "web/src/routes/settings.tsx"}, documents...) {
			text := flat(repoFile(t, name))
			for _, claim := range []string{"does not alert", "never alert", "doesn't alert"} {
				if strings.Contains(text, claim) {
					t.Errorf("%s says %q, and the product sends alerts", name, claim)
				}
			}
		}
	})

	// A receiver is named as one that works with this document only after
	// somebody has sent the document to it. For this one nobody has, and it is
	// not even clear that it takes the shape.
	t.Run("no document names a service nobody tried", func(t *testing.T) {
		t.Parallel()
		names := append([]string{}, documents...)
		names = append(names, sources(t, "web/src/components", ".tsx", ".ts")...)
		names = append(names, sources(t, "internal/alerting", ".go")...)
		for _, name := range names {
			if strings.Contains(flat(repoFile(t, name)), "gotify") {
				t.Errorf("%s names a service this project has not tried", name)
			}
		}
	})

	t.Run("the guide has the alerts section with its limits", func(t *testing.T) {
		t.Parallel()
		text := flat(section(t, "docs/guide.md", "Alerts"))
		for what, word := range map[string]string{
			"what a dry run does":                      "--dry-run",
			"where the address is kept":                "settings.json",
			"where the state is kept":                  "alerting/state.json",
			"that the address is a secret":             "secret",
			"that a machine that is off sends nothing": "nothing leaves",
			"that a rolled back version loses it":      "rolled back",
			"that there is no heartbeat":               "heartbeat",
			"that a mountpoint goes to the receiver":   "mountpoint",
			"that a volume's own name goes with it":    "/var/mnt/<name>",
			"that a node's UUID does not go":           "hardware uuid",
		} {
			if !strings.Contains(text, word) {
				t.Errorf("the Alerts section of the guide does not say %s (looked for %q)", what, word)
			}
		}
	})

	t.Run("the data directory lists alerting", func(t *testing.T) {
		t.Parallel()
		_, rest, found := strings.Cut(section(t, "docs/guide.md", "Data directory"), "```\n")
		if !found {
			t.Fatal("the data directory section has no listing")
		}
		listing, _, _ := strings.Cut(rest, "```")
		for line := range strings.Lines(listing) {
			if strings.HasPrefix(line, "alerting/") {
				return
			}
		}
		t.Error("the listing of the data directory has no line for alerting/")
	})

	t.Run("the readme says it", func(t *testing.T) {
		t.Parallel()
		if !strings.Contains(section(t, "README.md", "What it does"), "\n- **Alerts:**") {
			t.Error(`README.md has no "- **Alerts:**" point under "What it does"`)
		}
	})

	t.Run("the contract says what dry-run does to alerts", func(t *testing.T) {
		t.Parallel()
		if !strings.Contains(flat(section(t, "docs/api-contract.md", "Dry-run")), "alert") {
			t.Error("the Dry-run section of the contract does not mention alerts")
		}
	})

	t.Run("the vocabulary the guide names is the product's", func(t *testing.T) {
		t.Parallel()
		text := section(t, "docs/guide.md", "Alerts")
		for _, kind := range alerting.Kinds() {
			if !strings.Contains(text, "`"+string(kind)+"`") {
				t.Errorf("the Alerts section of the guide does not name `%s`", kind)
			}
		}
	})
}
