// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"

	"github.com/alexedwards/scs/v2"

	"github.com/holzcloud/holzkube-manager/internal/auth/scsstore"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store"
)

// CookieName is the session cookie's name. The __Host- prefix makes the browser
// refuse the cookie unless it is Secure, has Path=/ and carries no Domain, so a
// sibling subdomain cannot plant or overwrite a session for this host.
const CookieName = "__Host-holzkube-manager_session"

// Session state keys. The values live in the session record, which travels
// through store.Sessions() like every other record.
const (
	sessionKeyUser = "user_id"

	// sessionKeyEpoch is the account's SessionEpoch at sign-in. A session from
	// before the field existed carries none, which reads as zero.
	sessionKeyEpoch = "session_epoch"

	// sessionKeyAuthenticatedAt is when this session's identity was
	// established, in Unix nanoseconds. It is the anchor of the absolute
	// lifetime: the limit is measured from here and from nothing else, so no
	// amount of later traffic can move it.
	sessionKeyAuthenticatedAt = "authenticated_at"

	// sessionKeyProviderSignIn marks a session that came in through the
	// identity provider. The value predates this package owning it -- the OIDC
	// handlers wrote it -- and keeping it means a session from an earlier
	// release is still recognised for what it is.
	sessionKeyProviderSignIn = "oidc.authenticated"

	// sessionKeyProviderBinding is a fingerprint of the provider identity the
	// session came in through: a hash, so that the session record does not
	// carry somebody's subject at a third party.
	sessionKeyProviderBinding = "oidc.binding"
)

// newSessionManager configures the session manager: an absolute
// lifetime, server-side state, and a cookie a browser will only return to us.
//
// The manager's inactivity-expiry option is deliberately left at its zero value
// and never assigned. A sliding window would extend a session for as long as
// somebody kept using it, which is exactly the property the operator chose
// against when they picked 24 hours over 30 days.
func newSessionManager(st store.Store, lifetime time.Duration) *scs.SessionManager {
	sm := scs.New()
	sm.Store = scsstore.New(st.Sessions())
	sm.Lifetime = lifetime
	sm.Cookie.Name = CookieName
	sm.Cookie.Path = "/"
	sm.Cookie.HttpOnly = true
	sm.Cookie.Secure = true
	sm.Cookie.SameSite = http.SameSiteLaxMode
	sm.Cookie.Persist = true
	return sm
}

// Sessions exposes the session manager so the HTTP layer can install its
// load-and-save middleware.
func (s *Service) Sessions() *scs.SessionManager { return s.sm }

// SessionID returns the current session token, for the audit trail.
//
// The audit package shortens it where the record is sealed, so nothing that
// reaches a log holds a usable credential.
func (s *Service) SessionID(ctx context.Context) string {
	return s.sm.Token(ctx)
}

// currentToken is the token of the session ctx carries, or "" when it carries
// none.
//
// scs answers a context without session data with a panic, not an error. A
// password reset is reached through the session middleware today, but nothing
// about resetting a password needs a session, and a caller without one -- a
// test, a command on the host -- must get a reset, not a crash.
func (s *Service) currentToken(ctx context.Context) (token string) {
	defer func() {
		if recover() != nil {
			token = ""
		}
	}()
	return s.sm.Token(ctx)
}

// markAuthenticated attaches an identity to the session and stamps the moment
// the absolute lifetime is counted from.
//
// Callers must have rotated the token first: writing the identity onto the
// pre-authentication id, even briefly, is the session-fixation hole.
func (s *Service) markAuthenticated(ctx context.Context, u model.User) {
	s.sm.Put(ctx, sessionKeyUser, string(u.ID))
	s.sm.Put(ctx, sessionKeyEpoch, int64(u.SessionEpoch)) //nolint:gosec // counts password changes
	s.sm.Put(ctx, sessionKeyAuthenticatedAt, s.now().UnixNano())

	// Rotating the token keeps the session's data, so a sign-in in a browser
	// whose previous session came through the provider would otherwise inherit
	// that session's tie to the link. StartProviderSession sets the marks
	// again after this; every other way in is not through the provider.
	s.sm.Remove(ctx, sessionKeyProviderSignIn)
	s.sm.Remove(ctx, sessionKeyProviderBinding)
}

// keepOwnSession moves the calling session on to the account's new epoch, when
// it is that account's own: whoever changes their own password stays signed in.
func (s *Service) keepOwnSession(ctx context.Context, u model.User) {
	if s.currentToken(ctx) == "" || s.sm.GetString(ctx, sessionKeyUser) != string(u.ID) {
		return
	}
	s.sm.Put(ctx, sessionKeyEpoch, int64(u.SessionEpoch)) //nolint:gosec // counts password changes
}

// StartProviderSession is StartSession for a sign-in through the identity
// provider, and ties the session to the identity it came in through.
//
// Such a session lives only as long as that identity is linked to its account
// (see providerLinkHolds). That is what makes an unlink the way to end it: the
// remedy for a wrong link is an unlink, and a remedy that left the wrong
// person's session open until it expired would be no remedy -- the other way to
// end a session, removing the account, is refused for the only admin.
func (s *Service) StartProviderSession(ctx context.Context, u model.User, issuer, subject string) error {
	if err := s.StartSession(ctx, u); err != nil {
		return err
	}
	s.sm.Put(ctx, sessionKeyProviderSignIn, true)
	s.sm.Put(ctx, sessionKeyProviderBinding, bindingFingerprint(issuer, subject))
	return nil
}

// SignedInThroughProvider reports whether this session came in through the
// identity provider.
func (s *Service) SignedInThroughProvider(ctx context.Context) bool {
	return s.sm.GetBool(ctx, sessionKeyProviderSignIn)
}

// providerLinkHolds reports whether a session's way in still exists.
//
// A password session always holds. A session through the provider holds while
// its account is linked to the identity it came in through: an unlink ends it
// at its next request, and so does a relink to a different identity. A
// provider session from before the fingerprint existed carries none, and of it
// only "the account is still linked" can be checked.
func (s *Service) providerLinkHolds(ctx context.Context, u model.User) bool {
	if !s.sm.GetBool(ctx, sessionKeyProviderSignIn) {
		return true
	}
	if !u.HasIdentityBinding() {
		return false
	}
	fp := s.sm.GetString(ctx, sessionKeyProviderBinding)
	if fp == "" {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(fp), []byte(bindingFingerprint(u.Issuer, u.Subject))) == 1
}

// bindingFingerprint is a one-way digest of a provider identity.
func bindingFingerprint(issuer, subject string) string {
	sum := sha256.Sum256([]byte(issuer + "\x00" + subject))
	return hex.EncodeToString(sum[:])
}

// withinAbsoluteLifetime reports whether the session was authenticated less
// than one lifetime ago.
//
// The session manager enforces its own deadline as well; this is the second,
// independent barrier, and it is the one a test can move a clock against. A
// session with no stamp at all -- written by nothing this package does -- is
// treated as expired, because failing towards "log in again" costs a login and
// failing the other way costs the session limit.
func (s *Service) withinAbsoluteLifetime(ctx context.Context) bool {
	stamp := s.sm.GetInt64(ctx, sessionKeyAuthenticatedAt)
	if stamp == 0 {
		return false
	}
	return s.now().Before(time.Unix(0, stamp).Add(s.lifetime))
}

// InvalidateUser ends every session of one account except keep.
//
// This used to delete every session record there was, on the reasoning that
// the instance has exactly one operator and every live session is therefore
// theirs. It has had accounts and roles since, and the reasoning stayed: any
// account changing its own password -- a reader will do -- signed everybody
// else out, and took the sign-ins that were mid-way through the identity
// provider with them. The other half was missing altogether: an admin
// resetting somebody's password, which is what one does about an account
// that is no longer trusted, ended none of that account's sessions.
//
// There is no per-user index, so the records are read and each one's owner is
// taken from its own data. A record that does not decode is left alone: it
// cannot be said to be this account's, and it authenticates nobody.
func (s *Service) InvalidateUser(ctx context.Context, user model.UserID, keep string) error {
	records, err := s.store.Sessions().List(ctx)
	if err != nil {
		return fmt.Errorf("auth: list sessions: %w", err)
	}
	for _, rec := range records {
		if rec.ID == keep {
			continue
		}
		_, values, err := s.sm.Codec.Decode(rec.Data)
		if err != nil {
			continue
		}
		if owner, _ := values[sessionKeyUser].(string); owner != string(user) {
			continue
		}
		if err := s.store.Sessions().Delete(ctx, rec.ID); err != nil {
			return fmt.Errorf("auth: delete session: %w", err)
		}
	}
	return nil
}
