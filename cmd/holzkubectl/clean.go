// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

// What the server answers carries text this product did not write: a node says
// what its hostname is, and a terminal obeys the control characters in it. An
// escape sequence can rewrite lines already printed, and a newline or a tab can
// add a row or a column to a table. So every string is cleaned before it is
// printed. --json is not: it is the server's answer for a program to read.

package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode"
)

// cleanLine makes one server string safe to print inside a line: every control
// character, line and paragraph separator and direction override becomes "?".
func cleanLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' || r == '\u2029' {
			return '?'
		}
		return r
	}, s)
}

// cleanDocument is cleanLine for a file written to stdout: it keeps the line
// breaks and tabs a document is made of. A valid YAML file has no other control
// character, so nothing a reader of the file needs is lost.
func cleanDocument(raw []byte) []byte {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	return []byte(strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return '?'
		}
		return r
	}, text))
}

// decode reads a JSON answer into out with every string in it cleaned, keys of
// objects included. Done on the document and not field by field, so that a field
// added to a row later is covered without anybody remembering to.
func decode(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return err
	}
	again, err := json.Marshal(cleaned(doc))
	if err != nil {
		return err
	}
	return json.Unmarshal(again, out)
}

func cleaned(v any) any {
	switch v := v.(type) {
	case string:
		return cleanLine(v)
	case []any:
		for i := range v {
			v[i] = cleaned(v[i])
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, value := range v {
			out[cleanLine(key)] = cleaned(value)
		}
		return out
	default:
		return v
	}
}
