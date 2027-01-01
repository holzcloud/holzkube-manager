// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers

import (
	"context"
	"errors"
	"net/http"

	"github.com/holzcloud/holzkube-manager/internal/audit"
	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/httpapi/middleware"
)

// The records of a sign-in and of a re-authentication through the provider.
// Both happen in the callback, a GET, which the audit middleware does not
// record, so the callback writes them itself: who, from where, which provider
// and how it ended. Never the subject.
const (
	actionProviderLogin = "auth.oidc.login"
	actionProviderSudo  = "auth.oidc.sudo"
)

func providerAction(sudo bool) string {
	if sudo {
		return actionProviderSudo
	}
	return actionProviderLogin
}

// recordProviderAttempt writes the intent. actor is "" when nobody is known.
func recordProviderAttempt(d httpapi.Deps, r *http.Request, action, actor string) (uint64, error) {
	if d.Audit == nil {
		return 0, errors.New("the audit log is not configured")
	}
	params := audit.Params(action, map[string]any{"provider": providerHost(d.OIDC.Issuer())})
	params[middleware.RequestIDParam] = middleware.RequestIDFromContext(r.Context())
	session := ""
	if actor == "" {
		actor = "anonymous"
	} else if action == actionProviderSudo {
		// A sign-in has no session to name: the one the request carries is
		// about to be rotated.
		session = d.Auth.SessionID(r.Context())
	}
	return d.Audit.Attempt(r.Context(), audit.Record{
		Actor:   actor,
		Session: session,
		SrcIP:   middleware.ClientIP(r),
		Action:  action,
		Params:  params,
	})
}

// recordProviderOutcome closes a record: a success for an empty code.
func recordProviderOutcome(ctx context.Context, d httpapi.Deps, seq uint64, code string) {
	outcome, cause := audit.OutcomeSuccess, error(nil)
	if code != "" {
		outcome, cause = audit.OutcomeError, errors.New(code)
	}
	if err := d.Audit.Outcome(ctx, seq, outcome, cause); err != nil {
		d.Logger.ErrorContext(ctx, "the outcome of a sign-in through the provider could not be recorded", "error", err)
	}
}

// recordProviderRefusal records a refusal. It is refused either way, so a
// failure to record it is logged and changes nothing.
func recordProviderRefusal(d httpapi.Deps, r *http.Request, action, actor, code string) {
	seq, err := recordProviderAttempt(d, r, action, actor)
	if err != nil {
		d.Logger.ErrorContext(r.Context(), "a refused sign-in through the provider could not be recorded", "error", err)
		return
	}
	recordProviderOutcome(r.Context(), d, seq, code)
}

// signedInName is the account the request is signed in as, or "".
func signedInName(d httpapi.Deps, r *http.Request) string {
	u, ok := d.Auth.CurrentUser(r.Context())
	if !ok {
		return ""
	}
	return u.Username
}
