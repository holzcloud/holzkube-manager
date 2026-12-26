// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

// Package jobs runs long-running, dangerous operations as persisted records.
//
// The whole design follows from one sentence: **a kill -9 in the middle of a
// step must never produce a doubled side effect.** Everything else here is
// what that sentence costs.
//
// A step is not a function. It is a function plus a paired read-only question
// -- "did this already happen?" -- and a step that cannot answer that question
// is marked unverifiable. The distinction is not bookkeeping:
//
//   - A verifiable step interrupted mid-flight is resumed by asking. If the
//     side effect happened, the step is skipped; if not, it runs.
//   - An unverifiable step interrupted mid-flight is **parked**, and a human
//     decides. The machine cannot know, and both guesses are wrong in a way
//     that matters: retrying a reset that already ran is a second wipe;
//     declaring it failed when it succeeded reports a node as intact that is
//     not.
//
// "Parked" is therefore not a failure mode of this engine. It is the engine's
// most important output.
//
// One mutating job runs per cluster at a time. Two operations
// overlapping on one cluster is how a reboot lands in the middle of an upgrade,
// and the lease is what makes that impossible rather than unlikely.
package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store"
	"github.com/holzcloud/holzkube-manager/internal/streamhub"
)

var (
	// ErrNotFound reports a job that is not in the store.
	ErrNotFound = errors.New("jobs: no such job")

	// ErrClusterBusy reports that another mutating job holds the cluster's
	// lease.
	ErrClusterBusy = errors.New("jobs: another job is already running on this cluster")

	// ErrUnknownKind reports a job whose kind this binary has no steps for.
	// It is what an older record meets after an upgrade removed its kind, and
	// it parks rather than fails.
	ErrUnknownKind = errors.New("jobs: unknown job kind")

	// ErrNotCancellable reports a cancel request against a job that has
	// already finished.
	ErrNotCancellable = errors.New("jobs: job is no longer running")

	// ErrCommitted reports a cancel request against a job in a part where
	// stopping would leave things worse than finishing.
	ErrCommitted = errors.New("jobs: this job cannot be cancelled at this point")

	// ErrClosed reports a submission to an engine that has been shut down.
	ErrClosed = errors.New("jobs: the engine is shutting down")
)

// Step is one unit of work plus the question that makes it safe to resume.
type Step struct {
	Name string

	// Do performs the step.
	Do func(ctx context.Context, j *model.Job) error

	// Happened answers "did this already take effect?" without changing
	// anything.
	//
	// It is nil for a step that cannot be checked, and nil is a real and
	// common answer rather than an omission: nothing a node can be asked
	// distinguishes "this node was reset five seconds ago and is booting" from
	// "this node is booting for another reason". A nil Happened makes the step
	// unverifiable, which makes an interrupted run of it a parked job.
	Happened func(ctx context.Context, j *model.Job) (bool, error)

	// NoCancel marks a step a running job cannot be cancelled during, because
	// stopping there leaves a cluster worse off than finishing.
	NoCancel bool
}

// Verifiable reports whether this step can be resumed without a human.
func (s Step) Verifiable() bool { return s.Happened != nil }

// Definition is one job kind: its steps, in order.
type Definition struct {
	Kind  JobKindDef
	Steps []Step
}

// JobKindDef is model.JobKind, re-stated so this package's registry type reads
// as a definition rather than as a string.
type JobKindDef = model.JobKind

// Builder produces the steps for one job. It is a function of the job record
// rather than a fixed list because a step closes over the job's parameters --
// which disk to wipe, whether to reboot -- and those are stored per job.
type Builder func(j model.Job) ([]Step, error)

// Deps is what the engine needs.
type Deps struct {
	Store  store.Store
	Logger *slog.Logger

	// Hub is where step progress is published, so a browser watching a job
	// sees it move. It is the same fan-out the log panels use.
	Hub *streamhub.Hub

	Now func() time.Time

	// TopicLinger is how long a finished job's topic stays on the hub for a
	// viewer that arrives just after the end. Zero means DefaultTopicLinger.
	TopicLinger time.Duration
}

// DefaultTopicLinger is how long a finished job's progress stream is kept.
const DefaultTopicLinger = 2 * time.Minute

// Engine runs jobs.
type Engine struct {
	deps Deps

	builders map[model.JobKind]Builder

	mu sync.Mutex
	// leases maps a cluster to the job currently holding it. It is in memory
	// because it is a statement about *this* process: a lease that survived a
	// crash would block every job on a cluster until somebody cleared it by
	// hand, and the record a crashed job left behind is already the thing that
	// says what happened.
	leases map[model.ClusterID]model.JobID

	// running maps a job to its cancel function, so a cancel request reaches
	// the step boundary promptly rather than at the next poll.
	running map[model.JobID]context.CancelFunc

	// committed marks a running job that is in a part it may not be cancelled
	// out of, and cancelling one a cancel has been accepted for. Both are
	// read and written under mu, so that a cancel is either refused or is
	// seen before the first such step starts.
	committed  map[model.JobID]bool
	cancelling map[model.JobID]bool

	// shutdown is cancelled by Close and by nothing else. It is what tells a
	// step that was interrupted because the process is going away (resumable,
	// Resume decides) from one the operator cancelled (finished, cancelled).
	// Both cancel the step's own context; only this one says which it was.
	shutdown       context.Context
	shutdownCancel context.CancelFunc

	wg     sync.WaitGroup
	closed bool
}

// New builds an engine.
func New(d Deps) *Engine {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	shutdown, shutdownCancel := context.WithCancel(context.Background())
	return &Engine{
		shutdown:       shutdown,
		shutdownCancel: shutdownCancel,
		deps:           d,
		builders:       map[model.JobKind]Builder{},
		leases:         map[model.ClusterID]model.JobID{},
		running:        map[model.JobID]context.CancelFunc{},
		committed:      map[model.JobID]bool{},
		cancelling:     map[model.JobID]bool{},
	}
}

// Register teaches the engine a job kind.
func (e *Engine) Register(kind model.JobKind, build Builder) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.builders[kind] = build
}

// Topic is where a job's progress is published.
func Topic(id model.JobID) streamhub.Topic { return streamhub.Topic("job:" + string(id)) }

// Progress is one entry on a job's stream.
type Progress struct {
	Job   model.JobID    `json:"job"`
	State model.JobState `json:"state"`
	Step  string         `json:"step,omitempty"`
	Index int            `json:"index"`
	Total int            `json:"total"`

	// StepState is the step's own state, so a viewer can tell "starting" from
	// "finished" without diffing two messages.
	StepState model.StepState `json:"step_state,omitempty"`

	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

// Submit creates a job and starts it if the cluster's lease is free.
//
// It returns immediately: the caller is an HTTP handler answering 202 with the
// job's id, and a destructive operation that completes inside a
// request is a destructive operation whose progress nobody can watch and whose
// failure arrives as a timeout.
func (e *Engine) Submit(ctx context.Context, j model.Job) (model.Job, error) {
	if j.Kind == "" {
		return model.Job{}, errors.New("jobs: a job needs a kind")
	}

	e.mu.Lock()
	build, known := e.builders[j.Kind]
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return model.Job{}, ErrClosed
	}
	if !known {
		return model.Job{}, fmt.Errorf("%w: %s", ErrUnknownKind, j.Kind)
	}

	steps, err := build(j)
	if err != nil {
		return model.Job{}, err
	}
	if len(steps) == 0 {
		return model.Job{}, fmt.Errorf("jobs: %s has no steps", j.Kind)
	}

	id, err := newJobID()
	if err != nil {
		return model.Job{}, err
	}

	j.ID = id
	j.State = model.JobPending
	j.Current = 0
	j.CreatedAt = e.deps.Now().UTC()
	j.Rev = 0
	j.Steps = make([]model.JobStep, 0, len(steps))
	for _, s := range steps {
		j.Steps = append(j.Steps, model.JobStep{
			Name:  s.Name,
			State: model.StepPending,
			// Recorded now, from the step list that will actually run. On
			// resume the stored value is used rather than a fresh lookup: a
			// later binary that added a check must not conclude that an older
			// interrupted step was safe to retry.
			Verifiable: s.Verifiable(),
		})
	}

	// The lease is taken before the record is written, so two concurrent
	// submissions cannot both see a free cluster.
	if err := e.acquire(j.Cluster, j.ID); err != nil {
		return model.Job{}, err
	}

	stored, err := e.deps.Store.Jobs().Put(ctx, j)
	if err != nil {
		e.release(j.Cluster, j.ID)
		return model.Job{}, err
	}

	if !e.start(stored, steps) {
		// Close won the race between the check above and the start. The record
		// is withdrawn rather than left pending with nobody to run it.
		_ = e.deps.Store.Jobs().Delete(context.WithoutCancel(ctx), stored.ID)
		e.release(j.Cluster, j.ID)
		return model.Job{}, ErrClosed
	}
	return stored, nil
}

// start runs a job in the background.
//
// The goroutine gets its own copy, and that is not defensive tidiness: a
// model.Job passed by value still shares its Steps array and its Params map
// with the caller. Submit's caller is an HTTP handler that JSON-encodes the
// returned job into its 202 while run() below is already writing
// Steps[i].State into the same backing array. The race detector caught it on
// CI, on the path every reboot, shutdown, reset, provision and upgrade takes.
//
// It reports false, having started nothing, when the engine is closed.
func (e *Engine) start(j model.Job, steps []Step) bool {
	j = j.Clone()

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return false
	}
	// Deliberately not derived from the request context: a job outlives the
	// HTTP call that asked for it, and a reboot that stopped because the
	// operator closed the tab would be the worst kind of half-done.
	runCtx, cancel := context.WithCancel(e.shutdown)
	e.running[j.ID] = cancel
	e.mu.Unlock()

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer func() {
			e.mu.Lock()
			delete(e.running, j.ID)
			delete(e.committed, j.ID)
			delete(e.cancelling, j.ID)
			e.mu.Unlock()
			e.release(j.Cluster, j.ID)
		}()

		e.run(runCtx, j, steps)
		e.dropTopicLater(j.ID)
	}()
	return true
}

// Busy reports whether a job is executing in this process right now.
//
// It is what a restart of the daemon has to ask first. A job in a step is
// interrupted by one: at best Resume picks it up afterwards, at worst the step
// cannot be verified and the job is parked for a person. The update that runs
// every hour restarts the daemon, and it used to do so without asking.
//
// It answers from memory and reads nothing, because the route that carries it
// answers before authentication. A parked job is not busy: nothing is
// executing, and it would otherwise hold off every update until somebody
// decided about it.
func (e *Engine) Busy() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.running) > 0
}

// dropTopicLater forgets a finished job's stream once the linger has passed. A
// job left running or parked by a shutdown keeps its topic: it is not over.
func (e *Engine) dropTopicLater(id model.JobID) {
	if e.deps.Hub == nil {
		return
	}
	final, err := e.deps.Store.Jobs().Get(context.WithoutCancel(e.shutdown), id)
	if err != nil || !final.State.Terminal() {
		return
	}
	linger := e.deps.TopicLinger
	if linger <= 0 {
		linger = DefaultTopicLinger
	}
	hub := e.deps.Hub
	time.AfterFunc(linger, func() { hub.Drop(Topic(id)) })
}

// run executes a job's steps, persisting before and after each one.
//
// Two writes per step is the price of being able to say anything after a
// crash. The alternative -- writing once at the end -- makes every
// interruption indistinguishable from every other.
func (e *Engine) run(ctx context.Context, j model.Job, steps []Step) {
	j.State = model.JobRunning
	j.StartedAt = e.deps.Now().UTC()
	j = e.save(ctx, j)
	e.publish(j, "", model.StepPending, "")

	for i := j.Current; i < len(steps); i++ {
		// The cancel check is at the step boundary and nowhere else.
		// Cancelling inside a step would leave exactly the ambiguity this
		// engine exists to avoid.
		cancelled, reason := e.cancelRequested(ctx, j)
		if e.shutdown.Err() != nil && !cancelled {
			// The process is going away at a boundary and nobody asked for a
			// cancel. The job stays as it is for Resume.
			e.deps.Logger.Info("job interrupted by shutdown at a step boundary",
				slog.String("job", string(j.ID)))
			return
		}
		if !cancelled && !e.enter(j.ID, steps[i].NoCancel) {
			cancelled, reason = true, "the job was cancelled"
		}
		if cancelled {
			e.finishCancelled(j, steps[i].Name, model.StepPending, reason)
			return
		}

		j.Current = i
		j.Steps[i].State = model.StepRunning
		j.Steps[i].StartedAt = e.deps.Now().UTC()
		// This write is the one Resume reasons from, and so it is the one
		// write that is not allowed to fail quietly. A step whose "running"
		// was never recorded and that is then interrupted reads, after a
		// restart, as a step that never started: Resume runs it as new, and
		// for a step with no Happened -- a wipe -- that is the second wipe
		// this engine exists to prevent. So the step does not start: the job
		// fails before the side effect, which is the one outcome that is
		// certain about the node.
		saved, err := e.saveChecked(ctx, j)
		if err != nil {
			j.Steps[i].State = model.StepFailed
			j.Steps[i].Detail = "not started: holzkube-manager could not record that this step was starting (" +
				err.Error() + "), and a step that is not on record cannot be resumed safely after a crash. " +
				"Nothing was done on the node by this step."
			j.Steps[i].FinishedAt = e.deps.Now().UTC()
			j.State = model.JobFailed
			j.FinishedAt = j.Steps[i].FinishedAt
			e.release(j.Cluster, j.ID)
			j = e.save(context.WithoutCancel(ctx), j)
			e.publish(j, steps[i].Name, model.StepFailed, j.Steps[i].Detail)
			return
		}
		j = saved
		e.publish(j, steps[i].Name, model.StepRunning, "")

		err = steps[i].Do(ctx, &j)

		now := e.deps.Now().UTC()
		j.Steps[i].FinishedAt = now
		// A step that returned an error while its context is cancelled was
		// interrupted, whatever the error says. It used to be recognised by
		// errors.Is(err, context.Canceled), and a step that was inside a gRPC
		// call does not return that: it returns a status error with
		// codes.Canceled, which is not context.Canceled and does not wrap it.
		// So a restart of the daemon in the middle of a Talos call wrote the
		// job down as failed, and Resume never looked at it again -- an
		// upgrade stopped after the node it happened to be on.
		switch {
		case err == nil:
			j.Steps[i].State = model.StepDone
		case ctx.Err() != nil && e.shutdown.Err() == nil:
			// The operator cancelled while the step was in flight. The step was
			// interrupted, so what it did is unknown; the record says so, and
			// the job ends cancelled so that no restart resumes it.
			j.Steps[i].State = model.StepFailed
			j.Steps[i].Detail = "cancelled while this step was running; it may or may not have taken effect"
			e.finishCancelled(j, steps[i].Name, model.StepFailed, j.Steps[i].Detail)
			return
		case ctx.Err() != nil:
			// The process is shutting down mid-step. Leave the step marked
			// running and the job marked running: what happens next is
			// Resume's decision at the next start, and it is the decision this
			// engine exists to make carefully.
			e.deps.Logger.Info("job interrupted by shutdown",
				slog.String("job", string(j.ID)), slog.String("step", steps[i].Name))
			return
		default:
			j.Steps[i].State = model.StepFailed
			j.Steps[i].Detail = err.Error()
			j.State = model.JobFailed
			j.FinishedAt = now
			e.release(j.Cluster, j.ID)
			j = e.save(ctx, j)
			e.publish(j, steps[i].Name, model.StepFailed, err.Error())
			return
		}

		j = e.save(ctx, j)
		e.publish(j, steps[i].Name, model.StepDone, j.Steps[i].Detail)
	}

	j.State = model.JobSucceeded
	j.Current = len(steps) - 1
	j.FinishedAt = e.deps.Now().UTC()
	e.release(j.Cluster, j.ID)
	j = e.save(ctx, j)
	e.publish(j, "", model.StepDone, "")
}

// finishCancelled records the end of an operator-cancelled job. It writes with
// a context that survives the cancel, which is the very thing that just fired.
func (e *Engine) finishCancelled(j model.Job, step string, stepState model.StepState, reason string) {
	j.State = model.JobCancelled
	j.FinishedAt = e.deps.Now().UTC()
	e.release(j.Cluster, j.ID)
	j = e.save(context.WithoutCancel(e.shutdown), j)
	e.publish(j, step, stepState, reason)
}

// cancelRequested re-reads the record, because a cancel arrives through the
// store from an HTTP handler rather than through a channel. A cancelled context
// alone does not count: it is also what a process shutdown looks like.
func (e *Engine) cancelRequested(ctx context.Context, j model.Job) (bool, string) {
	if ctx.Err() != nil && e.shutdown.Err() == nil {
		return true, "the job was cancelled"
	}
	current, err := e.deps.Store.Jobs().Get(context.WithoutCancel(ctx), j.ID)
	if err != nil {
		return false, ""
	}
	if current.CancelRequested {
		return true, "cancelled at a step boundary, before the next step ran"
	}
	return false, ""
}

// Resume is the most important function in this package.
//
// It runs at startup over every job the store holds that is not terminal, and
// decides, per job, between three outcomes:
//
//   - the interrupted step is verifiable and its paired question says the side
//     effect happened: skip it and carry on;
//   - the interrupted step is verifiable and says it did not: run it;
//   - the interrupted step is not verifiable: **park the job** and say what a
//     person has to check.
//
// It never guesses. A job whose kind this binary does not know is parked too,
// for the same reason: the steps it would run are not the steps it was
// submitted with.
func (e *Engine) Resume(ctx context.Context) error {
	all, err := e.deps.Store.Jobs().List(ctx)
	if err != nil {
		return err
	}

	for _, j := range all {
		if j.State.Terminal() || j.State == model.JobParked {
			continue
		}

		e.mu.Lock()
		build, known := e.builders[j.Kind]
		e.mu.Unlock()

		if !known {
			e.park(ctx, j, fmt.Sprintf(
				"this build has no steps for a %s job, so it cannot be continued. "+
					"Check the node and close the job by hand.", j.Kind))
			continue
		}

		steps, err := build(j)
		if err != nil || len(steps) != len(j.Steps) {
			e.park(ctx, j, "the job's steps could not be rebuilt as they were submitted, "+
				"so continuing would run something other than what was asked for.")
			continue
		}

		idx := j.Current
		if idx < 0 || idx >= len(steps) {
			e.park(ctx, j, "the job's recorded position is outside its own step list.")
			continue
		}

		// A job that was interrupted between steps -- its current step is
		// pending or done -- is simply continued. The dangerous case is the
		// one below it.
		if j.Steps[idx].State != model.StepRunning {
			if j.Steps[idx].State == model.StepDone || j.Steps[idx].State == model.StepSkipped {
				idx++
			}
			if idx >= len(steps) {
				j.State = model.JobSucceeded
				j.FinishedAt = e.deps.Now().UTC()
				_ = e.save(ctx, j)
				continue
			}
			j.Current = idx
			e.resumeJob(ctx, j, steps)
			continue
		}

		// Interrupted *inside* a step. The stored Verifiable flag decides, not
		// a fresh look at the step: the question is what was true when the
		// process died.
		if !j.Steps[idx].Verifiable {
			e.park(ctx, j, fmt.Sprintf(
				"holzkube-manager was interrupted while running %q, and that step cannot be checked "+
					"after the fact. It may or may not have taken effect. Look at the node, "+
					"then close or re-submit this job.", j.Steps[idx].Name))
			continue
		}

		happened, err := steps[idx].Happened(ctx, &j)
		if err != nil {
			e.park(ctx, j, fmt.Sprintf(
				"holzkube-manager was interrupted while running %q and could not find out whether it "+
					"took effect (%v). Look at the node, then close or re-submit this job.",
				j.Steps[idx].Name, err))
			continue
		}

		if happened {
			j.Steps[idx].State = model.StepSkipped
			j.Steps[idx].Detail = "already in effect when holzkube-manager restarted"
			j.Steps[idx].FinishedAt = e.deps.Now().UTC()
			idx++
			if idx >= len(steps) {
				j.State = model.JobSucceeded
				j.FinishedAt = e.deps.Now().UTC()
				_ = e.save(ctx, j)
				continue
			}
		} else {
			j.Steps[idx].State = model.StepPending
		}
		j.Current = idx
		e.resumeJob(ctx, j, steps)
	}
	return nil
}

// resumeJob re-takes the lease and continues a job.
func (e *Engine) resumeJob(ctx context.Context, j model.Job, steps []Step) {
	if err := e.acquire(j.Cluster, j.ID); err != nil {
		e.park(ctx, j, "another job holds this cluster; resume it once that one is done.")
		return
	}
	j = e.save(ctx, j)
	if !e.start(j, steps) {
		e.release(j.Cluster, j.ID)
	}
}

// park stops a job and says what a person has to decide.
func (e *Engine) park(ctx context.Context, j model.Job, reason string) {
	j.State = model.JobParked
	j.ParkedReason = reason
	j = e.save(ctx, j)
	e.publish(j, "", "", reason)

	e.deps.Logger.Warn("job parked for a human",
		slog.String("job", string(j.ID)),
		slog.String("kind", string(j.Kind)),
		slog.String("reason", reason))
}

// enter records whether the step about to run may be cancelled. It answers
// false for one that may not when a cancel has already been accepted.
func (e *Engine) enter(id model.JobID, noCancel bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if noCancel && e.cancelling[id] {
		return false
	}
	e.committed[id] = noCancel
	return true
}

// Cancel asks a job to stop at its next step boundary.
func (e *Engine) Cancel(ctx context.Context, id model.JobID) (model.Job, error) {
	j, err := e.deps.Store.Jobs().Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return model.Job{}, ErrNotFound
		}
		return model.Job{}, err
	}
	if j.State.Terminal() {
		return model.Job{}, ErrNotCancellable
	}

	e.mu.Lock()
	committed := e.committed[id]
	if !committed && e.running[id] != nil {
		e.cancelling[id] = true
	}
	e.mu.Unlock()
	if committed {
		return model.Job{}, ErrCommitted
	}

	j.CancelRequested = true
	if j.State == model.JobParked {
		// Nothing runs a parked job, so there is no step boundary to wait for:
		// the cancel is the end of it.
		j.State = model.JobCancelled
		j.FinishedAt = e.deps.Now().UTC()
	}
	stored, err := e.deps.Store.Jobs().Put(ctx, j)
	if err != nil {
		return model.Job{}, err
	}
	if stored.State == model.JobCancelled {
		e.publish(stored, "", "", "cancelled while parked")
		e.dropTopicLater(stored.ID)
	}

	// The stored flag is what the loop reads at the boundary; the context
	// cancel is what stops a step that is waiting on a node so the boundary
	// arrives promptly. Both, because either alone is slow or unreliable.
	e.mu.Lock()
	cancel := e.running[id]
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return stored, nil
}

// Get returns one job.
func (e *Engine) Get(ctx context.Context, id model.JobID) (model.Job, error) {
	j, err := e.deps.Store.Jobs().Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return model.Job{}, ErrNotFound
		}
		return model.Job{}, err
	}
	return j, nil
}

// List returns every job, newest first.
func (e *Engine) List(ctx context.Context) ([]model.Job, error) {
	all, err := e.deps.Store.Jobs().List(ctx)
	if err != nil {
		return nil, err
	}
	for i, jj := range all {
		for k := i + 1; k < len(all); k++ {
			if all[k].CreatedAt.After(jj.CreatedAt) {
				all[i], all[k] = all[k], all[i]
				jj = all[i]
			}
		}
	}
	return all, nil
}

// acquire takes a cluster's lease.
func (e *Engine) acquire(cluster model.ClusterID, id model.JobID) error {
	if cluster == "" {
		// A job on a machine that belongs to no cluster has nothing to
		// serialise against. Refusing it would make a maintenance-mode machine
		// permanently untouchable.
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	if holder, taken := e.leases[cluster]; taken && holder != id {
		return fmt.Errorf("%w: %s is running", ErrClusterBusy, holder)
	}
	e.leases[cluster] = id
	return nil
}

// release gives a cluster's lease back. It is called before the end of a job is
// written, not only when the job's goroutine returns: a client that waits for
// "finished" and sends the next job straight away must not be refused with
// ErrClusterBusy by a job that has nothing left to do. It is safe to call twice;
// the goroutine's own release afterwards finds nothing of this job's to remove.
func (e *Engine) release(cluster model.ClusterID, id model.JobID) {
	if cluster == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.leases[cluster] == id {
		delete(e.leases, cluster)
	}
}

// save persists a job's execution state and returns the stored record.
//
// It is a read-modify-write rather than a bare Put, and the reason is a
// concrete bug rather than caution: a cancel arrives from an HTTP handler and
// writes CancelRequested to the same record, bumping its revision. The running
// job's copy is then stale, its next Put fails the compare-and-swap, and
// without this the job never records another state -- a cancelled job that
// runs forever.
//
// So the two writers own different fields and neither clobbers the other's.
// The engine owns where the job *is*; everything else -- the cancel flag
// today, whatever is added later -- is taken from the stored record.
//
// A failed save is logged and not fatal, and that is a deliberate and
// uncomfortable choice: the job is already running, and refusing to continue
// because the progress record could not be written would abandon the operation
// half-done for a bookkeeping failure. What it costs is that the crash
// reasoning above is only as good as the last successful write, which is why
// the failure is logged loudly. The one exception is the write that marks a
// step running: run uses saveChecked for it and does not start the step when
// it fails, because that write is the whole of what Resume knows.
func (e *Engine) save(ctx context.Context, j model.Job) model.Job {
	saved, err := e.saveChecked(ctx, j)
	if err != nil {
		return j
	}
	return saved
}

// saveChecked is save that also says whether the write landed. The failure is
// already logged; the caller decides what it means.
func (e *Engine) saveChecked(ctx context.Context, j model.Job) (model.Job, error) {
	// Two attempts. One retry covers the ordinary race -- a cancel landing
	// between the read and the write -- and a loop would be a spin against
	// whatever is writing faster than this.
	for attempt := range 2 {
		stored, err := e.deps.Store.Jobs().Get(ctx, j.ID)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				e.deps.Logger.Error("could not read a job before saving it",
					slog.String("job", string(j.ID)), slog.Any("error", err))
				return j, err
			}
			// Not there yet: this is the first write.
			stored = j
			stored.Rev = 0
		}

		// The engine's fields onto the record everybody else has been writing.
		stored.State = j.State
		stored.Steps = j.Steps
		stored.Current = j.Current
		stored.StartedAt = j.StartedAt
		stored.FinishedAt = j.FinishedAt
		stored.ParkedReason = j.ParkedReason
		// A step may note something in the parameters for a later step (the
		// removal's cordon step records that the cordon was its own). Nothing
		// else writes them after Submit, so the run's copy is the newer one;
		// without this the note is lost at the end of the very step that made
		// it, in memory as well as on disk.
		stored.Params = maps.Clone(j.Params)

		saved, err := e.deps.Store.Jobs().Put(ctx, stored)
		if err == nil {
			return saved, nil
		}
		if errors.Is(err, store.ErrConflict) && attempt == 0 {
			continue
		}
		e.deps.Logger.Error("could not persist job progress",
			slog.String("job", string(j.ID)), slog.Any("error", err))
		return j, err
	}
	return j, errors.New("jobs: the job could not be saved")
}

// publish puts a progress entry on the job's topic.
func (e *Engine) publish(j model.Job, step string, stepState model.StepState, detail string) {
	if e.deps.Hub == nil {
		return
	}
	raw, err := json.Marshal(Progress{
		Job:       j.ID,
		State:     j.State,
		Step:      step,
		Index:     j.Current,
		Total:     len(j.Steps),
		StepState: stepState,
		Detail:    detail,
		At:        e.deps.Now().UTC(),
	})
	if err != nil {
		return
	}
	_, _ = e.deps.Hub.Publish(Topic(j.ID), raw)
}

// Close stops every running job and waits for them.
//
// The jobs are cancelled rather than abandoned, so a step that is waiting on a
// node returns instead of being killed mid-call -- and the record it leaves is
// "running", which is exactly what Resume is written to interpret.
func (e *Engine) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	e.shutdownCancel()
	cancels := make([]context.CancelFunc, 0, len(e.running))
	for _, cancel := range e.running {
		cancels = append(cancels, cancel)
	}
	e.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	e.wg.Wait()
	return nil
}

func newJobID() (model.JobID, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("jobs: generate job id: %w", err)
	}
	return model.JobID(hex.EncodeToString(b[:])), nil
}
