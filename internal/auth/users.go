// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package auth

// Account management.
//
// The rule the whole file turns on is the lockout guard: an instance must
// always have at least one admin who can sign in with a password. Every refusal
// here is a case where a single legitimate-looking action would leave nobody
// able to manage the instance, and the repair for that is a shell on the host.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store"
)

var (
	// ErrLastAdmin reports a change that would leave the instance with no
	// admin who can sign in.
	ErrLastAdmin = errors.New("auth: this is the last account that can manage this instance")

	// ErrUsernameTaken reports a username another account already has.
	ErrUsernameTaken = errors.New("auth: that username is taken")

	// ErrInvalidRole reports a role that is not one of the three.
	ErrInvalidRole = errors.New("auth: that is not a role")

	// ErrSelfDemotion reports an admin removing their own ability to manage
	// accounts. It is separate from ErrLastAdmin because the remedy is
	// different: another admin can do it, and the account itself cannot.
	ErrSelfDemotion = errors.New("auth: an account cannot take away its own admin role")
)

// Users lists the accounts, without password hashes.
//
// The hash is stripped here rather than at the HTTP boundary. A hash is not a
// password and is also not nothing -- it is the input to an offline attack --
// and the place to decide it never leaves this package is the place that reads
// it from the store, not each of the handlers that might forget.
func (s *Service) Users(ctx context.Context) ([]model.User, error) {
	users, err := s.store.Users().List(ctx)
	if err != nil {
		return nil, err
	}
	for i := range users {
		users[i].PasswordHash = ""
		users[i].Role = users[i].Role.OrAdmin()
	}
	return users, nil
}

// CreateUser adds an account.
func (s *Service) CreateUser(ctx context.Context, id, username, password string, role model.UserRole) (model.User, error) {
	username = strings.TrimSpace(username)
	if !role.Valid() {
		return model.User{}, ErrInvalidRole
	}

	if _, err := s.FindByUsername(ctx, username); err == nil {
		return model.User{}, ErrUsernameTaken
	} else if !errors.Is(err, store.ErrNotFound) {
		return model.User{}, err
	}

	hash, err := Hash(password)
	if err != nil {
		return model.User{}, fmt.Errorf("auth: hash the password: %w", err)
	}

	created, err := s.store.Users().Put(ctx, model.User{
		ID:           model.UserID(id),
		Username:     username,
		PasswordHash: hash,
		Role:         role,
		CreatedAt:    s.now().UTC(),
	})
	if err != nil {
		return model.User{}, err
	}
	created.PasswordHash = ""
	return created, nil
}

// SetRole changes one account's role.
//
// Two refusals, and they are different questions. An account may not take its
// own admin role away, because the operator doing it is one click from having
// nobody to undo it -- and the instance may not lose its last admin at all.
// Reporting them separately is what lets the interface say "ask another admin"
// in one case and "promote somebody first" in the other.
func (s *Service) SetRole(ctx context.Context, actor model.UserID, id model.UserID, role model.UserRole) (model.User, error) {
	if !role.Valid() {
		return model.User{}, ErrInvalidRole
	}

	u, err := s.store.Users().Get(ctx, id)
	if err != nil {
		return model.User{}, err
	}

	demoting := u.Role.OrAdmin() == model.RoleAdmin && role != model.RoleAdmin
	if demoting {
		if id == actor {
			return model.User{}, ErrSelfDemotion
		}
		if err := s.refuseIfLastAdmin(ctx, u); err != nil {
			return model.User{}, err
		}
	}

	u.Role = role
	saved, err := s.store.Users().Put(ctx, u)
	if err != nil {
		return model.User{}, err
	}
	saved.PasswordHash = ""
	return saved, nil
}

// DeleteUser removes an account.
//
// An account may delete itself -- that is somebody leaving, and refusing it
// would make an admin ask another admin to do a thing they are entitled to do.
// What it may not do is leave the instance with no admin.
func (s *Service) DeleteUser(ctx context.Context, id model.UserID) error {
	u, err := s.store.Users().Get(ctx, id)
	if err != nil {
		return err
	}
	if u.Role.OrAdmin() == model.RoleAdmin {
		if err := s.refuseIfLastAdmin(ctx, u); err != nil {
			return err
		}
	}
	if err := s.refuseIfLastPerson(ctx, u); err != nil {
		return err
	}
	return s.store.Users().Delete(ctx, id)
}

// SetPassword replaces an account's password without knowing the old one.
//
// It is the admin's reset, and it is deliberately not the same operation as
// the account's own change: that one asks for the current password, because
// what it defends against is a stolen session. This one cannot ask, because
// the point of it is that nobody has the old password any more.
func (s *Service) SetPassword(ctx context.Context, id model.UserID, password string) error {
	u, err := s.store.Users().Get(ctx, id)
	if err != nil {
		return err
	}
	// A service account signs in with a token and never with a password, so
	// a password set on one would be stored and mean nothing -- and the
	// answer would say it had been done.
	if u.IsService() {
		return ErrNotAPerson
	}

	hash, err := Hash(password)
	if err != nil {
		return fmt.Errorf("auth: hash the password: %w", err)
	}
	u.PasswordHash = hash
	u.SessionEpoch++

	if _, err := s.store.Users().Put(ctx, u); err != nil {
		return err
	}
	s.keepOwnSession(ctx, u)

	// A reset is what an admin does about an account they no longer trust,
	// and a session opened with the old password is the thing not trusted. It
	// used to stay open until it expired. The session doing the reset is kept
	// when it is the account's own -- an admin resetting their own password
	// this way is not signing themselves out.
	if err := s.InvalidateUser(ctx, id, s.currentToken(ctx)); err != nil {
		// As in ChangePassword: the password is written, and reporting a
		// failure here would say it was not.
		slog.ErrorContext(ctx, "password reset, but the account's sessions could not all be ended",
			slog.Any("error", err))
	}
	return nil
}

// refuseIfLastAdmin fails when target is the only person who can manage this
// instance.
//
// "Can manage" means an admin who is a person. A service account cannot sign
// in, and the break-glass token is an admin that runs out within a day: counted
// here, either let the last person be removed and left nobody. It deliberately
// does not ask whether the person has a usable password: an admin bound to an
// identity provider and no password is still an admin, and treating them as
// absent would delete the account of the person who is about to sign in. The
// case that is genuinely lost -- every admin bound to a provider that has gone
// away -- is a shell on the host, and no rule here can prevent it without
// preventing single sign-on.
func (s *Service) refuseIfLastAdmin(ctx context.Context, target model.User) error {
	// Taking a service account away takes nobody's way in with it.
	if target.IsService() {
		return nil
	}
	users, err := s.store.Users().List(ctx)
	if err != nil {
		return err
	}

	for _, u := range users {
		if u.ID != target.ID && !u.IsService() && u.Role.OrAdmin() == model.RoleAdmin {
			return nil
		}
	}
	return fmt.Errorf("%w: promote another account to admin first", ErrLastAdmin)
}

// refuseIfLastPerson fails when target is the only account a person holds,
// whatever its role. First-run setup opens when there is no person, and a
// daemon that started with one has no setup token to guard it, so removing the
// last one would let anybody who can reach the port make themselves the admin.
func (s *Service) refuseIfLastPerson(ctx context.Context, target model.User) error {
	if target.IsService() {
		return nil
	}
	users, err := s.store.Users().List(ctx)
	if err != nil {
		return err
	}
	for _, u := range users {
		if u.ID != target.ID && !u.IsService() {
			return nil
		}
	}
	return fmt.Errorf("%w: it is the only account of a person", ErrLastAdmin)
}
