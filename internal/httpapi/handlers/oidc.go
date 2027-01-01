// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/audit"
	"github.com/holzcloud/holzkube-manager/internal/auth"
	"github.com/holzcloud/holzkube-manager/internal/auth/oidc"
	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/httpapi/middleware"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store"
)

// Session keys for the in-flight authorisation request. They live in the
// server-side session rather than in a cookie or a signed parameter: state,
// nonce and the PKCE verifier are only worth anything if the browser carrying
// them cannot read or choose them.
const (
	sessionKeyState    = "oidc.state"
	sessionKeyNonce    = "oidc.nonce"
	sessionKeyVerifier = "oidc.verifier"
	sessionKeyRedirect = "oidc.redirect"
	sessionKeySudoFlow = "oidc.sudo"
	// gosec G101 flags this because the name contains "token" and the value is
	// a literal. It is a session *key* -- the name under which the token is
	// stored -- and not the token itself, which only ever arrives from the
	// provider at runtime. Renaming it to something without the word would hide
	// the finding by making the constant worse.
	//
	// Whether the session came in through the provider, and through which
	// identity, is the auth package's to keep (StartProviderSession): it is
	// what decides whether the session is still signed in.
	sessionKeyIDToken = "oidc.id_token" //nolint:gosec // a session key name, not a credential
)

// afterAuth is where the browser lands once the flow completes.
//
// It is a constant, and deliberately not a parameter the caller may supply. A
// return-to parameter on an authentication callback is the standard open
// redirect: the link that carries an operator through a real login and drops
// them on somebody else's page afterwards is indistinguishable, to them, from
// the product working.
const afterAuth = "/"

// OIDCRoutes serves the browser redirects of the authorization code flow.
//
// They are GET routes that answer with 302 rather than JSON, because every step
// is a navigation the browser performs. The CSRF link in the per-route chain
// covers mutating methods only, which is correct here: the callback's defence
// is the state parameter it compares against the session, and that is stronger
// than a token check because it also proves the flow started on this server.
func OIDCRoutes(d httpapi.Deps) []httpapi.Route {
	if d.OIDC == nil {
		// No provider configured: the routes do not exist rather than existing
		// and answering 404. A route table that mirrors the configuration is
		// one an operator can read to find out what this instance accepts.
		return nil
	}

	return []httpapi.Route{
		{
			Method:          http.MethodGet,
			Pattern:         "/api/v1/auth/oidc/start",
			RequiresSession: false,
			Action:          "auth.oidc.start",
			Handler:         handler(func(w http.ResponseWriter, r *http.Request) { oidcStart(d, w, r, false) }),
		},
		{
			Method:  http.MethodGet,
			Pattern: "/api/v1/auth/oidc/sudo",

			// Not destructive, for the same reason POST /auth/sudo is not:
			// gating re-authentication behind an open window would be a lock
			// whose key is inside it.
			Destructive:     false,
			RequiresSession: true,
			MinRole:         model.RoleReader,
			Action:          "auth.oidc.sudo",
			Handler:         handler(func(w http.ResponseWriter, r *http.Request) { oidcStart(d, w, r, true) }),
		},
		{
			Method:          http.MethodGet,
			Pattern:         "/api/v1/auth/oidc/callback",
			RequiresSession: false,
			Action:          "auth.oidc.callback",
			Handler:         handler(func(w http.ResponseWriter, r *http.Request) { oidcCallback(d, w, r) }),
		},
		{
			Method:          http.MethodPost,
			Pattern:         "/api/v1/auth/oidc/logout",
			RequiresSession: true,
			MinRole:         model.RoleReader,
			Action:          "auth.oidc.logout",
			Handler:         handler(func(w http.ResponseWriter, r *http.Request) { oidcLogout(d, w, r) }),
		},
	}
}

// redirectURI is the callback address as the browser will reach it.
//
// It is derived from the request rather than configured because one instance
// answers on more than one name -- a LAN address and a public hostname -- and
// the provider requires the redirect_uri at the token endpoint to be identical
// to the one in the authorisation request. Deriving it is safe only because
// middleware.AllowHosts has already refused any Host this instance does not
// serve; without that check the caller would be naming the redirect target.
//
// The scheme comes from the connection, never from X-Forwarded-Proto: that
// header is set by whoever spoke to us, and here that would let a caller
// downgrade the redirect it is about to be sent to.
func redirectURI(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/api/v1/auth/oidc/callback"
}

// oidcStart sends the browser to the provider.
//
// It answers every caller the same way, whatever this instance holds. It used
// to refuse a sign-in on an SSO-only address before leaving -- setup-required
// with no person account, bind-host with people and none linked, through to
// the provider when somebody was linked -- to save a round trip that was bound
// to end in "not linked". Each of those answers told an anonymous caller, with
// no account at the provider at all, something about this instance's accounts
// that finishing the flow would not have: the callback on that address answers
// every identity that is not linked with bind-host, before it counts anything.
// It also showed the moment an unlink opened the first-use window. The round
// trip is the cheaper price.
func oidcStart(d httpapi.Deps, w http.ResponseWriter, r *http.Request, sudo bool) {
	flow, err := oidc.NewFlowState(redirectURI(r), sudo)
	if err != nil {
		httpapi.WriteInternal(w, r, d.Logger, err)
		return
	}

	url, err := d.OIDC.AuthCodeURL(r.Context(), flow)
	if err != nil {
		writeProviderProblem(d, w, r, sudo, err)
		return
	}

	sm := d.Auth.Sessions()
	sm.Put(r.Context(), sessionKeyState, flow.State)
	sm.Put(r.Context(), sessionKeyNonce, flow.Nonce)
	sm.Put(r.Context(), sessionKeyVerifier, flow.Verifier)
	sm.Put(r.Context(), sessionKeyRedirect, flow.Redirect)
	sm.Put(r.Context(), sessionKeySudoFlow, flow.Sudo)

	// gosec G710 sees a redirect target that came out of a function and cannot
	// tell where it came from. This one is the provider's authorization
	// endpoint, taken from the discovery document of --oidc-issuer, with our own
	// parameters appended. The issuer is configuration, it is refused unless it
	// is https (see config.optionTable), and nothing on the request influences
	// it. The genuinely attacker-shaped redirect in this flow is the one back to
	// the application afterwards, and that is the constant afterAuth.
	http.Redirect(w, r, url, http.StatusFound) //nolint:gosec // target derives from the configured issuer, not from the request
}

// failSignIn ends a failed sign-in the way a browser navigation has to end:
// back on the sign-in page, with a stable code the page can render.
//
// These four routes are navigations, not API calls. A problem document is the
// right answer to fetch() and the wrong one to a redirect chain the operator is
// riding through: it renders as raw JSON in the address bar, which is where
// this flow has actually left people standing. The code is the machine-readable
// half of the problem that was there before; the human half moves into the
// page, which can say it in the operator's own language and offer the next
// step. The detail stays in the server log, where it was already going.
//
// Only the sign-in flow redirects. A failure during sudo re-authentication
// keeps its problem document: the caller is already authenticated, /login is
// the wrong place to send them, and that path is diagnosed far more often than
// it is walked into.
func failSignIn(w http.ResponseWriter, r *http.Request, code string) {
	http.Redirect(w, r, afterAuthFailure+"?sso_error="+url.QueryEscape(code), http.StatusFound)
}

// afterAuthFailure is the sign-in page. Like afterAuth it is a constant and not
// anything the caller may influence.
const afterAuthFailure = "/login"

// failSudo hands a refused re-authentication back to the application instead of
// leaving the operator on a problem document.
//
// The sign-in flow already does this, and the comment above failSignIn says why:
// a problem document reached by NAVIGATION renders as raw JSON in the address
// bar, "which is where this flow has actually left people standing". The sudo
// flow was deliberately excluded from that on the grounds that its caller is
// already authenticated and /login is the wrong destination -- which is true,
// and did not make the JSON any more readable. An operator met exactly that: a
// destructive action refused three times, each ending on a page of JSON they
// had no reason to read as an error.
//
// It goes to afterAuth rather than /login because the session is fine; only the
// window is shut. The code rides in the query string so the page can say which
// of the three refusals this was, each of which has a different remedy and a
// different person to carry it out.
func failSudo(w http.ResponseWriter, r *http.Request, code string) {
	http.Redirect(w, r, afterAuth+"?sudo_error="+url.QueryEscape(code), http.StatusFound)
}

func oidcCallback(d httpapi.Deps, w http.ResponseWriter, r *http.Request) {
	sm := d.Auth.Sessions()
	flow := oidc.FlowState{
		State:    sm.GetString(r.Context(), sessionKeyState),
		Nonce:    sm.GetString(r.Context(), sessionKeyNonce),
		Verifier: sm.GetString(r.Context(), sessionKeyVerifier),
		Redirect: sm.GetString(r.Context(), sessionKeyRedirect),
		Sudo:     sm.GetBool(r.Context(), sessionKeySudoFlow),
	}
	// One flow per session, consumed whether or not it succeeds. Leaving the
	// state behind would let a captured callback URL be replayed.
	clearFlow(d, r)

	if flow.State == "" || flow.Verifier == "" {
		refuseCallback(d, w, r, flow, "no-flow")
		return
	}

	// The provider reports its own refusals here rather than at the token
	// endpoint: an operator who is not assigned to this application in
	// Authentik arrives with error=access_denied and no code at all.
	if e := r.URL.Query().Get("error"); e != "" {
		d.Logger.WarnContext(r.Context(), "the identity provider refused the sign-in", "error", e)
		recordProviderRefusal(d, r, providerAction(flow.Sudo), signedInName(d, r), "denied")
		failSignIn(w, r, "denied")
		return
	}
	if !flow.MatchesState(r.URL.Query().Get("state")) {
		refuseCallback(d, w, r, flow, "state-mismatch")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		refuseCallback(d, w, r, flow, "no-code")
		return
	}

	identity, err := d.OIDC.Exchange(r.Context(), flow, code)
	if err != nil {
		if errors.Is(err, oidc.ErrProviderUnreachable) {
			recordProviderRefusal(d, r, providerAction(flow.Sudo), signedInName(d, r), "provider-unreachable")
			writeProviderProblem(d, w, r, flow.Sudo, err)
			return
		}
		// The detail stays generic. The error text names token contents and
		// provider internals, and this response is rendered in a browser.
		d.Logger.WarnContext(r.Context(), "oidc callback failed", "error", err)
		recordProviderRefusal(d, r, providerAction(flow.Sudo), signedInName(d, r), "exchange-failed")
		failSignIn(w, r, "exchange-failed")
		return
	}

	if flow.Sudo {
		completeSudo(d, w, r, identity)
		return
	}
	completeLogin(d, w, r, identity)
}

// refuseCallback ends a callback that failed before the token exchange, and
// says in the journal which check it was.
//
// These three used to redirect and write nothing. On the operator's Pi a sudo
// round trip came back, answered in 32 microseconds with a redirect to /login,
// and left no line at all: the journal could exclude the token exchange and all
// three named sudo refusals, and could not say which of the remaining three
// had fired. The redirect a browser follows is not a record.
//
// signed_in is there because it separates the two readings that matter. A
// caller with a live session who arrives with no flow lost only the flow -- a
// second tab, a flow consumed by an earlier callback -- while a caller with no
// session lost the cookie, which is a different repair. Nothing from the query
// string is logged: state and code are single-use credentials.
func refuseCallback(d httpapi.Deps, w http.ResponseWriter, r *http.Request, flow oidc.FlowState, code string) {
	d.Logger.WarnContext(r.Context(), "an identity-provider callback was refused before the token exchange",
		slog.String("code", code),
		slog.Bool("sudo_flow", flow.Sudo),
		slog.Bool("signed_in", d.Auth.IsAuthenticated(r.Context())),
		slog.Bool("state_present", r.URL.Query().Get("state") != ""),
		slog.Bool("code_present", r.URL.Query().Get("code") != ""))
	// Without a flow nobody started a sign-in: that is a bare request to the
	// callback, which anybody can send, and not a refusal of anything.
	if flow.State != "" && flow.Verifier != "" {
		recordProviderRefusal(d, r, providerAction(flow.Sudo), signedInName(d, r), code)
	}
	failSignIn(w, r, code)
}

// completeLogin turns a verified identity into a session.
func completeLogin(d httpapi.Deps, w http.ResponseWriter, r *http.Request, identity oidc.Identity) {
	issuer := d.OIDC.Issuer()

	u, err := d.Auth.FindByIdentity(r.Context(), issuer, identity.Subject)
	switch {
	case err == nil:
		// Bound already: sign in.

	case errors.Is(err, auth.ErrNoIdentityBinding):
		bound, bindErr := bindFirstIdentity(d, r, issuer, identity)
		if bindErr != nil {
			code := bindCode(bindErr)
			if code == "" {
				code = "internal.unexpected"
			}
			recordProviderRefusal(d, r, actionProviderLogin, "", code)
			writeBindProblem(d, w, r, bindErr)
			return
		}
		u = bound

	default:
		recordProviderRefusal(d, r, actionProviderLogin, "", "internal.unexpected")
		httpapi.WriteInternal(w, r, d.Logger, err)
		return
	}

	// A sign-in that cannot be recorded is not made.
	seq, err := recordProviderAttempt(d, r, actionProviderLogin, u.Username)
	if err != nil {
		httpapi.WriteInternal(w, r, d.Logger, fmt.Errorf("record audit intent: %w", err))
		return
	}

	// Tied to the identity it came in through: unlinking that identity ends
	// this session at its next request, while the account's password sessions
	// go on.
	if err := d.Auth.StartProviderSession(r.Context(), u, issuer, identity.Subject); err != nil {
		recordProviderOutcome(r.Context(), d, seq, "internal.unexpected")
		httpapi.WriteInternal(w, r, d.Logger, err)
		return
	}
	d.Auth.Sessions().Put(r.Context(), sessionKeyIDToken, identity.RawIDToken)
	recordProviderOutcome(r.Context(), d, seq, "")

	http.Redirect(w, r, afterAuth, http.StatusFound)
}

// errBindFromUntrustedHost is returned when the first sign-in through the
// provider arrives on a host where the local password is not accepted.
var errBindFromUntrustedHost = errors.New("oidc: first binding must not happen on an SSO-only host")

// errBindBeforeSetup is returned when no account exists yet.
var errBindBeforeSetup = errors.New("oidc: setup has not created an account yet")

// errBindNoPerson is returned when accounts exist and none of them is a person:
// only service accounts are left, which never sign in through the provider.
//
// It is not setup-required, because setup refuses to run once any account
// exists (setup.already-completed). The remedy is an admin creating an account
// for a person -- with an admin service account's token if no person is left,
// since a token satisfies the sudo window.
var errBindNoPerson = errors.New("oidc: there is no account for a person, only service accounts")

// errBindAmbiguous is returned when this instance has more than one account
// for a person.
//
// Binding on first sign-in is trust on first use, and trust on first use needs
// somebody to trust. With one person there is no question about which account
// an arriving identity belongs to; with two there is no answer, and the
// plausible-looking guesses -- match on username, take the admin, take the
// first -- are each a way for a new subject at the provider to take over
// somebody else's account.
//
// Only accounts for people count. A service account never signs in through the
// provider, so it is never a candidate and never makes the answer ambiguous.
//
// With more than one person, no identity can be linked at all: there is no
// operation that links a chosen account, so an unlinked account stays unlinked
// until it is the only person account again. That is the price of never
// guessing, and the accounts page says so before an unlink rather than after.
var errBindAmbiguous = errors.New("oidc: this instance has more than one account for a person, " +
	"so a first binding cannot be inferred")

// bindFirstIdentity links the provider identity to the one operator account.
//
// Two conditions, and both are about the same question: who is allowed to
// become the operator of this instance.
//
// The account must already exist, so that a break-glass credential is always
// there before the provider becomes a way in -- an instance whose only route to
// authentication is the identity provider it manages the cluster for can lock
// its operator out of the repair.
//
// And the binding may not be made from an SSO-only host, which in practice
// means it may not be made from the internet. Binding on first sign-in is trust
// on first use; requiring it to happen on the LAN puts that trust behind the
// same boundary the break-glass account already sits behind, rather than
// offering it to whoever reaches the public name first.
func bindFirstIdentity(d httpapi.Deps, r *http.Request, issuer string, identity oidc.Identity) (model.User, error) {
	if d.SSOOnly(r) {
		return model.User{}, errBindFromUntrustedHost
	}

	u, err := d.Auth.SinglePersonAccount(r.Context())
	switch {
	case errors.Is(err, auth.ErrNoPersonAccount):
		everyone, listErr := d.Auth.Users(r.Context())
		if listErr != nil {
			return model.User{}, listErr
		}
		if len(everyone) > 0 {
			return model.User{}, errBindNoPerson
		}
		return model.User{}, errBindBeforeSetup
	case errors.Is(err, auth.ErrSeveralPersonAccounts):
		return model.User{}, errBindAmbiguous
	case err != nil:
		return model.User{}, err
	}

	// Recorded before it happens, like every audited mutation: a link that
	// cannot be recorded is not made.
	seq, err := recordLinkAttempt(d, r, u, issuer)
	if err != nil {
		d.Logger.ErrorContext(r.Context(), "a first-use link could not be recorded, so it was not made",
			"error", err)
		return model.User{}, errLinkNotRecorded
	}

	bound, err := d.Auth.BindIdentity(r.Context(), u, issuer, identity.Subject)
	outcome, cause := audit.OutcomeSuccess, error(nil)
	if err != nil {
		code := bindCode(err)
		if code == "" {
			// The same token the middleware records for an unexpected failure:
			// a record whose cause is empty says nothing.
			code = "internal.unexpected"
		}
		outcome, cause = audit.OutcomeError, errors.New(code)
	}
	if oerr := d.Audit.Outcome(r.Context(), seq, outcome, cause); oerr != nil {
		// The intent is durable, and an intent with no outcome is the designed
		// signal that something went wrong after it.
		d.Logger.WarnContext(r.Context(), "a first-use link's outcome could not be recorded", "error", oerr)
	}
	if err != nil {
		return model.User{}, err
	}
	d.Logger.InfoContext(r.Context(), "operator account bound to a provider identity",
		"username", bound.Username, "issuer", issuer)
	return bound, nil
}

// errLinkNotRecorded is returned when the audit archive refused the record of a
// first-use link, which is then not made.
var errLinkNotRecorded = errors.New("oidc: the first-use link could not be recorded")

// recordLinkAttempt writes the intent record of a first-use link.
//
// The callback is a GET, and the audit middleware records only mutating
// methods -- so the one sign-in that hands an account, usually the only admin,
// to a provider identity would otherwise leave nothing but a log line, while
// the unlink before it is in the archive. Nobody is signed in yet, so the actor
// is "anonymous"; the record says which account, which provider (its host, as
// the account list shows it) and from which address. Never the subject.
func recordLinkAttempt(d httpapi.Deps, r *http.Request, u model.User, issuer string) (uint64, error) {
	if d.Audit == nil {
		return 0, errors.New("the audit log is not configured")
	}
	params := audit.Params("user.identity-link", map[string]any{
		audit.AccountParam:         string(u.ID),
		audit.AccountUsernameParam: u.Username,
		"provider":                 providerHost(issuer),
	})
	params[middleware.RequestIDParam] = middleware.RequestIDFromContext(r.Context())
	// No session: the one this request carries is about to be rotated by the
	// sign-in, so its handle would correlate with nothing that follows.
	return d.Audit.Attempt(r.Context(), audit.Record{
		Actor:  "anonymous",
		SrcIP:  middleware.ClientIP(r),
		Action: "user.identity-link",
		Params: params,
	})
}

// bindCode is the stable code a failed first-use link ends with: the sign-in
// page's sso_error, and the cause in the link's audit record.
func bindCode(err error) string {
	switch {
	case errors.Is(err, errBindFromUntrustedHost):
		return "bind-host"
	case errors.Is(err, errBindBeforeSetup):
		return "setup-required"
	case errors.Is(err, errBindNoPerson):
		return "no-person"
	case errors.Is(err, errBindAmbiguous):
		return "bind-ambiguous"
	case errors.Is(err, auth.ErrAlreadyBound):
		return "other-identity"
	case errors.Is(err, store.ErrConflict):
		return "account-changed"
	case errors.Is(err, errLinkNotRecorded):
		return "link-unrecorded"
	default:
		return ""
	}
}

func writeBindProblem(d httpapi.Deps, w http.ResponseWriter, r *http.Request, err error) {
	if code := bindCode(err); code != "" {
		// account-changed: the account kept changing while the bind was
		// written (BindIdentity already re-read it once). Signing in again is
		// the whole remedy, and a problem document reached by navigation would
		// say it as raw JSON.
		failSignIn(w, r, code)
		return
	}
	// An unexpected failure keeps its problem document and its request id:
	// this one is a bug report, not something the operator can act on from the
	// sign-in page.
	httpapi.WriteInternal(w, r, d.Logger, err)
}

// sudoIdentityRefusal says why a provider re-authentication cannot confirm for
// the signed-in account, and "" when it can.
//
// An account with no binding is its own answer. Unlinking ends the sessions
// that came in through the link, but a password session of an unlinked account
// lives on and can still ask the provider to confirm -- and that used to come
// back as "a different account", which names the wrong cause and the wrong
// remedy: nothing about the provider's account is different, this one simply
// is not linked to any. The remedy is the password, on the local network.
func sudoIdentityRefusal(u model.User, issuer, subject string) string {
	if !u.HasIdentityBinding() {
		return "oidc.not-linked"
	}
	if u.Issuer != issuer || u.Subject != subject {
		return "oidc.other-identity"
	}
	return ""
}

// completeSudo opens the sudo window after a re-authentication.
func completeSudo(d httpapi.Deps, w http.ResponseWriter, r *http.Request, identity oidc.Identity) {
	u, ok := d.Auth.CurrentUser(r.Context())
	if !ok {
		recordProviderRefusal(d, r, actionProviderSudo, "", "auth.unauthenticated")
		httpapi.WriteProblem(w, r, httpapi.Unauthenticated())
		return
	}
	refuseSudo := func(code string) {
		recordProviderRefusal(d, r, actionProviderSudo, u.Username, code)
		failSudo(w, r, code)
	}

	// The returning identity must be the one already signed in. Without this,
	// a second operator's completed flow would open the sudo window on the
	// first one's session.
	switch sudoIdentityRefusal(u, d.OIDC.Issuer(), identity.Subject) {
	case "oidc.not-linked":
		d.Logger.Warn("a sudo re-authentication through the provider for an account that is not linked to it, "+
			"so the provider cannot confirm anything for it",
			slog.String("signed-in", u.Username))
		refuseSudo("oidc.not-linked")
		return
	case "oidc.other-identity":
		d.Logger.Warn("a sudo re-authentication came back as a different account than the one signed in",
			slog.String("signed-in", u.Username))
		refuseSudo("oidc.other-identity")
		return
	}

	// prompt=login and max_age=0 asked the provider to authenticate afresh;
	// auth_time is where it says whether it did. A provider that reused an
	// existing session answers with an old timestamp, and accepting that would
	// make the sudo gate a redirect with no proof behind it.
	//
	// THE TWO CAUSES ARE TOLD APART because they need different repairs from
	// different people, and this used to answer both with one sentence. A
	// missing claim is the provider's configuration -- auth_time is OPTIONAL in
	// OIDC Core unless it is asked for, so a provider that never sends it makes
	// this gate permanently impassable however often the operator tries. An
	// auth_time that is merely old is the provider declining to re-prompt, which
	// the operator fixes by signing out there first. That distinction was
	// missing when an operator met this on real hardware: three round trips,
	// three identical 403s, nothing in the journal, and no way to tell which of
	// the two they were looking at.
	if identity.AuthTime.IsZero() {
		d.Logger.Warn("the identity provider sent no auth_time, so a re-authentication cannot be proven",
			slog.String("issuer", d.OIDC.Issuer()),
			slog.String("remedy", "the provider must emit the auth_time claim in its ID token; "+
				"it is optional in OIDC Core and this gate cannot work without it"))
		refuseSudo("oidc.no-auth-time")
		return
	}
	if !identity.FreshlyAuthenticated(time.Now()) {
		d.Logger.Warn("the identity provider did not re-authenticate for a sudo round trip",
			slog.String("issuer", d.OIDC.Issuer()),
			slog.Time("auth_time", identity.AuthTime),
			slog.Duration("age", time.Since(identity.AuthTime)),
			slog.String("remedy", "the provider reused an existing session despite prompt=login; "+
				"sign out there first, or allow it to re-prompt"))
		refuseSudo("oidc.not-fresh")
		return
	}

	// Logged on success too, because whether this provider sends auth_time at
	// all was, on the operator's installation, never once measured: every
	// attempt there failed before the claim was read.
	d.Logger.Info("a sudo window was opened through the identity provider",
		slog.String("signed-in", u.Username),
		slog.Duration("auth_time_age", time.Since(identity.AuthTime)))

	seq, err := recordProviderAttempt(d, r, actionProviderSudo, u.Username)
	if err != nil {
		httpapi.WriteInternal(w, r, d.Logger, fmt.Errorf("record audit intent: %w", err))
		return
	}
	d.Auth.OpenSudoWindow(r.Context())
	recordProviderOutcome(r.Context(), d, seq, "")
	d.Auth.Sessions().Put(r.Context(), sessionKeyIDToken, identity.RawIDToken)
	http.Redirect(w, r, afterAuth, http.StatusFound)
}

// oidcLogout ends the local session and hands the browser to the provider's
// RP-initiated logout, so that the next sign-in is a real one.
//
// Without it, signing out here and back in round-trips through a provider that
// still holds a session and returns immediately -- which is indistinguishable,
// to the operator, from the logout having been ignored.
func oidcLogout(d httpapi.Deps, w http.ResponseWriter, r *http.Request) {
	idToken := d.Auth.Sessions().GetString(r.Context(), sessionKeyIDToken)

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	end := d.OIDC.EndSessionURL(r.Context(), idToken, scheme+"://"+r.Host+"/")

	if err := d.Auth.Logout(r.Context()); err != nil {
		httpapi.WriteInternal(w, r, d.Logger, err)
		return
	}
	if end == "" {
		// The provider advertises no end_session_endpoint. The local session is
		// gone either way, which is the part this server is responsible for.
		end = afterAuth
	}
	// The address is answered, not redirected to. The route is a POST under
	// the CSRF preconditions like every other mutation, because as a GET any
	// page on the internet could sign the operator out with a link or an
	// image (SameSite=Lax sends the cookie on a top-level navigation). A
	// fetch cannot follow a cross-origin redirect into a page, so the client
	// navigates to what this says. end comes from the provider's discovery
	// document, never from anything the caller sent.
	writeJSON(w, http.StatusOK, map[string]string{"redirect": end})
}

func clearFlow(d httpapi.Deps, r *http.Request) {
	sm := d.Auth.Sessions()
	for _, k := range []string{
		sessionKeyState, sessionKeyNonce, sessionKeyVerifier, sessionKeyRedirect, sessionKeySudoFlow,
	} {
		sm.Remove(r.Context(), k)
	}
}

// writeProviderProblem answers a provider outage with 503 rather than 500. The
// distinction is what tells the operator to use the local account instead of
// filing a bug against this server.
func writeProviderProblem(d httpapi.Deps, w http.ResponseWriter, r *http.Request, sudo bool, err error) {
	d.Logger.WarnContext(r.Context(), "identity provider unreachable", "error", err)
	if sudo {
		httpapi.WriteProblem(w, r, httpapi.Upstream("oidc.provider-unreachable",
			"The identity provider could not be reached."))
		return
	}
	failSignIn(w, r, "provider-unreachable")
}
