// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
)

// TestAUserDisksConfirmationCarriesTheDisksIdentity: the token is what
// authorises the wipe, so it is only issued when the request says which disk
// each name stood for, and says what the server's own list says.
func TestAUserDisksConfirmationCarriesTheDisksIdentity(t *testing.T) {
	h := newJobHarness(t,
		talossim.DiskFixture{Device: "nvme0n1", Size: 1 << 40},
		talossim.DiskFixture{Device: "sdb", Size: 1 << 40, Serial: "SERIAL-B", WWID: "naa.5000000000000001"},
	)
	id := h.adoptedMachine(t)
	// Only a locked cluster refuses the refresh that reads the disks.
	h.unlockEverything(t)
	if resp, raw := h.do(t, http.MethodPost, "/api/v1/machines/"+string(id)+"/refresh", map[string]string{}); resp.StatusCode >= 300 {
		t.Fatalf("refresh: %d (%s)", resp.StatusCode, raw)
	}

	resp, raw := h.do(t, http.MethodGet, "/api/v1/machines/"+string(id)+"/reset-preview", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reset preview: %d (%s)", resp.StatusCode, raw)
	}
	var preview struct {
		ConfirmPhrase string `json:"confirm_phrase"`
		Disks         []struct {
			Device   string `json:"device"`
			Serial   string `json:"serial"`
			Identity string `json:"identity"`
		} `json:"disks"`
	}
	if err := json.Unmarshal(raw, &preview); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if len(preview.Disks) != 2 || preview.Disks[1].Serial != "SERIAL-B" {
		t.Fatalf("the preview does not list the disks: %s", raw)
	}
	disk := preview.Disks[1]
	if want := model.DiskIdentity("naa.5000000000000001", disk.Serial); disk.Identity != want {
		t.Fatalf("identity = %q, want %q", disk.Identity, want)
	}

	confirm := func(ids map[string]string) int {
		t.Helper()
		params := map[string]string{
			"wipe_mode": "user-disks", "graceful": "true", "reboot": "true", "user_disks": disk.Device,
		}
		if ids != nil {
			b, err := json.Marshal(ids)
			if err != nil {
				t.Fatal(err)
			}
			params["user_disk_ids"] = string(b)
		}
		resp, _ := h.do(t, http.MethodPost, "/api/v1/machines/"+string(id)+"/confirm", map[string]any{
			"action": string(model.JobReset), "params": params, "typed": preview.ConfirmPhrase,
		})
		return resp.StatusCode
	}

	if got := confirm(map[string]string{disk.Device: disk.Identity}); got != http.StatusOK {
		t.Errorf("the identity as shown: %d, want 200", got)
	}
	if got := confirm(nil); got != http.StatusBadRequest {
		t.Errorf("no identity for a disk that has one: %d, want 400", got)
	}
	if got := confirm(map[string]string{disk.Device: "serial=OTHER"}); got != http.StatusBadRequest {
		t.Errorf("another disk's identity: %d, want 400", got)
	}
}
