// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"os"
	"regexp"
	"testing"
)

// The upgrade job reports a reboot through a hook that nothing fails without:
// unset, a staged configuration stays marked pending after the boot that
// applied it.
func TestTheUpgradeJobClearsTheStagedMarkOnReboot(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\tupgradeDeps\.AfterReboot = configSvc\.ClearStaged$`).Match(src) {
		t.Error("main.go does not set upgradeDeps.AfterReboot to configSvc.ClearStaged")
	}
}
