// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/audit"
)

// The response is already on its way when the outcome is written, so a failure
// has nobody to be returned to. It has to be in the journal.
func TestAnOutcomeThatCannotBeWrittenIsLogged(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	al, err := audit.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer al.Close()

	var journal bytes.Buffer
	adapter := auditAdapter{deps: Deps{Audit: al, Logger: slog.New(slog.NewTextHandler(&journal, nil))}}
	if err := adapter.Outcome(context.Background(), 999, audit.OutcomeSuccess, nil); err == nil {
		t.Fatal("an outcome for no attempt was accepted")
	}
	if !strings.Contains(journal.String(), "level=ERROR") || !strings.Contains(journal.String(), "seq=999") {
		t.Errorf("nothing in the journal: %q", journal.String())
	}
}
