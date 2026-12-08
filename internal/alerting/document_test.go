// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
)

var documentAt = time.Date(2026, 10, 16, 8, 5, 0, 0, time.UTC)

// goldenDelivery is what testdata/document-v1.json was written for.
func goldenDelivery() alerting.Delivery {
	cluster := alerting.Ref{ID: "c1", Name: "R&D"}
	return alerting.Delivery{
		ID: "d_3f9c0a6e51b24f08", Kind: alerting.DocumentAttention, CreatedAt: documentAt,
		Events: []alerting.Event{
			{
				ID: "e_91b2c4d0a7e35f61", Key: "node-unreachable/n_7d41e8b2c9a05f36", Kind: alerting.KindNodeUnreachable,
				Transition: alerting.TransitionAttention, Severity: alerting.SeverityCritical,
				Cluster: cluster, Node: alerting.Ref{ID: "n_7d41e8b2c9a05f36", Name: "cp-1"},
				Since: documentAt.Add(-5 * time.Minute), Sentence: "cp-1 (R&D) is not reachable.",
			},
			{
				ID: "e_5a07c1d9b3f24e86", Key: "backup-overdue/c1", Kind: alerting.KindBackupOverdue,
				Transition: alerting.TransitionRecovered, Severity: alerting.SeverityWarning,
				Cluster: cluster, Sentence: "The etcd snapshots of R&D are on schedule again.",
			},
		},
		Open: 2, More: 3,
	}
}

func golden(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/document-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSuffix(raw, []byte("\n"))
}

type document struct {
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	Title   string `json:"title"`
	Message string `json:"message"`
	Text    string `json:"text"`
	Open    int    `json:"open"`
	Events  []struct {
		Sentence string `json:"sentence"`
	} `json:"events"`
	More int `json:"more"`
}

func built(t *testing.T, d alerting.Delivery) ([]byte, document) {
	t.Helper()
	raw, err := alerting.Build(d)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	var doc document
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, raw)
	}
	return raw, doc
}

func TestTheDocumentMatchesTheGolden(t *testing.T) {
	got, _ := built(t, goldenDelivery())
	if want := golden(t); !bytes.Equal(got, want) {
		t.Errorf("the document is a published interface and differs from testdata/document-v1.json:\n got %s\nwant %s", got, want)
	}
}

// keysOf returns the keys of a JSON object in the order they are written.
func keysOf(t *testing.T, object []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(object))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not an object: %v %v", tok, err)
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		key, ok := tok.(string)
		if !ok {
			t.Fatalf("not a key: %v", tok)
		}
		keys = append(keys, key)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

// The words a receiver matches on are written out here. Changing one changes
// what scripts out there compare against.
func TestTheVocabularyIsPinned(t *testing.T) {
	var kinds []string
	for _, k := range alerting.Kinds() {
		kinds = append(kinds, string(k))
	}
	for name, c := range map[string]struct{ got, want []string }{
		"condition": {kinds, []string{
			"node-unreachable", "node-temperature", "node-disk", "host",
			"backup-overdue", "client-certificate", "cluster-certificate", "config-drift",
		}},
		"transition": {
			[]string{
				string(alerting.TransitionAttention), string(alerting.TransitionWorsened),
				string(alerting.TransitionRecovered), string(alerting.TransitionBaseline),
			},
			// baseline is only in the list on the card, never in a document.
			[]string{"attention", "worsened", "recovered", "baseline"},
		},
		"severity": {
			[]string{string(alerting.SeverityWarning), string(alerting.SeverityCritical)},
			[]string{"warning", "critical"},
		},
		"kind": {
			[]string{alerting.DocumentAttention, alerting.DocumentTest},
			[]string{"attention", "test"},
		},
		"class": {
			[]string{
				string(alerting.ClassOK), string(alerting.ClassTimeout), string(alerting.ClassUnreachable),
				string(alerting.ClassTLS), string(alerting.ClassRefused), string(alerting.ClassRateLimited),
				string(alerting.ClassServer), string(alerting.ClassRedirect), string(alerting.ClassBadAddress),
				string(alerting.ClassCancelled), string(alerting.ClassDryRun),
			},
			[]string{
				"ok", "timeout", "unreachable", "tls", "refused-by-endpoint", "rate-limited",
				"server-error", "redirect", "bad-address", "cancelled", "dry-run",
			},
		},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s: %q, want %q", name, c.got, c.want)
		}
	}
	if alerting.DocumentVersion != 1 {
		t.Errorf("DocumentVersion = %d", alerting.DocumentVersion)
	}

	// The keys, read from the golden and from what Build writes.
	produced, _ := built(t, goldenDelivery())
	for name, raw := range map[string][]byte{"golden": golden(t), "built": produced} {
		want := []string{"version", "kind", "delivery_id", "created_at", "source", "title", "message", "text", "open", "events", "more"}
		if got := keysOf(t, raw); !slices.Equal(got, want) {
			t.Errorf("%s: top keys %q, want %q", name, got, want)
		}
		var doc struct {
			Events []json.RawMessage `json:"events"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Events) == 0 {
			t.Fatalf("%s: no events: %v", name, err)
		}
		want = []string{"id", "condition", "key", "transition", "severity", "cluster", "node", "since", "sentence"}
		if got := keysOf(t, doc.Events[0]); !slices.Equal(got, want) {
			t.Errorf("%s: event keys %q, want %q", name, got, want)
		}
	}
}

func TestTheDocumentIsByteIdenticalOnEveryRetry(t *testing.T) {
	d := goldenDelivery()
	// A clock's reading, as a tracker would put it there.
	d.CreatedAt = documentAt.Add(123456789 * time.Nanosecond)
	first, _ := built(t, d)

	time.Sleep(2 * time.Millisecond)
	d.Attempts++
	d.LastClass, d.LastStatus = string(alerting.ClassServer), 503
	d.NextAttemptAt = d.CreatedAt.Add(time.Minute)
	second, _ := built(t, d)

	// And after a restart, from the stored state.
	st := alerting.NewState()
	st.Pending = &d
	raw, err := st.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var restored alerting.State
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	third, _ := built(t, *restored.Pending)

	if !bytes.Equal(first, second) || !bytes.Equal(first, third) {
		t.Errorf("a retry says something else:\n%s\n%s\n%s", first, second, third)
	}
	// Whole seconds, so that the form of a time does not depend on its value.
	if !bytes.Contains(first, []byte(`"created_at":"2026-10-16T08:05:00Z"`)) {
		t.Errorf("created_at is not the delivery's time in whole seconds: %s", first)
	}
}

// events makes n events of one transition, each with a sentence of length runes.
func events(n, length int, transition alerting.Transition) []alerting.Event {
	out := make([]alerting.Event, 0, n)
	for i := range n {
		head := fmt.Sprintf("n%02d ", i)
		out = append(out, alerting.Event{
			ID: fmt.Sprintf("e_%02d", i), Key: fmt.Sprintf("node-disk/m%02d", i), Kind: alerting.KindNodeDisk,
			Transition: transition, Severity: alerting.SeverityWarning,
			Sentence: head + strings.Repeat("ä", length-utf8.RuneCountInString(head)-1) + ".",
		})
	}
	return out
}

func TestTheTitleAndTheHelperKeys(t *testing.T) {
	attention := func(parts ...[]alerting.Event) alerting.Delivery {
		return alerting.Delivery{
			ID: "d_1", Kind: alerting.DocumentAttention, CreatedAt: documentAt, Events: slices.Concat(parts...),
		}
	}
	for _, c := range []struct {
		name  string
		d     alerting.Delivery
		title string
	}{
		{"one", attention(events(1, 20, alerting.TransitionAttention)), "1 thing needs attention"},
		{"three", attention(events(2, 20, alerting.TransitionAttention), events(1, 20, alerting.TransitionWorsened)), "3 things need attention"},
		{"with a recovery", attention(events(2, 20, alerting.TransitionAttention), events(1, 20, alerting.TransitionRecovered)), "2 things need attention, 1 recovered"},
		{"one recovery", attention(events(1, 20, alerting.TransitionRecovered)), "1 thing is back to normal"},
		{"recoveries only", attention(events(3, 20, alerting.TransitionRecovered)), "3 things are back to normal"},
		{"setup", alerting.Delivery{Kind: alerting.DocumentTest, Purpose: alerting.PurposeSetup}, "holzkube-manager alerts are set up"},
		{"test", alerting.Delivery{Kind: alerting.DocumentTest, Purpose: alerting.PurposeManual}, "holzkube-manager test message"},
	} {
		_, doc := built(t, c.d)
		if doc.Title != c.title {
			t.Errorf("%s: title %q, want %q", c.name, doc.Title, c.title)
		}
		if doc.Message == "" || doc.Title == "" || doc.Text != doc.Title+"\n"+doc.Message {
			t.Errorf("%s: title %q, message %q, text %q", c.name, doc.Title, doc.Message, doc.Text)
		}
		var sentences []string
		for _, e := range doc.Events {
			sentences = append(sentences, e.Sentence)
		}
		if c.d.Kind == alerting.DocumentAttention && doc.Message != strings.Join(sentences, "\n") {
			t.Errorf("%s: message %q is not the sentences line by line", c.name, doc.Message)
		}
	}
}

// capped checks a message that had to be cut: only whole sentences, and a last
// line that counts what is missing from it.
func capped(t *testing.T, name string, doc document, total int) {
	t.Helper()
	for field, s := range map[string]string{"message": doc.Message, "text": doc.Text} {
		if n := utf8.RuneCountInString(s); n > 3500 {
			t.Errorf("%s: %s has %d characters", name, field, n)
		}
		if !utf8.ValidString(s) || strings.ContainsRune(s, utf8.RuneError) {
			t.Errorf("%s: %s was cut inside a character", name, field)
		}
	}
	lines := strings.Split(doc.Message, "\n")
	whole := lines[:len(lines)-1]
	for i, line := range whole {
		if i >= len(doc.Events) || line != doc.Events[i].Sentence {
			t.Errorf("%s: line %d is not a whole sentence: %q", name, i, line)
		}
	}
	if want := fmt.Sprintf("…and %d more", total-len(whole)); lines[len(lines)-1] != want {
		t.Errorf("%s: last line %q, want %q", name, lines[len(lines)-1], want)
	}
}

func TestTheMessageIsCapped(t *testing.T) {
	d := alerting.Delivery{Kind: alerting.DocumentAttention, Events: events(60, 100, alerting.TransitionAttention)}
	_, doc := built(t, d)
	capped(t, "sixty events", doc, 60)

	d = alerting.Delivery{Kind: alerting.DocumentAttention, Events: events(20, 290, alerting.TransitionAttention), More: 7}
	_, doc = built(t, d)
	capped(t, "long sentences", doc, 27)
	if len(doc.Events) != 20 {
		t.Errorf("the cut of the message took events with it: %d", len(doc.Events))
	}
	// Cut, but no further than it has to be.
	if n := utf8.RuneCountInString(doc.Text); n < 3500-300 {
		t.Errorf("text has only %d characters", n)
	}

	d = alerting.Delivery{Kind: alerting.DocumentAttention, Events: events(1, 1000, alerting.TransitionAttention)}
	_, doc = built(t, d)
	if got := doc.Events[0].Sentence; utf8.RuneCountInString(got) != 300 || !strings.HasSuffix(got, "ä…") {
		t.Errorf("a long sentence: %d characters, ends %q", utf8.RuneCountInString(got), got[len(got)-8:])
	}
	if doc.Message != doc.Events[0].Sentence {
		t.Errorf("the message carries the sentence uncut")
	}
}

func TestAtMostTwentyEvents(t *testing.T) {
	d := alerting.Delivery{Kind: alerting.DocumentAttention, Events: events(25, 20, alerting.TransitionAttention), More: 2}
	_, doc := built(t, d)
	if len(doc.Events) != 20 || doc.More != 7 {
		t.Errorf("%d events, more %d, want 20 and 7", len(doc.Events), doc.More)
	}
	if !strings.HasSuffix(doc.Message, "\n…and 7 more") || doc.Title != "20 things need attention" {
		t.Errorf("title %q, message ends %q", doc.Title, doc.Message[len(doc.Message)-20:])
	}
}

func TestAHostileSentenceCannotLeaveTheJSON(t *testing.T) {
	hostile := "a \"b\", \"more\":99}\n\t</script> <b>&amp;</b> " + string(rune(0x2028)) + " c:\\d \x01 \U0001F525"
	d := goldenDelivery()
	d.Events[0].Sentence = hostile
	d.Events[0].Node.Name = hostile
	raw, doc := built(t, d)
	if !json.Valid(raw) {
		t.Fatalf("not valid JSON: %s", raw)
	}
	if doc.Events[0].Sentence != hostile {
		t.Errorf("sentence reads back as %q, want %q", doc.Events[0].Sentence, hostile)
	}
	if doc.More != 3 || doc.Version != 1 || len(doc.Events) != 2 {
		t.Errorf("the sentence changed the document: version %d, more %d, %d events", doc.Version, doc.More, len(doc.Events))
	}
}

func TestATestDocumentHasNoEventsAndNeverNull(t *testing.T) {
	setup := alerting.Delivery{
		ID: "d_1", Kind: alerting.DocumentTest, Purpose: alerting.PurposeSetup, CreatedAt: documentAt,
		Lines: []string{"cp-1 (homelab) is not reachable.", "The etcd snapshots of homelab are overdue.", "This host: / is 91 % full."},
		Open:  3,
	}
	raw, doc := built(t, setup)
	if !bytes.Contains(raw, []byte(`"events":[]`)) || doc.Kind != "test" || doc.Open != 3 {
		t.Errorf("setup: %s", raw)
	}
	if want := strings.Join(setup.Lines, "\n"); doc.Message != want {
		t.Errorf("setup: message %q, want %q", doc.Message, want)
	}

	// Only ten lines are kept with a delivery; the rest is counted.
	setup.Open = 14
	_, doc = built(t, setup)
	if !strings.HasSuffix(doc.Message, "\n…and 11 more") {
		t.Errorf("setup with more open than listed: message %q", doc.Message)
	}

	setup.Lines, setup.Open = nil, 0
	raw, doc = built(t, setup)
	if !bytes.Contains(raw, []byte(`"events":[]`)) || doc.Message != "Nothing needs attention right now." {
		t.Errorf("setup with nothing open: %s", raw)
	}

	manual := alerting.Delivery{ID: "d_2", Kind: alerting.DocumentTest, Purpose: alerting.PurposeManual, CreatedAt: documentAt, Open: 4}
	raw, doc = built(t, manual)
	if !bytes.Contains(raw, []byte(`"events":[]`)) || doc.Message != "This is a test. Alerts from holzkube-manager arrive here." {
		t.Errorf("manual test: %s", raw)
	}

	// No events and no list of them at all.
	raw, _ = built(t, alerting.Delivery{Kind: alerting.DocumentAttention})
	if bytes.Contains(raw, []byte("null")) {
		t.Errorf("null in the document: %s", raw)
	}
}

// The document is made of record names and sentences. What the delivery carries
// for its own bookkeeping stays at home.
func TestNoAddressNoPathNoErrorInTheDocument(t *testing.T) {
	d := goldenDelivery()
	d.Events[0].Cluster.Name, d.Events[0].Node.Name = "cluster-MARK", "node-MARK"
	d.Events[0].Sentence = "node-MARK (cluster-MARK) is not reachable."
	d.Purpose, d.Attempts = alerting.PurposeManual, 3
	d.LastClass, d.LastStatus = "refused-by-endpoint", 418
	d.NextAttemptAt = documentAt.Add(time.Hour)
	d.Lines = []string{"https://ntfy.example.com/holzkube"}
	raw, _ := built(t, d)
	for _, absent := range []string{"://", "secret", "ntfy", "refused-by-endpoint", "418", "attempts", "next_attempt", "last_class", "purpose", "lines"} {
		if bytes.Contains(raw, []byte(absent)) {
			t.Errorf("%q is in the document: %s", absent, raw)
		}
	}
	for _, present := range []string{"node-MARK", "cluster-MARK"} {
		if !bytes.Contains(raw, []byte(present)) {
			t.Errorf("%q is missing: %s", present, raw)
		}
	}
}
