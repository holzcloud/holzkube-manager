// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package secretval_test

// These tests sit outside the package on purpose: they see exactly what a caller
// sees, and a caller is who a secret has to be safe from.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/secretval"
)

// marker stands for a secret. It may appear in the output of Reveal and nowhere
// else.
const marker = "SECRETVAL-MARKER-3f9c0a6e51b24f08"

const exampleURL = "https://ntfy.example.com/holzkube"

func leaks(t *testing.T, name, out string) {
	t.Helper()
	if strings.Contains(out, marker) {
		t.Errorf("%s printed the secret: %s", name, out)
	}
}

// exported is a structure whose field fmt and json can ask for itself.
type exported struct{ S secretval.Secret }

// hidden is the case a plain string type would fail: fmt cannot call a method on
// an unexported field and prints what it finds there by reflection.
type hidden struct{ secret secretval.Secret }

// mixed has a field that does not fit %s, which makes fmt print the whole
// structure again without calling any method at all.
type mixed struct {
	N int
	S secretval.Secret
}

// logged runs one attribute through a slog handler and returns the line.
func logged(json bool, attr slog.Attr) string {
	var buf bytes.Buffer
	var h slog.Handler = slog.NewTextHandler(&buf, nil)
	if json {
		h = slog.NewJSONHandler(&buf, nil)
	}
	slog.New(h).LogAttrs(context.Background(), slog.LevelInfo, "m", attr)
	return strings.TrimSuffix(buf.String(), "\n")
}

// textValue is what stands behind key= at the end of a text handler's line.
func textValue(t *testing.T, line, key string) string {
	t.Helper()
	_, v, found := strings.Cut(line, " "+key+"=")
	if !found {
		t.Fatalf("no %s= in %s", key, line)
	}
	if strings.HasPrefix(v, `"`) {
		u, err := strconv.Unquote(v)
		if err != nil {
			t.Fatalf("unquoting %s: %v", v, err)
		}
		return u
	}
	return v
}

// decoded returns the string found at path in a JSON document. The comparison
// has to happen after decoding: encoding/json writes < and > as escapes, so the
// raw bytes never contain the marker for a redacted value.
func decoded(t *testing.T, doc []byte, path ...string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(doc, &v); err != nil {
		t.Fatalf("not JSON: %v: %s", err, doc)
	}
	for _, key := range path {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("no object at %q in %s", key, doc)
		}
		if v, ok = m[key]; !ok {
			t.Fatalf("no %q in %s", key, doc)
		}
	}
	s, ok := v.(string)
	if !ok {
		t.Fatalf("%v is not a string in %s", path, doc)
	}
	return s
}

func marshalled(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// channel is one way a value can reach a reader. print returns everything that
// was written, and the part of it that stands for the secret.
type channel struct {
	name  string
	print func(t *testing.T, s secretval.Secret) (out, shown string)
	// want turns the secret's own rendering into what shown has to be. nil
	// means only the absence of the secret is checked: what is printed there
	// contains a memory address.
	want func(rendering string) string
}

func itself(r string) string { return r }

// verb prints through a format string held in a variable: some of the verbs here
// are wrong on purpose, which go vet would rightly refuse as a constant.
func verb(format string, wrap func(secretval.Secret) any, want func(string) string) channel {
	return channel{
		name: fmt.Sprintf("Sprintf(%q, %T)", format, wrap(secretval.Secret{})),
		print: func(_ *testing.T, s secretval.Secret) (string, string) {
			out := fmt.Sprintf(format, wrap(s))
			return out, out
		},
		want: want,
	}
}

func channels() []channel {
	plain := func(s secretval.Secret) any { return s }
	pointer := func(s secretval.Secret) any { return &s }
	unexported := func(s secretval.Secret) any { return hidden{secret: s} }

	all := []channel{
		{"Sprint", func(_ *testing.T, s secretval.Secret) (string, string) {
			out := fmt.Sprint(s)
			return out, out
		}, itself},
		{"String", func(_ *testing.T, s secretval.Secret) (string, string) {
			return s.String(), s.String()
		}, itself},
		{"GoString", func(_ *testing.T, s secretval.Secret) (string, string) {
			return s.GoString(), s.GoString()
		}, itself},
		{"MarshalText", func(t *testing.T, s secretval.Secret) (string, string) {
			b, err := s.MarshalText()
			if err != nil {
				t.Fatalf("MarshalText: %v", err)
			}
			return string(b), string(b)
		}, itself},
		{"json.Marshal value", func(t *testing.T, s secretval.Secret) (string, string) {
			b := marshalled(t, s)
			return string(b), decoded(t, b)
		}, itself},
		{"json.Marshal pointer", func(t *testing.T, s secretval.Secret) (string, string) {
			b := marshalled(t, &s)
			return string(b), decoded(t, b)
		}, itself},
		{"json.Marshal exported field", func(t *testing.T, s secretval.Secret) (string, string) {
			b := marshalled(t, exported{S: s})
			return string(b), decoded(t, b, "S")
		}, itself},
		{"json.MarshalIndent", func(t *testing.T, s secretval.Secret) (string, string) {
			b, err := json.MarshalIndent(exported{S: s}, "", "  ")
			if err != nil {
				t.Fatalf("MarshalIndent: %v", err)
			}
			return string(b), decoded(t, b, "S")
		}, itself},
		// What a handler is handed, before it decides how to write it: a string,
		// not a structure it might walk by reflection.
		{"slog resolved value", func(_ *testing.T, s secretval.Secret) (string, string) {
			v := slog.AnyValue(s).Resolve()
			return v.String(), v.Kind().String() + ":" + v.String()
		}, func(r string) string { return slog.KindString.String() + ":" + r }},
		{"slog text value", func(t *testing.T, s secretval.Secret) (string, string) {
			out := logged(false, slog.Any("s", s))
			return out, textValue(t, out, "s")
		}, itself},
		{"slog JSON value", func(t *testing.T, s secretval.Secret) (string, string) {
			out := logged(true, slog.Any("s", s))
			return out, decoded(t, []byte(out), "s")
		}, itself},
		{"slog text exported field", func(t *testing.T, s secretval.Secret) (string, string) {
			out := logged(false, slog.Any("rec", exported{S: s}))
			return out, textValue(t, out, "rec")
		}, func(r string) string { return "{S:" + r + "}" }},
		{"slog JSON exported field", func(t *testing.T, s secretval.Secret) (string, string) {
			out := logged(true, slog.Any("rec", exported{S: s}))
			return out, decoded(t, []byte(out), "rec", "S")
		}, itself},
		{"slog text group", func(t *testing.T, s secretval.Secret) (string, string) {
			out := logged(false, slog.Group("g", slog.Any("s", s)))
			return out, textValue(t, out, "g.s")
		}, itself},
		{"slog JSON group", func(t *testing.T, s secretval.Secret) (string, string) {
			out := logged(true, slog.Group("g", slog.Any("s", s)))
			return out, decoded(t, []byte(out), "g", "s")
		}, itself},
		{"slog text unexported field", func(_ *testing.T, s secretval.Secret) (string, string) {
			out := logged(false, slog.Any("rec", hidden{secret: s}))
			return out, out
		}, nil},
		{"slog JSON unexported field", func(t *testing.T, s secretval.Secret) (string, string) {
			// json sees exported fields only, so there is nothing at all.
			out := logged(true, slog.Any("rec", hidden{secret: s}))
			var doc struct{ Rec json.RawMessage }
			if err := json.Unmarshal([]byte(out), &doc); err != nil {
				t.Fatalf("not JSON: %v: %s", err, out)
			}
			return out, string(doc.Rec)
		}, func(string) string { return "{}" }},
	}

	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d", "%10s", "%-12v"} {
		all = append(all,
			verb(format, plain, itself),
			verb(format, pointer, itself))
	}
	all = append(all,
		verb("%v", func(s secretval.Secret) any { return []secretval.Secret{s} },
			func(r string) string { return "[" + r + "]" }),
		verb("%v", func(s secretval.Secret) any { return map[string]secretval.Secret{"k": s} },
			func(r string) string { return "map[k:" + r + "]" }),
		verb("%v", func(s secretval.Secret) any { return map[string]any{"k": s} },
			func(r string) string { return "map[k:" + r + "]" }),
		verb("%+v", func(s secretval.Secret) any { return exported{S: s} },
			func(r string) string { return "{S:" + r + "}" }),

		// Everything below reads the structure by reflection.
		verb("%v", unexported, nil),
		verb("%+v", unexported, nil),
		verb("%#v", unexported, nil),
		verb("%s", unexported, nil),
		verb("%+v", func(s secretval.Secret) any { return &hidden{secret: s} }, nil),
		verb("%s", func(s secretval.Secret) any { return mixed{N: 1, S: s} }, nil),
		verb("%p", plain, nil),
		verb("%w", plain, nil),
	)
	return all
}

func TestNoChannelPrintsTheValue(t *testing.T) {
	for _, c := range channels() {
		t.Run(c.name, func(t *testing.T) {
			out, shown := c.print(t, secretval.New(marker))
			leaks(t, c.name, out)
			if c.want != nil && shown != c.want(secretval.Redacted) {
				t.Errorf("%s shows %q, want %q", c.name, shown, c.want(secretval.Redacted))
			}

			_, shown = c.print(t, secretval.Secret{})
			if c.want != nil && shown != c.want("") {
				t.Errorf("%s shows %q for a secret that is not set, want %q", c.name, shown, c.want(""))
			}
		})
	}
}

func TestAnUnsetSecretIsNotSet(t *testing.T) {
	for name, s := range map[string]secretval.Secret{"zero value": {}, `New("")`: secretval.New("")} {
		if s.IsSet() || !s.IsZero() || s.Reveal() != "" {
			t.Errorf("%s: IsSet=%v IsZero=%v Reveal=%q", name, s.IsSet(), s.IsZero(), s.Reveal())
		}
	}
	set := secretval.New("x")
	if !set.IsSet() || set.IsZero() {
		t.Errorf("a set secret: IsSet=%v IsZero=%v", set.IsSet(), set.IsZero())
	}

	// That a secret is set may be seen; what it is may not.
	if set.String() != secretval.Redacted {
		t.Errorf("a set secret prints %q", set.String())
	}

	type record struct {
		S secretval.Secret `json:"s,omitzero"`
	}
	if got := string(marshalled(t, record{})); got != "{}" {
		t.Errorf("omitzero kept a secret that is not set: %s", got)
	}
}

func TestEqualComparesInConstantTimeAndOnlyEqualValuesAreEqual(t *testing.T) {
	a := secretval.New("a")
	if !a.Equal(secretval.New("a")) {
		t.Error("two secrets with the same value are not equal")
	}
	if a.Equal(secretval.New("b")) {
		t.Error("two different secrets are equal")
	}
	if a.Equal(secretval.New("")) || secretval.New("").Equal(a) {
		t.Error("a set secret equals one that is not set")
	}
	if !secretval.New("").Equal(secretval.Secret{}) {
		t.Error("two secrets that are not set are not equal")
	}

	// == would compare pointers and call two equal secrets different, without
	// anything saying so. The type refuses the operator instead.
	if reflect.TypeOf(secretval.Secret{}).Comparable() {
		t.Error("Secret is comparable with ==")
	}
}

func TestTheMarkerIsRefusedOnTheWayIn(t *testing.T) {
	body := marshalled(t, secretval.Redacted)
	for name, decode := range map[string]func(*secretval.Secret) error{
		"json.Unmarshal":         func(s *secretval.Secret) error { return json.Unmarshal(body, s) },
		"json.Unmarshal literal": func(s *secretval.Secret) error { return json.Unmarshal([]byte(`"<redacted>"`), s) },
		"UnmarshalText":          func(s *secretval.Secret) error { return s.UnmarshalText([]byte(secretval.Redacted)) },
	} {
		stored := secretval.New(exampleURL)
		if err := decode(&stored); !errors.Is(err, secretval.ErrRedacted) {
			t.Errorf("%s: err=%v, want ErrRedacted", name, err)
		}
		if stored.Reveal() != exampleURL {
			t.Errorf("%s changed the stored secret to %q", name, stored.Reveal())
		}
	}

	// A value that merely contains the marker is a value like any other.
	value := "x" + secretval.Redacted
	var fromJSON, fromText secretval.Secret
	if err := json.Unmarshal(marshalled(t, value), &fromJSON); err != nil || fromJSON.Reveal() != value {
		t.Errorf("json: err=%v value=%q", err, fromJSON.Reveal())
	}
	if err := fromText.UnmarshalText([]byte(value)); err != nil || fromText.Reveal() != value {
		t.Errorf("text: err=%v value=%q", err, fromText.Reveal())
	}
}

func TestOnlyAStringIsAccepted(t *testing.T) {
	for _, body := range []string{`7`, `{"a":"b"}`, `["a"]`, `true`} {
		stored := secretval.New(exampleURL)
		if err := json.Unmarshal([]byte(body), &stored); !errors.Is(err, secretval.ErrNotAString) {
			t.Errorf("%s: err=%v, want ErrNotAString", body, err)
		}
		if stored.Reveal() != exampleURL {
			t.Errorf("%s changed the stored secret", body)
		}
	}

	stored := secretval.New(exampleURL)
	if err := json.Unmarshal([]byte(`null`), &stored); err != nil {
		t.Errorf("null: %v", err)
	}
	if stored.Reveal() != exampleURL {
		t.Errorf("null changed the stored secret to %q", stored.Reveal())
	}
}

func TestAnErrorFromDecodingNeverCarriesTheInput(t *testing.T) {
	var s secretval.Secret
	var req struct {
		URL *secretval.Secret `json:"url"`
	}
	object := []byte(`{"x":"` + marker + `"}`)
	for name, err := range map[string]error{
		"object":           json.Unmarshal(object, &s),
		"list":             json.Unmarshal([]byte(`["`+marker+`"]`), &s),
		"field":            json.Unmarshal([]byte(`{"url":{"x":"`+marker+`"}}`), &req),
		"direct call":      s.UnmarshalJSON(object),
		"not even JSON":    s.UnmarshalJSON([]byte(marker)),
		"truncated string": s.UnmarshalJSON([]byte(`"` + marker)),
	} {
		if err == nil {
			t.Errorf("%s was accepted", name)
			continue
		}
		leaks(t, name, err.Error())
	}
}

func TestDecodingIntoAStructField(t *testing.T) {
	// An API request needs to tell "keep what is stored" from "remove it".
	type request struct {
		URL *secretval.Secret `json:"url"`
	}
	decode := func(body string) request {
		var r request
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		return r
	}

	if r := decode(`{"url":"` + exampleURL + `"}`); r.URL == nil || !r.URL.IsSet() || r.URL.Reveal() != exampleURL {
		t.Errorf("a value did not arrive: %v", r.URL)
	}
	if r := decode(`{"url":""}`); r.URL == nil || r.URL.IsSet() {
		t.Errorf("an empty string is not a pointer to a secret that is not set: %v", r.URL)
	}
	if r := decode(`{}`); r.URL != nil {
		t.Errorf("an omitted field is not nil: %v", r.URL)
	}
}

func TestRevealIsTheOnlyWayOut(t *testing.T) {
	s := secretval.New(marker)
	_ = fmt.Sprint(s)
	marshalled(t, s)
	logged(false, slog.Any("s", s))
	logged(true, slog.Any("s", s))
	if s.Reveal() != marker {
		t.Errorf("Reveal() = %q after the value was printed", s.Reveal())
	}
}
