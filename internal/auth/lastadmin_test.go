// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/model"
)

// A service account cannot sign in, and a break-glass token runs out. Neither
// is somebody who can manage this instance tomorrow.
func TestAServiceAccountIsNotTheOtherAdmin(t *testing.T) {
	svc, st := newTestService(t, time.Hour)
	useTestParams(t)
	person := seedCheapUser(t, st)
	ctx := context.Background()

	robot, _, err := svc.MintBreakGlass(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	if err := svc.DeleteUser(ctx, person.ID); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("delete the only person: %v, want ErrLastAdmin", err)
	}
	if _, err := svc.SetRole(ctx, robot.ID, person.ID, model.RoleReader); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("demote the only person: %v, want ErrLastAdmin", err)
	}
	// The service account itself is nobody's way in, and goes freely.
	if err := svc.DeleteUser(ctx, robot.ID); err != nil {
		t.Errorf("delete the service account: %v", err)
	}
}
