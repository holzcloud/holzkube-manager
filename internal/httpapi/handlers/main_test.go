// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers_test

import (
	"os"
	"testing"

	"github.com/alexedwards/argon2id"

	"github.com/holzcloud/holzkube-manager/internal/audit"
	"github.com/holzcloud/holzkube-manager/internal/auth"
)

// TestMain writes this package's password hashes at a cost of milliseconds
// and leaves the audit log's fsync out, for the reason internal/httpapi's
// TestMain gives: these tests sign in over and over, and one of them waited
// six seconds for a hash. Nothing here tests the hash's cost or the log's
// durability; internal/auth and internal/audit hold both.
func TestMain(m *testing.M) {
	auth.UseParamsForTest(&argon2id.Params{
		Memory:      8 * 1024,
		Iterations:  1,
		Parallelism: 1,
		SaltLength:  16,
		KeyLength:   32,
	})
	audit.SkipRecordSyncForTest()
	os.Exit(m.Run())
}
