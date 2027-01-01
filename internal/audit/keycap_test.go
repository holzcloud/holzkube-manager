// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package audit

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// The keys of a body are written as they were sent, and a login needs no
// account. Without a bound, anybody who reaches the page fills the card the log
// is on, which nothing ever empties.
func TestTheKeysOfABodyCannotFillTheArchive(t *testing.T) {
	raw := map[string]any{"username": "operator", "password": "x"}
	for i := range 500 {
		raw[fmt.Sprintf("a%03d-%s", i, strings.Repeat("k", 100))] = 1
	}
	raw[strings.Repeat("z", 60_000)] = 1

	out := Params("auth.login", raw)
	written, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) > 4<<10 {
		t.Errorf("the parameters are %d bytes", len(written))
	}
	if out["username"] != "operator" {
		t.Errorf("username = %v; padding must not push out what the record is for", out["username"])
	}
	if out["password"] != RedactedMarker {
		t.Errorf("password = %v", out["password"])
	}
	if out[DroppedKeysParam] == nil {
		t.Errorf("nothing says that keys were left out: %v", out[DroppedKeysParam])
	}
}

// The same bound inside an object the table descends into.
func TestTheKeysOfANestedObjectAreBoundedToo(t *testing.T) {
	inner := map[string]any{"mode": "all"}
	for i := range 500 {
		inner[fmt.Sprintf("a%03d-%s", i, strings.Repeat("k", 100))] = 1
	}
	written, err := json.Marshal(Params("node.reset", map[string]any{"params": inner}))
	if err != nil {
		t.Fatal(err)
	}
	if len(written) > 4<<10 || !strings.Contains(string(written), `"mode":"all"`) {
		t.Errorf("%d bytes: %.200s", len(written), written)
	}
}
