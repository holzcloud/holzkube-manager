// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/secretval"
	"github.com/holzcloud/holzkube-manager/internal/store"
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

// updateAttempts is how often a write is tried while others write the same
// record.
const updateAttempts = 3

// SettingsConfig keeps the setting on the settings record.
type SettingsConfig struct {
	st  store.SettingsStore
	now func() time.Time
}

// NewSettingsConfig is the ConfigStore of the daemon.
func NewSettingsConfig(st store.SettingsStore, now func() time.Time) *SettingsConfig {
	if now == nil {
		now = time.Now
	}
	return &SettingsConfig{st: st, now: now}
}

// record reads the settings record; none yet is an empty one.
func (c *SettingsConfig) record(ctx context.Context) (model.Settings, error) {
	rec, err := c.st.Get(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return model.Settings{}, nil
	}
	if err != nil {
		return model.Settings{}, fmt.Errorf("alerting: read the settings: %w", err)
	}
	return rec, nil
}

// Load implements ConfigStore. Nothing set up is an inactive Config.
func (c *SettingsConfig) Load(ctx context.Context) (Config, error) {
	rec, err := c.record(ctx)
	if err != nil {
		return Config{}, err
	}
	return fromRecord(rec.Alerting), nil
}

// Update implements ConfigStore. It writes with the revision it read, so what
// somebody else stored on the record in between is not overwritten.
func (c *SettingsConfig) Update(ctx context.Context, fn func(Config) (Config, error)) (Config, error) {
	var conflict error
	for range updateAttempts {
		rec, err := c.record(ctx)
		if err != nil {
			return Config{}, err
		}
		next, err := fn(fromRecord(rec.Alerting))
		if err != nil {
			return Config{}, err
		}
		next.ChangedAt = c.now().UTC()
		rec.Alerting = toRecord(next)

		_, err = c.st.Put(ctx, rec)
		switch {
		case err == nil:
			return next, nil
		case !errors.Is(err, store.ErrConflict):
			return Config{}, fmt.Errorf("alerting: write the settings: %w", err)
		}
		conflict = err
	}
	return Config{}, fmt.Errorf("alerting: write the settings: %w", conflict)
}

// fromRecord and toRecord are the one place the address enters its type and
// leaves it.
func fromRecord(r *model.AlertingSettings) Config {
	if r == nil {
		return Config{}
	}
	c := Config{URL: secretval.New(r.URL), Enabled: r.Enabled, ChangedAt: r.ChangedAt}
	if len(r.DisabledKinds) > 0 {
		c.DisabledKinds = make(map[Kind]bool, len(r.DisabledKinds))
		for _, k := range r.DisabledKinds {
			c.DisabledKinds[Kind(k)] = true
		}
	}
	return c
}

func toRecord(c Config) *model.AlertingSettings {
	r := &model.AlertingSettings{URL: c.URL.Reveal(), Enabled: c.Enabled, ChangedAt: c.ChangedAt}
	for _, k := range slices.Sorted(maps.Keys(c.DisabledKinds)) {
		if c.DisabledKinds[k] {
			r.DisabledKinds = append(r.DisabledKinds, string(k))
		}
	}
	return r
}

// validate checks a change before anything is read or written.
func (u Update) validate() error {
	// An empty address is the way to remove it, which ParseTarget refuses.
	if u.URL != nil && u.URL.IsSet() {
		if _, err := ParseTarget(*u.URL); err != nil {
			reason := reasonForm
			var refused *URLError
			if errors.As(err, &refused) {
				reason = refused.Reason
			}
			return &ValidationError{Field: "url", Reason: reason}
		}
	}
	if u.DisabledKinds != nil {
		for _, k := range *u.DisabledKinds {
			if !slices.Contains(Kinds(), k) {
				return &ValidationError{Field: "disabled_kinds", Reason: "contains a kind this version does not know"}
			}
		}
	}
	return nil
}

// apply is the setting after the change.
func (u Update) apply(c Config) Config {
	first := !c.URL.IsSet()
	if u.URL != nil {
		c.URL = *u.URL
	}
	switch {
	case u.Enabled != nil:
		c.Enabled = *u.Enabled
	// Somebody who enters an address wants to hear from it.
	case first && c.URL.IsSet():
		c.Enabled = true
	}
	if u.DisabledKinds != nil {
		c.DisabledKinds = make(map[Kind]bool, len(*u.DisabledKinds))
		for _, k := range *u.DisabledKinds {
			c.DisabledKinds[k] = true
		}
	}
	return c
}

// Configure changes the setting and returns the view of the result.
//
// A channel that becomes active starts like a first time: what stands then is
// recorded, not reported one by one. A new address is confirmed by one message
// that names what is open, and what was on its way to the old one is dropped.
func (s *Service) Configure(ctx context.Context, u Update) (View, error) {
	if err := u.validate(); err != nil {
		return View{}, err
	}
	if err := s.change(ctx, u); err != nil {
		return View{}, err
	}
	s.Poke()
	return s.View(ctx)
}

// change stores the setting and marks the state, under the lock a pass reads
// both with.
func (s *Service) change(ctx context.Context, u Update) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var before Config
	after, err := s.deps.Config.Update(ctx, func(c Config) (Config, error) {
		before = c
		return u.apply(c), nil
	})
	if err != nil {
		return err
	}

	activated := !before.Active() && after.Active()
	moved := !before.URL.Equal(after.URL)
	switch {
	case !after.URL.IsSet():
		s.st.SetupPending = false
		s.discard()
	case activated || moved:
		s.st.SetupPending = true
		if activated {
			s.st.Baselined = false
		}
		s.st.RetryNotBefore = time.Time{}
		s.discard()
	// A kind that is switched off says nothing, also not in another attempt of
	// something put together before. What else was in it is found again.
	case !after.Active(), says(s.st.Pending, switchedOff(before, after)):
		s.discard()
	}
	s.persist()
	return nil
}

// switchedOff are the kinds that were watched before a change and are not after.
func switchedOff(before, after Config) []Kind {
	var out []Kind
	for _, k := range Kinds() {
		if before.KindEnabled(k) && !after.KindEnabled(k) {
			out = append(out, k)
		}
	}
	return out
}

// says reports whether a document may say something about one of these kinds.
func says(d *Delivery, kinds []Kind) bool {
	if d == nil || len(kinds) == 0 {
		return false
	}
	// A confirmation names what was open in lines that do not say their kind.
	return len(d.Lines) > 0 || slices.ContainsFunc(d.Events, func(e Event) bool {
		return slices.Contains(kinds, e.Kind)
	})
}
