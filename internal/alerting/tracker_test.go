// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"fmt"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
)

const (
	downKey      = "node-unreachable/m1"
	downSentence = "cp-1 (homelab) is not reachable."
	upSentence   = "cp-1 (homelab) is reachable again."
)

var nodeHold = alerting.Hold{ForWarning: 5 * time.Minute, ForCritical: 5 * time.Minute, Clear: 2 * time.Minute}

// seen wraps conditions into a pass that looked at all of their scopes.
func seen(conditions ...alerting.Condition) alerting.Assessment {
	a := alerting.Assessment{
		Conditions: conditions,
		Looked:     map[alerting.Scope]bool{},
		Subjects:   map[string]bool{},
	}
	for _, c := range conditions {
		a.Looked[c.Scope] = true
		a.Subjects[c.Scope.Subject] = true
	}
	return a
}

func nodeCondition(v alerting.Verdict) alerting.Condition {
	c := alerting.Condition{
		Key:     downKey,
		Kind:    alerting.KindNodeUnreachable,
		Scope:   alerting.Scope{Kind: alerting.KindNodeUnreachable, Subject: "m1"},
		Verdict: v,
		Cluster: alerting.Ref{ID: "c1", Name: "homelab"},
		Node:    alerting.Ref{ID: "m1", Name: "cp-1"},
		Hold:    nodeHold,
	}
	switch v {
	case alerting.Firing:
		c.Severity, c.Sentence = alerting.SeverityCritical, downSentence
	case alerting.OK:
		c.Sentence = upSentence
	}
	return c
}

func down() alerting.Assessment    { return seen(nodeCondition(alerting.Firing)) }
func up() alerting.Assessment      { return seen(nodeCondition(alerting.OK)) }
func unknown() alerting.Assessment { return seen(nodeCondition(alerting.Unknown)) }

// gap is a pass in which the node is there and nobody looked at it.
func gap() alerting.Assessment {
	return alerting.Assessment{Looked: map[alerting.Scope]bool{}, Subjects: map[string]bool{"m1": true}}
}

// sensor is one temperature with the two different holds of a real one.
func sensor(v alerting.Verdict, s alerting.Severity) alerting.Assessment {
	c := alerting.Condition{
		Key:     "node-temperature/m1/cpu/package",
		Kind:    alerting.KindNodeTemperature,
		Scope:   alerting.Scope{Kind: alerting.KindNodeTemperature, Subject: "m1"},
		Verdict: v,
		Hold:    alerting.Hold{ForWarning: 30 * time.Minute, ForCritical: 5 * time.Minute, Clear: 5 * time.Minute},
	}
	switch v {
	case alerting.Firing:
		c.Severity, c.Sentence = s, "cpu is hot ("+string(s)+")."
	case alerting.OK:
		c.Sentence = "cpu is cool again."
	}
	return seen(c)
}

// many is n firing conditions with no hold, the first few critical.
func many(n, critical int) alerting.Assessment {
	conditions := make([]alerting.Condition, 0, n)
	for i := range n {
		s := alerting.SeverityWarning
		if i >= n-critical {
			s = alerting.SeverityCritical
		}
		id := fmt.Sprintf("c%02d", i)
		conditions = append(conditions, alerting.Condition{
			Key:      "backup-overdue/" + id,
			Kind:     alerting.KindBackupOverdue,
			Scope:    alerting.Scope{Kind: alerting.KindBackupOverdue, Subject: id},
			Verdict:  alerting.Firing,
			Severity: s,
			Sentence: "The etcd snapshots of " + id + " are overdue.",
		})
	}
	return seen(conditions...)
}

// harness drives a tracker with a clock the test moves.
type harness struct {
	t  *testing.T
	st *alerting.State
	tr *alerting.Tracker
	at time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return resume(t, alerting.NewState(), now)
}

func resume(t *testing.T, st *alerting.State, at time.Time) *harness {
	t.Helper()
	n := 0
	tr := alerting.NewTracker(st, func() string { n++; return fmt.Sprintf("%04d", n) })
	return &harness{t: t, st: st, tr: tr, at: at}
}

func (h *harness) pass(a alerting.Assessment) bool { return h.tr.Apply(a, h.at, nil) }

// watch runs a pass every thirty seconds for d and fails on any event.
func (h *harness) watch(a alerting.Assessment, d time.Duration) {
	h.t.Helper()
	for end := h.at.Add(d); h.at.Before(end); {
		h.at = h.at.Add(30 * time.Second)
		h.pass(a)
		h.quiet()
	}
}

// after moves the clock, runs one pass and returns what it derives.
func (h *harness) after(d time.Duration, a alerting.Assessment) []alerting.Event {
	h.at = h.at.Add(d)
	h.pass(a)
	return h.tr.Derive(h.at)
}

func (h *harness) quiet() {
	h.t.Helper()
	if ev := h.tr.Derive(h.at); len(ev) != 0 {
		h.t.Fatalf("at +%s: want nothing, got %+v", h.at.Sub(now), ev)
	}
}

func (h *harness) one(ev []alerting.Event, want alerting.Transition) alerting.Event {
	h.t.Helper()
	if len(ev) != 1 || ev[0].Transition != want {
		h.t.Fatalf("at +%s: want one %q, got %+v", h.at.Sub(now), want, ev)
	}
	return ev[0]
}

func only(e alerting.Event) []alerting.Event { return []alerting.Event{e} }

func (h *harness) compose(ev []alerting.Event) alerting.Delivery {
	h.t.Helper()
	d, ok := h.tr.Compose(ev, h.at)
	if !ok {
		h.t.Fatalf("nothing composed from %+v", ev)
	}
	return d
}

func (h *harness) send(ev []alerting.Event, out alerting.Outcome) {
	h.t.Helper()
	h.compose(ev)
	h.tr.Resolve(out, h.at)
}

var (
	delivered = alerting.Outcome{Delivered: true, Class: "ok", Status: 200}
	failed    = alerting.Outcome{Class: "server-error", Status: 500}
)

// ring is the ring as "transition delivery" pairs, oldest first.
func (h *harness) ring() []string {
	out := []string{}
	for _, e := range h.st.Ring {
		out = append(out, string(e.Transition)+" "+e.Delivery)
	}
	return out
}

func (h *harness) wantRing(want ...string) {
	h.t.Helper()
	if got := h.ring(); !slices.Equal(got, want) {
		h.t.Fatalf("ring is %q, want %q", got, want)
	}
}

// announced brings the node down, waits out the hold and delivers.
func (h *harness) announced() {
	h.t.Helper()
	h.pass(down())
	h.send(only(h.one(h.after(5*time.Minute, down()), alerting.TransitionAttention)), delivered)
}

func TestTracerADownNodeIsAnnouncedOnceAndRecoveredOnce(t *testing.T) {
	h := newHarness(t)

	if !h.pass(down()) {
		t.Fatal("the first firing pass changes nothing")
	}
	h.quiet()

	for h.at.Before(now.Add(4*time.Minute + 30*time.Second)) {
		h.at = h.at.Add(30 * time.Second)
		if h.pass(down()) {
			t.Fatalf("at +%s: the same observation changed the state", h.at.Sub(now))
		}
		h.quiet()
	}

	ev := h.after(30*time.Second, down())
	e := h.one(ev, alerting.TransitionAttention)
	if e.Severity != alerting.SeverityCritical || e.Sentence != downSentence || e.Node.Name != "cp-1" ||
		e.Key != downKey || e.Kind != alerting.KindNodeUnreachable || !e.Since.Equal(now) {
		t.Fatalf("event is %+v", e)
	}

	d := h.compose(ev)
	if d.Kind != "attention" || len(d.Events) != 1 || d.Open != 1 || d.More != 0 || d.ID == "" || d.Events[0].ID == "" {
		t.Fatalf("document is %+v", d)
	}
	if h.st.Pending == nil || h.st.Pending.ID != d.ID || !h.st.LastDocumentAt.Equal(h.at) {
		t.Fatalf("the document is not in flight: %+v", h.st.Pending)
	}
	h.wantRing("attention pending")
	if _, ok := h.tr.Compose(ev, h.at); ok {
		t.Fatal("a second document while one is in flight")
	}
	h.quiet()

	h.tr.Resolve(delivered, h.at)
	entry := h.st.Entries[downKey]
	if entry == nil || !entry.Announced || entry.AnnouncedSeverity != alerting.SeverityCritical {
		t.Fatalf("entry after delivery: %+v", entry)
	}
	h.wantRing("attention delivered")
	if h.st.LastDelivery == nil || !h.st.LastDelivery.OK || h.st.LastDelivery.DeliveryID != d.ID || h.st.Pending != nil {
		t.Fatalf("after delivery: last %+v pending %+v", h.st.LastDelivery, h.st.Pending)
	}

	for range 10 {
		if got := h.after(30*time.Second, down()); len(got) != 0 {
			t.Fatalf("a standing fault again: %+v", got)
		}
	}

	if got := h.after(30*time.Second, up()); len(got) != 0 {
		t.Fatalf("recovered before the clear time: %+v", got)
	}
	ev = h.after(2*time.Minute, up())
	e = h.one(ev, alerting.TransitionRecovered)
	if e.Sentence != upSentence || e.Severity != alerting.SeverityCritical {
		t.Fatalf("recovery is %+v", e)
	}
	h.send(ev, delivered)
	if len(h.st.Entries) != 0 || len(h.tr.OpenConditions(h.at)) != 0 {
		t.Fatalf("something is left: %+v", h.st.Entries)
	}
	h.wantRing("attention delivered", "recovered delivered")
	if got := h.after(10*time.Minute, up()); len(got) != 0 {
		t.Fatalf("after the recovery: %+v", got)
	}
}

func TestAStandingFaultIsSentOnce(t *testing.T) {
	h := newHarness(t)
	a := many(1, 0)
	for range 10 {
		if ev := h.after(30*time.Second, a); len(ev) != 1 {
			t.Fatalf("before delivery: %+v", ev)
		}
	}
	h.send(h.tr.Derive(h.at), delivered)
	for range 10 {
		if ev := h.after(30*time.Second, a); len(ev) != 0 {
			t.Fatalf("after delivery: %+v", ev)
		}
	}
}

func TestAShortBlipIsNotAnAlert(t *testing.T) {
	h := newHarness(t)
	h.pass(down())
	h.quiet()
	h.watch(down(), 2*time.Minute)
	h.watch(up(), 30*time.Second)
	if len(h.st.Entries) != 0 {
		t.Fatalf("the blip is still remembered: %+v", h.st.Entries)
	}
	h.wantRing()
	h.watch(up(), 10*time.Minute)
}

func TestARecoveryOfWhatWasNeverAnnouncedIsNotSent(t *testing.T) {
	h := newHarness(t)
	h.pass(down())
	h.compose(only(h.one(h.after(5*time.Minute, down()), alerting.TransitionAttention)))

	// While the attention is still on its way, nothing has been said yet, so
	// there is nothing to take back.
	h.after(30*time.Second, up())
	h.at = h.at.Add(5 * time.Minute)
	h.quiet()

	h.tr.Resolve(failed, h.at)
	if ev := h.after(30*time.Second, up()); len(ev) != 0 {
		t.Fatalf("recovery of something nobody heard of: %+v", ev)
	}
	if len(h.st.Entries) != 0 {
		t.Fatalf("entry left: %+v", h.st.Entries)
	}
	h.wantRing("attention failed", "recovered not-sent")
	last := h.st.Ring[len(h.st.Ring)-1]
	if last.Key != downKey || last.Sentence != upSentence || last.Severity != alerting.SeverityCritical {
		t.Fatalf("ring entry %+v", last)
	}
}

func TestAnAttentionDeliveredAfterTheRecoveryIsStillTakenBack(t *testing.T) {
	h := newHarness(t)
	h.pass(down())
	h.compose(only(h.one(h.after(5*time.Minute, down()), alerting.TransitionAttention)))

	// The node comes back while the document is being retried, and the
	// receiver accepts it afterwards: it now believes the node is down.
	h.after(30*time.Second, up())
	h.after(5*time.Minute, up())
	h.tr.Resolve(delivered, h.at)

	h.send(only(h.one(h.after(30*time.Second, up()), alerting.TransitionRecovered)), delivered)
	if len(h.st.Entries) != 0 {
		t.Fatalf("entry left: %+v", h.st.Entries)
	}
}

func TestAFailedDeliveryIsNotMarkedDelivered(t *testing.T) {
	h := newHarness(t)
	h.pass(down())
	ev := h.after(5*time.Minute, down())
	h.send(ev, failed)

	if e := h.st.Entries[downKey]; e == nil || e.Announced || !e.Attempted {
		t.Fatalf("entry after a failed delivery: %+v", e)
	}
	h.wantRing("attention failed")
	if l := h.st.LastDelivery; l == nil || l.OK || l.Class != "server-error" || l.Status != 500 {
		t.Fatalf("last delivery %+v", l)
	}
	again := h.one(h.after(30*time.Second, down()), alerting.TransitionAttention)
	if again.Key != ev[0].Key {
		t.Fatalf("another event: %+v", again)
	}
}

func TestANotSentOutcomeAnnouncesWithoutDeliveringAndLeavesLastDeliveryAlone(t *testing.T) {
	h := newHarness(t)
	before := &alerting.DeliveryRecord{At: now.Add(-time.Hour), OK: true, DeliveryID: "d_before"}
	h.st.LastDelivery = before
	h.pass(down())
	h.send(h.after(5*time.Minute, down()), alerting.Outcome{NotSent: true})

	if e := h.st.Entries[downKey]; e == nil || !e.Announced {
		t.Fatalf("entry: %+v", e)
	}
	h.wantRing("attention not-sent")
	if h.st.LastDelivery != before || h.st.LastDelivery.DeliveryID != "d_before" || h.st.Pending != nil {
		t.Fatalf("last delivery %+v", h.st.LastDelivery)
	}
	for range 3 {
		if ev := h.after(30*time.Second, down()); len(ev) != 0 {
			t.Fatalf("the same event again: %+v", ev)
		}
	}
}

func TestUnknownNeverRecovers(t *testing.T) {
	h := newHarness(t)
	h.announced()
	for range 40 {
		if ev := h.after(30*time.Second, unknown()); len(ev) != 0 {
			t.Fatalf("unknown produced %+v", ev)
		}
	}
	if e := h.st.Entries[downKey]; e == nil || !e.Announced || !e.Firing || e.AnnouncedSeverity != alerting.SeverityCritical {
		t.Fatalf("entry: %+v", e)
	}
	// Nor does the clear time run on while nobody knows.
	h.after(30*time.Second, up())
	h.after(time.Minute, unknown())
	if ev := h.after(90*time.Second, up()); len(ev) != 0 {
		t.Fatalf("clear time ran through an unknown: %+v", ev)
	}

	// A hold counts uninterrupted observations only.
	h = newHarness(t)
	h.pass(down())
	h.watch(down(), 3*time.Minute)
	h.watch(unknown(), 30*time.Second)
	h.watch(down(), 3*time.Minute)
}

func TestAHoldStartsAgainAfterAnUnknown(t *testing.T) {
	h := newHarness(t)
	warm := sensor(alerting.Firing, alerting.SeverityWarning)
	h.pass(warm)
	h.watch(warm, 20*time.Minute)
	h.watch(sensor(alerting.Unknown, ""), time.Minute)
	h.after(30*time.Second, warm)
	h.watch(warm, 29*time.Minute)
	h.one(h.after(time.Minute, warm), alerting.TransitionAttention)
}

func TestAReadingThatIsMissingInterruptsAHold(t *testing.T) {
	// A failed hardware read leaves no condition at all, only a scope nobody
	// looked at. Those minutes were not observed and must not count.
	h := newHarness(t)
	h.pass(down())
	h.watch(down(), time.Minute)
	h.watch(gap(), 20*time.Minute)
	h.after(30*time.Second, down())
	h.quiet()
	h.watch(down(), 4*time.Minute+30*time.Second)
	h.one(h.after(30*time.Second, down()), alerting.TransitionAttention)
}

func TestAnUnlookedScopeKeepsItsEntries(t *testing.T) {
	h := newHarness(t)
	h.announced()
	for range 20 {
		if ev := h.after(30*time.Second, gap()); len(ev) != 0 {
			t.Fatalf("a gap produced %+v", ev)
		}
	}
	if e := h.st.Entries[downKey]; e == nil || !e.Announced || !e.Firing || !h.tr.IsFiring(downKey) {
		t.Fatalf("entry: %+v", e)
	}
}

func TestALookedScopeWithoutTheKeyLeavesQuietly(t *testing.T) {
	h := newHarness(t)
	h.announced()
	a := gap()
	a.Looked[alerting.Scope{Kind: alerting.KindNodeUnreachable, Subject: "m1"}] = true
	if ev := h.after(30*time.Second, a); len(ev) != 0 {
		t.Fatalf("events: %+v", ev)
	}
	if len(h.st.Entries) != 0 {
		t.Fatalf("entry left: %+v", h.st.Entries)
	}
	h.wantRing("attention delivered")
}

func TestAForgottenSubjectLeavesQuietly(t *testing.T) {
	h := newHarness(t)
	h.announced()
	a := alerting.Assessment{Looked: map[alerting.Scope]bool{}, Subjects: map[string]bool{}}
	if ev := h.after(30*time.Second, a); len(ev) != 0 {
		t.Fatalf("a forgotten node is not a recovered node: %+v", ev)
	}
	if len(h.st.Entries) != 0 {
		t.Fatalf("entry left: %+v", h.st.Entries)
	}
	h.wantRing("attention delivered")
}

func TestASwitchedOffKindLeavesQuietly(t *testing.T) {
	h := newHarness(t)
	h.announced()
	off := func(k alerting.Kind) bool { return k != alerting.KindNodeUnreachable }
	h.at = h.at.Add(30 * time.Second)
	if !h.tr.Apply(down(), h.at, off) {
		t.Fatal("removing the entry is a change")
	}
	h.quiet()
	if len(h.st.Entries) != 0 || h.tr.IsFiring(downKey) {
		t.Fatalf("entry left: %+v", h.st.Entries)
	}
	h.wantRing("attention delivered")
	h.at = h.at.Add(time.Hour)
	if h.tr.Apply(down(), h.at, off) || len(h.st.Entries) != 0 {
		t.Fatalf("a switched off kind was taken up: %+v", h.st.Entries)
	}

	// Also when nobody looked at its scope in that pass: a failed read must not
	// keep a switched off kind alive.
	h = newHarness(t)
	h.announced()
	h.tr.Apply(gap(), h.at, off)
	if len(h.st.Entries) != 0 {
		t.Fatalf("entry left behind a gap: %+v", h.st.Entries)
	}
}

func TestAWorsenedIsAnEventAndAnImprovementIsNot(t *testing.T) {
	h := newHarness(t)
	warm, hot := sensor(alerting.Firing, alerting.SeverityWarning), sensor(alerting.Firing, alerting.SeverityCritical)
	h.pass(warm)
	h.send(h.after(30*time.Minute, warm), delivered)

	// Red has to last like it would have to for a first message.
	h.at = h.at.Add(30 * time.Second)
	h.pass(hot)
	h.quiet()
	h.watch(hot, 4*time.Minute+30*time.Second)
	e := h.one(h.after(30*time.Second, hot), alerting.TransitionWorsened)
	if e.Severity != alerting.SeverityCritical {
		t.Fatalf("event %+v", e)
	}
	h.send([]alerting.Event{e}, delivered)

	if ev := h.after(time.Hour, warm); len(ev) != 0 {
		t.Fatalf("an improvement is no event: %+v", ev)
	}
}

// One reading past the red line is not "critical now", and it must not use up
// the one message the episode has for becoming critical.
func TestASpikePastTheRedLineDoesNotUseUpTheWorsened(t *testing.T) {
	h := newHarness(t)
	warm, hot := sensor(alerting.Firing, alerting.SeverityWarning), sensor(alerting.Firing, alerting.SeverityCritical)
	h.pass(warm)
	h.send(h.after(30*time.Minute, warm), delivered)

	if ev := h.after(30*time.Second, hot); len(ev) != 0 {
		t.Fatalf("one reading past the red line: %+v", ev)
	}
	h.watch(warm, 10*time.Minute)
	h.watch(hot, 5*time.Minute) // the first of these passes starts the wait
	h.one(h.after(30*time.Second, hot), alerting.TransitionWorsened)
}

func TestAFlappingSeverityDoesNotNotifyTwice(t *testing.T) {
	h := newHarness(t)
	warm, hot := sensor(alerting.Firing, alerting.SeverityWarning), sensor(alerting.Firing, alerting.SeverityCritical)
	h.pass(hot)
	h.send(h.after(5*time.Minute, hot), delivered)
	for range 3 {
		if ev := h.after(30*time.Second, warm); len(ev) != 0 {
			t.Fatalf("falling: %+v", ev)
		}
		if ev := h.after(30*time.Second, hot); len(ev) != 0 {
			t.Fatalf("rising back to what was already said: %+v", ev)
		}
	}
}

func TestATemperatureRuleHoldsTheAmberBack(t *testing.T) {
	warm, hot := sensor(alerting.Firing, alerting.SeverityWarning), sensor(alerting.Firing, alerting.SeverityCritical)

	h := newHarness(t)
	h.pass(warm)
	h.watch(warm, 29*time.Minute)
	h.one(h.after(time.Minute, warm), alerting.TransitionAttention)

	h = newHarness(t)
	h.pass(hot)
	h.watch(hot, 4*time.Minute+30*time.Second)
	h.one(h.after(30*time.Second, hot), alerting.TransitionAttention)

	h = newHarness(t)
	h.pass(hot)
	h.watch(hot, 4*time.Minute)
	h.watch(warm, 30*time.Second)
	h.watch(hot, 5*time.Minute) // red again since +4m30s
	h.one(h.after(30*time.Second, hot), alerting.TransitionAttention)
}

func TestOneDocumentPerPassWithAtMostTwentyEvents(t *testing.T) {
	h := newHarness(t)
	a := many(25, 3)
	h.pass(a)
	ev := h.tr.Derive(h.at)
	if len(ev) != 25 {
		t.Fatalf("%d events", len(ev))
	}
	slices.Reverse(ev) // Compose orders for itself.
	d := h.compose(ev)
	// Open is how many conditions are open, not how many this document names.
	if len(d.Events) != 20 || d.More != 5 || d.Open != 25 {
		t.Fatalf("%d events, more %d, open %d", len(d.Events), d.More, d.Open)
	}
	got := []string{}
	for _, e := range d.Events[:5] {
		got = append(got, e.Key)
	}
	want := []string{"backup-overdue/c22", "backup-overdue/c23", "backup-overdue/c24", "backup-overdue/c00", "backup-overdue/c01"}
	if !slices.Equal(got, want) {
		t.Fatalf("order %q, want %q", got, want)
	}
	h.tr.Resolve(delivered, h.at)
	rest := h.after(30*time.Second, a)
	if len(rest) != 5 || rest[0].Key != "backup-overdue/c17" {
		t.Fatalf("the rest: %+v", rest)
	}
	if d := h.compose(rest); d.Open != 25 || d.More != 0 {
		t.Fatalf("second document: open %d more %d", d.Open, d.More)
	}
}

func TestAnEventInFlightIsNotDerivedAgain(t *testing.T) {
	h := newHarness(t)
	h.pass(many(1, 0))
	h.compose(h.tr.Derive(h.at))
	ev := h.after(30*time.Second, many(2, 0))
	if len(ev) != 1 || ev[0].Key != "backup-overdue/c01" {
		t.Fatalf("want only the new one, got %+v", ev)
	}
}

func TestTheRingKeepsFiftyAndNoMore(t *testing.T) {
	h := newHarness(t)
	for range 4 {
		h.pass(many(20, 0))
		h.send(h.tr.Derive(h.at), delivered)
		// Looked at and gone: the entries are dropped, and the next round is new.
		a := many(20, 0)
		a.Conditions = nil
		h.pass(a)
	}
	if len(h.st.Ring) != alerting.RingSize || alerting.RingSize != 50 {
		t.Fatalf("%d in the ring", len(h.st.Ring))
	}
	if h.st.Ring[49].ID <= h.st.Ring[0].ID {
		t.Fatalf("newest is not last: %s %s", h.st.Ring[0].ID, h.st.Ring[49].ID)
	}
}

func TestTheStateIsWrittenOnlyOnChange(t *testing.T) {
	for name, a := range map[string]alerting.Assessment{"firing": down(), "fine": up(), "unknown": unknown()} {
		h := newHarness(t)
		changes := 0
		for range 100 {
			h.at = h.at.Add(30 * time.Second)
			if h.pass(a) {
				changes++
			}
		}
		want := 0
		if name == "firing" {
			want = 1
		}
		if changes != want {
			t.Errorf("%s: %d of 100 passes changed the state, want %d", name, changes, want)
		}
	}

	// The same for what was announced, in every state it can rest in.
	h := newHarness(t)
	h.announced()
	for i, a := range []alerting.Assessment{down(), gap(), up()} {
		name := []string{"firing", "gap", "fine"}[i]
		h.after(30*time.Second, a)
		for range 100 {
			h.at = h.at.Add(30 * time.Second)
			if h.pass(a) {
				t.Fatalf("%s: the same observation changed the state", name)
			}
		}
	}
}

func TestAFaultThatReturnsWithinTheClearTimeIsTheSameEpisode(t *testing.T) {
	h := newHarness(t)
	h.announced()
	h.after(30*time.Second, up())
	if ev := h.after(30*time.Second, down()); len(ev) != 0 {
		t.Fatalf("events: %+v", ev)
	}
	if e := h.st.Entries[downKey]; !e.Since.Equal(now) || !e.Announced {
		t.Fatalf("the episode started over: %+v", e)
	}
	// And the clear time starts over too.
	h.after(30*time.Second, up())
	if ev := h.after(90*time.Second, up()); len(ev) != 0 {
		t.Fatalf("recovered early: %+v", ev)
	}
	h.one(h.after(30*time.Second, up()), alerting.TransitionRecovered)
}

func TestAFaultThatReturnsWhileTheRecoveryIsInFlightIsAnnouncedAgain(t *testing.T) {
	h := newHarness(t)
	h.announced()
	h.after(30*time.Second, up())
	h.compose(h.after(2*time.Minute, up()))
	back := h.at.Add(30 * time.Second)
	h.after(30*time.Second, down())
	h.tr.Resolve(delivered, h.at)

	e := h.st.Entries[downKey]
	if e == nil || e.Announced || e.AnnouncedSeverity != "" || !e.Since.Equal(back) {
		t.Fatalf("entry: %+v", e)
	}
	h.quiet()
	h.watch(down(), 4*time.Minute+30*time.Second)
	h.one(h.after(30*time.Second, down()), alerting.TransitionAttention)
}

func TestASourceThatKnowsTheStartIsBelieved(t *testing.T) {
	h := newHarness(t)
	a := many(1, 0)
	since := now.Add(-48 * time.Hour)
	a.Conditions[0].Since = since
	h.pass(a)
	if ev := h.tr.Derive(h.at); len(ev) != 1 || !ev[0].Since.Equal(since) {
		t.Fatalf("events: %+v", ev)
	}
}

func TestOpenConditionsAreAnnouncedOrDue(t *testing.T) {
	h := newHarness(t)
	h.pass(down())
	if open := h.tr.OpenConditions(h.at); len(open) != 0 {
		t.Fatalf("still in its hold: %+v", open)
	}
	if !h.tr.IsFiring(downKey) || h.tr.IsFiring("node-unreachable/m2") {
		t.Fatal("IsFiring does not follow the observation")
	}

	h.after(5*time.Minute, down())
	open := h.tr.OpenConditions(h.at)
	if len(open) != 1 || open[0].Announced || open[0].Sentence != downSentence ||
		open[0].Severity != alerting.SeverityCritical || !open[0].Since.Equal(now) {
		t.Fatalf("due: %+v", open)
	}
	counts := h.tr.Counts(h.at)
	if len(counts) != len(alerting.Kinds()) || counts[alerting.KindNodeUnreachable] != 1 || counts[alerting.KindNodeDisk] != 0 {
		t.Fatalf("counts: %v", counts)
	}

	h.send(h.tr.Derive(h.at), delivered)
	h.after(30*time.Second, unknown())
	open = h.tr.OpenConditions(h.at)
	if len(open) != 1 || !open[0].Announced || open[0].Sentence != downSentence || open[0].Severity != alerting.SeverityCritical {
		t.Fatalf("announced, now unknown: %+v", open)
	}
	// After a restart the sentence comes from the list of what was sent.
	r := resume(t, h.st, h.at)
	if open = r.tr.OpenConditions(r.at); len(open) != 1 || open[0].Sentence != downSentence {
		t.Fatalf("after a restart: %+v", open)
	}

	h.after(30*time.Second, up())
	if open = h.tr.OpenConditions(h.at); len(open) != 0 {
		t.Fatalf("fine again, waiting out the clear time: %+v", open)
	}
}

func TestIDsAreRandomAndPrefixed(t *testing.T) {
	tr := alerting.NewTracker(alerting.NewState(), nil)
	tr.Apply(many(2, 0), now, nil)
	d, ok := tr.Compose(tr.Derive(now), now)
	if !ok {
		t.Fatal("nothing composed")
	}
	event := regexp.MustCompile(`^e_[0-9a-f]{16}$`)
	if !regexp.MustCompile(`^d_[0-9a-f]{16}$`).MatchString(d.ID) || !event.MatchString(d.Events[0].ID) ||
		!event.MatchString(d.Events[1].ID) || d.Events[0].ID == d.Events[1].ID {
		t.Fatalf("ids %q %q %q", d.ID, d.Events[0].ID, d.Events[1].ID)
	}
}
