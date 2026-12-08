// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/health"
	"github.com/holzcloud/holzkube-manager/internal/host"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/secretval"
	"github.com/holzcloud/holzkube-manager/internal/store/fsstore"
)

// The rig is the service with everything real that can be: the sender, the
// store's read and atomic write, and a receiver that is a real HTTP server on
// this machine. The clock and the read model are the test's.

// arrival is one request as the receiver saw it, with the rig's clock.
type arrival struct {
	method, uri, contentType string
	body                     []byte
	at                       time.Time
}

type rig struct {
	t   *testing.T
	dir string // the data directory

	mu       sync.Mutex
	clock    time.Time
	answer   http.HandlerFunc
	arrived  []arrival
	readErr  error
	machines []inventory.MachineView
	clusters []inventory.ClusterView
	records  alerting.Records

	hook   *httptest.Server
	memory *memoryConfig
	config alerting.ConfigStore
	sender *alerting.Sender
	host   func() (host.Snapshot, bool)
	dryRun bool
	log    lockedBuffer

	svc *alerting.Service
}

// newRig is one cluster "homelab" with one node "cp-1" that answers, and a
// channel that is on and points at the receiver, token and all.
func newRig(t *testing.T, opts ...func(*rig)) *rig {
	t.Helper()
	r := &rig{t: t, dir: t.TempDir(), clock: now, sender: localSender()}
	r.hook = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.arrived = append(r.arrived, arrival{
			method: req.Method, uri: req.RequestURI, contentType: req.Header.Get("Content-Type"),
			body: body, at: r.clock,
		})
		answer := r.answer
		r.mu.Unlock()
		if answer == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		answer(w, req)
	}))
	t.Cleanup(r.hook.Close)

	r.clusters = []inventory.ClusterView{clusterView("c1", "homelab")}
	r.records.Clusters = []model.Cluster{clusterRecord("c1", "homelab")}
	r.addNode("m1", "cp-1", health.StageWatching)

	r.memory = &memoryConfig{cfg: alerting.Config{URL: r.address(), Enabled: true}}
	r.config = r.memory
	for _, opt := range opts {
		opt(r)
	}
	r.service()
	return r
}

// localSender is the real sender with a transport that refuses to leave this
// machine, so that a test with a mistake in it reaches nobody.
func localSender() *alerting.Sender {
	transport := &http.Transport{}
	return &alerting.Sender{Client: &http.Client{
		Transport: roundTripper(func(req *http.Request) (*http.Response, error) {
			if h := req.URL.Hostname(); h != "127.0.0.1" && h != "::1" {
				return nil, errors.New("this test sends nothing off the machine")
			}
			return transport.RoundTrip(req)
		}),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// service builds the service anew over the same data directory: a restart.
func (r *rig) service() *alerting.Service {
	r.svc = alerting.New(alerting.Deps{
		Machines: func(context.Context) ([]inventory.MachineView, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.readErr != nil {
				return nil, r.readErr
			}
			return slices.Clone(r.machines), nil
		},
		Clusters: func(context.Context) ([]inventory.ClusterView, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return slices.Clone(r.clusters), nil
		},
		Records: func(context.Context) (alerting.Records, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return alerting.Records{
				Machines: slices.Clone(r.records.Machines),
				Clusters: slices.Clone(r.records.Clusters),
			}, nil
		},
		Jobs:      func(context.Context) ([]model.Job, error) { return nil, nil },
		Host:      r.host,
		Config:    r.config,
		StatePath: r.statePath(),
		Read:      fsstore.ReadFile,
		Write:     fsstore.WriteFileAtomic,
		Sender:    r.sender,
		DryRun:    r.dryRun,
		Now:       r.now,
		Log:       slog.New(slog.NewTextHandler(&r.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	return r.svc
}

func (r *rig) statePath() string { return alerting.StatePath(r.dir) }

func (r *rig) address() secretval.Secret {
	return secretval.New(r.hook.URL + "/hook?token=" + tokenMark)
}

func (r *rig) now() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.clock
}

func (r *rig) advance(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clock = r.clock.Add(d)
}

// tick makes n passes, thirty seconds apart, on a context without a deadline,
// which is what the daemon's loop has.
func (r *rig) tick(n int) {
	for range n {
		r.advance(30 * time.Second)
		r.svc.Tick(context.Background())
	}
}

func (r *rig) addNode(id, hostname string, stage health.Stage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.machines = append(r.machines, machineView(id, "c1", stage))
	r.records.Machines = append(r.records.Machines, machineRecord(id, "c1", hostname))
}

func (r *rig) setStage(id string, stage health.Stage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.machines {
		if string(r.machines[i].ID) == id {
			r.machines[i].Stage = stage
			r.machines[i].TalosVersion = nodeLevel(stage)
		}
	}
}

// failRead is the one node after a pass that failed, before it is called down.
func (r *rig) failRead() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.machines[0] = unread(r.machines[0])
}

// downEntry is the key of "not reachable" for a node of this rig.
func (r *rig) downEntry(id string) string {
	return "node-unreachable/" + alerting.NodeIdentifier(r.svc.StateInMemory().NodeKey, model.MachineID(id))
}

// setNode is the stage of the one node every rig has.
func (r *rig) setNode(stage health.Stage) { r.setStage("m1", stage) }

func (r *rig) setReadError(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.readErr = err
}

// answerWith sets how the receiver answers from now on; nil is 204.
func (r *rig) answerWith(h http.HandlerFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answer = h
}

func (r *rig) requests() []arrival {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.arrived)
}

func (r *rig) wantRequests(n int, when string) []arrival {
	r.t.Helper()
	got := r.requests()
	if len(got) != n {
		r.t.Fatalf("%s: the receiver has %d requests, want %d", when, len(got), n)
	}
	return got
}

func decoded(t *testing.T, a arrival) alerting.Document {
	t.Helper()
	var d alerting.Document
	if err := json.Unmarshal(a.body, &d); err != nil {
		t.Fatalf("the body is no document: %v: %s", err, a.body)
	}
	return d
}

// stored is what is on disk.
func (r *rig) stored() (*alerting.State, []byte) {
	r.t.Helper()
	raw, err := fsstore.ReadFile(r.statePath())
	if err != nil {
		r.t.Fatalf("read the state: %v", err)
	}
	st := &alerting.State{}
	if err := json.Unmarshal(raw, st); err != nil {
		r.t.Fatalf("the state file is not JSON: %v: %s", err, raw)
	}
	return st, raw
}

// memoryConfig is the setting without a store.
type memoryConfig struct {
	mu  sync.Mutex
	cfg alerting.Config
	err error
}

func (m *memoryConfig) Load(context.Context) (alerting.Config, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg, m.err
}

func (m *memoryConfig) Update(_ context.Context, fn func(alerting.Config) (alerting.Config, error)) (alerting.Config, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	next, err := fn(m.cfg)
	if err != nil {
		return alerting.Config{}, err
	}
	m.cfg = next
	return next, nil
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
