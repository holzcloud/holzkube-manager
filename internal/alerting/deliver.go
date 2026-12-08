// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"context"
	"log/slog"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/secretval"
)

const (
	// MinSpacing is the least time between two documents. Our own judgement:
	// what happens within it goes out together.
	MinSpacing = 30 * time.Second

	// MaxAttempts is how often one document is tried. Chosen by the operator.
	MaxAttempts = 4

	// HourlyRetry is how long after a document was given up the differences
	// that are still open are tried again, in a new one. Chosen by the
	// operator: a receiver that was away for an afternoon still hears.
	HourlyRetry = time.Hour
)

// RetryGaps are the waits after the first, second and third failed attempt of
// a document. Chosen by the operator.
var RetryGaps = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute}

// Deliverer puts a document on the wire. It is *Sender in the daemon.
type Deliverer interface {
	Send(ctx context.Context, address secretval.Secret, body []byte) Result
}

// outgoing is a document to try, copied out from under the lock.
type outgoing struct {
	delivery Delivery
	address  secretval.Secret
}

// waiting says until lies ahead, and no further than atMost. A time further off
// than any wait set here means the clock was moved -- a Pi's is set by the
// network some time after it starts -- and must not silence the channel.
func waiting(now, until time.Time, atMost time.Duration) bool {
	left := until.Sub(now)
	return left > 0 && left <= atMost
}

// next moves the state on by one pass and says what to send now: at most one
// document. Called with mu held.
func (s *Service) next(cfg Config, now time.Time) (outgoing, bool) {
	// A quiet channel goes on tracking, so that the card shows what is open.
	// It says nothing, and what was on its way is dropped.
	if !cfg.Active() {
		s.discard()
		return outgoing{}, false
	}

	// What already stands at a first look is recorded, not announced.
	var baseline *Baselined
	if !s.st.Baselined {
		b := s.tracker.Baseline(now)
		baseline = &b
	}
	// A dry run confirms no address: it reaches nobody.
	if s.deps.DryRun {
		s.st.SetupPending = false
	}

	switch {
	case s.st.Pending != nil:
	case waiting(now, s.st.LastDocumentAt.Add(MinSpacing), MinSpacing):
	case s.st.SetupPending:
		s.tracker.ComposeSetup(s.standing(baseline, now), now)
	case waiting(now, s.st.RetryNotBefore, HourlyRetry):
	default:
		s.tracker.Compose(s.tracker.Derive(now), now)
	}

	p := s.st.Pending
	switch {
	case p == nil:
	// A dry run is for looking at what would happen. It was decided that it
	// bothers no third party either, although it changes nothing on a node
	// when it does: what would have been sent counts as told and is listed.
	case s.deps.DryRun:
		s.tracker.Resolve(Outcome{NotSent: true, Class: string(ClassDryRun)}, now)
	case !waiting(now, p.NextAttemptAt, RetryGaps[len(RetryGaps)-1]):
		return outgoing{delivery: *p, address: cfg.URL}, true
	}
	return outgoing{}, false
}

// standing is what the setup message names: what the baseline just laid, or,
// when it was laid earlier, what is open now.
func (s *Service) standing(baseline *Baselined, now time.Time) Baselined {
	if baseline != nil {
		return *baseline
	}
	open := s.tracker.OpenConditions(now)
	b := Baselined{Count: len(open)}
	for _, o := range open {
		b.Lines = append(b.Lines, o.Sentence)
	}
	return b
}

// discard drops the document in flight without anything counting as told: what
// is still open is found again. Resolve cannot do this, as every outcome of it
// either records the events as told or as failed. Called with mu held.
func (s *Service) discard() {
	p := s.st.Pending
	if p == nil {
		return
	}
	for i := range s.st.Ring {
		if s.st.Ring[i].DeliveryID == p.ID {
			s.st.Ring[i].Delivery = DeliveryNotSent
		}
	}
	s.st.Pending = nil
}

// attempt makes one attempt at a document and takes in how it went.
func (s *Service) attempt(ctx context.Context, out outgoing) {
	// Made anew every time and from the stored document alone, so every retry
	// is the same bytes.
	body, err := Build(out.delivery)
	if err != nil {
		s.log.Warn("alerting: a document could not be built")
		return
	}
	res := s.deps.Sender.Send(ctx, out.address, body)

	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.st.Pending
	// The setting changed while it was on its way, and the document with it.
	if p == nil || p.ID != out.delivery.ID {
		return
	}
	s.record(p, res, s.now())
	s.persist()
}

// record takes in the result of an attempt. Called with mu held.
func (s *Service) record(p *Delivery, res Result, now time.Time) {
	// The daemon is stopping, which says nothing about the other end. The
	// document stays as it is and goes out after the start.
	if res.Class == ClassCancelled {
		return
	}
	p.Attempts++
	p.LastClass, p.LastStatus = string(res.Class), res.Status
	s.st.LastDocumentAt = now

	said := []any{
		slog.String("kind", p.Kind), slog.Int("events", len(p.Events)),
		slog.String("class", string(res.Class)), slog.Int("status", res.Status),
		slog.Int("attempts", p.Attempts),
	}
	outcome := Outcome{Delivered: res.OK(), Class: string(res.Class), Status: res.Status}

	switch {
	case res.OK():
		s.log.Info("alerting: a document was delivered", said...)
		s.st.RetryNotBefore = time.Time{}
		s.tracker.Resolve(outcome, now)

	case !res.Retryable() || p.Attempts >= MaxAttempts:
		s.log.Warn("alerting: a document was given up", said...)
		again := p.Kind == DocumentAttention
		s.tracker.Resolve(outcome, now)
		s.st.RetryNotBefore = now.Add(HourlyRetry)
		// A setup message is not sent again; what is open and was not told is.
		if again {
			s.st.LastDelivery.NextAttemptAt = s.st.RetryNotBefore
		}

	default:
		s.log.Info("alerting: a delivery attempt failed", said...)
		gap := RetryGaps[min(p.Attempts, len(RetryGaps))-1]
		p.NextAttemptAt = now.Add(max(gap, res.RetryAfter))
	}
}
