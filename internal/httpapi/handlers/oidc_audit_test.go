// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers

// The callback is a GET, which the audit middleware does not record, so a
// sign-in and a re-authentication through the provider have to write their own
// records, as the password ones are written.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/audit"
	"github.com/holzcloud/holzkube-manager/internal/auth/oidc"
	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

// outcomesOf answers "actor outcome error" for each record of an action that
// is not an intent, oldest first, and fails on a record that names a subject.
func outcomesOf(t *testing.T, d httpapi.Deps, action string) []string {
	t.Helper()
	page, err := d.Audit.Query(context.Background(), audit.Filter{Action: action})
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	var out []string
	attempts := 0
	for _, rec := range page.Items {
		if strings.Contains(string(mustJSON(t, rec)), "subject-") {
			t.Errorf("a record names the subject: %s", mustJSON(t, rec))
		}
		if rec.Outcome == audit.OutcomeAttempt {
			attempts++
			continue
		}
		cause, _ := rec.Params["error"].(string)
		out = append(out, strings.TrimSpace(rec.Actor+" "+rec.Outcome+" "+cause))
	}
	if attempts != len(out) {
		t.Errorf("%s: %d intents for %d outcomes", action, attempts, len(out))
	}
	slices.Reverse(out)
	return out
}

func linkedPerson(t *testing.T, ssoOnly bool) httpapi.Deps {
	t.Helper()
	d, st := callbackDeps(t, ssoOnly)
	if _, err := st.Users().Put(context.Background(), model.User{
		ID: "u-person", Username: "somebody", Role: model.RoleAdmin, Kind: model.KindPerson,
		PasswordHash: plantedHash, Issuer: rulesIssuer, Subject: "subject-0f3a9c", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("put person: %v", err)
	}
	return d
}

// inSession runs fn behind the session middleware with the cookies given.
func inSession(d httpapi.Deps, target string, cookies []*http.Cookie, fn http.HandlerFunc) []*http.Cookie {
	req := httptest.NewRequest(http.MethodGet, "https://192.168.1.10:8443"+target, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	d.Auth.Sessions().LoadAndSave(fn).ServeHTTP(rec, req)
	return rec.Result().Cookies()
}

func TestASignInThroughTheProviderIsInTheAuditArchive(t *testing.T) {
	t.Parallel()
	d := linkedPerson(t, true)

	completeLoginAs(t, d, "subject-0f3a9c")
	completeLoginAs(t, d, "subject-7d21e4")

	want := []string{"somebody success", "anonymous error bind-host"}
	if got := outcomesOf(t, d, "auth.oidc.login"); !slices.Equal(got, want) {
		t.Errorf("records = %q, want %q", got, want)
	}
}

func TestACallbackRefusedAfterAFlowStartedIsInTheAuditArchive(t *testing.T) {
	t.Parallel()
	d := linkedPerson(t, false)

	started := inSession(d, "/", nil, func(_ http.ResponseWriter, r *http.Request) {
		sm := d.Auth.Sessions()
		sm.Put(r.Context(), sessionKeyState, "the-state")
		sm.Put(r.Context(), sessionKeyVerifier, "the-verifier")
	})
	inSession(d, "/api/v1/auth/oidc/callback?state=another&code=c", started,
		func(w http.ResponseWriter, r *http.Request) { oidcCallback(d, w, r) })
	// No flow at all is not a sign-in anybody started.
	inSession(d, "/api/v1/auth/oidc/callback?state=another&code=c", nil,
		func(w http.ResponseWriter, r *http.Request) { oidcCallback(d, w, r) })

	want := []string{"anonymous error state-mismatch"}
	if got := outcomesOf(t, d, "auth.oidc.login"); !slices.Equal(got, want) {
		t.Errorf("records = %q, want %q", got, want)
	}
}

func TestAReAuthenticationThroughTheProviderIsInTheAuditArchive(t *testing.T) {
	t.Parallel()
	d := linkedPerson(t, false)
	_, cookies := completeLoginAs(t, d, "subject-0f3a9c")

	for _, identity := range []oidc.Identity{
		{Subject: "subject-7d21e4", AuthTime: time.Now()},
		{Subject: "subject-0f3a9c", AuthTime: time.Now()},
	} {
		inSession(d, "/api/v1/auth/oidc/callback", cookies,
			func(w http.ResponseWriter, r *http.Request) { completeSudo(d, w, r, identity) })
	}

	want := []string{"somebody error oidc.other-identity", "somebody success"}
	if got := outcomesOf(t, d, "auth.oidc.sudo"); !slices.Equal(got, want) {
		t.Errorf("records = %q, want %q", got, want)
	}
}
