// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/health"
	"github.com/holzcloud/holzkube-manager/internal/host"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/store/fsstore"
)

func TestTracerADownNodeIsAnnouncedOnceAndTheRestartDoesNotRepeatIt(t *testing.T) {
	r := newRig(t)

	// The first look lays the baseline and says nothing.
	r.tick(1)
	r.wantRequests(0, "after the first pass")
	if st, _ := r.stored(); !st.Baselined {
		t.Fatal("the baseline is not on disk after the first pass")
	}

	// Down for less than five minutes is a reboot.
	r.setNode(health.StageDown)
	r.tick(10)
	r.wantRequests(0, "within the first five minutes down")

	r.tick(1)
	got := r.wantRequests(1, "after five minutes down")[0]
	if got.method != http.MethodPost || got.contentType != "application/json" || got.uri != "/hook?token="+tokenMark {
		t.Fatalf("request %s %q %q", got.method, got.uri, got.contentType)
	}
	doc := decoded(t, got)
	if doc.Version != 1 || doc.Kind != "attention" || doc.Open != 1 || len(doc.Events) != 1 {
		t.Fatalf("document %s", got.body)
	}
	if !regexp.MustCompile(`^d_[0-9a-f]{16}$`).MatchString(doc.DeliveryID) {
		t.Fatalf("delivery_id %q", doc.DeliveryID)
	}
	ev := doc.Events[0]
	if ev.Condition != "node-unreachable" || ev.Transition != "attention" || ev.Severity != "critical" ||
		!strings.Contains(ev.Sentence, "cp-1") || !strings.Contains(ev.Sentence, "homelab") {
		t.Fatalf("event %+v", ev)
	}
	if st, raw := r.stored(); st.Entries[r.downEntry("m1")] == nil || !st.Entries[r.downEntry("m1")].Announced || st.Pending != nil {
		t.Fatalf("on disk: %s", raw)
	}

	r.tick(10)
	r.wantRequests(1, "while it stays down")

	// A restart. The observers have not arrived yet at the first look.
	r.service()
	r.setNode(health.StageConnecting)
	r.tick(1)
	r.setNode(health.StageDown)
	r.tick(15)
	r.wantRequests(1, "after the restart")

	r.setNode(health.StageWatching)
	r.tick(2)
	r.wantRequests(1, "one minute after it came back")
	r.tick(3)
	back := decoded(t, r.wantRequests(2, "two minutes after it came back")[1])
	if len(back.Events) != 1 || back.Events[0].Transition != "recovered" || back.Events[0].Sentence != upSentence {
		t.Fatalf("recovery %+v", back)
	}
	st, raw := r.stored()
	if _, still := st.Entries[r.downEntry("m1")]; still {
		t.Fatalf("the entry is still on disk: %s", raw)
	}
	r.tick(10)
	r.wantRequests(2, "after the recovery")

	// The token went to the receiver and nowhere else.
	if log := r.log.String(); strings.Contains(log, "SECRETTOKEN") {
		t.Fatalf("the log carries the token: %s", log)
	}
	if bytes.Contains(raw, []byte("SECRETTOKEN")) {
		t.Fatalf("the state file carries the token: %s", raw)
	}

	t.Run("what was down at the first look is recorded, not announced", func(t *testing.T) {
		r := newRig(t)
		r.setNode(health.StageDown)
		r.tick(30)
		r.wantRequests(0, "a node that was down before anybody watched")
		if st, raw := r.stored(); !st.Baselined || st.Entries[r.downEntry("m1")] == nil || !st.Entries[r.downEntry("m1")].Announced {
			t.Fatalf("on disk: %s", raw)
		}
	})
}

// Every test in this package runs under the test binary's own timeout and could
// not tell a loop that hangs from one that is slow. The daemon's context has no
// deadline at all, so this starts from one without.
func TestTheServiceRunsOnAContextWithoutADeadline(t *testing.T) {
	r := newRig(t, func(r *rig) { r.sender.Timeout = 200 * time.Millisecond })
	silent := make(chan struct{})
	t.Cleanup(func() { close(silent) }) // runs before the server is closed

	r.tick(1)
	r.setNode(health.StageDown)
	r.tick(10)
	r.answerWith(func(_ http.ResponseWriter, req *http.Request) {
		select {
		case <-req.Context().Done():
		case <-silent:
		}
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.tick(1)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the pass is still waiting for a receiver that says nothing")
	}
	if st, raw := r.stored(); st.Pending == nil || st.Pending.Attempts != 1 || st.Pending.LastClass != "timeout" {
		t.Fatalf("on disk: %s", raw)
	}

	// The same service goes on.
	r.answerWith(nil)
	r.tick(3)
	r.wantRequests(2, "the next attempt")
	if st, raw := r.stored(); st.Pending != nil || !st.Entries[r.downEntry("m1")].Announced {
		t.Fatalf("on disk: %s", raw)
	}
}

// A document is on disk before it is on the wire: a daemon that stops in
// between sends the same one again, under the same id.
func TestTheDocumentIsStoredBeforeItIsSent(t *testing.T) {
	r := newRig(t)
	r.tick(1)
	r.setNode(health.StageDown)
	r.tick(10)

	var onDisk []byte
	r.answerWith(func(w http.ResponseWriter, _ *http.Request) {
		onDisk, _ = fsstore.ReadFile(r.statePath())
		w.WriteHeader(http.StatusNoContent)
	})
	r.tick(1)
	doc := decoded(t, r.wantRequests(1, "after the hold")[0])
	if !bytes.Contains(onDisk, []byte(`"pending":{"id":"`+doc.DeliveryID+`"`)) {
		t.Fatalf("when the request arrived the file held: %s", onDisk)
	}
}

func TestAnUnreadableReadModelSkipsThePass(t *testing.T) {
	r := newRig(t)
	r.tick(1)
	r.setNode(health.StageDown)
	r.tick(3)
	_, before := r.stored()

	r.setReadError(errors.New("read https://ntfy.example.com/" + tokenMark + ": boom"))
	r.tick(20)
	r.wantRequests(0, "while the read model cannot be read")
	if _, after := r.stored(); !bytes.Equal(before, after) {
		t.Fatalf("a pass that read nothing changed the state:\n%s\n%s", before, after)
	}
	log := r.log.String()
	if !strings.Contains(log, "the pass was skipped") || !strings.Contains(log, "source=machines") {
		t.Fatalf("log %q", log)
	}
	if strings.Contains(log, "boom") || strings.Contains(log, "SECRETTOKEN") {
		t.Fatalf("the log quotes the error: %q", log)
	}
}

func TestAnUnreadableSettingSkipsThePass(t *testing.T) {
	r := newRig(t)
	r.memory.err = errors.New("boom " + tokenMark)
	r.tick(3)
	if _, err := fsstore.ReadFile(r.statePath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a state was written without a setting: %v", err)
	}
	if log := r.log.String(); !strings.Contains(log, "the setting could not be read") || strings.Contains(log, "boom") {
		t.Fatalf("log %q", log)
	}
}

// The sampler hands in what it read, and the host reader is asked.
func TestWhatTheSamplerAndTheHostReadReachesThePass(t *testing.T) {
	var snapshot func() (host.Snapshot, bool)
	r := newRig(t, func(r *rig) {
		r.host = func() (host.Snapshot, bool) { return snapshot() }
	})
	snapshot = func() (host.Snapshot, bool) { return host.Snapshot{}, false }
	r.tick(1)

	for range 40 {
		r.svc.ObserveHardware("m1", inventory.HardwareView{
			Filesystems: []inventory.HardwareFilesystem{filesystem("/var", 95, 100)},
		}, nil)
		r.tick(1)
	}
	doc := decoded(t, r.wantRequests(1, "a full disk")[0])
	if len(doc.Events) != 1 || doc.Events[0].Condition != alerting.KindNodeDisk {
		t.Fatalf("events %+v", doc.Events)
	}
}

func TestRunMakesPassesUntilItsContextEnds(t *testing.T) {
	r := newRig(t)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	// The first pass is an hour away, so the one that happens is the poke's.
	go func() {
		defer close(done)
		r.svc.Run(ctx, time.Hour)
	}()
	for range 5 {
		r.svc.Poke() // never blocks, however often
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := fsstore.ReadFile(r.statePath()); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no pass after a poke")
		}
		time.Sleep(5 * time.Millisecond)
	}

	stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not end with its context")
	}
}
