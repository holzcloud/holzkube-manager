// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"testing"
)

// The fixture was written by bbolt 1.5.1, the database etcd uses, with an etcd
// snapshot's buckets: branch pages, values that overflow a page, and no free
// list, as etcd writes it. It holds placeholder data only.
func TestARealBoltDatabaseIsReadThrough(t *testing.T) {
	t.Parallel()
	f, err := os.Open("testdata/bbolt-etcd.db.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	db, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}

	facts, err := inspectEtcdDB(bytes.NewReader(db), int64(len(db)))
	if err != nil {
		t.Fatal(err)
	}
	if len(facts.rootCAs) == 0 || string(facts.rootCAs[0]) != "real-bolt-ca" {
		t.Errorf("certificate authorities: %q", facts.rootCAs)
	}
	if len(facts.members) != 1 || facts.members[0].Name != "cp-1" {
		t.Errorf("members: %+v", facts.members)
	}
	if _, err := inspectEtcdDB(bytes.NewReader(db), int64(len(db)/2)); !errors.Is(err, ErrSnapshotCorrupt) {
		t.Errorf("half of it: %v", err)
	}
}
