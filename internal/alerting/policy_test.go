// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/health"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/secretval"
	"github.com/holzcloud/holzkube-manager/internal/store/fsstore"
)

// How the service behaves towards the other end: how often it tries, how long it
// waits, and when it says nothing at all.

// firstDocument takes a rig to the pass in which the node that went down is
// first sent, and returns that moment.
func (r *rig) firstDocument() time.Time {
	r.t.Helper()
	r.tick(1)
	r.setNode(health.StageDown)
	r.tick(11)
	return r.wantRequests(1, "after the hold")[0].at
}

func (r *rig) setCluster(change func(*inventory.ClusterView)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change(&r.clusters[0])
}

func (m *memoryConfig) set(change func(*alerting.Config)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	change(&m.cfg)
}

func offsets(arrivals []arrival) []time.Duration {
	var out []time.Duration
	for _, a := range arrivals {
		out = append(out, a.at.Sub(arrivals[0].at))
	}
	return out
}

// became is what the ring says about the events of one document.
func became(st *alerting.State, deliveryID string) []string {
	var out []string
	for _, e := range st.Ring {
		if e.DeliveryID == deliveryID {
			out = append(out, e.Delivery)
		}
	}
	return out
}

func TestRetriesStopAtTheLimit(t *testing.T) {
	r := newRig(t)
	r.answerWith(status(http.StatusInternalServerError))
	r.firstDocument()
	r.tick(189) // up to half a minute before the hourly retry

	want := []time.Duration{0, time.Minute, 6 * time.Minute, 36 * time.Minute}
	got := r.requests()
	if !slices.Equal(offsets(got), want) {
		t.Fatalf("attempts at %v, want %v", offsets(got), want)
	}
	st, raw := r.stored()
	last := st.LastDelivery
	if st.Pending != nil || last == nil || last.OK || last.Class != "server-error" || last.Status != 500 ||
		last.Attempts != alerting.MaxAttempts {
		t.Fatalf("on disk: %s", raw)
	}
	if !last.NextAttemptAt.Equal(got[3].at.Add(alerting.HourlyRetry)) || !st.RetryNotBefore.Equal(last.NextAttemptAt) {
		t.Fatalf("next attempt %v, retry not before %v", last.NextAttemptAt, st.RetryNotBefore)
	}
	if b := became(st, last.DeliveryID); !slices.Equal(b, []string{alerting.DeliveryFailed}) {
		t.Fatalf("ring %v", b)
	}
}

func TestAFailedDeliveryIsNotMarkedDeliveredByTheService(t *testing.T) {
	r := newRig(t)
	r.answerWith(status(http.StatusBadRequest))
	r.firstDocument()
	if st, raw := r.stored(); st.Entries[r.downEntry("m1")] == nil || st.Entries[r.downEntry("m1")].Announced {
		t.Fatalf("on disk: %s", raw)
	}

	r.answerWith(nil)
	r.tick(120)
	doc := decoded(t, r.wantRequests(2, "an hour later")[1])
	if len(doc.Events) != 1 || doc.Events[0].Transition != "attention" {
		t.Fatalf("events %+v", doc.Events)
	}
}

func TestARefusalIsNotRetried(t *testing.T) {
	for _, tt := range []struct {
		code  int
		class string
	}{{http.StatusBadRequest, "refused-by-endpoint"}, {http.StatusTemporaryRedirect, "redirect"}} {
		t.Run(tt.class, func(t *testing.T) {
			r := newRig(t)
			r.answerWith(status(tt.code, "Location", "/elsewhere"))
			r.firstDocument()
			r.tick(100)
			r.wantRequests(1, "fifty minutes later")
			st, raw := r.stored()
			if st.Pending != nil || st.LastDelivery == nil || st.LastDelivery.Class != tt.class ||
				st.LastDelivery.Attempts != 1 {
				t.Fatalf("on disk: %s", raw)
			}
		})
	}
}

func TestRetryAfterIsHonouredAndCappedByTheService(t *testing.T) {
	for _, tt := range []struct {
		header string
		wait   time.Duration
	}{{"120", 2 * time.Minute}, {"9999", alerting.MaxRetryAfter}, {"5", time.Minute}} {
		t.Run(tt.header, func(t *testing.T) {
			r := newRig(t)
			r.answerWith(status(http.StatusTooManyRequests, "Retry-After", tt.header))
			r.firstDocument()
			r.tick(11)
			got := r.requests()
			if len(got) < 2 || got[1].at.Sub(got[0].at) != tt.wait {
				t.Fatalf("attempts at %v, want the second after %v", offsets(got), tt.wait)
			}
		})
	}
}

func TestAFailedDocumentIsRetriedHourlyWhileOpen(t *testing.T) {
	r := newRig(t)
	r.addNode("m2", "worker-1", health.StageWatching)
	r.answerWith(status(http.StatusInternalServerError))
	r.firstDocument()
	r.tick(72)
	first := decoded(t, r.wantRequests(4, "when it is given up")[3])

	// Another node failing does not shorten the wait.
	r.setStage("m2", health.StageDown)
	r.tick(119)
	r.wantRequests(4, "within the hour")

	r.answerWith(nil)
	r.tick(1)
	doc := decoded(t, r.wantRequests(5, "an hour after it was given up")[4])
	if doc.DeliveryID == first.DeliveryID || len(doc.Events) != 2 {
		t.Fatalf("document %+v, the old one was %s", doc, first.DeliveryID)
	}
	st, raw := r.stored()
	if b := became(st, doc.DeliveryID); !slices.Equal(b, []string{"delivered", "delivered"}) {
		t.Fatalf("ring %v", b)
	}
	if !st.Entries[r.downEntry("m1")].Announced || !st.Entries[r.downEntry("m2")].Announced || !st.RetryNotBefore.IsZero() {
		t.Fatalf("on disk: %s", raw)
	}
}

func TestARetryKeepsTheDeliveryIDAndTheBytes(t *testing.T) {
	r := newRig(t)
	r.answerWith(status(http.StatusInternalServerError))
	r.firstDocument()
	r.tick(2)
	r.service() // also across a restart
	r.tick(70)

	got := r.wantRequests(4, "all attempts")
	for i, a := range got[1:] {
		if !bytes.Equal(a.body, got[0].body) {
			t.Fatalf("attempt %d says something else:\n%s\n%s", i+2, got[0].body, a.body)
		}
	}
}

func TestTheMinimumSpacingBetweenDocuments(t *testing.T) {
	// Passes five seconds apart, as pokes can make them.
	start := func(t *testing.T) *rig {
		t.Helper()
		r := newRig(t)
		r.addNode("m2", "worker-1", health.StageWatching)
		r.tick(1)
		r.setNode(health.StageDown)
		r.tick(1)
		r.advance(10 * time.Second)
		r.setStage("m2", health.StageDown)
		r.svc.Tick(context.Background())
		return r
	}
	run := func(r *rig, want int) []arrival {
		t.Helper()
		for range 200 {
			r.advance(5 * time.Second)
			r.svc.Tick(context.Background())
			if len(r.requests()) >= want {
				break
			}
		}
		return r.wantRequests(want, "with a pass every five seconds")
	}

	t.Run("between two documents", func(t *testing.T) {
		got := run(start(t), 2)
		if gap := got[1].at.Sub(got[0].at); gap != alerting.MinSpacing {
			t.Fatalf("the second document came %v after the first, want %v", gap, alerting.MinSpacing)
		}
	})
	t.Run("after a retry", func(t *testing.T) {
		r := start(t)
		r.answerWith(status(http.StatusInternalServerError))
		run(r, 1)
		r.answerWith(nil)
		got := run(r, 3)
		if gap := got[2].at.Sub(got[1].at); gap != alerting.MinSpacing {
			t.Fatalf("the next document came %v after the retry, want %v", gap, alerting.MinSpacing)
		}
	})
}

func TestOneDocumentPerPassWithAtMostTwentyEventsOnTheWire(t *testing.T) {
	r := newRig(t)
	for i := 2; i <= 25; i++ {
		r.addNode(fmt.Sprintf("m%d", i), fmt.Sprintf("worker-%d", i), health.StageWatching)
	}
	r.tick(1)
	for i := 1; i <= 25; i++ {
		r.setStage(fmt.Sprintf("m%d", i), health.StageDown)
	}
	had := 0
	for range 20 {
		r.tick(1)
		n := len(r.requests())
		if n > had+1 {
			t.Fatalf("%d documents in one pass", n-had)
		}
		had = n
	}
	got := r.wantRequests(2, "25 nodes down")
	first, second := decoded(t, got[0]), decoded(t, got[1])
	if len(first.Events) != 20 || first.More != 5 || len(second.Events) != 5 || second.More != 0 {
		t.Fatalf("%d events and %d more, then %d and %d", len(first.Events), first.More, len(second.Events), second.More)
	}
	// A receiver reads "open" as the state of the installation: it does not
	// depend on how much of it fitted into one document.
	if first.Open != 25 || second.Open != 25 {
		t.Fatalf("open %d, then %d, want 25 both times", first.Open, second.Open)
	}
}

func TestTheFirstPassLaysTheBaselineAndSaysNothingOfWhatIsOpen(t *testing.T) {
	r := newRig(t)
	r.setCluster(func(c *inventory.ClusterView) {
		c.CertificateUrgency, c.ClientCertDaysLeft = inventory.UrgencyBanner, 20
		c.ClientCertNotAfter = now.Add(20 * 24 * time.Hour)
	})
	r.tick(5)
	r.wantRequests(0, "what already stood")
	st, raw := r.stored()
	if e := st.Entries["client-certificate/c1"]; !st.Baselined || e == nil || !e.Announced ||
		len(st.Ring) != 1 || st.Ring[0].Transition != alerting.TransitionBaseline {
		t.Fatalf("on disk: %s", raw)
	}

	r.setCluster(func(c *inventory.ClusterView) { c.Backup = &model.BackupHealth{Enabled: true, Overdue: true} })
	r.tick(1)
	doc := decoded(t, r.wantRequests(1, "what came later")[0])
	if len(doc.Events) != 1 || doc.Events[0].Condition != alerting.KindBackupOverdue {
		t.Fatalf("events %+v", doc.Events)
	}
}

// owing is a data directory in which a setup message is owed, as it is after a
// new address was saved.
func owing(t *testing.T) func(*rig) {
	return func(r *rig) {
		t.Helper()
		st := alerting.NewState()
		st.SetupPending = true
		save(t, r.statePath(), st)
	}
}

func TestTheSetupMessageNamesWhatIsOpen(t *testing.T) {
	two := func(t *testing.T) *rig {
		t.Helper()
		r := newRig(t, owing(t))
		r.addNode("m2", "worker-1", health.StageDown)
		r.setNode(health.StageDown)
		return r
	}

	t.Run("delivered", func(t *testing.T) {
		r := two(t)
		r.tick(30)
		got := r.wantRequests(1, "one message for everything open")[0]
		doc := decoded(t, got)
		if doc.Kind != "test" || doc.Open != 2 || !bytes.Contains(got.body, []byte(`"events":[]`)) ||
			!strings.Contains(doc.Message, downSentence) ||
			!strings.Contains(doc.Message, "worker-1 (homelab) is not reachable.") {
			t.Fatalf("document %s", got.body)
		}
		if st, raw := r.stored(); st.SetupPending || st.Pending != nil || st.LastDelivery == nil || !st.LastDelivery.OK {
			t.Fatalf("on disk: %s", raw)
		}
	})

	t.Run("given up", func(t *testing.T) {
		r := two(t)
		r.answerWith(status(http.StatusInternalServerError))
		r.tick(1)
		if st, raw := r.stored(); !st.SetupPending || st.Pending == nil {
			t.Fatalf("while it is retried it is still owed: %s", raw)
		}
		r.tick(200)
		for _, a := range r.wantRequests(4, "the same ladder") {
			if doc := decoded(t, a); doc.Kind != "test" {
				t.Fatalf("document %s", a.body)
			}
		}
		st, raw := r.stored()
		// It is not tried again, so there is no next time to show.
		if st.SetupPending || st.Pending != nil || st.LastDelivery.OK || !st.LastDelivery.NextAttemptAt.IsZero() {
			t.Fatalf("on disk: %s", raw)
		}
	})
}

func TestADormantChannelSendsNothingAndKeepsTracking(t *testing.T) {
	dormant := map[string]func(*alerting.Config){
		"no address":   func(c *alerting.Config) { c.URL = secretval.Secret{} },
		"switched off": func(c *alerting.Config) { c.Enabled = false },
	}
	for name, quiet := range dormant {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, func(r *rig) { r.memory.set(quiet) })
			r.tick(1)
			r.setNode(health.StageDown)
			r.tick(500)
			r.wantRequests(0, "hours of a node being down")
			st, raw := r.stored()
			if e := st.Entries[r.downEntry("m1")]; e == nil || !e.Firing || e.Announced || st.Baselined {
				t.Fatalf("on disk: %s", raw)
			}
		})

		t.Run(name+" with a document on its way", func(t *testing.T) {
			r := newRig(t)
			r.answerWith(status(http.StatusInternalServerError))
			r.firstDocument()
			st, _ := r.stored()
			id := st.Pending.ID

			r.memory.set(quiet)
			r.answerWith(nil)
			r.tick(200)
			r.wantRequests(1, "after the channel went quiet")
			st, raw := r.stored()
			if st.Pending != nil || !slices.Equal(became(st, id), []string{alerting.DeliveryNotSent}) {
				t.Fatalf("on disk: %s", raw)
			}
			// Nobody was told, so it does not count as told.
			if st.Entries[r.downEntry("m1")].Announced {
				t.Fatalf("a dropped document counts as told: %s", raw)
			}
		})
	}
}

func TestReenablingIsLikeAFirstStart(t *testing.T) {
	r := newRig(t)
	r.addNode("m2", "worker-1", health.StageWatching)
	r.tick(1)
	r.memory.set(func(c *alerting.Config) { c.Enabled = false })
	r.setNode(health.StageDown)
	r.setStage("m2", health.StageDown)
	r.tick(20)
	r.wantRequests(0, "while off")

	// As saving the setting marks it.
	st, _ := r.stored()
	st.Baselined, st.SetupPending = false, true
	save(t, r.statePath(), st)
	r.memory.set(func(c *alerting.Config) { c.Enabled = true })
	r.service()
	r.tick(30)

	doc := decoded(t, r.wantRequests(1, "after switching it on again")[0])
	if doc.Kind != "test" || doc.Open != 2 {
		t.Fatalf("document %+v", doc)
	}
}

func TestDryRunSendsNothingAndWritesNothing(t *testing.T) {
	dry := func(r *rig) { r.dryRun = true }

	t.Run("a failure is listed and goes nowhere", func(t *testing.T) {
		r := newRig(t, dry)
		r.tick(1)
		r.setNode(health.StageDown)
		r.tick(11)
		st := r.svc.StateInMemory()
		last := st.Ring[len(st.Ring)-1]
		if last.Transition != alerting.TransitionAttention || last.Delivery != alerting.DeliveryNotSent ||
			st.Pending != nil || st.LastDelivery != nil {
			t.Fatalf("ring %+v pending %+v", st.Ring, st.Pending)
		}
		listed := len(st.Ring)
		r.tick(200)
		r.wantRequests(0, "a dry run")
		if n := len(r.svc.StateInMemory().Ring); n != listed {
			t.Fatalf("the same thing is found again and again: %d lines, then %d", listed, n)
		}
		if _, err := os.Stat(filepath.Join(r.dir, alerting.StateDir)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("a dry run wrote: %v", err)
		}
	})

	t.Run("an owed setup message and a document left behind", func(t *testing.T) {
		var before []byte
		r := newRig(t, dry, func(r *rig) {
			st := alerting.NewState()
			st.SetupPending = true
			st.Pending = &alerting.Delivery{ID: "d_0000000000000001", Kind: alerting.DocumentAttention, CreatedAt: now}
			save(t, r.statePath(), st)
			before, _ = fsstore.ReadFile(r.statePath())
		})
		r.setNode(health.StageDown)
		r.tick(30)
		r.wantRequests(0, "a dry run")
		if st := r.svc.StateInMemory(); st.SetupPending || st.Pending != nil {
			t.Fatalf("setup %v pending %+v", st.SetupPending, st.Pending)
		}
		if after, _ := fsstore.ReadFile(r.statePath()); !bytes.Equal(before, after) {
			t.Fatalf("a dry run wrote:\n%s\n%s", before, after)
		}
	})
}

func TestAnAttemptIsNotRecordedWhenTheDaemonIsStopping(t *testing.T) {
	r := newRig(t)
	r.tick(1)
	r.setNode(health.StageDown)
	r.tick(10)
	stopping, stop := context.WithCancel(context.Background())
	stop()
	r.advance(30 * time.Second)
	r.svc.Tick(stopping)

	st, raw := r.stored()
	if st.Pending == nil || st.Pending.Attempts != 0 || st.LastDelivery != nil {
		t.Fatalf("on disk: %s", raw)
	}
	id := st.Pending.ID
	if !slices.Equal(became(st, id), []string{alerting.DeliveryPending}) {
		t.Fatalf("ring %v", became(st, id))
	}

	r.service()
	r.tick(1)
	if doc := decoded(t, r.wantRequests(1, "after the restart")[0]); doc.DeliveryID != id {
		t.Fatalf("delivery_id %s, want %s", doc.DeliveryID, id)
	}
}

// A Pi's clock is set by the network some time after it starts. A wait that
// would end further ahead than any wait set here is not a wait.
func TestAClockSetBackDoesNotSilenceTheChannel(t *testing.T) {
	for name, code := range map[string]int{
		"after a delivery":    http.StatusNoContent,
		"after giving up":     http.StatusBadRequest,
		"waiting for a retry": http.StatusInternalServerError,
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.addNode("m2", "worker-1", health.StageWatching)
			r.answerWith(status(code))
			r.firstDocument()

			r.advance(-24 * time.Hour)
			r.answerWith(nil)
			r.setStage("m2", health.StageDown)
			r.tick(11)
			if n := len(r.requests()); n < 2 {
				t.Fatalf("%d requests: the channel waits for the clock to catch up", n)
			}
		})
	}
}
