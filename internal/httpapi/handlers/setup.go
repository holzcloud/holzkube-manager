// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/auth"
	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store"
)

const (
	minUsernameLen = 3
	maxUsernameLen = 64
	minPasswordLen = 12
)

type setupRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`

	// SetupToken is the one-time token the daemon wrote to its journal. It is
	// only checked when the daemon asked for one.
	SetupToken string `json:"setup_token"`
}

type setupResponse struct {
	ID       model.UserID `json:"id"`
	Username string       `json:"username"`
}

// SetupRoutes serves the first-run wizard that creates the one operator account.
func SetupRoutes(d httpapi.Deps) []httpapi.Route {
	return []httpapi.Route{
		{
			Method:          http.MethodPost,
			Pattern:         "/api/v1/setup",
			RequiresSession: false,
			Action:          "setup.create",
			Handler:         handler(func(w http.ResponseWriter, r *http.Request) { createFirstUser(d, w, r) }),
		},
	}
}

// reservedActors are the audit `actor` tokens no operator account may take.
//
// Only the flat token needs a rule. `job:<id>`, the other reserved shape,
// cannot collide with anything: the prefix and its colon are what make it
// unmistakable, which is half of why that shape was chosen.
var reservedActors = []string{"system"}

// isReservedActor reports whether a username would collide with a reserved
// audit actor. The comparison is case-insensitive, because two records reading
// "system" and "System" are not distinguishable to the person reading them a
// year later, which is the only reader the archive has.
func isReservedActor(username string) bool {
	for _, r := range reservedActors {
		if strings.EqualFold(username, r) {
			return true
		}
	}
	return false
}

var setupMu sync.Mutex

func createFirstUser(d httpapi.Deps, w http.ResponseWriter, r *http.Request) {
	// Setup creates the account that owns this instance, and it is reachable
	// before any credential exists. On the public address that is a race
	// anybody can enter: whoever loads the page first becomes the operator of
	// a tool the threat model calls equivalent to root on every managed node.
	//
	// An SSO-only host is by definition the exposed one, so setup is refused
	// there. The wizard runs on the local network, which is the same boundary
	// the break-glass account and the first identity binding already sit
	// behind.
	if d.SSOOnly(r) {
		httpapi.WriteProblem(w, r, httpapi.Forbidden("setup.sso-only",
			"The first account has to be created from the local network, not over the public address."))
		return
	}

	var req setupRequest
	if err := decodeJSON(w, r, &req); err != nil {
		httpapi.WriteProblem(w, r, httpapi.Validation("The request body could not be read as a setup request."))
		return
	}

	if d.SetupToken != "" && subtle.ConstantTimeCompare([]byte(req.SetupToken), []byte(d.SetupToken)) != 1 {
		httpapi.WriteProblem(w, r, httpapi.Forbidden("setup.token",
			"The setup token is missing or wrong. It is in the daemon's journal, written when it started."))
		return
	}

	username := strings.TrimSpace(req.Username)
	var fieldErrs []httpapi.FieldError
	if len(username) < minUsernameLen || len(username) > maxUsernameLen {
		fieldErrs = append(fieldErrs, httpapi.FieldError{
			Field:  "username",
			Reason: "must be between 3 and 64 characters",
		})
	}
	if isReservedActor(username) {
		// `system` is a reserved audit actor (docs/api-contract.md, "Actor
		// vocabulary"), and `actor` is part of the hash chain in an archive
		// with unlimited retention. A record whose actor is ambiguous between
		// the process and a person cannot be disambiguated later, so the
		// collision is closed at the only moment it is cheap: before the
		// account exists.
		fieldErrs = append(fieldErrs, httpapi.FieldError{
			Field:  "username",
			Reason: "is reserved: the audit log uses it to mean a mutation the process itself initiated",
		})
	}
	if len(req.Password) < minPasswordLen {
		fieldErrs = append(fieldErrs, httpapi.FieldError{
			Field:  "password",
			Reason: "must be at least 12 characters",
		})
	}
	if len(fieldErrs) > 0 {
		httpapi.WriteProblem(w, r, httpapi.Validation("The account details are not valid.", fieldErrs...))
		return
	}

	// The check and the create are one step. Two concurrent first requests both
	// saw an empty list and both created an admin; the wizard is not hot, so
	// serialising it costs nothing.
	setupMu.Lock()
	defer setupMu.Unlock()

	users, err := d.Store.Users().List(r.Context())
	if err != nil {
		httpapi.WriteInternal(w, r, d.Logger, err)
		return
	}
	if model.HasPerson(users) {
		// Actively refuse rather than merely hide the route. A route
		// that is only hidden is still a route; a 409 is a fact a client can
		// act on and a reviewer can test.
		httpapi.WriteProblem(w, r, httpapi.Conflict("setup.already-completed",
			"An operator account already exists. Setup can only run once."))
		return
	}

	// Service accounts may be there already: a break-glass token minted before
	// anybody ran the wizard is one. The name still has to be free.
	if _, err := d.Auth.FindByUsername(r.Context(), username); err == nil {
		httpapi.WriteProblem(w, r, httpapi.Conflict("conflict.username-taken",
			"Another account already has that username."))
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		httpapi.WriteInternal(w, r, d.Logger, err)
		return
	}

	hash, err := auth.Hash(req.Password)
	if err != nil {
		httpapi.WriteInternal(w, r, d.Logger, err)
		return
	}

	id, err := newID()
	if err != nil {
		httpapi.WriteInternal(w, r, d.Logger, err)
		return
	}

	created, err := d.Store.Users().Put(r.Context(), model.User{
		ID:           model.UserID(id),
		Username:     username,
		PasswordHash: hash,
		// The first account is an admin, and there is nothing to decide here:
		// it is the only account, so any other role would leave an instance
		// nobody can manage. The wizard does not ask, because a wizard that
		// offered the choice would be offering the operator a way to lock
		// themselves out on the first screen.
		Role:      model.RoleAdmin,
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		httpapi.WriteInternal(w, r, d.Logger, err)
		return
	}

	// Read first: a token account may have written settings already, and what
	// it wrote stays.
	settings, err := d.Store.Settings().Get(r.Context())
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		httpapi.WriteInternal(w, r, d.Logger, err)
		return
	}
	settings.SetupCompleted = true
	settings.CreatedAt = time.Now().UTC()
	if _, err := d.Store.Settings().Put(r.Context(), settings); err != nil {
		httpapi.WriteInternal(w, r, d.Logger, err)
		return
	}

	if err := d.Auth.StartSession(r.Context(), created); err != nil {
		httpapi.WriteInternal(w, r, d.Logger, err)
		return
	}

	writeJSON(w, http.StatusCreated, setupResponse{ID: created.ID, Username: created.Username})
}

// newID returns an opaque 128-bit identifier. Identifiers are opaque so that no
// caller can derive one from a username and address another operator's record.
func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
