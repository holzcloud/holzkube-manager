// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"bytes"
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/host"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

const (
	// DefaultEvery is the time between two passes.
	DefaultEvery = 30 * time.Second

	// TestMinGap is the least time between two test messages, so that a button
	// cannot be used to flood somebody.
	TestMinGap = 10 * time.Second
)

// Deps is what the service needs from the rest of the program.
type Deps struct {
	// Machines and Clusters are the inventory's views, the ones /metrics is
	// drawn from.
	Machines func(ctx context.Context) ([]inventory.MachineView, error)
	Clusters func(ctx context.Context) ([]inventory.ClusterView, error)

	Records func(ctx context.Context) (Records, error)
	Jobs    func(ctx context.Context) ([]model.Job, error)

	// Host is nil when there is no host reader.
	Host func() (host.Snapshot, bool)

	Config ConfigStore

	// StatePath is StatePath of the data directory. Read and Write are
	// fsstore.ReadFile and fsstore.WriteFileAtomic in the daemon.
	StatePath string
	Read      func(path string) ([]byte, error)
	Write     func(path string, data []byte) error

	Sender Deliverer

	// DryRun sends nothing and writes nothing.
	DryRun bool

	// Now defaults to time.Now.
	Now func() time.Time

	// NewID is for tests; nil means random.
	NewID func() string

	// Log gets fixed messages, with kinds, counts and classes. Never the text
	// of an error and never an address. Nil means discard.
	Log *slog.Logger

	// Every is the time between passes. Zero means DefaultEvery.
	Every time.Duration
}

// Service watches the read model, remembers what was told and tells what
// changed.
type Service struct {
	deps     Deps
	log      *slog.Logger
	hardware *HardwareCache
	poke     chan struct{}

	// passMu keeps passes one after the other, so that no document is on its
	// way twice.
	passMu sync.Mutex

	// mu protects what follows. It is not held while a document is sent: the
	// card must not wait for the other end.
	mu      sync.Mutex
	st      *State
	tracker *Tracker

	// written is the state as it is on disk, so that a pass that changed
	// nothing writes nothing: the file lives on an SD card.
	written []byte

	// testedAt is when the last test message was started.
	testedAt time.Time

	// judgedAt is when the last pass was taken into the state, and zero until
	// the first one of this process.
	judgedAt time.Time
}

// New builds the service and reads the stored state.
func New(d Deps) *Service {
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Every == 0 {
		d.Every = DefaultEvery
	}

	if d.NewID == nil {
		d.NewID = randomID
	}

	st, how := LoadState(d.StatePath, d.Read, d.Log)
	var written []byte
	if how == (Loaded{}) {
		written, _ = st.Encode()
	}
	// Made once and then kept: the first pass writes it, before anything is
	// sent under it.
	if st.NodeKey == "" {
		st.NodeKey = newNodeKey()
	}
	s := &Service{
		deps:     d,
		log:      d.Log,
		hardware: NewHardwareCache(d.Now),
		poke:     make(chan struct{}, 1),
		st:       st,
		tracker:  NewTracker(st, d.NewID),
		written:  written,
	}
	// The daemon was not running between the last pass and now.
	s.tracker.forgetHolds()
	return s
}

// now has no monotonic reading, so that it compares with the stored times the
// way they compare with each other.
func (s *Service) now() time.Time { return s.deps.Now().UTC() }

// Run makes a pass firstAfter from now, then every period and on every Poke,
// until ctx ends.
//
// ctx is the daemon's and has no deadline of its own, so nothing here may count
// on one: the sender gives every attempt its own. The drift watch once handed
// such a context to a client that refuses calls without a deadline, and every
// test passed, because every test ran under one.
func (s *Service) Run(ctx context.Context, firstAfter time.Duration) {
	timer := time.NewTimer(firstAfter)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			s.Tick(ctx)
			timer.Reset(s.deps.Every)
		case <-s.poke:
			s.Tick(ctx)
		}
	}
}

// Poke asks for a pass out of turn. It never blocks.
func (s *Service) Poke() {
	select {
	case s.poke <- struct{}{}:
	default:
	}
}

// ObserveHardware takes what the history sampler read from one node. It must
// not hold the sampler up.
func (s *Service) ObserveHardware(id model.MachineID, v inventory.HardwareView, err error) {
	s.hardware.Observe(id, v, err)
}

// Tick makes one pass: read, judge, and send at most one document.
func (s *Service) Tick(ctx context.Context) {
	s.passMu.Lock()
	defer s.passMu.Unlock()

	// A source that cannot be read skips the whole pass. An empty list in its
	// place would read as "all of that is gone".
	in, failed := s.read(ctx)
	if failed != "" {
		s.log.Warn("alerting: the pass was skipped, a source could not be read",
			slog.String("source", failed))
		return
	}
	if out, ok := s.judge(ctx, in); ok {
		s.attempt(ctx, out)
	}
}

// read gathers the input of one pass, or names the source that failed.
func (s *Service) read(ctx context.Context) (in Input, failed string) {
	var err error
	if in.Machines, err = s.deps.Machines(ctx); err != nil {
		return in, "machines"
	}
	if in.Clusters, err = s.deps.Clusters(ctx); err != nil {
		return in, "clusters"
	}
	if in.Records, err = s.deps.Records(ctx); err != nil {
		return in, "records"
	}
	if in.Jobs, err = s.deps.Jobs(ctx); err != nil {
		return in, "jobs"
	}
	in.Hardware = s.hardware.Snapshot()
	if s.deps.Host != nil {
		in.Host = &HostReading{}
		if snap, ok := s.deps.Host(); ok {
			in.Host.At, in.Host.Health = snap.At, snap.Health
		}
	}
	return in, ""
}

// judge takes the pass into the state and returns the document to try now, if
// there is one.
func (s *Service) judge(ctx context.Context, in Input) (outgoing, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Read under the lock: a pass must not act on a setting that was replaced
	// while it was reading the nodes.
	cfg, err := s.deps.Config.Load(ctx)
	if err != nil {
		s.log.Warn("alerting: the pass was skipped, the setting could not be read")
		return outgoing{}, false
	}

	now := s.now()
	// No pass for a while, or a clock that went forward or back since the last
	// one.
	if gap := now.Sub(s.judgedAt); !s.judgedAt.IsZero() && (gap < 0 || gap > unwatchedAfter*s.deps.Every) {
		s.tracker.forgetHolds()
	}
	s.judgedAt = now

	in.Now, in.Firing, in.NodeKey = now, s.tracker.IsFiring, s.st.NodeKey
	s.tracker.Apply(Assess(in), now, cfg.KindEnabled)

	keep := make(map[model.MachineID]bool, len(in.Machines))
	for _, m := range in.Machines {
		keep[m.ID] = true
	}
	s.hardware.Prune(keep)

	out, ok := s.next(cfg, now)
	// After composing and before sending: a daemon that stops in between sends
	// the same document again.
	s.persist()
	return out, ok
}

// persist writes the state when it differs from what is on disk. Comparing the
// bytes catches every change, whoever made it. Called with mu held.
func (s *Service) persist() {
	data, err := s.st.Encode()
	if err != nil {
		s.log.Warn("alerting: the state could not be encoded")
		return
	}
	if s.deps.DryRun || bytes.Equal(data, s.written) {
		return
	}
	if err := s.deps.Write(s.deps.StatePath, data); err != nil {
		s.log.Warn("alerting: the state could not be written")
		return
	}
	s.written = data
}
