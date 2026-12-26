// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package machineconfig

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	keyBegin = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)
	keyEnd   = regexp.MustCompile(`-----END [A-Z ]*PRIVATE KEY-----`)

	// base64Run is a run of base64, wrapped over lines or not.
	base64Run = regexp.MustCompile(`[A-Za-z0-9+/]+={0,2}(?:[ \t]*\r?\n[ \t]*[A-Za-z0-9+/]+={0,2})*`)

	// keyLine is what a line of a PEM key body, or a PEM header, looks like.
	keyLine = regexp.MustCompile(`^(?:[A-Za-z0-9+/=\s]*|Proc-Type:.*|DEK-Info:.*)$`)
)

// sweepPrivateKeys removes private keys from an encoded configuration, one
// value at a time.
//
// Never across the text as a whole: a BEGIN marker in one value and an END
// marker in a later one would take every key and value between them out of
// the document, and a diff of the result would not show what was there.
func sweepPrivateKeys(encoded []byte) ([]byte, error) {
	dec := yaml.NewDecoder(bytes.NewReader(encoded))
	var docs []*yaml.Node
	s := &sweeper{}
	for {
		var n yaml.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		s.walk(&n, false)
		docs = append(docs, &n)
	}
	if !s.changed {
		return encoded, nil
	}

	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(4)
	for _, n := range docs {
		if err := enc.Encode(n); err != nil {
			return nil, err
		}
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

type sweeper struct {
	// open is set while a key that began in an earlier value has not ended:
	// a key written as a list with one line per entry. It never reaches past
	// the list or map it began in.
	open    bool
	changed bool
}

func (s *sweeper) walk(n *yaml.Node, isKey bool) {
	if n.Kind == yaml.ScalarNode {
		s.scalar(n, isKey)
		return
	}
	for i, c := range n.Content {
		if c.Kind == yaml.ScalarNode {
			s.scalar(c, n.Kind == yaml.MappingNode && i%2 == 0)
			continue
		}
		open := s.open
		s.open = false
		s.walk(c, false)
		s.open = open
	}
	s.open = false
}

func (s *sweeper) scalar(n *yaml.Node, isKey bool) {
	v := n.Value
	if s.open && !isKey {
		switch {
		case keyEnd.MatchString(v):
			s.open = false
			s.replace(n, RedactedMarker+v[keyEnd.FindStringIndex(v)[1]:])
			return
		case keyLine.MatchString(v):
			s.replace(n, RedactedMarker)
			return
		default:
			s.open = false
		}
	}

	out := v
	// Complete blocks first, then whatever is left of a key: from a BEGIN
	// without an END to the end of the value, and up to an END without a BEGIN.
	out = pemPrivateKey.ReplaceAllString(out, RedactedMarker)
	if at := keyBegin.FindStringIndex(out); at != nil {
		out = out[:at[0]] + RedactedMarker
		if !isKey {
			s.open = true
		}
	}
	if at := keyEnd.FindStringIndex(out); at != nil {
		out = RedactedMarker + out[at[1]:]
	}
	out = base64Run.ReplaceAllStringFunc(out, func(run string) string {
		if holdsEncodedKey(run) {
			return RedactedMarker
		}
		return run
	})
	if out != v {
		s.replace(n, out)
	}
}

func (s *sweeper) replace(n *yaml.Node, value string) {
	n.Value, n.Tag, n.Style = value, "!!str", 0
	s.changed = true
}

// holdsEncodedKey decodes a run of base64 and looks for a key in it. A wrapped
// run can have an ordinary word as its first line, which shifts the decoding,
// so it is also tried from every line that begins like an encoded PEM block.
func holdsEncodedKey(run string) bool {
	if len(run) < 32 {
		return false
	}
	lines := strings.Fields(run)
	for i := range lines {
		if i > 0 && !strings.HasPrefix(lines[i], "LS0tLS") {
			continue
		}
		joined := strings.TrimRight(strings.Join(lines[i:], ""), "=")
		if len(joined)%4 == 1 {
			joined = joined[:len(joined)-1]
		}
		// The bytes decoded before an error are still worth looking at.
		buf := make([]byte, base64.RawStdEncoding.DecodedLen(len(joined)))
		n, _ := base64.RawStdEncoding.Decode(buf, []byte(joined))
		if keyBegin.Match(buf[:n]) {
			return true
		}
	}
	return false
}
