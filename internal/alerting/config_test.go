// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/health"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/secretval"
	"github.com/holzcloud/holzkube-manager/internal/store"
	"github.com/holzcloud/holzkube-manager/internal/store/fsstore"
	"github.com/holzcloud/holzkube-manager/internal/store/migrate"
)

// The setting, what the card is shown of it, and the test message.

// The signature is part of the promise: there is no way to hand a test message
// an address.
var _ interface {
	SendTest(context.Context) (alerting.TestResult, error)
} = (*alerting.Service)(nil)

// storedRig is a rig whose setting lives in a real store, with none yet.
func storedRig(t *testing.T) (*rig, store.Store) {
	t.Helper()
	var st *fsstore.Store
	r := newRig(t, func(r *rig) {
		// The store insists on a directory only its owner can enter, which it
		// makes itself.
		r.dir = filepath.Join(r.dir, "data")
		var err error
		if st, err = fsstore.Open(r.dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		r.config = alerting.NewSettingsConfig(st.Settings(), r.now)
	})
	return r, st
}

func toAddress(address string) alerting.Update {
	s := secretval.New(address)
	return alerting.Update{URL: &s}
}

func removal() alerting.Update { return alerting.Update{URL: &secretval.Secret{}} }

func switchedTo(on bool) alerting.Update { return alerting.Update{Enabled: &on} }

func (r *rig) configure(u alerting.Update) alerting.View {
	r.t.Helper()
	v, err := r.svc.Configure(context.Background(), u)
	if err != nil {
		r.t.Fatalf("configure: %v", err)
	}
	return v
}

func (r *rig) view() alerting.View {
	r.t.Helper()
	v, err := r.svc.View(context.Background())
	if err != nil {
		r.t.Fatalf("view: %v", err)
	}
	return v
}

func (r *rig) loaded() alerting.Config {
	r.t.Helper()
	cfg, err := r.config.Load(context.Background())
	if err != nil {
		r.t.Fatalf("load: %v", err)
	}
	return cfg
}

func (r *rig) test() alerting.TestResult {
	r.t.Helper()
	res, err := r.svc.SendTest(context.Background())
	if err != nil {
		r.t.Fatalf("test message: %v", err)
	}
	return res
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestConfigureValidatesTheURL(t *testing.T) {
	r, _ := storedRig(t)
	for _, address := range []string{
		"https://ntfy.example.com/holzkube",
		"http://192.168.1.10:8080/hook",
		"https://ntfy.example.com/holzkube?tpl=yes&t={{.title}}&m={{.message}}",
		"https://user:pass@example.com/hook",
		"http://localhost/x",
		"http://[::1]:8080/x",
		"http://homeserver:1/x",
	} {
		r.configure(toAddress(address))
		if got := r.loaded().URL; !got.Equal(secretval.New(address)) {
			t.Errorf("%s was not saved", address)
		}
	}

	kept := r.loaded()
	for _, address := range rejectedAddresses() {
		_, err := r.svc.Configure(context.Background(), toAddress(address))
		var refused *alerting.ValidationError
		if !errors.As(err, &refused) || refused.Field != "url" || !slices.Contains(targetReasons, refused.Reason) {
			t.Errorf("%q: %v, want a *ValidationError on url with a fixed reason", address, err)
		}
		if got := r.loaded(); !got.URL.Equal(kept.URL) || got.Enabled != kept.Enabled {
			t.Errorf("%q: a refused change changed the setting", address)
		}
	}
}

func TestARejectedURLIsNotEchoedByConfigure(t *testing.T) {
	r, _ := storedRig(t)
	for _, address := range rejectedAddresses() {
		v, err := r.svc.Configure(context.Background(), toAddress(address))
		if err == nil {
			t.Errorf("%q: not refused", address)
			continue
		}
		said := fmt.Sprintf("%v %+v %#v", err, err, err) + asJSON(t, v) + asJSON(t, r.view()) + r.log.String()
		if strings.Contains(said, tokenMark) {
			t.Errorf("a refused address is repeated: %s", said)
		}
	}
}

func TestAnOmittedURLKeepsTheOldOne(t *testing.T) {
	r, _ := storedRig(t)
	r.configure(toAddress("https://ntfy.example.com/one"))
	r.configure(switchedTo(false))
	kinds := []alerting.Kind{alerting.KindConfigDrift}
	v := r.configure(alerting.Update{DisabledKinds: &kinds})
	got := r.loaded()
	if !got.URL.Equal(secretval.New("https://ntfy.example.com/one")) || got.Enabled || got.KindEnabled(alerting.KindConfigDrift) {
		t.Fatalf("setting %+v", got)
	}
	if v.State != "paused" || !v.Configured || !got.ChangedAt.Equal(r.now()) || !v.ChangedAt.Equal(got.ChangedAt) {
		t.Fatalf("view %s, changed at %v", asJSON(t, v), got.ChangedAt)
	}
	// And switching on again keeps the kinds.
	r.configure(switchedTo(true))
	if r.loaded().KindEnabled(alerting.KindConfigDrift) {
		t.Fatal("an omitted list of kinds was reset")
	}
}

func TestAnEmptyURLRemovesIt(t *testing.T) {
	r, st := storedRig(t)
	r.configure(toAddress("https://ntfy.example.com/" + tokenMark))
	v := r.configure(removal())
	got := r.loaded()
	if got.URL.IsSet() || got.Active() || !got.Enabled {
		t.Fatalf("setting %+v", got)
	}
	if v.State != "not-set-up" || v.Configured || v.Target != nil {
		t.Fatalf("view %s", asJSON(t, v))
	}
	rec, err := st.Settings().Get(context.Background())
	if err != nil || rec.Alerting == nil || rec.Alerting.URL != "" {
		t.Fatalf("record %+v, %v", rec.Alerting, err)
	}
}

func TestAFirstAddressTurnsTheChannelOn(t *testing.T) {
	r, _ := storedRig(t)
	if v := r.configure(toAddress("https://ntfy.example.com/one")); v.State != "on" || !v.Enabled {
		t.Fatalf("view %s", asJSON(t, v))
	}
	r.configure(switchedTo(false))
	if v := r.configure(toAddress("https://ntfy.example.com/two")); v.State != "paused" {
		t.Fatalf("a new address ended the pause: %s", asJSON(t, v))
	}

	other, _ := storedRig(t)
	u := toAddress("https://ntfy.example.com/one")
	u.Enabled = new(bool)
	if v := other.configure(u); v.State != "paused" {
		t.Fatalf("view %s", asJSON(t, v))
	}
}

func TestOnlyKnownKindsCanBeSwitchedOff(t *testing.T) {
	r, _ := storedRig(t)
	kinds := []alerting.Kind{alerting.KindHost, alerting.Kind("made-up-" + tokenMark)}
	_, err := r.svc.Configure(context.Background(), alerting.Update{DisabledKinds: &kinds})
	var refused *alerting.ValidationError
	if !errors.As(err, &refused) || refused.Field != "disabled_kinds" ||
		refused.Reason != "contains a kind this version does not know" || strings.Contains(err.Error(), "made-up") {
		t.Fatalf("err %v", err)
	}
	if !r.loaded().KindEnabled(alerting.KindHost) {
		t.Fatal("a refused change changed the setting")
	}
}

func TestADisabledKindIsNotTrackedAndLeavesQuietly(t *testing.T) {
	r := newRig(t)
	r.firstDocument()

	kinds := []alerting.Kind{alerting.KindNodeUnreachable}
	v := r.configure(alerting.Update{DisabledKinds: &kinds})
	if i := slices.IndexFunc(v.Kinds, func(k alerting.KindView) bool { return k.Kind == kinds[0] }); v.Kinds[i].Enabled {
		t.Fatalf("view %s", asJSON(t, v.Kinds))
	}
	r.tick(20)
	r.wantRequests(1, "a kind that was switched off says nothing, also no recovery")
	if st, raw := r.stored(); st.Entries[r.downEntry("m1")] != nil {
		t.Fatalf("on disk: %s", raw)
	}

	r.configure(alerting.Update{DisabledKinds: &[]alerting.Kind{}})
	r.tick(11)
	doc := decoded(t, r.wantRequests(2, "switched on again")[1])
	if len(doc.Events) != 1 || doc.Events[0].Transition != "attention" {
		t.Fatalf("events %+v", doc.Events)
	}
}

// without switches one kind off.
func without(k alerting.Kind) alerting.Update {
	kinds := []alerting.Kind{k}
	return alerting.Update{DisabledKinds: &kinds}
}

// A document that is still waiting for another attempt is not sent with a kind
// in it that has been switched off since. What else it held is still told.
func TestASwitchedOffKindIsNotRetried(t *testing.T) {
	r := newRig(t)
	r.answerWith(status(http.StatusInternalServerError))
	r.tick(1)
	r.setNode(health.StageDown)
	r.tick(10)
	r.setCluster(func(v *inventory.ClusterView) {
		v.Backup = &model.BackupHealth{Enabled: true, Overdue: true}
	})
	r.tick(1) // the node has been down long enough in this very pass
	if got := decoded(t, r.wantRequests(1, "one document")[0]).Events; len(got) != 2 {
		t.Fatalf("the document on its way has %d events, want the node and the snapshots", len(got))
	}

	r.configure(without(alerting.KindBackupOverdue))
	r.answerWith(nil)
	r.tick(70) // past every wait before another attempt
	got := r.requests()[1:]
	if len(got) != 1 {
		t.Fatalf("%d documents after switching the kind off, want one", len(got))
	}
	events := decoded(t, got[0]).Events
	if len(events) != 1 || events[0].Condition != alerting.KindNodeUnreachable {
		t.Errorf("events %+v, want the node alone", events)
	}
}

// The confirmation of an address names what is open in lines of prose, which is
// saying it too.
func TestASwitchedOffKindIsNotNamedByAConfirmationStillOnItsWay(t *testing.T) {
	r := newRig(t)
	r.firstDocument()
	r.answerWith(status(http.StatusInternalServerError))
	next := r.hook.URL + "/new"
	r.configure(toAddress(next))
	r.tick(2)
	before := r.requests()
	if got := before[len(before)-1].body; !bytes.Contains(got, []byte("cp-1 (homelab) is not reachable.")) {
		t.Fatalf("the confirmation does not name the node: %s", got)
	}

	r.configure(without(alerting.KindNodeUnreachable))
	r.answerWith(nil)
	r.tick(12)
	got := r.requests()[len(before):]
	if len(got) != 1 || bytes.Contains(got[0].body, []byte("not reachable")) {
		t.Fatalf("%d documents after switching the kind off, the first: %s", len(got), got[0].body)
	}
}

// addWallLink writes the settings record the way making a wall link does: read,
// change, write.
func addWallLink(t *testing.T, st store.SettingsStore, id string) {
	t.Helper()
	rec, err := st.Get(context.Background())
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	rec.WallLinks = append(rec.WallLinks, model.WallLink{ID: id, Label: id})
	if _, err := st.Put(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
}

func TestTheRecordRoundTripKeepsTheURL(t *testing.T) {
	r, st := storedRig(t)
	if cfg := r.loaded(); cfg.URL.IsSet() || cfg.Active() {
		t.Fatalf("without a record: %+v", cfg)
	}
	addWallLink(t, st.Settings(), "hall")
	if cfg := r.loaded(); cfg.URL.IsSet() || cfg.Active() {
		t.Fatalf("with a record without the field: %+v", cfg)
	}

	address := "https://ntfy.example.com/" + tokenMark
	r.configure(toAddress(address))
	// The file is the one place that holds it.
	raw, err := fsstore.ReadFile(filepath.Join(r.dir, "settings.json"))
	if err != nil || !bytes.Contains(raw, []byte(address)) {
		t.Fatalf("settings.json: %v: %s", err, raw)
	}
	addWallLink(t, st.Settings(), "office")
	rec, err := st.Settings().Get(context.Background())
	if err != nil || rec.Alerting == nil || rec.Alerting.URL != address || !rec.Alerting.Enabled || len(rec.WallLinks) != 2 {
		t.Fatalf("record %v, alerting set: %t, %d wall links", err, rec.Alerting != nil, len(rec.WallLinks))
	}

	// An added field, and no new version of the data directory.
	if migrate.CurrentVersion != 7 {
		t.Fatalf("the data directory is at version %d, want 7", migrate.CurrentVersion)
	}
	var old model.Settings
	if err := json.Unmarshal([]byte(`{"setup_completed":true,"rev":3}`), &old); err != nil || old.Alerting != nil {
		t.Fatalf("a record from before: %+v, %v", old.Alerting, err)
	}
	if s := asJSON(t, model.Settings{}); strings.Contains(s, "alerting") {
		t.Fatalf("a record without the setting writes it: %s", s)
	}
}

func TestTheRecordNeverPrintsTheURL(t *testing.T) {
	rec := model.AlertingSettings{
		URL: "https://ntfy.example.com/" + tokenMark, Enabled: true, DisabledKinds: []string{"host"},
	}
	settings := model.Settings{SetupCompleted: true, Alerting: &rec}

	for name, value := range map[string]any{
		"alerting": rec, "alerting pointer": &rec, "settings": settings, "settings pointer": &settings,
	} {
		printed := fmt.Sprintf("%v\n%+v\n%#v\n%s\n", value, value, value, value)
		for handler, build := range map[string]func(*bytes.Buffer) slog.Handler{
			"text": func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
			"json": func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) },
		} {
			var out bytes.Buffer
			log := slog.New(build(&out))
			log.Info("value", "v", value)
			log.Info("grouped", slog.Group("g", slog.Any("v", value)))
			log.With("v", value).Info("with")
			if strings.Contains(out.String(), tokenMark) {
				t.Errorf("%s through the %s handler: %s", name, handler, out.String())
			}
		}
		if strings.Contains(printed, tokenMark) {
			t.Errorf("%s printed: %s", name, printed)
		}
		if !strings.Contains(printed, secretval.Redacted) {
			t.Errorf("%s does not say an address is set: %s", name, printed)
		}
	}
	if printed := fmt.Sprintf("%+v", model.AlertingSettings{Enabled: true}); strings.Contains(printed, secretval.Redacted) {
		t.Errorf("no address printed as one that is set: %s", printed)
	}

	// The file has to hold it.
	if !strings.Contains(asJSON(t, settings), tokenMark) {
		t.Error("the record as it is written has lost the address")
	}
}

// contended lets somebody else write the record just before each of the first
// writes, so that the store itself refuses them.
type contended struct {
	store.SettingsStore
	t     *testing.T
	times int
	puts  int
}

func (c *contended) Put(ctx context.Context, rec model.Settings) (model.Settings, error) {
	c.puts++
	if c.times > 0 {
		c.times--
		addWallLink(c.t, c.SettingsStore, fmt.Sprintf("link-%d", c.puts))
	}
	return c.SettingsStore.Put(ctx, rec)
}

func TestAConflictingWriteIsRetried(t *testing.T) {
	r, st := storedRig(t)
	set := func(cfg alerting.Config) (alerting.Config, error) {
		cfg.URL, cfg.Enabled = secretval.New("https://ntfy.example.com/one"), true
		return cfg, nil
	}

	once := &contended{SettingsStore: st.Settings(), t: t, times: 1}
	if _, err := alerting.NewSettingsConfig(once, r.now).Update(context.Background(), set); err != nil {
		t.Fatalf("one conflict: %v", err)
	}
	rec, err := st.Settings().Get(context.Background())
	if err != nil || once.puts != 2 || rec.Alerting == nil || len(rec.WallLinks) != 1 {
		t.Fatalf("%d writes, %d wall links, %v", once.puts, len(rec.WallLinks), err)
	}

	always := &contended{SettingsStore: st.Settings(), t: t, times: 100}
	_, err = alerting.NewSettingsConfig(always, r.now).Update(context.Background(), func(cfg alerting.Config) (alerting.Config, error) {
		cfg.URL = secretval.New("https://ntfy.example.com/two")
		return cfg, nil
	})
	if !errors.Is(err, store.ErrConflict) || always.puts != 3 {
		t.Fatalf("after %d writes: %v", always.puts, err)
	}
	if !r.loaded().URL.Equal(secretval.New("https://ntfy.example.com/one")) {
		t.Fatal("a change that failed is stored")
	}
}

func TestActivatingTheChannelIsAFirstStart(t *testing.T) {
	r, _ := storedRig(t)
	r.setNode(health.StageDown)
	r.tick(20)
	r.wantRequests(0, "without a setting")

	r.configure(toAddress(r.address().Reveal()))
	if st := r.svc.StateInMemory(); !st.SetupPending || st.Baselined {
		t.Fatalf("setup pending %t, baselined %t", st.SetupPending, st.Baselined)
	}
	r.tick(30)
	doc := decoded(t, r.wantRequests(1, "one confirmation")[0])
	if doc.Kind != "test" || doc.Open != 1 {
		t.Fatalf("document %+v", doc)
	}

	// Switching off and on again is the same, also for what went wrong in
	// between.
	r.configure(switchedTo(false))
	r.addNode("m2", "worker-1", health.StageDown)
	r.tick(20)
	r.configure(switchedTo(true))
	r.tick(30)
	if doc := decoded(t, r.wantRequests(2, "switched on again")[1]); doc.Kind != "test" || doc.Open != 2 {
		t.Fatalf("document %+v", doc)
	}
}

func TestChangingTheAddressSendsOneSetupMessage(t *testing.T) {
	r := newRig(t)
	r.answerWith(status(http.StatusInternalServerError))
	r.firstDocument()

	next := newReceiver(t, nil)
	r.configure(toAddress(next.URL + "/new"))
	if st := r.svc.StateInMemory(); st.Pending != nil || !st.SetupPending || !st.Baselined {
		t.Fatalf("pending %+v, setup pending %t, baselined %t", st.Pending, st.SetupPending, st.Baselined)
	}
	r.tick(1)
	if got := next.requests(); len(got) != 1 || !bytes.Contains(got[0].body, []byte(`"kind":"test"`)) {
		t.Fatalf("the new address has %d requests", len(got))
	}
	r.tick(200)
	r.wantRequests(1, "the old address after the change")
	got := next.requests()
	// What the old address never took is told to the new one, once.
	if len(got) != 2 || !bytes.Contains(got[1].body, []byte(`"kind":"attention"`)) {
		t.Fatalf("the new address has %d requests", len(got))
	}
}

func TestASettingChangedWhileADocumentIsOnItsWay(t *testing.T) {
	r := newRig(t)
	next := newReceiver(t, nil)
	r.tick(1)
	r.setNode(health.StageDown)
	r.tick(10)
	r.answerWith(func(w http.ResponseWriter, _ *http.Request) {
		// While the document is on its way the card answers and the setting
		// can be changed: nothing waits for the other end.
		done := make(chan error, 1)
		go func() {
			_, err := r.svc.Configure(context.Background(), toAddress(next.URL+"/new"))
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(2 * time.Second):
			t.Error("saving waits for the receiver")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	r.tick(1)

	// The answer is about a document that no longer exists.
	st := r.svc.StateInMemory()
	if st.Entries[r.downEntry("m1")].Announced || st.LastDelivery != nil || !st.SetupPending {
		t.Fatalf("entry %+v, last delivery %+v", st.Entries[r.downEntry("m1")], st.LastDelivery)
	}
}

func TestTheTestMessageGoesOnlyToTheStoredURL(t *testing.T) {
	r, _ := storedRig(t)
	other := newReceiver(t, nil)
	r.configure(toAddress(r.address().Reveal()))

	res := r.test()
	if !res.OK || res.Class != "ok" || res.Status != http.StatusNoContent || !res.At.Equal(r.now()) {
		t.Fatalf("result %+v", res)
	}
	got := r.wantRequests(1, "one test message")[0]
	doc := decoded(t, got)
	if got.uri != "/hook?token="+tokenMark || doc.Kind != "test" || doc.Title != "holzkube-manager test message" ||
		!strings.HasPrefix(doc.DeliveryID, "d_") {
		t.Fatalf("%s %s", got.uri, got.body)
	}
	if len(other.requests()) != 0 {
		t.Fatal("a receiver nobody saved got something")
	}
}

func TestATestMessageLeavesTheConditionsAlone(t *testing.T) {
	r := newRig(t)
	r.answerWith(status(http.StatusInternalServerError))
	r.firstDocument()
	before := r.svc.StateInMemory()

	r.answerWith(nil)
	r.test()
	after := r.svc.StateInMemory()
	last := after.LastTest
	if last == nil || !last.OK || last.Attempts != 1 || !last.At.Equal(r.now()) {
		t.Fatalf("last test %+v", last)
	}
	// That and the wait before the next attempt, which a success ends.
	after.LastTest = before.LastTest
	if before.Pending == nil || after.Pending == nil || before.Pending.NextAttemptAt.IsZero() {
		t.Fatalf("no document was waiting: %+v, %+v", before.Pending, after.Pending)
	}
	after.Pending.NextAttemptAt = before.Pending.NextAttemptAt
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("a test message changed more than its own record and the wait:\n%s\n%s", asJSON(t, before), asJSON(t, after))
	}
	if st, _ := r.stored(); st.LastTest == nil {
		t.Fatal("the last test is not on disk")
	}
}

func TestASuccessfulTestClearsTheBackoff(t *testing.T) {
	r := newRig(t)
	r.answerWith(status(http.StatusBadRequest))
	r.firstDocument()
	r.tick(2)
	r.wantRequests(1, "given up")

	// A test that fails changes nothing about the wait.
	r.test()
	if st := r.svc.StateInMemory(); st.RetryNotBefore.IsZero() {
		t.Fatal("a failed test cleared the wait")
	}
	r.answerWith(nil)
	r.advance(alerting.TestMinGap)
	r.test()
	if st := r.svc.StateInMemory(); !st.RetryNotBefore.IsZero() || !st.LastDelivery.NextAttemptAt.IsZero() {
		t.Fatalf("retry not before %v, next attempt %v", st.RetryNotBefore, st.LastDelivery.NextAttemptAt)
	}
	r.tick(1)
	doc := decoded(t, r.wantRequests(4, "the open difference")[3])
	if doc.Kind != "attention" || len(doc.Events) != 1 {
		t.Fatalf("document %+v", doc)
	}
}

// The same while a document is still waiting for its next attempt: whoever
// repaired the receiver and tried it should not wait half an hour for what was
// held up.
func TestASuccessfulTestSendsTheDocumentThatWasWaiting(t *testing.T) {
	r := newRig(t)
	r.answerWith(status(http.StatusInternalServerError))
	r.firstDocument()
	r.tick(2) // the second attempt, after which the third is five minutes off
	held := decoded(t, r.wantRequests(2, "two failed attempts")[1])
	r.svc.Poked() // whatever the setting up of this test asked for

	// A test that fails changes nothing.
	r.test()
	if r.svc.Poked() {
		t.Error("a failed test asked for a pass")
	}
	r.tick(1)
	r.wantRequests(3, "still waiting after a failed test")

	r.answerWith(nil)
	r.advance(alerting.TestMinGap)
	r.test()
	if !r.svc.Poked() {
		t.Error("nothing asked for a pass, so the document waits for the next one")
	}
	r.tick(1)
	doc := decoded(t, r.wantRequests(5, "the pass after a successful test")[4])
	if doc.DeliveryID != held.DeliveryID {
		t.Errorf("delivery %s, want the one that was waiting, %s", doc.DeliveryID, held.DeliveryID)
	}
}

func TestTheTestMessageIsThrottled(t *testing.T) {
	r := newRig(t)
	r.test()
	r.advance(4 * time.Second)
	_, err := r.svc.SendTest(context.Background())
	var soon *alerting.TooSoonError
	if !errors.As(err, &soon) || soon.RetryAfter != 6*time.Second {
		t.Fatalf("err %v", err)
	}
	r.wantRequests(1, "two tests within ten seconds")
	r.advance(6 * time.Second)
	r.test()
	r.wantRequests(2, "ten seconds later")
}

func TestTheTestMessageNeedsAnAddressAndRefusesDryRun(t *testing.T) {
	none, _ := storedRig(t)
	if _, err := none.svc.SendTest(context.Background()); !errors.Is(err, alerting.ErrNotConfigured) {
		t.Fatalf("without an address: %v", err)
	}

	dry := newRig(t, func(r *rig) { r.dryRun = true })
	if _, err := dry.svc.SendTest(context.Background()); !errors.Is(err, alerting.ErrDryRun) {
		t.Fatalf("in a dry run: %v", err)
	}
	dry.wantRequests(0, "a dry run")

	paused := newRig(t)
	paused.configure(switchedTo(false))
	if res := paused.test(); !res.OK {
		t.Fatalf("a paused channel can be tried: %+v", res)
	}
}

func TestTheTestMessageIsOneAttemptWithoutRetry(t *testing.T) {
	r := newRig(t)
	r.answerWith(status(http.StatusInternalServerError))
	res := r.test()
	if res.OK || res.Class != "server-error" || res.Status != 500 {
		t.Fatalf("result %+v", res)
	}
	r.tick(100)
	r.wantRequests(1, "a failed test message")
	if st := r.svc.StateInMemory(); st.Pending != nil || st.LastDelivery != nil {
		t.Fatalf("pending %+v, last delivery %+v", st.Pending, st.LastDelivery)
	}

	// Somebody who gave up waiting says nothing about the other end.
	r.advance(time.Minute)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	before := r.svc.StateInMemory().LastTest
	if res, err := r.svc.SendTest(gone); err != nil || res.Class != "cancelled" {
		t.Fatalf("result %+v, %v", res, err)
	}
	if after := r.svc.StateInMemory().LastTest; !reflect.DeepEqual(before, after) {
		t.Fatalf("a cancelled test was recorded: %+v", after)
	}
}

// carries are the parts of the address of fullAddress that may not be shown.
var carries = []string{tokenMark, "user-marker", "pw-marker", "path-marker"}

const fullAddress = "https://user-marker:pw-marker@ntfy.example.com:8443/path-marker?token=" + tokenMark

func TestTheViewNeverCarriesTheURL(t *testing.T) {
	r := newRig(t)
	r.answerWith(status(http.StatusInternalServerError))
	r.firstDocument()
	r.answerWith(nil)
	r.test()
	// The saved address leaves this machine, so no pass is made after it.
	saved := r.configure(toAddress(fullAddress))
	for _, v := range []alerting.View{saved, r.view()} {
		said := asJSON(t, v) + fmt.Sprintf("%+v %+v", v, v.Target)
		for _, part := range carries {
			if strings.Contains(said, part) {
				t.Errorf("the view carries %q: %s", part, said)
			}
		}
		if strings.Contains(said, "/hook") {
			t.Errorf("the view carries the old path: %s", said)
		}
	}
}

func TestTheViewShowsOnlySchemeHostAndPort(t *testing.T) {
	r := newRig(t)
	v := r.configure(toAddress(fullAddress))
	want := alerting.TargetView{
		Display: "https://ntfy.example.com:8443", Scheme: "https", Host: "ntfy.example.com", Port: "8443",
	}
	if v.Target == nil || *v.Target != want {
		t.Fatalf("target %+v, want %+v", v.Target, want)
	}
}

func TestPlainHTTPToANonLoopbackHostIsFlagged(t *testing.T) {
	r := newRig(t)
	for address, want := range map[string]struct{ plain, loopback bool }{
		"http://ntfy.example.com/x":  {true, false},
		"http://localhost/x":         {true, true},
		"https://ntfy.example.com/x": {false, false},
	} {
		v := r.configure(toAddress(address))
		if v.Target == nil || v.Target.Plain != want.plain || v.Target.Loopback != want.loopback {
			t.Errorf("%s: target %+v", address, v.Target)
		}
	}
}

func TestTheViewStates(t *testing.T) {
	for _, tt := range []struct {
		state            string
		address, enabled bool
		dry              bool
	}{
		{"not-set-up", false, false, false},
		{"not-set-up", false, true, true},
		{"paused", true, false, false},
		{"paused", true, false, true},
		{"dry-run", true, true, true},
		{"on", true, true, false},
	} {
		r := newRig(t, func(r *rig) {
			r.dryRun = tt.dry
			r.memory.set(func(c *alerting.Config) {
				c.Enabled = tt.enabled
				if !tt.address {
					c.URL = secretval.Secret{}
				}
			})
		})
		v := r.view()
		if v.State != tt.state || v.Configured != tt.address || v.Enabled != tt.enabled || v.DryRun != tt.dry ||
			(v.Target != nil) != tt.address {
			t.Errorf("%+v: view %s", tt, asJSON(t, v))
		}
	}

	// A paused channel still shows what is open.
	r := newRig(t, func(r *rig) { r.memory.set(func(c *alerting.Config) { c.Enabled = false }) })
	r.setNode(health.StageDown)
	r.tick(11)
	v := r.view()
	if len(v.Open) != 1 || v.Open[0].Kind != alerting.KindNodeUnreachable || v.Open[0].Severity != "critical" ||
		v.Open[0].Sentence != downSentence || v.Open[0].Announced || v.Open[0].Since.IsZero() {
		t.Fatalf("open %s", asJSON(t, v.Open))
	}

	// And a document on its way is shown as one.
	on := newRig(t)
	on.answerWith(status(http.StatusInternalServerError))
	at := on.firstDocument()
	v = on.view()
	if d := v.Delivering; d == nil || !d.At.Equal(at) || d.Attempts != 1 || d.Class != "server-error" ||
		!d.NextAttemptAt.Equal(at.Add(time.Minute)) || v.LastDelivery != nil {
		t.Fatalf("view %s", asJSON(t, v))
	}
	for _, key := range []string{`"state":"on"`, `"delivering":{"at":`, `"next_attempt_at":`, `"last_delivery":null`,
		`"last_test":null`, `"dry_run":false`, `"open":[{"kind":"node-unreachable","severity":"critical"`} {
		if !strings.Contains(asJSON(t, v), key) {
			t.Errorf("the view lacks %s: %s", key, asJSON(t, v))
		}
	}
}

func TestTheViewListsAreNeverNull(t *testing.T) {
	r := newRig(t, func(r *rig) { r.memory.set(func(c *alerting.Config) { *c = alerting.Config{} }) })
	v := r.view()
	said := asJSON(t, v)
	for _, want := range []string{`"open":[]`, `"events":[]`, `"target":null`, `"delivering":null`, `"kinds":[{`} {
		if !strings.Contains(said, want) {
			t.Errorf("the view lacks %s: %s", want, said)
		}
	}
	if len(v.Kinds) != len(alerting.Kinds()) {
		t.Fatalf("%d kinds", len(v.Kinds))
	}
	for i, k := range alerting.Kinds() {
		if v.Kinds[i] != (alerting.KindView{Kind: k, Label: alerting.KindLabel(k), Enabled: true}) {
			t.Errorf("kind %d: %+v", i, v.Kinds[i])
		}
	}
}

func TestTheViewOrdersEventsNewestFirst(t *testing.T) {
	r := newRig(t)
	r.firstDocument()
	r.setNode(health.StageWatching)
	r.tick(5)
	v := r.view()
	var got []alerting.Transition
	for _, e := range v.Events {
		got = append(got, e.Transition)
		if e.ID == "" || e.At.IsZero() || e.Sentence == "" || e.Delivery == "" {
			t.Errorf("event %+v", e)
		}
	}
	want := []alerting.Transition{alerting.TransitionRecovered, alerting.TransitionAttention, alerting.TransitionBaseline}
	if !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
}

func TestChannelStat(t *testing.T) {
	r := newRig(t)
	s := r.svc.ChannelStat(r.now())
	if !s.Active || s.Failing || s.LastDeliveryAge >= 0 || len(s.Open) != len(alerting.Kinds()) {
		t.Fatalf("fresh: %+v", s)
	}

	r.firstDocument()
	r.advance(time.Minute)
	s = r.svc.ChannelStat(r.now())
	if s.Open[alerting.KindNodeUnreachable] != 1 || s.Open[alerting.KindHost] != 0 || s.LastDeliveryAge != time.Minute || s.Failing {
		t.Fatalf("after a delivery: %+v", s)
	}

	// A failure later does not forget when something last arrived.
	r.answerWith(status(http.StatusBadRequest))
	r.setCluster(func(c *inventory.ClusterView) { c.Backup = &model.BackupHealth{Enabled: true, Overdue: true} })
	r.tick(1)
	r.service()
	s = r.svc.ChannelStat(r.now())
	if !s.Failing || s.LastDeliveryAge != 90*time.Second {
		t.Fatalf("after a failure and a restart: %+v", s)
	}

	r.memory.set(func(c *alerting.Config) { c.Enabled = false })
	if r.svc.ChannelStat(r.now()).Active {
		t.Fatal("a channel that is off counts as on")
	}
}

func TestTheTokenAppearsNowhereButTheWireAndTheSettingsFile(t *testing.T) {
	r, _ := storedRig(t)
	saved := r.configure(toAddress(r.address().Reveal()))
	r.answerWith(status(http.StatusInternalServerError))
	r.tick(1)
	r.setNode(health.StageDown)
	r.tick(14)
	r.answerWith(nil)
	r.tick(20)
	res := r.test()
	if got := r.requests(); len(got) < 3 || got[0].uri != "/hook?token="+tokenMark {
		t.Fatalf("the token did not reach the receiver: %d requests", len(got))
	}

	for name, said := range map[string]string{
		"the log":     r.log.String(),
		"the view":    asJSON(t, saved) + asJSON(t, r.view()),
		"the result":  asJSON(t, res) + fmt.Sprintf("%+v", res),
		"the state":   asJSON(t, r.svc.StateInMemory()),
		"the setting": fmt.Sprintf("%v %+v %#v", r.loaded(), r.loaded(), r.loaded()),
	} {
		if strings.Contains(said, "SECRETTOKEN") {
			t.Errorf("%s carries the token: %s", name, said)
		}
	}

	var holding []string
	err := filepath.WalkDir(r.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if bytes.Contains(raw, []byte("SECRETTOKEN")) {
			name, _ := filepath.Rel(r.dir, path)
			holding = append(holding, name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(holding, []string{"settings.json"}) {
		t.Errorf("the token is in %v, want settings.json alone", holding)
	}
}

// A dry run sends nothing, so it is not a channel that is on, whatever the
// setting says.
func TestChannelStatIsNotActiveInADryRun(t *testing.T) {
	r := newRig(t, func(r *rig) { r.dryRun = true })
	if r.svc.ChannelStat(r.now()).Active {
		t.Error("a dry run reports an active channel")
	}
}
