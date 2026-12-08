// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"
)

var (
	// ErrNotConfigured refuses a test message with nowhere to go.
	ErrNotConfigured = errors.New("alerting: no webhook address is set")

	// ErrDryRun refuses a test message in a dry run.
	ErrDryRun = errors.New("alerting: this instance runs with --dry-run and sends nothing")
)

// TooSoonError refuses a test message right after another.
type TooSoonError struct{ RetryAfter time.Duration }

func (e *TooSoonError) Error() string { return "alerting: a test message was sent a moment ago" }

// TestResult is how a test message went. Class is one of the fixed words, never
// a text of an error or of the other end.
type TestResult struct {
	At     time.Time `json:"at"`
	OK     bool      `json:"ok"`
	Class  string    `json:"class"`
	Status int       `json:"status"`
}

// The words for View.State, in the order they take precedence.
const (
	viewNotSetUp = "not-set-up"
	viewPaused   = "paused"
	viewDryRun   = "dry-run"
	viewOn       = "on"
)

// View is what the settings card is shown. Lists are never null.
//
// No field of it, or of its parts, carries the address or anything taken from
// it but where it goes.
type View struct {
	State      string `json:"state"`
	Configured bool   `json:"configured"`
	Enabled    bool   `json:"enabled"`
	DryRun     bool   `json:"dry_run"`

	// Target is null without an address.
	Target *TargetView `json:"target"`

	// Kinds are all of them, in the order of Kinds.
	Kinds []KindView `json:"kinds"`

	ChangedAt time.Time `json:"changed_at,omitzero"`

	// Delivering is null when nothing is on its way.
	Delivering   *DeliveringView `json:"delivering"`
	LastDelivery *DeliveryView   `json:"last_delivery"`
	LastTest     *DeliveryView   `json:"last_test"`

	// Open is what is open now, critical first.
	Open []OpenView `json:"open"`

	// Events are the newest first.
	Events []EventView `json:"events"`
}

// TargetView is where the address goes.
type TargetView struct {
	Display  string `json:"display"`
	Scheme   string `json:"scheme"`
	Host     string `json:"host"`
	Port     string `json:"port"`
	Plain    bool   `json:"plain"`
	Loopback bool   `json:"loopback"`
}

// KindView is one switch.
type KindView struct {
	Kind    Kind   `json:"kind"`
	Label   string `json:"label"`
	Enabled bool   `json:"enabled"`
}

// DeliveryView is how a delivery or a test went.
type DeliveryView struct {
	At            time.Time `json:"at"`
	OK            bool      `json:"ok"`
	Class         string    `json:"class"`
	Status        int       `json:"status"`
	Attempts      int       `json:"attempts"`
	NextAttemptAt time.Time `json:"next_attempt_at,omitzero"`
}

// DeliveringView is the document on its way.
type DeliveringView struct {
	At            time.Time `json:"at"`
	Attempts      int       `json:"attempts"`
	NextAttemptAt time.Time `json:"next_attempt_at,omitzero"`
	Class         string    `json:"class"`
}

// OpenView is a condition that is open.
type OpenView struct {
	Kind      Kind      `json:"kind"`
	Severity  Severity  `json:"severity"`
	Sentence  string    `json:"sentence"`
	Since     time.Time `json:"since,omitzero"`
	Announced bool      `json:"announced"`
}

// EventView is one line of the list.
type EventView struct {
	ID         string     `json:"id"`
	At         time.Time  `json:"at"`
	Kind       Kind       `json:"kind"`
	Transition Transition `json:"transition"`
	Severity   Severity   `json:"severity"`
	Sentence   string     `json:"sentence"`
	Delivery   string     `json:"delivery"`
}

// View is the setting and what became of it.
func (s *Service) View(ctx context.Context) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.deps.Config.Load(ctx)
	if err != nil {
		return View{}, fmt.Errorf("alerting: read the setting: %w", err)
	}

	v := View{
		Configured:   cfg.URL.IsSet(),
		Enabled:      cfg.Enabled,
		DryRun:       s.deps.DryRun,
		ChangedAt:    cfg.ChangedAt,
		LastDelivery: deliveryView(s.st.LastDelivery),
		LastTest:     deliveryView(s.st.LastTest),
		Kinds:        []KindView{},
		Open:         []OpenView{},
		Events:       []EventView{},
	}
	switch {
	case !v.Configured:
		v.State = viewNotSetUp
	case !cfg.Enabled:
		v.State = viewPaused
	case s.deps.DryRun:
		v.State = viewDryRun
	default:
		v.State = viewOn
	}
	if t, err := ParseTarget(cfg.URL); err == nil {
		v.Target = &TargetView{
			Display: t.Display(), Scheme: t.Scheme, Host: t.Host, Port: t.Port,
			Plain: t.Plain, Loopback: t.Loopback,
		}
	}
	for _, k := range Kinds() {
		v.Kinds = append(v.Kinds, KindView{Kind: k, Label: KindLabel(k), Enabled: cfg.KindEnabled(k)})
	}
	if p := s.st.Pending; p != nil {
		v.Delivering = &DeliveringView{
			At: p.CreatedAt, Attempts: p.Attempts, NextAttemptAt: p.NextAttemptAt, Class: p.LastClass,
		}
	}
	for _, o := range s.tracker.OpenConditions(s.now()) {
		v.Open = append(v.Open, OpenView(o))
	}
	for _, e := range slices.Backward(s.st.Ring) {
		v.Events = append(v.Events, EventView{
			ID: e.ID, At: e.At, Kind: e.Kind, Transition: e.Transition, Severity: e.Severity,
			Sentence: e.Sentence, Delivery: e.Delivery,
		})
	}
	return v, nil
}

func deliveryView(r *DeliveryRecord) *DeliveryView {
	if r == nil {
		return nil
	}
	return &DeliveryView{
		At: r.At, OK: r.OK, Class: r.Class, Status: r.Status,
		Attempts: r.Attempts, NextAttemptAt: r.NextAttemptAt,
	}
}

// SendTest sends one test message to the stored address, once.
//
// It takes no address on purpose: a way to try one that is not saved would be a
// way to make this machine post to anything. A paused channel can be tried.
// Nothing about the conditions changes; a success ends the wait after a failure,
// since the other end is evidently back: also that of a document still on its
// way, which a pass out of turn then sends.
func (s *Service) SendTest(ctx context.Context) (TestResult, error) {
	if s.deps.DryRun {
		return TestResult{}, ErrDryRun
	}
	delivery, out, err := s.prepareTest(ctx)
	if err != nil {
		return TestResult{}, err
	}
	body, err := Build(delivery)
	if err != nil {
		return TestResult{}, err
	}
	res := s.deps.Sender.Send(ctx, out.address, body)
	result := TestResult{At: delivery.CreatedAt, OK: res.OK(), Class: string(res.Class), Status: res.Status}
	// Given up by the caller: it says nothing about the other end.
	if res.Class == ClassCancelled {
		return result, nil
	}
	s.log.Info("alerting: a test message was sent",
		slog.String("class", result.Class), slog.Int("status", result.Status))

	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.LastTest = &DeliveryRecord{
		At: result.At, OK: result.OK, Class: result.Class, Status: result.Status,
		Attempts: 1, DeliveryID: delivery.ID,
	}
	if result.OK {
		s.st.RetryNotBefore = time.Time{}
		if s.st.LastDelivery != nil {
			s.st.LastDelivery.NextAttemptAt = time.Time{}
		}
		if p := s.st.Pending; p != nil {
			p.NextAttemptAt = time.Time{}
		}
		// It never blocks, and the pass waits for the lock held here.
		s.Poke()
	}
	s.persist()
	return result, nil
}

// prepareTest claims the turn for a test message and says where it goes.
func (s *Service) prepareTest(ctx context.Context) (Delivery, outgoing, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.deps.Config.Load(ctx)
	if err != nil {
		return Delivery{}, outgoing{}, fmt.Errorf("alerting: read the setting: %w", err)
	}
	if !cfg.URL.IsSet() {
		return Delivery{}, outgoing{}, ErrNotConfigured
	}
	now := s.now()
	if wait := s.testedAt.Add(TestMinGap); waiting(now, wait, TestMinGap) {
		return Delivery{}, outgoing{}, &TooSoonError{RetryAfter: wait.Sub(now)}
	}
	s.testedAt = now

	d := Delivery{
		ID: "d_" + s.deps.NewID(), Kind: DocumentTest, Purpose: PurposeManual, CreatedAt: now,
		Open: len(s.tracker.OpenConditions(now)),
	}
	return d, outgoing{address: cfg.URL}, nil
}

// ChannelStat is the standing of the channel, for the metrics.
type ChannelStat struct {
	// Active says documents go out: there is an address, the channel is on and
	// this is not a dry run.
	Active bool

	// Open is the number of open conditions of every kind, zeros included.
	Open map[Kind]int

	// LastDeliveryAge is negative when nothing ever arrived.
	LastDeliveryAge time.Duration

	// Failing says the last delivery was given up.
	Failing bool
}

// ChannelStat reads the standing at now.
func (s *Service) ChannelStat(now time.Time) ChannelStat {
	s.mu.Lock()
	defer s.mu.Unlock()

	stat := ChannelStat{
		Open:            s.tracker.Counts(now),
		LastDeliveryAge: -1,
		Failing:         s.st.LastDelivery != nil && !s.st.LastDelivery.OK,
	}
	// A setting that cannot be read is not a channel that is on. The read is of
	// a local file and has nobody to wait for.
	if cfg, err := s.deps.Config.Load(context.Background()); err == nil {
		stat.Active = cfg.Active() && !s.deps.DryRun
	}
	if !s.st.LastDeliveredAt.IsZero() {
		stat.LastDeliveryAge = max(0, now.Sub(s.st.LastDeliveredAt))
	}
	return stat
}
