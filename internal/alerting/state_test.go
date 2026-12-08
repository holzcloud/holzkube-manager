// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/secretval"
	"github.com/holzcloud/holzkube-manager/internal/store/fsstore"
)

// The files here go through the store's own read and atomic write, which is
// what the daemon hands in.

func statePath(t *testing.T) string {
	t.Helper()
	return alerting.StatePath(t.TempDir())
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := fsstore.WriteFileAtomic(path, data); err != nil {
		t.Fatal(err)
	}
}

func load(path string) (*alerting.State, alerting.Loaded, string) {
	var log bytes.Buffer
	st, how := alerting.LoadState(path, fsstore.ReadFile, slog.New(slog.NewTextHandler(&log, nil)))
	return st, how, log.String()
}

func save(t *testing.T, path string, st *alerting.State) {
	t.Helper()
	if err := alerting.Save(path, fsstore.WriteFileAtomic, st); err != nil {
		t.Fatal(err)
	}
}

func TestTheStatePath(t *testing.T) {
	want := filepath.Join("data", "alerting", "state.json")
	if got := alerting.StatePath("data"); got != want {
		t.Fatalf("%q, want %q", got, want)
	}
}

func TestARestartSendsNothingAgain(t *testing.T) {
	path := statePath(t)
	a := newHarness(t)
	a.pass(down())
	a.send(a.after(6*time.Minute, down()), delivered)
	save(t, path, a.st)

	st, how, log := load(path)
	if how != (alerting.Loaded{}) || log != "" {
		t.Fatalf("loaded %+v, log %q", how, log)
	}
	b := resume(t, st, a.at)
	// The first look after a start cannot say anything yet.
	b.watch(unknown(), time.Minute)
	b.watch(down(), 15*time.Minute)

	b.after(30*time.Second, up())
	b.one(b.after(2*time.Minute, up()), alerting.TransitionRecovered)
}

func TestAFreshStateIsABaselineNotAnEmptyAnnouncedOne(t *testing.T) {
	st, how, log := load(statePath(t))
	if how != (alerting.Loaded{Fresh: true}) {
		t.Fatalf("loaded %+v", how)
	}
	if st == nil || st.Baselined || st.SetupPending || st.Format != alerting.StateFormat || st.Entries == nil {
		t.Fatalf("state %+v", st)
	}
	if log != "" {
		t.Fatalf("a first start is no warning: %q", log)
	}
}

func TestADamagedStateIsABaselineNotAnEmptyState(t *testing.T) {
	const marker = "content-marker.example.com"
	// A file that would be perfectly good, were it not for the one thing wrong
	// with each case: "already set up, nothing open".
	good := `{"format":1,"baselined":true,"entries":{},"events":[],"note":"` + marker + `"}`

	for name, c := range map[string]struct {
		content []byte
		reason  string
	}{
		"truncated":  {[]byte(good[:len(good)-1]), "not decodable"},
		"garbage":    {[]byte("\x00\x01 " + marker), "not decodable"},
		"empty":      {[]byte{}, "not decodable"},
		"null":       {[]byte("null"), "unknown format"},
		"format 2":   {[]byte(strings.Replace(good, `"format":1`, `"format":2`, 1)), "unknown format"},
		"2 MiB":      {append([]byte(good), bytes.Repeat([]byte(" "), 2<<20)...), "too large"},
		"unreadable": {nil, "unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			path := statePath(t)
			read := fsstore.ReadFile
			if c.content == nil {
				read = func(string) ([]byte, error) { return []byte(good), errors.New("failed at " + marker) }
			} else {
				write(t, path, c.content)
			}
			var log bytes.Buffer
			st, how := alerting.LoadState(path, read, slog.New(slog.NewTextHandler(&log, nil)))

			if how != (alerting.Loaded{Damaged: true}) {
				t.Fatalf("loaded %+v", how)
			}
			if st == nil || st.Baselined || st.Format != alerting.StateFormat || st.Entries == nil || len(st.Entries) != 0 {
				t.Fatalf("state %+v", st)
			}
			out := log.String()
			if strings.Count(out, "level=WARN") != 1 || strings.Count(out, "\n") != 1 {
				t.Fatalf("want exactly one warning, got %q", out)
			}
			if !strings.Contains(out, path) || !strings.Contains(out, c.reason) {
				t.Fatalf("the warning names neither file nor %q: %q", c.reason, out)
			}
			if strings.Contains(out, marker) {
				t.Fatalf("the warning carries the content: %q", out)
			}
			resume(t, st, now).pass(down())
		})
	}

	// What the baseline prevents: without it, everything that stands is news.
	st, _ := alerting.LoadState(statePath(t), func(string) ([]byte, error) { return []byte("{"), nil }, nil)
	h := resume(t, st, now)
	h.pass(many(3, 0))
	if ev := h.tr.Derive(h.at); len(ev) != 3 {
		t.Fatalf("without a baseline: %+v", ev)
	}
	h.tr.Baseline(h.at)
	h.quiet()
}

func TestAMissingFileIsToldApartFromABrokenOne(t *testing.T) {
	read := func(string) ([]byte, error) { return nil, &fs.PathError{Op: "open", Path: "x", Err: fs.ErrNotExist} }
	if _, how := alerting.LoadState("x", read, nil); how != (alerting.Loaded{Fresh: true}) {
		t.Fatalf("loaded %+v", how)
	}
}

func TestAnUnknownKindIsDroppedOnLoad(t *testing.T) {
	path := statePath(t)
	write(t, path, []byte(`{"format":1,"baselined":true,"entries":{
		"node-weather/m1":{"scope":{"kind":"node-weather","subject":"m1"},"firing":true,"announced":true},
		"node-unreachable/m1":{"scope":{"kind":"node-unreachable","subject":"m1"},"firing":true,"announced":true,
			"announced_severity":"critical"},
		"node-unreachable/m2":null}}`))
	st, how, log := load(path)
	if how != (alerting.Loaded{}) || log != "" || !st.Baselined {
		t.Fatalf("loaded %+v %+v, log %q", how, st, log)
	}
	if len(st.Entries) != 1 || st.Entries[downKey] == nil || !st.Entries[downKey].Announced {
		t.Fatalf("entries %v", st.Entries)
	}
	h := resume(t, st, now)
	h.pass(down())
	h.quiet()
}

func TestALongerListIsCutOnLoad(t *testing.T) {
	path := statePath(t)
	st := alerting.NewState()
	for i := range alerting.RingSize + 7 {
		st.Ring = append(st.Ring, alerting.RingEvent{At: now.Add(time.Duration(i) * time.Second)})
	}
	save(t, path, st)
	got, _, _ := load(path)
	if len(got.Ring) != alerting.RingSize || !got.Ring[0].At.Equal(now.Add(7*time.Second)) {
		t.Fatalf("%d events, first %v", len(got.Ring), got.Ring[0].At)
	}
}

func TestTheBaselineAnnouncesWhatIsFiringAndNothingElse(t *testing.T) {
	h := newHarness(t)

	// An announced condition that is fine again and waits out its clear time.
	cleared := alerting.Condition{
		Key:  "node-disk/m9/var",
		Kind: alerting.KindNodeDisk, Scope: alerting.Scope{Kind: alerting.KindNodeDisk, Subject: "m9"},
		Verdict: alerting.Firing, Severity: alerting.SeverityWarning, Sentence: "var is full.",
		Hold: alerting.Hold{Clear: time.Hour},
	}
	h.pass(seen(cleared))
	h.send(h.tr.Derive(h.at), delivered)

	due := many(1, 0).Conditions[0]        // no hold
	held := nodeCondition(alerting.Firing) // five minutes to go
	cleared.Verdict, cleared.Severity, cleared.Sentence = alerting.OK, "", "var has room again."
	all := seen(due, held, cleared)
	h.at = h.at.Add(30 * time.Second)
	h.pass(all)
	before := *h.st.Entries[cleared.Key]

	b := h.tr.Baseline(h.at)

	if b.Count != 2 || !slices.Equal(b.Lines, []string{downSentence, due.Sentence}) {
		t.Fatalf("baseline %+v", b)
	}
	for key, severity := range map[string]alerting.Severity{downKey: alerting.SeverityCritical, due.Key: alerting.SeverityWarning} {
		if e := h.st.Entries[key]; !e.Announced || e.AnnouncedSeverity != severity {
			t.Errorf("%s: %+v", key, e)
		}
	}
	if *h.st.Entries[cleared.Key] != before {
		t.Errorf("an entry that is not firing was touched: %+v", h.st.Entries[cleared.Key])
	}
	if !h.st.Baselined {
		t.Error("not marked as baselined")
	}
	h.wantRing("attention delivered", "baseline not-sent")
	if s := h.st.Ring[1].Sentence; s != "2 conditions were open when alerts were set up and are not announced one by one." {
		t.Errorf("sentence %q", s)
	}
	h.at = h.at.Add(10 * time.Minute)
	h.pass(all)
	h.quiet()

	// Something new afterwards is told as usual, after its hold.
	second := held
	second.Key, second.Scope.Subject = "node-unreachable/m2", "m2"
	more := seen(due, held, cleared, second)
	h.pass(more)
	h.quiet()
	h.at = h.at.Add(5 * time.Minute)
	h.pass(more)
	if e := h.one(h.tr.Derive(h.at), alerting.TransitionAttention); e.Key != second.Key {
		t.Fatalf("event %+v", e)
	}
}

func TestTheBaselineNamesAtMostTenAndCountsThemAll(t *testing.T) {
	h := newHarness(t)
	h.pass(many(15, 2))
	b := h.tr.Baseline(h.at)
	if b.Count != 15 || len(b.Lines) != 10 || b.Lines[0] != "The etcd snapshots of c13 are overdue." {
		t.Fatalf("baseline %d %q", b.Count, b.Lines)
	}

	h = newHarness(t)
	if b := h.tr.Baseline(h.at); b.Count != 0 || len(b.Lines) != 0 ||
		h.st.Ring[0].Sentence != "No condition was open when alerts were set up." {
		t.Fatalf("empty baseline %+v %q", b, h.st.Ring[0].Sentence)
	}

	h = newHarness(t)
	h.pass(many(1, 0))
	h.tr.Baseline(h.at)
	if s := h.st.Ring[0].Sentence; s != "1 condition was open when alerts were set up and is not announced on its own." {
		t.Fatalf("sentence %q", s)
	}
}

func TestABaselineOfWhatNobodyCouldReadTakesTheFirstSeverityQuietly(t *testing.T) {
	// Switched on again after a restart: the node was firing when last seen, and
	// this pass cannot say anything about it.
	h := newHarness(t)
	h.pass(down())
	r := resume(t, h.st, now)
	r.pass(unknown())
	b := r.tr.Baseline(r.at)
	if b.Count != 1 || b.Lines[0] != "Node not reachable: cp-1 (homelab), not read at the moment." {
		t.Fatalf("baseline %+v", b)
	}
	r.watch(down(), 10*time.Minute)
	if e := r.st.Entries[downKey]; e.AnnouncedSeverity != alerting.SeverityCritical {
		t.Fatalf("entry %+v", e)
	}
}

func TestTheSetupMessageGoesThroughTheSameResolve(t *testing.T) {
	for _, c := range []struct {
		out  alerting.Outcome
		want string
	}{{delivered, alerting.DeliveryDelivered}, {failed, alerting.DeliveryFailed}} {
		h := newHarness(t)
		h.st.SetupPending = true
		h.pass(many(12, 0))
		b := h.tr.Baseline(h.at)

		d := h.tr.ComposeSetup(b, h.at)
		if d.Kind != "test" || d.Purpose != "setup" || d.Open != 12 || len(d.Lines) != 10 || len(d.Events) != 0 || d.ID == "" {
			t.Fatalf("document %+v", d)
		}
		if h.st.Pending == nil || h.st.Pending.ID != d.ID || !h.st.LastDocumentAt.Equal(h.at) {
			t.Fatalf("not in flight: %+v", h.st.Pending)
		}
		h.wantRing("baseline pending")
		if again := h.tr.ComposeSetup(b, h.at); again.ID != d.ID {
			t.Fatalf("a document in flight was replaced: %+v", again)
		}

		h.tr.Resolve(c.out, h.at)
		h.wantRing("baseline " + c.want)
		if h.st.SetupPending || h.st.Pending != nil || h.st.LastDelivery.OK != c.out.Delivered {
			t.Fatalf("%s: %+v", c.want, h.st)
		}

		// A second one without a new baseline leaves the old line as it was.
		h.tr.ComposeSetup(b, h.at)
		h.wantRing("baseline " + c.want)
	}
}

func TestNoStateTypeCanHoldAnAddress(t *testing.T) {
	secret := reflect.TypeFor[secretval.Secret]()
	address := reflect.TypeFor[url.URL]()
	walked := map[reflect.Type]bool{}

	var walk func(reflect.Type, string)
	walk = func(typ reflect.Type, at string) {
		if typ == secret || typ == address {
			t.Errorf("%s is a %s", at, typ)
			return
		}
		switch typ.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walk(typ.Elem(), at)
		case reflect.Map:
			walk(typ.Key(), at)
			walk(typ.Elem(), at)
		case reflect.Interface:
			t.Errorf("%s is an interface and could hold anything", at)
		case reflect.Struct:
			if walked[typ] || typ == reflect.TypeFor[time.Time]() {
				return
			}
			walked[typ] = true
			for i := range typ.NumField() {
				f := typ.Field(i)
				name := strings.ToLower(f.Name)
				for _, word := range []string{"url", "addr", "secret", "token", "password"} {
					if strings.Contains(name, word) {
						t.Errorf("%s.%s: the state must not have a place for this", at, f.Name)
					}
				}
				walk(f.Type, at+"."+f.Name)
			}
		}
	}
	walk(reflect.TypeFor[alerting.State](), "State")

	if len(walked) < 8 {
		t.Fatalf("only %d types walked: the test no longer reaches the state", len(walked))
	}
}

// full is a state with something in every part of it.
func full(t *testing.T) *alerting.State {
	t.Helper()
	h := newHarness(t)
	h.pass(many(25, 3))
	h.send(h.tr.Derive(h.at), delivered)
	h.compose(h.after(30*time.Second, many(25, 3)))
	h.st.LastTest = &alerting.DeliveryRecord{At: now, OK: true}
	h.st.RetryNotBefore = now.Add(time.Hour)
	return h.st
}

func TestTheStateIsEncodedTheSameWayTwice(t *testing.T) {
	encode := func(st *alerting.State) []byte {
		data, err := st.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	a, b := encode(full(t)), encode(full(t))
	if !bytes.Equal(a, b) {
		t.Fatal("two equal states, two encodings")
	}
	path := statePath(t)
	write(t, path, a)
	back, how, _ := load(path)
	if how != (alerting.Loaded{}) || !bytes.Equal(encode(back), a) {
		t.Fatalf("what was read back is not what was written (%+v)", how)
	}
}

func TestEncodeNeverMentionsAURL(t *testing.T) {
	data, err := full(t).Encode()
	if err != nil {
		t.Fatal(err)
	}
	for _, scheme := range []string{"http://", "https://"} {
		if bytes.Contains(data, []byte(scheme)) {
			t.Fatalf("the state carries %q", scheme)
		}
	}
}

func TestAFailedWriteIsReported(t *testing.T) {
	boom := errors.New("card is full")
	err := alerting.Save("x", func(string, []byte) error { return boom }, alerting.NewState())
	if !errors.Is(err, boom) {
		t.Fatalf("error %v", err)
	}
}
