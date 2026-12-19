// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package audit

import (
	"sync/atomic"
	"testing"
)

// skipRecordSync is set only by SkipRecordSyncForTest. The zero value is the
// production behaviour: every record is fsynced before Attempt returns.
var skipRecordSync atomic.Bool

// SkipRecordSyncForTest stops the per-record fsync, for the tests of other
// packages that drive the routes hundreds of times in parallel. On a laptop an
// fsync is a full flush of the disk, every request writes a record, and a few
// hundred parallel tests queue behind each other for it: about a third of the
// time internal/httpapi's suite took. Nothing there tests durability; this
// package's own tests keep the sync, and it is a no-op for them.
//
// It refuses outside a test binary -- testing.Testing is false in every binary
// go build makes -- so the daemon cannot reach it and keeps fsyncing each
// record. Rotation still fsyncs: it is rare and says what a day's last record
// is worth.
func SkipRecordSyncForTest() {
	if !testing.Testing() {
		panic("audit: SkipRecordSyncForTest outside a test binary")
	}
	skipRecordSync.Store(true)
}
