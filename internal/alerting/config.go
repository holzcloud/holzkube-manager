// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"context"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/secretval"
)

// Config is the setting of the channel.
type Config struct {
	URL           secretval.Secret
	Enabled       bool
	DisabledKinds map[Kind]bool
	ChangedAt     time.Time
}

// Active says documents go out: there is an address and the channel is on.
func (c Config) Active() bool { return c.URL.IsSet() && c.Enabled }

// KindEnabled says a kind is watched. A kind nobody switched off is, also one a
// newer version brought.
func (c Config) KindEnabled(k Kind) bool { return !c.DisabledKinds[k] }

// ConfigStore keeps the setting.
type ConfigStore interface {
	Load(ctx context.Context) (Config, error)

	// Update applies fn to what is stored and writes the result, unless
	// somebody else wrote in between, in which case it starts over.
	Update(ctx context.Context, fn func(Config) (Config, error)) (Config, error)
}

// Update is a change to the setting. A nil field is left as it is.
type Update struct {
	// URL replaces the address; set to an empty secret it removes it.
	URL *secretval.Secret

	// Enabled left nil with a first address turns the channel on.
	Enabled *bool

	DisabledKinds *[]Kind
}

// ValidationError is a refused change. Reason is a fixed sentence, never built
// from the input: the input may be the address with its token.
type ValidationError struct{ Field, Reason string }

func (e *ValidationError) Error() string { return "alerting: " + e.Field + ": " + e.Reason }
