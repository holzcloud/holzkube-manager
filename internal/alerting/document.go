// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// DocumentVersion is the version a receiver reads first.
const DocumentVersion = 1

const (
	documentSource = "holzkube-manager"

	// maxMessageRunes bounds message and text. ntfy, one of the receivers this
	// is meant to reach, takes 4096 bytes.
	maxMessageRunes = 3500

	// maxSentenceRunes bounds one sentence. It is made of record names, which
	// the operator may have made long.
	maxSentenceRunes = 300

	titleSetup     = "holzkube-manager alerts are set up"
	titleTest      = "holzkube-manager test message"
	sentenceTest   = "This is a test. Alerts from holzkube-manager arrive here."
	sentenceNoOpen = "Nothing needs attention right now."
)

// Document is what a webhook receives.
//
// It is a published interface: receivers write scripts against these keys.
// Fields may be added and the version stays 1; renaming or removing one, or
// changing what one means, needs a new version. testdata/document-v1.json
// holds the form.
//
// It never carries an address, a node's hardware UUID, an error text of a node,
// the subject of a certificate, a digest or a path of this installation. It
// goes to somebody else's service.
type Document struct {
	Version int `json:"version"`

	// Kind is "attention" or "test".
	Kind string `json:"kind"`

	// DeliveryID is the same for every retry, so a receiver can tell a
	// repetition from something new.
	DeliveryID string    `json:"delivery_id"`
	CreatedAt  time.Time `json:"created_at"`
	Source     string    `json:"source"`

	// Title, Message and Text say the same thing in the three shapes that
	// receivers which know nothing of this document look for. Text is the title
	// and the message together.
	Title   string `json:"title"`
	Message string `json:"message"`
	Text    string `json:"text"`

	// Open is how many conditions are open.
	Open int `json:"open"`

	// Events is empty, never null, in a test document.
	Events []DocEvent `json:"events"`

	// More is how many events did not fit.
	More int `json:"more"`
}

// DocEvent is one thing that happened.
type DocEvent struct {
	ID         string     `json:"id"`
	Condition  Kind       `json:"condition"`
	Key        string     `json:"key"`
	Transition Transition `json:"transition"`
	Severity   Severity   `json:"severity"`
	Cluster    Ref        `json:"cluster,omitzero"`
	Node       Ref        `json:"node,omitzero"`
	Since      time.Time  `json:"since,omitzero"`
	Sentence   string     `json:"sentence"`
}

// Build makes the bytes that are sent. The same Delivery gives the same bytes:
// there is no clock and no chance in here, and what a delivery records about
// its own attempts does not go in.
func Build(d Delivery) ([]byte, error) {
	events, more := d.Events, d.More
	if over := len(events) - MaxEventsPerDocument; over > 0 {
		events, more = events[:MaxEventsPerDocument], more+over
	}
	doc := Document{
		Version:    DocumentVersion,
		Kind:       d.Kind,
		DeliveryID: d.ID,
		CreatedAt:  wireTime(d.CreatedAt),
		Source:     documentSource,
		Open:       d.Open,
		Events:     make([]DocEvent, 0, len(events)),
		More:       more,
	}

	var lines []string
	for _, e := range events {
		sentence := clip(e.Sentence)
		doc.Events = append(doc.Events, DocEvent{
			ID: e.ID, Condition: e.Kind, Key: e.Key, Transition: e.Transition, Severity: e.Severity,
			Cluster: e.Cluster, Node: e.Node, Since: wireTime(e.Since), Sentence: sentence,
		})
		lines = append(lines, sentence)
	}

	// unlisted is what the message does not name.
	unlisted := more
	switch {
	case d.Kind != DocumentTest:
		doc.Title = attentionTitle(events)
	case d.Purpose == PurposeSetup:
		doc.Title = titleSetup
		for _, line := range d.Lines {
			lines = append(lines, clip(line))
		}
		unlisted += max(0, d.Open-len(d.Lines))
	default:
		doc.Title = titleTest
		lines = []string{sentenceTest}
	}
	if len(lines) == 0 && unlisted == 0 {
		lines = []string{sentenceNoOpen}
	}

	// Room for the title and the line break, so that Text stays in bounds too.
	doc.Message = fit(lines, unlisted, maxMessageRunes-utf8.RuneCountInString(doc.Title)-1)
	doc.Text = doc.Title + "\n" + doc.Message

	// Encoded from the types, never put together as text: a name with a quote
	// or a line break in it stays a value.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // receivers show these strings, "R&D" and all
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("alerting: encode the document: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// wireTime is UTC in whole seconds, so that the form of a time in the document
// does not depend on its value.
func wireTime(t time.Time) time.Time { return t.UTC().Truncate(time.Second) }

func attentionTitle(events []Event) string {
	var needs, back int
	for _, e := range events {
		if e.Transition == TransitionRecovered {
			back++
		} else {
			needs++
		}
	}
	switch {
	case needs == 0 && back == 1:
		return "1 thing is back to normal"
	case needs == 0 && back > 1:
		return fmt.Sprintf("%d things are back to normal", back)
	}
	title := fmt.Sprintf("%d things need attention", needs)
	if needs == 1 {
		title = "1 thing needs attention"
	}
	if back > 0 {
		title += fmt.Sprintf(", %d recovered", back)
	}
	return title
}

func clip(s string) string {
	if utf8.RuneCountInString(s) <= maxSentenceRunes {
		return s
	}
	return string([]rune(s)[:maxSentenceRunes-1]) + "…"
}

// fit joins as many whole lines as limit characters hold. A last line counts
// the ones left out, together with those there were no line for.
func fit(lines []string, unlisted, limit int) string {
	for n := len(lines); ; n-- {
		kept := lines[:n:n]
		if rest := unlisted + len(lines) - n; rest > 0 {
			kept = append(kept, fmt.Sprintf("…and %d more", rest))
		}
		if s := strings.Join(kept, "\n"); n == 0 || utf8.RuneCountInString(s) <= limit {
			return s
		}
	}
}
