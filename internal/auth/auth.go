// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

// Package auth owns password verification, the session lifecycle, the sudo-mode
// window and the login rate limit. It knows nothing about Talos and nothing
// about HTTP.
//
// The file split follows the four concerns: argon.go is the cost of a password,
// session.go is how long an identity lasts, sudo.go is what a valid session is
// still not allowed to do, and ratelimit.go is how slowly guessing goes.
package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/alexedwards/scs/v2"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store"
)

// ErrInvalidCredentials is returned for an unknown username, a wrong password
// and a wrong current password on a change. Callers must not distinguish them,
// and neither does this error.
var ErrInvalidCredentials = errors.New("auth: invalid credentials")

// Service is the authentication service.
type Service struct {
	store    store.Store
	sm       *scs.SessionManager
	lifetime time.Duration

	// now is the clock. It exists so the absolute session limit and the sudo
	// window can be tested at the durations they actually run at rather than
	// at durations chosen to keep a test fast.
	now func() time.Time
}

// New builds the service and its session manager. Sessions are absolute-lifetime
// only: 24 hours from issue, with no sliding window.
func New(st store.Store, lifetime time.Duration) (*Service, error) {
	if st == nil {
		return nil, errors.New("auth: nil store")
	}
	if lifetime <= 0 {
		return nil, errors.New("auth: session lifetime must be positive")
	}

	// Calibrate here rather than lazily on the first login, so the cost is
	// paid and reported at start instead of showing up as a slow first
	// request that nobody can explain.
	_ = ActiveParams()

	return &Service{
		store:    st,
		sm:       newSessionManager(st, lifetime),
		lifetime: lifetime,
		now:      time.Now,
	}, nil
}

// decoyHash is verified against when the username is unknown, so that the
// "no such user" path costs the same as the "wrong password" path. Without it
// the response time alone enumerates accounts.
var decoyHash = sync.OnceValue(func() string {
	h, err := Hash("holzkube-manager-decoy-password-never-valid")
	if err != nil {
		return ""
	}
	return h
})

// FindByUsername returns the account with the given username.
func (s *Service) FindByUsername(ctx context.Context, username string) (model.User, error) {
	users, err := s.store.Users().List(ctx)
	if err != nil {
		return model.User{}, err
	}
	want := normalizeUsername(username)
	for _, u := range users {
		if subtle.ConstantTimeCompare([]byte(normalizeUsername(u.Username)), []byte(want)) == 1 {
			return u, nil
		}
	}
	return model.User{}, store.ErrNotFound
}

// verifyPassword checks a password against the one account, spending the same
// work whether the account exists or not.
func (s *Service) verifyPassword(ctx context.Context, username, password string) (model.User, error) {
	u, err := s.FindByUsername(ctx, username)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if h := decoyHash(); h != "" {
			_, _ = Verify(password, h)
		}
		return model.User{}, ErrInvalidCredentials
	case err != nil:
		return model.User{}, err
	}

	// A service account has no password, and the refusal is here rather than
	// at the sign-in form so that every path to a password check meets it. It
	// is placed after FindByUsername and before Verify so that the work spent
	// is the same as for a person whose password is wrong: a service account's
	// username must not be distinguishable from a person's by how long the
	// answer takes.
	if u.IsService() {
		if h := decoyHash(); h != "" {
			_, _ = Verify(password, h)
		}
		return model.User{}, ErrInvalidCredentials
	}

	ok, err := Verify(password, u.PasswordHash)
	if err != nil {
		return model.User{}, fmt.Errorf("auth: verify password: %w", err)
	}
	if !ok {
		return model.User{}, ErrInvalidCredentials
	}
	return u, nil
}

// Login verifies the credentials and, on success, rotates the session id before
// attaching the identity to it.
//
// The order matters: RenewToken first, then write the identity. Renewing after
// would leave the authenticated identity briefly reachable under the
// pre-authentication session id, which is the session-fixation hole this is
// here to close.
//
// A successful login is also the only moment the cleartext password exists in
// the process, so it is the only moment a hash written with older, cheaper
// parameters can be upgraded. That is what makes raising the cost a decision
// rather than a migration.
func (s *Service) Login(ctx context.Context, username, password string) (model.User, error) {
	u, err := s.verifyPassword(ctx, username, password)
	if err != nil {
		return model.User{}, err
	}

	if err := s.sm.RenewToken(ctx); err != nil {
		return model.User{}, fmt.Errorf("auth: rotate session: %w", err)
	}
	s.markAuthenticated(ctx, u)

	u = s.rehashIfOutdated(ctx, u, password)
	return u, nil
}

// rehashIfOutdated rewrites the stored hash when the active parameters are
// above the ones it was written with.
//
// Failure is logged and swallowed on purpose: the operator has just proved
// their identity, and refusing the login because a background upgrade lost a
// revision race would turn a security improvement into an outage.
func (s *Service) rehashIfOutdated(ctx context.Context, u model.User, password string) model.User {
	if !NeedsRehash(u.PasswordHash) {
		return u
	}
	hash, err := Hash(password)
	if err != nil {
		slog.WarnContext(ctx, "could not rehash the password with the current parameters", slog.Any("error", err))
		return u
	}
	u.PasswordHash = hash
	updated, err := s.store.Users().Put(ctx, u)
	if err != nil {
		slog.WarnContext(ctx, "could not store the rehashed password", slog.Any("error", err))
		return u
	}
	slog.InfoContext(ctx, "password hash upgraded to the current argon2id parameters")
	return updated
}

// StartSession attaches an identity to a freshly rotated session without
// re-checking a password. It exists for the setup wizard, which has just proven
// possession of the credentials by choosing them.
//
// A service account never gets a session: it signs in with a token on every
// request, and a session would skip what a token is checked for -- for the
// break-glass account, its expiry.
func (s *Service) StartSession(ctx context.Context, u model.User) error {
	if u.IsService() {
		return ErrNotAPerson
	}
	if err := s.sm.RenewToken(ctx); err != nil {
		return fmt.Errorf("auth: rotate session: %w", err)
	}
	s.markAuthenticated(ctx, u)
	return nil
}

// Logout destroys the session.
func (s *Service) Logout(ctx context.Context) error {
	return s.sm.Destroy(ctx)
}

// ChangePassword replaces the operator's password and invalidates every other
// session.
//
// Keeping the calling session alive is deliberate. A password change in a
// single-operator tool is nearly always a reaction to a suspicion; logging the
// operator out of the browser they are fixing things in punishes exactly the
// right instinct. Every other session goes, because those are the ones that
// might not be theirs.
//
// A non-nil error means the password was not changed. Once the new hash is
// durable this returns nil even if the invalidation sweep failed, because the
// alternative tells the operator to retry a change that already succeeded.
func (s *Service) ChangePassword(ctx context.Context, current, next string) error {
	u, ok := s.CurrentUser(ctx)
	if !ok {
		return ErrInvalidCredentials
	}

	// A service account has no password to change, and this is reachable: the
	// route needs only RoleReader, and a bearer token satisfies both the CSRF
	// check and the sudo window, so every gate in front of it hands the
	// request through. Without this, Verify is handed an empty hash -- not a
	// wrong password but an undecodable one -- and returns an error rather
	// than false, which becomes a 500 and a log line about an unexpected
	// internal condition. There is nothing unexpected about it.
	//
	// Unlike the refusal in Authenticate above, this one names the reason. The
	// two are different questions: there, an anonymous caller is guessing at
	// usernames and must learn nothing from the answer; here, the caller has
	// already proven which account it is and is being told a fact about its
	// own account.
	if u.IsService() {
		return ErrNotAPerson
	}

	valid, err := Verify(current, u.PasswordHash)
	if err != nil {
		return fmt.Errorf("auth: verify current password: %w", err)
	}
	if !valid {
		return ErrInvalidCredentials
	}

	hash, err := Hash(next)
	if err != nil {
		return err
	}
	u.PasswordHash = hash
	u.SessionEpoch++
	if _, err := s.store.Users().Put(ctx, u); err != nil {
		return fmt.Errorf("auth: store new password: %w", err)
	}
	s.keepOwnSession(ctx, u)

	if err := s.InvalidateUser(ctx, u.ID, s.sm.Token(ctx)); err != nil {
		// The password write above is the operation, and it is already
		// durable. Reporting failure here maps to a 500 and tells the operator
		// the change did not happen -- so they retry with the old current
		// password, get 401, and conclude they are locked out of the
		// credential guarding their cluster PKI. The invalidation is
		// best-effort cleanup, and it fails for reasons as ordinary as one
		// unparsable session file, so it is logged rather than surfaced. Same
		// reasoning as rehashIfOutdated.
		slog.ErrorContext(ctx, "password changed, but other sessions could not all be invalidated",
			slog.Any("error", err))
	}
	return nil
}

// CurrentUser returns the authenticated account, if any.
//
// Two ways in and one answer. A service-account token is resolved per request
// and left on the context by the middleware that validated it; a person's
// identity lives in the session. The context is asked first, because a request
// carrying a token is a request that named its identity explicitly, and because
// a machine never has a session for the two to disagree about.
func (s *Service) CurrentUser(ctx context.Context) (model.User, bool) {
	if u, ok := TokenActor(ctx); ok {
		return u, true
	}

	id := s.sm.GetString(ctx, sessionKeyUser)
	if id == "" {
		return model.User{}, false
	}
	if !s.withinAbsoluteLifetime(ctx) {
		return model.User{}, false
	}
	u, err := s.store.Users().Get(ctx, model.UserID(id))
	if err != nil {
		return model.User{}, false
	}
	// No path in this release puts a service account into a session, but an
	// earlier one did: its sign-in through the provider honoured a binding on a
	// service account. Such a session is not one.
	if u.IsService() {
		return model.User{}, false
	}
	// A password change ends every session signed in before it.
	if uint64(s.sm.GetInt64(ctx, sessionKeyEpoch)) != u.SessionEpoch { //nolint:gosec // never negative
		return model.User{}, false
	}
	// A session through the provider ends with the link it came in through.
	if !s.providerLinkHolds(ctx, u) {
		return model.User{}, false
	}
	return u, true
}

// StillSignedIn asks again about a request that has been running for a while.
//
// CurrentUser reads the session as it was loaded when the request arrived,
// which says nothing about a logout since, so the session is loaded afresh from
// the store. For a token request the token is authenticated again.
func (s *Service) StillSignedIn(ctx context.Context, bearer string) bool {
	if actor, ok := TokenActor(ctx); ok {
		u, err := s.AuthenticateToken(ctx, bearer)
		return err == nil && u.ID == actor.ID
	}
	token := s.currentToken(ctx)
	if token == "" {
		return false
	}
	fresh, err := s.sm.Load(context.Background(), token)
	if err != nil {
		return false
	}
	// Not derived from ctx on purpose: that one already carries the session as it
	// was, and loading into it would hand the same data back.
	return s.IsAuthenticated(fresh) //nolint:contextcheck // see above
}

// IsAuthenticated reports whether the request carries a live session.
func (s *Service) IsAuthenticated(ctx context.Context) bool {
	_, ok := s.CurrentUser(ctx)
	return ok
}

func normalizeUsername(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}
