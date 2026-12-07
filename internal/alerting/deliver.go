// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"context"
	"log/slog"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/secretval"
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

// next says what to send in this pass. Called with mu held.
func (s *Service) next(cfg Config, now time.Time) (outgoing, bool) {
	if !cfg.Active() {
		return outgoing{}, false
	}
	if !s.st.Baselined {
		s.tracker.Baseline(now)
	}
	if s.st.Pending == nil {
		s.tracker.Compose(s.tracker.Derive(now), now)
	}
	p := s.st.Pending
	if p == nil || now.Before(p.NextAttemptAt) {
		return outgoing{}, false
	}
	return outgoing{delivery: *p, address: cfg.URL}, true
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
	p.Attempts++
	p.LastClass, p.LastStatus = string(res.Class), res.Status
	if !res.OK() {
		p.NextAttemptAt = now.Add(RetryGaps[0])
		s.log.Info("alerting: a delivery attempt failed", slog.String("class", string(res.Class)),
			slog.Int("status", res.Status), slog.Int("attempts", p.Attempts))
		return
	}
	s.log.Info("alerting: a document was delivered", slog.String("kind", p.Kind),
		slog.Int("events", len(p.Events)), slog.Int("attempts", p.Attempts))
	s.tracker.Resolve(Outcome{Delivered: true, Class: string(res.Class), Status: res.Status}, now)
}
