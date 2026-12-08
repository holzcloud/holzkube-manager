// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package secretval_test

import (
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/audit"
	"github.com/holzcloud/holzkube-manager/internal/secretval"
)

// One placeholder, not two: whoever reads a log and the audit archive beside it
// sees the same word for the same thing, and what refuses it on the way in
// refuses what either of them shows. The package itself imports nothing from
// the project, so the two constants are held together here.
func TestTheMarkerIsTheAuditMarker(t *testing.T) {
	if secretval.Redacted != audit.RedactedMarker {
		t.Errorf("secretval.Redacted = %q, audit.RedactedMarker = %q", secretval.Redacted, audit.RedactedMarker)
	}
}
