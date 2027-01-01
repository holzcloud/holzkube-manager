// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/config"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store/fsstore"
)

// The wizard stays open while no person can sign in, so the token that guards
// it beyond loopback has to be asked for just as long.
func TestTheSetupTokenIsAskedForWhileThereIsNoPerson(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := fsstore.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Users().Put(context.Background(), model.User{
		ID: "u-break-glass", Username: "break-glass", Kind: model.KindService, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	if firstRunToken(context.Background(), st, config.Config{Listen: "0.0.0.0:8443"}, quiet) == "" {
		t.Fatal("the wizard is open on the network and asks for no token")
	}
}
