// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

// The alerting routes through the real chain: router, store, audit log, and a
// receiver that is a real HTTP server on this machine.
//
// The webhook address carries a token, so most of what is asserted here is
// where that token is NOT: in no answer, no log line, no record of the archive
// and no file but the one that has to hold it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/audit"
	"github.com/holzcloud/holzkube-manager/internal/health"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store"
	"github.com/holzcloud/holzkube-manager/internal/store/fsstore"
)

// alertMark is the token in every address these tests send.
const alertMark = "SECRETTOKEN-3f9c0a6e51b24f08"

const (
	alertingPath     = "/api/v1/alerting"
	alertingTestPath = "/api/v1/alerting/test"
)

type receivedDocument struct {
	uri  string
	body []byte
}

// webhook is a receiver that remembers what it was sent and answers 204.
type webhook struct {
	*httptest.Server

	mu  sync.Mutex
	got []receivedDocument
}

func newWebhook(t *testing.T) *webhook {
	t.Helper()
	h := &webhook{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.got = append(h.got, receivedDocument{uri: r.RequestURI, body: body})
		h.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *webhook) requests() []receivedDocument {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.got)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type onlyThisMachine struct{ next http.RoundTripper }

// RoundTrip refuses everything that would leave this machine, so that a mistake
// in a test, or a fault put into the code on purpose, reaches nobody.
func (o onlyThisMachine) RoundTrip(r *http.Request) (*http.Response, error) {
	if h := r.URL.Hostname(); h != "127.0.0.1" && h != "::1" {
		return nil, errors.New("this test sends nothing off the machine")
	}
	return o.next.RoundTrip(r)
}

type alertingHarness struct {
	*harness

	// stored is the receiver whose address gets saved; foreign is one nobody
	// ever saves.
	stored, foreign *webhook

	// log is what the HTTP layer and the service logged.
	log *syncBuffer

	// answers is every response body and header this test was given.
	answers bytes.Buffer

	// contended makes every write of the settings lose against another writer.
	contended atomic.Bool
}

// contendedSettings is the settings store while something else keeps writing.
type contendedSettings struct {
	store.SettingsStore
	on *atomic.Bool
}

func (c contendedSettings) Put(ctx context.Context, rec model.Settings) (model.Settings, error) {
	if c.on.Load() {
		return model.Settings{}, store.ErrConflict
	}
	return c.SettingsStore.Put(ctx, rec)
}

// newAlertingHarness is the real service over the harness's store and data
// directory, with one cluster of one node to read, signed in as an admin whose
// sudo window is closed.
func newAlertingHarness(t *testing.T, dryRun bool) *alertingHarness {
	t.Helper()

	a := &alertingHarness{stored: newWebhook(t), foreign: newWebhook(t), log: &syncBuffer{}}
	a.harness = newHarness(t, withLogTo(a.log), withAlerting(func(h *harness) *alerting.Service {
		sender := alerting.NewSender()
		sender.Client.Transport = onlyThisMachine{next: http.DefaultTransport}
		return alerting.New(alerting.Deps{
			Machines: func(context.Context) ([]inventory.MachineView, error) {
				return []inventory.MachineView{{ID: "m1", Cluster: "c1", Stage: health.StageWatching}}, nil
			},
			Clusters: func(context.Context) ([]inventory.ClusterView, error) {
				return []inventory.ClusterView{{
					ID: "c1", Name: "homelab",
					CertificateUrgency: inventory.UrgencyNone, ClientCertDaysLeft: 300,
				}}, nil
			},
			Records: func(context.Context) (alerting.Records, error) {
				return alerting.Records{
					Machines: []model.Machine{{ID: "m1", Cluster: "c1", Hostname: "cp-1"}},
					Clusters: []model.Cluster{{ID: "c1", Name: "homelab"}},
				}, nil
			},
			Jobs: func(context.Context) ([]model.Job, error) { return nil, nil },
			Config: alerting.NewSettingsConfig(
				contendedSettings{SettingsStore: h.store.Settings(), on: &a.contended}, time.Now),
			StatePath: alerting.StatePath(h.dataDir),
			Read:      fsstore.ReadFile,
			Write:     fsstore.WriteFileAtomic,
			Sender:    sender,
			DryRun:    dryRun,
			Log:       slog.New(slog.NewTextHandler(a.log, nil)),
		})
	}))
	a.setupAndLogin(t)
	return a
}

// address is the stored receiver's, token and all.
func (a *alertingHarness) address() string { return a.stored.URL + "/hook?token=" + alertMark }

func (a *alertingHarness) call(t *testing.T, method, path string, body any) (*http.Response, []byte) {
	t.Helper()
	resp, raw := a.do(t, method, path, body)
	a.answers.Write(raw)
	for k, v := range resp.Header {
		a.answers.WriteString(k + ": " + strings.Join(v, ",") + "\n")
	}
	return resp, raw
}

func (a *alertingHarness) view(t *testing.T) (alerting.View, []byte) {
	t.Helper()
	resp, raw := a.call(t, http.MethodGet, alertingPath, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reading the view: %d (%s)", resp.StatusCode, raw)
	}
	var v alerting.View
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode the view: %v (%s)", err, raw)
	}
	return v, raw
}

// configure saves a change with the window open and wants it taken.
func (a *alertingHarness) configure(t *testing.T, body any) alerting.View {
	t.Helper()
	a.openSudo(t)
	resp, raw := a.call(t, http.MethodPut, alertingPath, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("saving %v: %d (%s)", body, resp.StatusCode, raw)
	}
	var v alerting.View
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode the view: %v (%s)", err, raw)
	}
	return v
}

// filesHolding are the files under the data directory that contain s.
func (a *alertingHarness) filesHolding(t *testing.T, s string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(a.dataDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(raw, []byte(s)) {
			rel, _ := filepath.Rel(a.dataDir, path)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the data directory: %v", err)
	}
	return out
}

func TestTracerAnAdminSetsTheAddressAndSendsATestMessage(t *testing.T) {
	a := newAlertingHarness(t, false)

	v, raw := a.view(t)
	if v.State != "not-set-up" || v.Configured || v.Target != nil || len(v.Kinds) != 8 {
		t.Fatalf("before anything: %s", raw)
	}
	for _, want := range []string{`"target":null`, `"open":[]`, `"events":[]`} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Errorf("before anything, no %s in %s", want, raw)
		}
	}

	checkOn := func(v alerting.View, when string) {
		t.Helper()
		if !v.Configured || !v.Enabled || v.State != "on" || v.Target == nil {
			t.Fatalf("%s: state %q configured %v enabled %v target %+v", when, v.State, v.Configured, v.Enabled, v.Target)
		}
		if v.Target.Display != a.stored.URL || !v.Target.Plain || !v.Target.Loopback {
			t.Errorf("%s: target %+v, want %s, plain and loopback", when, *v.Target, a.stored.URL)
		}
	}
	checkOn(a.configure(t, map[string]any{"url": a.address()}), "the answer to the save")
	v, _ = a.view(t)
	checkOn(v, "read again")

	resp, raw := a.call(t, http.MethodPost, alertingTestPath, map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the test message: %d (%s)", resp.StatusCode, raw)
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("decode: %v (%s)", err, raw)
	}
	at, _ := result["at"].(string)
	if result["ok"] != true || result["class"] != "ok" || result["status"] != float64(204) || at == "" || len(result) != 4 {
		t.Errorf("the test result is %s", raw)
	}

	got := a.stored.requests()
	if len(got) != 1 {
		t.Fatalf("the stored receiver has %d requests, want 1", len(got))
	}
	if got[0].uri != "/hook?token="+alertMark {
		t.Errorf("the receiver was asked for %q, want the stored path and query", got[0].uri)
	}
	var doc alerting.Document
	if err := json.Unmarshal(got[0].body, &doc); err != nil || doc.Version != 1 || doc.Kind != "test" {
		t.Errorf("the body is no test document: %v: %s", err, got[0].body)
	}
	if n := len(a.foreign.requests()); n != 0 {
		t.Errorf("a receiver nobody saved has %d requests", n)
	}

	if files := a.filesHolding(t, alertMark); !slices.Equal(files, []string{"settings.json"}) {
		t.Errorf("the token is in %q, want settings.json alone", files)
	}
	if strings.Contains(a.answers.String(), alertMark) {
		t.Errorf("an answer carries the token: %s", a.answers.String())
	}
	if strings.Contains(a.log.String(), alertMark) {
		t.Errorf("a log line carries the token: %s", a.log.String())
	}
}

func TestConfigureNeedsAdminAndSudo(t *testing.T) {
	a := newAlertingHarness(t, false)
	a.openSudo(t)
	for _, role := range []model.UserRole{model.RoleOperator, model.RoleReader} {
		resp, raw := a.call(t, http.MethodPost, "/api/v1/users", map[string]string{
			"username": string(role) + "-account", "password": newAccountPass, "role": string(role),
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("creating the %s account: %d (%s)", role, resp.StatusCode, raw)
		}
	}
	body := map[string]any{"url": a.address()}

	for _, role := range []model.UserRole{model.RoleOperator, model.RoleReader} {
		c := a.asUser(t, string(role)+"-account", newAccountPass)
		for _, call := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, alertingPath, nil},
			{http.MethodPut, alertingPath, body},
			{http.MethodPost, alertingTestPath, map[string]any{}},
		} {
			got, raw := c.status(t, call.method, call.path, call.body)
			if got != http.StatusForbidden || problemCode(raw) != "forbidden.role" {
				t.Errorf("a %s on %s %s: %d (%s), want 403 forbidden.role", role, call.method, call.path, got, raw)
			}
		}
	}

	// A second browser of the same admin, whose window was never opened.
	admin := a.asUser(t, testUser, testPass)
	if got, raw := admin.status(t, http.MethodPut, alertingPath, body); got != http.StatusPreconditionRequired {
		t.Errorf("a save without the window: %d (%s), want 428", got, raw)
	}
	if v, _ := a.view(t); v.Configured {
		t.Error("a refused save stored an address")
	}
	// The test message changes nothing and goes only where an admin already
	// pointed it, so it asks for no password.
	if got, raw := admin.status(t, http.MethodPost, alertingTestPath, map[string]any{}); got != http.StatusConflict {
		t.Errorf("the test message without the window: %d (%s), want it to reach the service (409)", got, raw)
	}
	a.configure(t, body)
}

func TestARejectedURLIsNotEchoed(t *testing.T) {
	a := newAlertingHarness(t, false)
	a.configure(t, map[string]any{"url": a.address()})
	a.openSudo(t)

	refuse := func(name string, body map[string]any, field string) problemBody {
		t.Helper()
		resp, raw := a.call(t, http.MethodPut, alertingPath, body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: %d (%s), want 400", name, resp.StatusCode, raw)
		}
		p := decodeProblem(t, resp, raw)
		if len(p.Errors) != 1 || p.Errors[0].Field != field || p.Errors[0].Reason == "" {
			t.Errorf("%s: errors %+v, want one for %q with a reason", name, p.Errors, field)
		}
		if bytes.Contains(raw, []byte(alertMark)) {
			t.Errorf("%s: the answer repeats the address: %s", name, raw)
		}
		return p
	}

	for name, address := range map[string]string{
		"another scheme": "ftp://ntfy.example.com/" + alertMark,
		"no host":        "https:///" + alertMark,
		"a space":        "https://ntfy.example.com/ " + alertMark,
		"too long":       "https://ntfy.example.com/" + alertMark + strings.Repeat("a", 3000),
		"no URL":         "https://ntfy.example.com/%zz" + alertMark,
	} {
		refuse(name, map[string]any{"url": address}, "url")
	}

	p := refuse("the placeholder", map[string]any{"url": "<redacted>"}, "url")
	for _, want := range []string{"placeholder", "Leave the field out"} {
		if !strings.Contains(p.Detail, want) {
			t.Errorf("the placeholder: detail %q does not say %q", p.Detail, want)
		}
	}
	refuse("a number", map[string]any{"url": 5}, "url")
	refuse("a list", map[string]any{"url": []string{alertMark}}, "url")
	refuse("an unknown kind", map[string]any{"disabled_kinds": []string{"moon-phase"}}, "disabled_kinds")

	// None of it changed anything.
	v, _ := a.view(t)
	if !v.Configured || v.Target == nil || v.Target.Display != a.stored.URL {
		t.Errorf("a refused change moved the setting: %+v", v)
	}
	for _, k := range v.Kinds {
		if !k.Enabled {
			t.Errorf("a refused change switched %s off", k.Kind)
		}
	}
	if strings.Contains(a.log.String(), alertMark) {
		t.Errorf("a log line carries the token: %s", a.log.String())
	}
}

func TestAnOmittedURLKeepsTheOldOne(t *testing.T) {
	a := newAlertingHarness(t, false)
	a.configure(t, map[string]any{"url": a.address()})

	v := a.configure(t, map[string]any{"enabled": false})
	if v.State != "paused" || !v.Configured {
		t.Errorf("switched off: state %q configured %v", v.State, v.Configured)
	}
	v = a.configure(t, map[string]any{"disabled_kinds": []string{"config-drift"}})
	if !v.Configured || v.Target == nil || v.Target.Display != a.stored.URL {
		t.Errorf("switching a kind off lost the address: %+v", v)
	}
	for _, k := range v.Kinds {
		if k.Enabled == (k.Kind == alerting.KindConfigDrift) {
			t.Errorf("after switching config-drift off, %s is enabled=%v", k.Kind, k.Enabled)
		}
	}
	// null is how a client that sends every field says "leave it".
	if v = a.configure(t, map[string]any{"url": nil, "enabled": true}); !v.Configured || v.State != "on" {
		t.Errorf("a null url: state %q configured %v", v.State, v.Configured)
	}
	if v = a.configure(t, map[string]any{"url": ""}); v.State != "not-set-up" || v.Configured || v.Target != nil {
		t.Errorf("an empty url did not remove the address: %+v", v)
	}
	if files := a.filesHolding(t, alertMark); len(files) != 0 {
		t.Errorf("the removed token is still in %q", files)
	}
}

func TestTheTestMessageIgnoresAnyURLInTheRequest(t *testing.T) {
	a := newAlertingHarness(t, false)
	a.configure(t, map[string]any{"url": a.address()})

	resp, raw := a.call(t, http.MethodPost, alertingTestPath, map[string]any{"url": a.foreign.URL + "/x"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%d (%s)", resp.StatusCode, raw)
	}
	if n := len(a.foreign.requests()); n != 0 {
		t.Errorf("the address in the request was posted to %d times: the button is a way into the LAN", n)
	}
	if n := len(a.stored.requests()); n != 1 {
		t.Errorf("the stored receiver has %d requests, want 1", n)
	}
}

func TestTheTestMessageNeedsAnAddress(t *testing.T) {
	a := newAlertingHarness(t, false)
	resp, raw := a.call(t, http.MethodPost, alertingTestPath, map[string]any{})
	if resp.StatusCode != http.StatusConflict || problemCode(raw) != "conflict.alerting-not-configured" {
		t.Errorf("%d (%s), want 409 conflict.alerting-not-configured", resp.StatusCode, raw)
	}
}

func TestTheTestMessageIsThrottled(t *testing.T) {
	a := newAlertingHarness(t, false)
	a.configure(t, map[string]any{"url": a.address()})

	if resp, raw := a.call(t, http.MethodPost, alertingTestPath, map[string]any{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("the first: %d (%s)", resp.StatusCode, raw)
	}
	resp, raw := a.call(t, http.MethodPost, alertingTestPath, map[string]any{})
	if resp.StatusCode != http.StatusTooManyRequests || problemCode(raw) != "ratelimit.delayed" {
		t.Fatalf("the second: %d (%s), want 429 ratelimit.delayed", resp.StatusCode, raw)
	}
	if s := resp.Header.Get("Retry-After"); s == "" || s == "0" {
		t.Errorf("Retry-After is %q", s)
	}
	if n := len(a.stored.requests()); n != 1 {
		t.Errorf("the receiver has %d requests, want 1", n)
	}
}

func TestDryRunRefusesTheTest(t *testing.T) {
	a := newAlertingHarness(t, true)
	// The setting is the operator's own act and is stored in a dry run too.
	if v := a.configure(t, map[string]any{"url": a.address()}); v.State != "dry-run" || !v.DryRun {
		t.Errorf("state %q dry_run %v", v.State, v.DryRun)
	}
	resp, raw := a.call(t, http.MethodPost, alertingTestPath, map[string]any{})
	if resp.StatusCode != http.StatusForbidden || problemCode(raw) != "forbidden.dry-run" {
		t.Errorf("%d (%s), want 403 forbidden.dry-run", resp.StatusCode, raw)
	}
	if n := len(a.stored.requests()); n != 0 {
		t.Errorf("a dry run sent %d requests", n)
	}
}

func TestAnInstanceWithoutTheServiceAnswers502(t *testing.T) {
	h := newHarness(t)
	h.setupAndLogin(t)
	h.openSudo(t)
	for _, call := range []struct{ method, path string }{
		{http.MethodGet, alertingPath},
		{http.MethodPut, alertingPath},
		{http.MethodPost, alertingTestPath},
	} {
		resp, raw := h.do(t, call.method, call.path, map[string]any{})
		if resp.StatusCode != http.StatusBadGateway || problemCode(raw) != "upstream.alerting-unavailable" {
			t.Errorf("%s %s: %d (%s), want 502 upstream.alerting-unavailable", call.method, call.path, resp.StatusCode, raw)
		}
	}
}

func TestASaveThatKeepsConflictingAnswers409(t *testing.T) {
	a := newAlertingHarness(t, false)
	a.openSudo(t)
	a.contended.Store(true)

	resp, raw := a.call(t, http.MethodPut, alertingPath, map[string]any{"url": a.address()})
	if resp.StatusCode != http.StatusConflict || problemCode(raw) != "store.conflict" {
		t.Fatalf("%d (%s), want 409 store.conflict", resp.StatusCode, raw)
	}
	if p := decodeProblem(t, resp, raw); !strings.Contains(p.Detail, "nothing was saved") {
		t.Errorf("the detail does not say what became of the change: %q", p.Detail)
	}
	if v, _ := a.view(t); v.Configured {
		t.Error("an address was stored after all")
	}
}

// records are the archive's records of one action, intents and outcomes.
func (a *alertingHarness) records(t *testing.T, action string) (attempts, all []audit.Record) {
	t.Helper()
	page, err := a.logger.Query(context.Background(), audit.Filter{Action: action})
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	for _, rec := range page.Items {
		if rec.Outcome == audit.OutcomeAttempt {
			attempts = append(attempts, rec)
		}
	}
	return attempts, page.Items
}

func TestTheAuditRecordNeverHoldsTheURL(t *testing.T) {
	a := newAlertingHarness(t, false)
	a.configure(t, map[string]any{"url": a.address(), "enabled": true, "disabled_kinds": []string{"config-drift"}})

	attempts, _ := a.records(t, "alerting.configure")
	if len(attempts) != 1 {
		t.Fatalf("%d intents of alerting.configure, want 1", len(attempts))
	}
	params := attempts[0].Params
	if params["url"] != audit.RedactedMarker {
		t.Errorf("params.url is %v, want %s", params["url"], audit.RedactedMarker)
	}
	if params["enabled"] != true {
		t.Errorf("params.enabled is %v, want true", params["enabled"])
	}
	if !reflect.DeepEqual(params["disabled_kinds"], []any{"config-drift"}) {
		t.Errorf("params.disabled_kinds is %#v, want the kinds in clear", params["disabled_kinds"])
	}

	// A refused save is on the record too, and so is how it ended.
	a.openSudo(t)
	if resp, raw := a.call(t, http.MethodPut, alertingPath,
		map[string]any{"url": "ftp://ntfy.example.com/" + alertMark}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("the refused save: %d (%s)", resp.StatusCode, raw)
	}
	if resp, raw := a.call(t, http.MethodPost, alertingTestPath,
		map[string]any{"url": a.foreign.URL + "/" + alertMark}); resp.StatusCode != http.StatusOK {
		t.Fatalf("the test message: %d (%s)", resp.StatusCode, raw)
	}

	attempts, all := a.records(t, "alerting.configure")
	if len(attempts) != 2 || len(all) != 4 {
		t.Errorf("alerting.configure: %d intents of %d records, want 2 of 4", len(attempts), len(all))
	}
	tests, testRecords := a.records(t, "alerting.test")
	if len(tests) != 1 {
		t.Fatalf("%d intents of alerting.test, want 1", len(tests))
	}
	// Nothing is permitted for it: what was sent along is a marker.
	for key, value := range tests[0].Params {
		if key != "request_id" && value != audit.RedactedMarker {
			t.Errorf("alerting.test kept %s = %v", key, value)
		}
	}
	for _, rec := range append(all, testRecords...) {
		encoded, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if bytes.Contains(encoded, []byte(alertMark)) {
			t.Errorf("the archive holds the token: %s", encoded)
		}
	}
	for _, f := range a.filesHolding(t, alertMark) {
		if f != "settings.json" {
			t.Errorf("the token is in %s", f)
		}
	}
	if strings.Contains(a.log.String(), alertMark) {
		t.Errorf("a log line carries the token: %s", a.log.String())
	}
}

// A client that puts the address into the wrong field is refused, and the
// intent of that refused request is in the archive for good: the address must
// not be in it.
func TestAnAddressInTheWrongFieldIsNotArchived(t *testing.T) {
	a := newAlertingHarness(t, false)
	a.openSudo(t)
	address := a.address()

	bodies := []map[string]any{
		{"enabled": address},
		{"disabled_kinds": address},
		{"enabled": map[string]any{"url": address}},
		{"enabled": []string{address}},
		{"disabled_kinds": []any{map[string]any{"url": address}}},
		{"disabled_kinds": map[string]any{"url": address}},
	}
	for _, body := range bodies {
		if resp, raw := a.call(t, http.MethodPut, alertingPath, body); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%v: %d (%s), want 400", body, resp.StatusCode, raw)
		}
	}

	attempts, all := a.records(t, "alerting.configure")
	if len(attempts) != len(bodies) {
		t.Fatalf("%d intents of alerting.configure, want %d", len(attempts), len(bodies))
	}
	for _, rec := range attempts {
		for key, value := range rec.Params {
			if key != "request_id" && value != audit.RedactedMarker {
				t.Errorf("%s was recorded as %#v, want %s", key, value, audit.RedactedMarker)
			}
		}
	}
	for _, rec := range all {
		encoded, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if bytes.Contains(encoded, []byte(alertMark)) {
			t.Errorf("the archive holds the token: %s", encoded)
		}
	}
	for _, f := range a.filesHolding(t, alertMark) {
		t.Errorf("the token is in %s", f)
	}
	if strings.Contains(a.log.String(), alertMark) {
		t.Errorf("a log line carries the token: %s", a.log.String())
	}
}
