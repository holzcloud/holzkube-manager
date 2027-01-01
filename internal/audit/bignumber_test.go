// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package audit

import (
	"context"
	"encoding/json"
	"testing"
)

// A number too large for a float64 is valid JSON, and the record keeps it as it
// was sent. Reading it back must not refuse the file: the daemon reads the
// archive at every start.
func TestANumberNoFloatHoldsDoesNotBlockTheNextStart(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	params := Params("cluster.backup-schedule", map[string]any{"keep": json.Number("1e999")})
	if _, err := l.Attempt(context.Background(), Record{
		Actor: "reader", Action: "cluster.backup-schedule", Params: params,
	}); err != nil {
		t.Fatalf("attempt: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	l, err = Open(dir)
	if err != nil {
		t.Fatalf("the archive could not be opened again: %v", err)
	}
	defer l.Close()

	ok, file, line, err := l.Verify(context.Background())
	if err != nil || !ok {
		t.Fatalf("verify: ok=%v file=%s line=%d err=%v", ok, file, line, err)
	}
	page, err := l.Query(context.Background(), Filter{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if got := page.Items[0].Params["keep"]; got != json.Number("1e999") {
		t.Fatalf("keep = %#v, want the number as it was sent", got)
	}
}
