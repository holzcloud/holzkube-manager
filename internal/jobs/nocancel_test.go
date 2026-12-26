// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package jobs_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/jobs"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store"
)

// A step that leaves things worse when stopped is not cancelled out of, and a
// cancel accepted before it is honoured before it starts.
func TestAStepThatMayNotBeCancelledIsNot(t *testing.T) {
	t.Parallel()

	for _, during := range []string{"first", "second"} {
		t.Run("cancel during the "+during+" step", func(t *testing.T) {
			t.Parallel()
			e := newEngine(t, newStore(t))
			entered, leave := make(chan struct{}), make(chan struct{})
			ran := make(chan struct{}, 1)
			block := func(ctx context.Context) error {
				close(entered)
				select {
				case <-leave:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			e.Register(model.JobReboot, func(model.Job) ([]jobs.Step, error) {
				return []jobs.Step{
					{Name: "first", Do: func(context.Context, *model.Job) error {
						if during == "first" {
							// Outlasts the cancel of its context, as a call
							// that does not look at it would.
							close(entered)
							<-leave
						}
						return nil
					}},
					{Name: "second", NoCancel: true, Do: func(ctx context.Context, _ *model.Job) error {
						ran <- struct{}{}
						if during == "second" {
							return block(ctx)
						}
						return nil
					}},
				}, nil
			})
			j, err := e.Submit(t.Context(), model.Job{Kind: model.JobReboot, Cluster: testCluster, Machine: "m1"})
			if err != nil {
				t.Fatal(err)
			}
			waitEntered(t, entered)
			_, err = e.Cancel(t.Context(), j.ID)
			close(leave)
			done := waitForTerminal(t, e, j.ID, 10*time.Second)
			switch during {
			case "first":
				if err != nil || len(ran) != 0 || done.State != model.JobCancelled {
					t.Errorf("cancel %v, the second step ran %d times, job %s", err, len(ran), done.State)
				}
			default:
				if !errors.Is(err, jobs.ErrCommitted) || done.State != model.JobSucceeded {
					t.Errorf("cancel %v, job %s", err, done.State)
				}
			}
		})
	}
}

// stalledCancel holds back the write of a cancel, which is the moment between
// a cancel being accepted and it being on record.
type stalledCancel struct {
	store.Store
	writing, write chan struct{}
}

func (s stalledCancel) Jobs() store.JobStore {
	return stalledJobs{JobStore: s.Store.Jobs(), s: s}
}

type stalledJobs struct {
	store.JobStore
	s stalledCancel
}

func (r stalledJobs) Put(ctx context.Context, j model.Job) (model.Job, error) {
	if j.CancelRequested && !j.State.Terminal() {
		close(r.s.writing)
		<-r.s.write
	}
	return r.JobStore.Put(ctx, j)
}

func TestACancelNotYetOnRecordStillStopsBeforeAStepThatMayNotBeCancelled(t *testing.T) {
	t.Parallel()
	st := stalledCancel{Store: newStore(t), writing: make(chan struct{}), write: make(chan struct{})}
	e := newEngine(t, st)
	entered, leave := make(chan struct{}), make(chan struct{})
	ran := make(chan struct{}, 1)
	e.Register(model.JobReboot, func(model.Job) ([]jobs.Step, error) {
		return []jobs.Step{
			{Name: "first", Do: func(context.Context, *model.Job) error {
				close(entered)
				<-leave
				return nil
			}},
			{Name: "second", NoCancel: true, Do: func(context.Context, *model.Job) error {
				ran <- struct{}{}
				return nil
			}},
		}, nil
	})
	j, err := e.Submit(t.Context(), model.Job{Kind: model.JobReboot, Cluster: testCluster, Machine: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	waitEntered(t, entered)
	cancelled := make(chan struct{})
	go func() {
		defer close(cancelled)
		_, _ = e.Cancel(context.Background(), j.ID)
	}()
	<-st.writing
	close(leave)
	select {
	case <-ran:
		t.Error("the step that may not be cancelled started after a cancel was accepted")
	case <-time.After(500 * time.Millisecond):
	}
	close(st.write)
	<-cancelled
}
