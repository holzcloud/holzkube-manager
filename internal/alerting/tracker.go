// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"time"
)

// Outcome is what became of the document in flight. NotSent is the dry run: it
// counts as told, so that the same event is not found again in every pass, and
// nothing is recorded as delivered.
type Outcome struct {
	Delivered bool
	NotSent   bool
	Class     string
	Status    int
}

// Open is a condition that is open now.
type Open struct {
	Kind      Kind
	Severity  Severity
	Sentence  string
	Since     time.Time
	Announced bool
}

// Baselined is what already stood when the baseline was laid.
type Baselined struct {
	Count int

	// Lines are at most maxBaselineLines of their sentences, critical first.
	Lines []string
}

const maxBaselineLines = 10

// Tracker turns what the passes observe into transitions, each of which is told
// once. It has no clock, no file and no network, and it is not safe for
// concurrent use: whoever owns it holds the lock.
type Tracker struct {
	st    *State
	newID func() string

	// live are the observations of the last pass.
	live map[string]Condition

	// last is the last firing observation of each remembered key, so that a
	// stretch of "unknown" does not lose what the fault said.
	last map[string]Condition
}

// NewTracker works on st and changes it in place. newID returns the part of an
// id behind its "e_" or "d_" prefix; nil means random.
func NewTracker(st *State, newID func() string) *Tracker {
	if st == nil {
		st = NewState()
	}
	if st.Entries == nil {
		st.Entries = map[string]*Entry{}
	}
	if newID == nil {
		newID = randomID
	}
	return &Tracker{st: st, newID: newID, live: map[string]Condition{}, last: map[string]Condition{}}
}

func randomID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("alerting: no randomness: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// Apply takes in one pass. It reports whether anything that is stored changed,
// which is when the state has to be written. enabled says which kinds are
// watched; nil means all.
func (t *Tracker) Apply(a Assessment, now time.Time, enabled func(Kind) bool) (changed bool) {
	if enabled == nil {
		enabled = func(Kind) bool { return true }
	}
	t.live = make(map[string]Condition, len(a.Conditions))

	for _, c := range a.Conditions {
		if !enabled(c.Kind) {
			continue
		}
		t.live[c.Key] = c
		switch c.Verdict {
		case Firing:
			changed = t.fire(c, now) || changed
		case OK:
			changed = t.clear(c, now) || changed
		case Unknown:
			changed = t.interrupt(c.Key) || changed
		}
	}

	for key, e := range t.st.Entries {
		_, observed := t.live[key]
		switch {
		// Switched off, forgotten, or looked at and no longer there: none of
		// these is "fine again", so they leave without a word.
		case !enabled(e.Scope.Kind), !a.Subjects[e.Scope.Subject], !observed && a.Looked[e.Scope]:
			t.drop(key)
			changed = true
		// Not read, or missing for not long enough to be gone. The entry stays,
		// and the time does not count towards a hold.
		case !observed:
			changed = t.interrupt(key) || changed
			switch grace, fades := a.GoneAfter[e.Scope]; {
			// An absence is only counted while it is being looked at.
			case !fades:
				changed = !e.MissingSince.IsZero() || changed
				e.MissingSince = time.Time{}
			case e.MissingSince.IsZero():
				e.MissingSince = now
				changed = true
			case now.Sub(e.MissingSince) >= grace:
				t.drop(key)
				changed = true
			}
		case !e.MissingSince.IsZero():
			e.MissingSince = time.Time{}
			changed = true
		}
	}
	return changed
}

// fire takes in a firing observation.
func (t *Tracker) fire(c Condition, now time.Time) bool {
	e, known := t.st.Entries[c.Key]
	if !known {
		e = &Entry{}
	}
	before := *e
	t.last[c.Key] = c
	e.Scope, e.Cluster, e.Node = c.Scope, c.Cluster, c.Node

	// An announced condition that was fine for less than its clear time is
	// still the same episode and keeps its start.
	if !e.Firing && !e.Announced {
		e.Since = now
		if !c.Since.IsZero() {
			e.Since = c.Since
		}
	}
	e.Firing = true
	e.ClearSince = time.Time{}

	// Also set after an "unknown" emptied it: the hold starts over then.
	if e.PendingSince.IsZero() {
		e.PendingSince = now
	}
	switch {
	case c.Severity != SeverityCritical:
		e.CriticalSince = time.Time{}
	case e.CriticalSince.IsZero():
		e.CriticalSince = now
	}
	// Recorded without a severity, because nothing could be read then.
	if e.Announced && e.AnnouncedSeverity == "" {
		e.AnnouncedSeverity = c.Severity
	}

	t.st.Entries[c.Key] = e
	return !known || *e != before
}

// clear takes in a fine observation.
func (t *Tracker) clear(c Condition, now time.Time) bool {
	e, known := t.st.Entries[c.Key]
	if !known {
		return false
	}
	// With the attention still on its way the entry has to stay: if it arrives,
	// the receiver is owed the recovery too.
	if !e.Announced && !t.inFlight(c.Key, TransitionAttention) {
		if e.Attempted {
			// Nobody was told, so nobody is told it is over. The card shows it.
			t.st.remember(RingEvent{
				ID: t.id("e_"), At: now, Key: c.Key, Kind: c.Kind, Transition: TransitionRecovered,
				Severity: t.last[c.Key].Severity, Sentence: c.Sentence,
				Cluster: c.Cluster, Node: c.Node, Delivery: DeliveryNotSent,
			})
		}
		t.drop(c.Key)
		return true
	}
	before := *e
	e.Firing = false
	e.PendingSince, e.CriticalSince = time.Time{}, time.Time{}
	if e.ClearSince.IsZero() {
		e.ClearSince = now
	}
	return *e != before
}

// forgetHolds starts every waiting time over. A waiting time is time somebody
// watched: after a restart, a long gap or a moved clock the stored start of one
// says nothing about how long the condition has been seen. What was announced
// stands.
func (t *Tracker) forgetHolds() {
	for key, e := range t.st.Entries {
		t.interrupt(key)
		e.MissingSince = time.Time{}
	}
}

// interrupt stops every running hold of a key. What was announced stands.
func (t *Tracker) interrupt(key string) bool {
	e, known := t.st.Entries[key]
	if !known {
		return false
	}
	before := *e
	e.PendingSince, e.CriticalSince, e.ClearSince = time.Time{}, time.Time{}, time.Time{}
	return *e != before
}

func (t *Tracker) drop(key string) {
	delete(t.st.Entries, key)
	delete(t.last, key)
}

func (t *Tracker) inFlight(key string, tr Transition) bool {
	if t.st.Pending == nil {
		return false
	}
	return slices.ContainsFunc(t.st.Pending.Events, func(e Event) bool {
		return e.Key == key && e.Transition == tr
	})
}

// lasted says whether what started at since has gone on for hold.
func lasted(since, now time.Time, hold time.Duration) bool {
	return !since.IsZero() && now.Sub(since) >= hold
}

// due says whether a firing entry has lasted long enough to be told.
func due(e *Entry, c Condition, now time.Time) bool {
	switch {
	case e.Announced:
		return true
	case c.Hold.ForWarning == 0 && c.Hold.ForCritical == 0:
		return true
	case c.Severity == SeverityCritical && lasted(e.CriticalSince, now, c.Hold.ForCritical):
		return true
	}
	return lasted(e.PendingSince, now, c.Hold.ForWarning)
}

// Derive is what needs saying now: the difference between the last pass and
// what was announced. Critical first, then attention, worsened and recovered,
// then by key. A condition the last pass could not judge says nothing.
func (t *Tracker) Derive(now time.Time) []Event {
	var out []Event
	for key, c := range t.live {
		e, known := t.st.Entries[key]
		if !known {
			continue
		}
		ev := Event{
			Key: key, Kind: c.Kind, Severity: c.Severity, Cluster: c.Cluster, Node: c.Node,
			Since: e.Since.UTC(), Sentence: c.Sentence,
		}
		switch {
		case c.Verdict == Firing && !e.Announced && due(e, c, now):
			ev.Transition = TransitionAttention
		// Worse than told, which only critical can be, and for as long as a
		// first message about it would have taken.
		case c.Verdict == Firing && e.Announced && c.Severity.Rank() > e.AnnouncedSeverity.Rank() &&
			lasted(e.CriticalSince, now, c.Hold.ForCritical):
			ev.Transition = TransitionWorsened
		case c.Verdict == OK && e.Announced && !e.Firing &&
			!e.ClearSince.IsZero() && now.Sub(e.ClearSince) >= c.Hold.Clear:
			ev.Transition = TransitionRecovered
			ev.Severity = cmp.Or(e.AnnouncedSeverity, SeverityWarning)
		default:
			continue
		}
		if t.inFlight(key, ev.Transition) {
			continue
		}
		out = append(out, ev)
	}
	slices.SortFunc(out, compareEvents)
	return out
}

func compareEvents(a, b Event) int {
	order := func(tr Transition) int {
		return slices.Index([]Transition{TransitionAttention, TransitionWorsened, TransitionRecovered}, tr)
	}
	return cmp.Or(
		cmp.Compare(b.Severity.Rank(), a.Severity.Rank()),
		cmp.Compare(order(a.Transition), order(b.Transition)),
		cmp.Compare(a.Key, b.Key),
	)
}

func (t *Tracker) id(prefix string) string { return prefix + t.newID() }

// Compose puts one document with these events in flight. It reports false when
// there is nothing to say or a document is in flight already. Nothing counts as
// told yet: that is Resolve's to say.
func (t *Tracker) Compose(events []Event, now time.Time) (Delivery, bool) {
	if len(events) == 0 || t.st.Pending != nil {
		return Delivery{}, false
	}
	events = slices.Clone(events)
	slices.SortFunc(events, compareEvents)

	d := &Delivery{ID: t.id("d_"), Kind: DocumentAttention, CreatedAt: now.UTC()}
	if over := len(events) - MaxEventsPerDocument; over > 0 {
		d.More, events = over, events[:MaxEventsPerDocument]
	}
	d.Events = events

	for i := range d.Events {
		ev := &d.Events[i]
		ev.ID = t.id("e_")
		t.st.remember(RingEvent{
			ID: ev.ID, At: d.CreatedAt, Key: ev.Key, Kind: ev.Kind, Transition: ev.Transition,
			Severity: ev.Severity, Sentence: ev.Sentence, Cluster: ev.Cluster, Node: ev.Node,
			Delivery: DeliveryPending, DeliveryID: d.ID,
		})
		if e, known := t.st.Entries[ev.Key]; known && ev.Transition == TransitionAttention {
			e.Attempted = true
		}
	}
	// Everything that is open, also what did not fit into this document and is
	// told in the next one: the receiver reads it as how things stand.
	d.Open = len(t.OpenConditions(now))

	t.st.Pending = d
	t.st.LastDocumentAt = d.CreatedAt
	return *d, true
}

// Resolve settles the document in flight. Only a delivered one (or a dry run)
// moves what was announced; after a failure the difference stays open and is
// derived again.
func (t *Tracker) Resolve(out Outcome, now time.Time) {
	d := t.st.Pending
	if d == nil {
		return
	}

	became := DeliveryFailed
	switch {
	case out.NotSent:
		became = DeliveryNotSent
	case out.Delivered:
		became = DeliveryDelivered
	}

	if became != DeliveryFailed {
		for _, ev := range d.Events {
			t.settle(ev, now)
		}
	}
	for i := range t.st.Ring {
		if t.st.Ring[i].DeliveryID == d.ID {
			t.st.Ring[i].Delivery = became
		}
	}
	if !out.NotSent {
		t.st.LastDelivery = &DeliveryRecord{
			At: now.UTC(), OK: out.Delivered, Class: out.Class, Status: out.Status,
			Attempts: d.Attempts, DeliveryID: d.ID,
		}
	}
	if out.Delivered {
		t.st.LastDeliveredAt = now.UTC()
	}
	// Failed or not, the setup message is not owed for ever; the card shows how
	// it went.
	if d.Purpose == PurposeSetup {
		t.st.SetupPending = false
	}
	t.st.Pending = nil
}

// settle records that one event was told.
func (t *Tracker) settle(ev Event, now time.Time) {
	e, known := t.st.Entries[ev.Key]
	if !known {
		return
	}
	if ev.Transition == TransitionRecovered {
		if !e.Firing {
			t.drop(ev.Key)
			return
		}
		// It came back while the recovery was on its way: a new episode, which
		// has to last its hold like any other.
		e.Announced, e.AnnouncedSeverity, e.AnnouncedAt = false, "", time.Time{}
		e.Since = cmp.Or(e.PendingSince, now)
		return
	}
	if !e.Announced {
		e.Announced, e.AnnouncedAt = true, now
	}
	if ev.Severity.Rank() > e.AnnouncedSeverity.Rank() {
		e.AnnouncedSeverity = ev.Severity
	}
	e.Attempted = false
}

// Baseline records everything that is firing as announced without announcing
// it, also what is still inside its hold. It is what a first start, and a state
// that could not be used, begin with. What is not firing is left alone.
func (t *Tracker) Baseline(now time.Time) Baselined {
	var keys []string
	for key, e := range t.st.Entries {
		if e.Firing {
			keys = append(keys, key)
		}
	}
	t.sortBySeverity(keys)

	b := Baselined{Count: len(keys)}
	for _, key := range keys {
		e := t.st.Entries[key]
		if len(b.Lines) < maxBaselineLines {
			b.Lines = append(b.Lines, t.sentence(key))
		}
		// Empty when nothing could be read: the first reading fills it in.
		e.AnnouncedSeverity = t.severity(key)
		if !e.Announced {
			e.Announced, e.AnnouncedAt = true, now
		}
		e.Attempted = false
	}

	t.st.Baselined = true
	t.st.remember(RingEvent{
		ID: t.id("e_"), At: now.UTC(), Transition: TransitionBaseline,
		Sentence: baselineSentence(b.Count), Delivery: DeliveryNotSent,
	})
	return b
}

func baselineSentence(count int) string {
	switch count {
	case 0:
		return "No condition was open when alerts were set up."
	case 1:
		return "1 condition was open when alerts were set up and is not announced on its own."
	}
	return fmt.Sprintf("%d conditions were open when alerts were set up and are not announced one by one.", count)
}

// ComposeSetup puts the message that confirms a new address in flight; Resolve
// settles it like any other. With a document already in flight that one is
// returned, unchanged.
func (t *Tracker) ComposeSetup(b Baselined, now time.Time) Delivery {
	if t.st.Pending != nil {
		return *t.st.Pending
	}
	d := &Delivery{
		ID: t.id("d_"), Kind: DocumentTest, Purpose: PurposeSetup, CreatedAt: now.UTC(),
		Events: []Event{}, Open: b.Count,
		Lines: slices.Clone(b.Lines[:min(len(b.Lines), maxBaselineLines)]),
	}
	// The baseline's line in the list travels with this message, unless an
	// earlier one already carried it.
	for i, r := range slices.Backward(t.st.Ring) {
		if r.Transition != TransitionBaseline {
			continue
		}
		if r.DeliveryID == "" {
			t.st.Ring[i].Delivery, t.st.Ring[i].DeliveryID = DeliveryPending, d.ID
		}
		break
	}
	t.st.Pending = d
	t.st.LastDocumentAt = d.CreatedAt
	return *d
}

// OpenConditions are those that are firing and either announced or due,
// critical first, then by key.
func (t *Tracker) OpenConditions(now time.Time) []Open {
	var keys []string
	for key, e := range t.st.Entries {
		c, observed := t.live[key]
		if e.Firing && (e.Announced || observed && c.Verdict == Firing && due(e, c, now)) {
			keys = append(keys, key)
		}
	}
	t.sortBySeverity(keys)

	out := make([]Open, 0, len(keys))
	for _, key := range keys {
		e := t.st.Entries[key]
		out = append(out, Open{
			Kind: e.Scope.Kind, Severity: t.severity(key), Sentence: t.sentence(key),
			Since: e.Since, Announced: e.Announced,
		})
	}
	return out
}

func (t *Tracker) sortBySeverity(keys []string) {
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(cmp.Compare(t.severity(b).Rank(), t.severity(a).Rank()), cmp.Compare(a, b))
	})
}

// severity is the current one, or the last known one while nobody can say.
func (t *Tracker) severity(key string) Severity {
	if c, ok := t.live[key]; ok && c.Verdict == Firing {
		return c.Severity
	}
	if c, ok := t.last[key]; ok {
		return c.Severity
	}
	if e, ok := t.st.Entries[key]; ok {
		return e.AnnouncedSeverity
	}
	return ""
}

// sentence is what the fault says now, or said last. After a restart that is in
// the ring, and for what was never in it, the names have to do.
func (t *Tracker) sentence(key string) string {
	if c, ok := t.live[key]; ok && c.Verdict == Firing {
		return c.Sentence
	}
	if c, ok := t.last[key]; ok {
		return c.Sentence
	}
	for _, r := range slices.Backward(t.st.Ring) {
		if r.Key == key && (r.Transition == TransitionAttention || r.Transition == TransitionWorsened) {
			return r.Sentence
		}
	}
	e, ok := t.st.Entries[key]
	if !ok {
		return ""
	}
	about := e.Cluster.Name
	if e.Node.Name != "" {
		about = nodeName(e.Node, e.Cluster)
	}
	if about != "" {
		about = ": " + about
	}
	return KindLabel(e.Scope.Kind) + about + ", not read at the moment."
}

// Counts is the number of open conditions of every kind, zeros included.
func (t *Tracker) Counts(now time.Time) map[Kind]int {
	out := make(map[Kind]int, len(Kinds()))
	for _, k := range Kinds() {
		out[k] = 0
	}
	for _, o := range t.OpenConditions(now) {
		out[o.Kind]++
	}
	return out
}

// IsFiring says whether a key was firing at the last judged look, which is what
// the hysteresis of Assess asks.
func (t *Tracker) IsFiring(key string) bool {
	e, ok := t.st.Entries[key]
	return ok && e.Firing
}
