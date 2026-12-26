// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package machineconfig

import (
	"errors"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
)

// errUncheckable carries no parser message on purpose: those can quote values,
// and here the values are unredacted.
var errUncheckable = errors.New("machineconfig: the configuration could not be compared to decide who may apply it")

// adminOnlyChanges returns the changed paths that only an Admin may change.
//
// It compares the two configurations unredacted: with both sides redacted, a
// secret replaced by another one is no change at all, and whoever may decide
// about that change would never be asked. Only paths leave this function. The
// diff itself holds secret values and is dropped here; it must never reach a
// response, a log or the audit archive.
func adminOnlyChanges(before, after []byte) ([]string, error) {
	left, err := normalise(before)
	if err != nil {
		return nil, errUncheckable
	}
	right, err := normalise(after)
	if err != nil {
		return nil, errUncheckable
	}
	d, err := compareDecoded(left, right)
	if err != nil {
		return nil, errUncheckable
	}
	return AdminOnlyPaths(d.Paths), nil
}

// normalise is the encoding Redact does, without the redaction, so that both
// sides of a comparison are written the same way.
func normalise(raw []byte) ([]byte, error) {
	provider, err := configloader.NewFromBytes(raw)
	if err != nil {
		return nil, err
	}
	return provider.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
}
