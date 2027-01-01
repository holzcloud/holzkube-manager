// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"context"
	"testing"
	"time"
)

// A request that was already running when the password was reset writes its
// session back when it finishes, after the sweep has deleted it. The account
// has to refuse that session all the same.
func TestASessionWrittenBackAfterAPasswordChangeIsNotSignedIn(t *testing.T) {
	const next = "an-entirely-new-passphrase"

	for name, change := range map[string]func(t *testing.T, svc *Service){
		"reset by an admin": func(t *testing.T, svc *Service) {
			u, err := svc.FindByUsername(context.Background(), testUsername)
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.SetPassword(context.Background(), u.ID, next); err != nil {
				t.Fatal(err)
			}
		},
		"changed by the account": func(t *testing.T, svc *Service) {
			own := runInSession(t, svc, func(ctx context.Context) {
				if _, err := svc.Login(ctx, testUsername, testPassword); err != nil {
					t.Fatal(err)
				}
			})
			after := continueSession(t, svc, own, func(ctx context.Context) {
				if err := svc.ChangePassword(ctx, testPassword, next); err != nil {
					t.Fatal(err)
				}
			})
			if !authenticatedIn(t, svc, after) {
				t.Error("the session that changed the password was signed out")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, st := newTestService(t, 24*time.Hour)
			useTestParams(t)
			seedCheapUser(t, st)

			stolen := runInSession(t, svc, func(ctx context.Context) {
				if _, err := svc.Login(ctx, testUsername, testPassword); err != nil {
					t.Fatal(err)
				}
			})
			// The request in flight: loaded before the change, saved after it.
			continueSession(t, svc, stolen, func(ctx context.Context) {
				change(t, svc)
				svc.TouchSudoWindow(ctx)
			})

			if authenticatedIn(t, svc, stolen) {
				t.Fatal("a session from before the password change is signed in again")
			}
		})
	}
}
