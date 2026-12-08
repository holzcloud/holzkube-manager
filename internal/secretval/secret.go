// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package secretval

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
)

// Redacted is what a Secret prints as, in every channel. It is the marker the
// audit log writes for a value it does not keep.
const Redacted = "<redacted>"

var (
	// ErrRedacted refuses the marker on the way in: a response sent back as a
	// request must not replace a stored secret with its placeholder.
	ErrRedacted = errors.New("secretval: the value is the redaction marker and not a secret")

	// ErrNotAString is the whole of what is said about a JSON value of another
	// kind. The decoder's own error is dropped, because it may quote the input.
	ErrNotAString = errors.New("secretval: a secret is a string")
)

// Secret holds one secret value. The zero value is "not set".
type Secret struct {
	_ [0]func() // not comparable with ==: Equal compares in constant time
	v *string   // behind a pointer so that fmt cannot print it by reflection from an unexported field
}

// New holds v. New("") is the zero value, so "empty" and "not set" are one state.
func New(v string) Secret {
	if v == "" {
		return Secret{}
	}
	return Secret{v: &v}
}

func (s Secret) value() string {
	if s.v == nil {
		return ""
	}
	return *s.v
}

// Reveal returns the value. It is the one way out, and every caller is on the
// list in reveal_guard_test.go.
func (s Secret) Reveal() string { return s.value() }

// IsSet says whether there is a value. That is not itself a secret.
func (s Secret) IsSet() bool { return s.v != nil }

// IsZero is the opposite of IsSet, for the omitzero struct tag.
func (s Secret) IsZero() bool { return s.v == nil }

// Equal compares two secrets in a time that does not depend on where they
// differ. Their lengths are not hidden.
func (s Secret) Equal(o Secret) bool {
	return subtle.ConstantTimeCompare([]byte(s.value()), []byte(o.value())) == 1
}

// String returns Redacted when the secret is set and "" when it is not.
func (s Secret) String() string {
	if s.v == nil {
		return ""
	}
	return Redacted
}

// GoString is String, for %#v.
func (s Secret) GoString() string { return s.String() }

// Format writes String for every verb, without quotes even for %q: a secret is
// not put into a form that somebody could take for a quotation of it.
func (s Secret) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte(s.String()))
}

// LogValue is String, for slog.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

// MarshalText is String.
func (s Secret) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// MarshalJSON is String as a JSON string.
func (s Secret) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

// UnmarshalText takes a value in the clear and refuses the marker.
func (s *Secret) UnmarshalText(b []byte) error { return s.accept(string(b)) }

// UnmarshalJSON takes a JSON string and refuses the marker. null leaves the
// secret as it was.
func (s *Secret) UnmarshalJSON(b []byte) error {
	var v *string
	if err := json.Unmarshal(b, &v); err != nil {
		return ErrNotAString
	}
	if v == nil {
		return nil
	}
	return s.accept(*v)
}

func (s *Secret) accept(v string) error {
	if v == Redacted {
		return ErrRedacted
	}
	*s = New(v)
	return nil
}
