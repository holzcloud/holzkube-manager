// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"time"
)

// The file.
//
// One file, rewritten whole through the store's atomic write, and only when a
// stored field changed. The daemon restarts itself for every update, so what
// the receiver was told has to be there again afterwards.
//
// A file that cannot be used -- unreadable, too large, not decodable, of
// another format -- is treated like no file at all: the next active pass
// records what is open as a baseline, and the file is replaced at the next
// write. It is never read as "set up, and nothing announced", which would
// report everything that stands once more. Like the metrics history, it is no
// reason to refuse to start.

const (
	// StateFormat is the version of the stored state.
	StateFormat = 1

	// StateDir is the state's directory under the data directory.
	StateDir = "alerting"

	// StateFile is the one file in it.
	StateFile = "state.json"

	// RingSize is how many events are kept for the list on the card.
	RingSize = 50

	// MaxEventsPerDocument bounds one document. The rest is counted in More and
	// goes out with the next one.
	MaxEventsPerDocument = 20

	// MaxStateBytes is the largest state file that is read back.
	MaxStateBytes = 1 << 20
)

// What became of an event in the ring.
const (
	DeliveryPending   = "pending"
	DeliveryDelivered = "delivered"
	DeliveryFailed    = "failed"
	DeliveryNotSent   = "not-sent"
)

// The two kinds of document, and why a test document is sent.
const (
	DocumentAttention = "attention"
	DocumentTest      = "test"

	PurposeSetup  = "setup"
	PurposeManual = "manual"
)

// State is what the receiver has been told, and what is on its way to it. What
// needs saying is the difference between this and what a pass observes; there
// is no queue.
//
// No field of it, or of any type it reaches, may carry an address, a token or
// any other secret that opens something: it is a plain file. The sentences in
// it contain names the operator gave to clusters and nodes.
type State struct {
	Format int `json:"format"`

	// NodeKey makes the identifiers nodes go by in documents. It opens nothing:
	// who can read this file can read the machines' own ids beside it. It is
	// here because the keys of Entries are made with it, so that the two are
	// kept, lost and replaced together.
	NodeKey string `json:"node_key"`

	// Baselined is false until what already stood was recorded: the next active
	// pass does that before it reports anything.
	Baselined bool `json:"baselined"`

	// SetupPending says a setup message is owed.
	SetupPending bool `json:"setup_pending"`

	// Entries are by Condition.Key.
	Entries map[string]*Entry `json:"entries"`

	// Ring is the newest last, at most RingSize.
	Ring []RingEvent `json:"events"`

	// Pending is the one document in flight.
	Pending *Delivery `json:"pending,omitempty"`

	LastDelivery   *DeliveryRecord `json:"last_delivery,omitempty"`
	LastTest       *DeliveryRecord `json:"last_test,omitempty"`
	RetryNotBefore time.Time       `json:"retry_not_before,omitzero"`
	LastDocumentAt time.Time       `json:"last_document_at,omitzero"`

	// LastDeliveredAt is when a document last arrived. LastDelivery is the last
	// one that was settled, which may have failed.
	LastDeliveredAt time.Time `json:"last_delivered_at,omitzero"`
}

// Entry is what is remembered about one condition. Its fields change when
// something happens, never merely because another pass ran: the file lives on
// an SD card. What changes with every reading -- the sentence, the current
// severity, the holds -- is therefore not in it.
type Entry struct {
	Scope   Scope `json:"scope"`
	Cluster Ref   `json:"cluster,omitzero"`
	Node    Ref   `json:"node,omitzero"`

	// Firing is the last judged observation.
	Firing bool `json:"firing"`

	// Since is the start of this episode: the first firing observation, or the
	// start the source itself knows.
	Since time.Time `json:"since,omitzero"`

	// PendingSince is uninterrupted firing, of any severity.
	PendingSince time.Time `json:"pending_since,omitzero"`

	// CriticalSince is uninterrupted critical.
	CriticalSince time.Time `json:"critical_since,omitzero"`

	// ClearSince is uninterrupted fine.
	ClearSince time.Time `json:"clear_since,omitzero"`

	// MissingSince is uninterrupted absence from looks that succeeded, for what
	// is only gone after a while.
	MissingSince time.Time `json:"missing_since,omitzero"`

	// Announced says the receiver was told, and has not yet been told the
	// recovery.
	Announced bool `json:"announced"`

	// AnnouncedSeverity is the highest severity told in this episode.
	AnnouncedSeverity Severity  `json:"announced_severity,omitempty"`
	AnnouncedAt       time.Time `json:"announced_at,omitzero"`

	// Attempted says an attention event of this entry went into a document that
	// was not delivered.
	Attempted bool `json:"attempted,omitempty"`
}

// Event is one thing a document says.
type Event struct {
	ID         string     `json:"id"`
	Key        string     `json:"key"`
	Kind       Kind       `json:"kind"`
	Transition Transition `json:"transition"`
	Severity   Severity   `json:"severity"`
	Cluster    Ref        `json:"cluster,omitzero"`
	Node       Ref        `json:"node,omitzero"`
	Since      time.Time  `json:"since,omitzero"`
	Sentence   string     `json:"sentence"`
}

// Delivery is the one document in flight. The bytes that are sent are made from
// it and from nothing else, so that every retry says the same thing under the
// same id.
type Delivery struct {
	ID            string    `json:"id"`
	Kind          string    `json:"kind"`
	Purpose       string    `json:"purpose,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	Events        []Event   `json:"events"`
	More          int       `json:"more"`
	Open          int       `json:"open"`
	Lines         []string  `json:"lines,omitempty"`
	Attempts      int       `json:"attempts"`
	NextAttemptAt time.Time `json:"next_attempt_at,omitzero"`
	LastClass     string    `json:"last_class,omitempty"`
	LastStatus    int       `json:"last_status,omitempty"`
}

// RingEvent is one line of the list on the card.
type RingEvent struct {
	ID         string     `json:"id"`
	At         time.Time  `json:"at"`
	Key        string     `json:"key,omitempty"`
	Kind       Kind       `json:"kind,omitempty"`
	Transition Transition `json:"transition"`
	Severity   Severity   `json:"severity,omitempty"`
	Sentence   string     `json:"sentence"`
	Cluster    Ref        `json:"cluster,omitzero"`
	Node       Ref        `json:"node,omitzero"`
	Delivery   string     `json:"delivery"`
	DeliveryID string     `json:"delivery_id,omitempty"`
}

// DeliveryRecord is how the last delivery or the last test went. Class is one
// of a fixed set of words, never the text of an error.
type DeliveryRecord struct {
	At            time.Time `json:"at"`
	OK            bool      `json:"ok"`
	Class         string    `json:"class,omitempty"`
	Status        int       `json:"status,omitempty"`
	Attempts      int       `json:"attempts,omitempty"`
	NextAttemptAt time.Time `json:"next_attempt_at,omitzero"`
	DeliveryID    string    `json:"delivery_id,omitempty"`
}

// NewState is an installation nothing has been said for yet.
func NewState() *State {
	return &State{Format: StateFormat, Entries: map[string]*Entry{}, Ring: []RingEvent{}}
}

// remember appends to the ring and drops the oldest past RingSize.
func (s *State) remember(e RingEvent) {
	s.Ring = append(s.Ring, e)
	s.trimRing()
}

func (s *State) trimRing() {
	if over := len(s.Ring) - RingSize; over > 0 {
		s.Ring = append([]RingEvent{}, s.Ring[over:]...)
	}
}

// Encode is the file's bytes. The same state gives the same bytes.
func (s *State) Encode() ([]byte, error) { return json.Marshal(s) }

// StatePath is where the state of a data directory is kept.
func StatePath(dataDir string) string {
	return filepath.Join(dataDir, StateDir, StateFile)
}

// Loaded says where a state came from: neither means from the file.
type Loaded struct{ Fresh, Damaged bool }

// LoadState reads the stored state. It always returns a usable one.
//
// read is fsstore.ReadFile in the daemon: the data directory is reached through
// the store package and nowhere else. The warning about a damaged file names
// the file and a fixed reason, never the content or the text of an error.
func LoadState(path string, read func(path string) ([]byte, error), log *slog.Logger) (*State, Loaded) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	damaged := func(reason string) (*State, Loaded) {
		log.Warn("the alerting state cannot be used; what is open is recorded again without being "+
			"announced one by one, and the file is replaced at the next write",
			slog.String("file", path), slog.String("reason", reason))
		return NewState(), Loaded{Damaged: true}
	}

	raw, err := read(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return NewState(), Loaded{Fresh: true}
	case err != nil:
		return damaged("unreadable")
	case len(raw) > MaxStateBytes:
		return damaged("too large")
	}

	st := &State{}
	if json.Unmarshal(raw, st) != nil {
		return damaged("not decodable")
	}
	if st.Format != StateFormat {
		return damaged("unknown format")
	}

	// A newer version may know kinds this one does not.
	maps.DeleteFunc(st.Entries, func(_ string, e *Entry) bool {
		return e == nil || !slices.Contains(Kinds(), e.Scope.Kind)
	})
	if st.Entries == nil {
		st.Entries = map[string]*Entry{}
	}
	if st.Ring == nil {
		st.Ring = []RingEvent{}
	}
	st.trimRing()
	return st, Loaded{}
}

// Save writes the state. write is fsstore.WriteFileAtomic in the daemon.
func Save(path string, write func(path string, data []byte) error, st *State) error {
	data, err := st.Encode()
	if err != nil {
		return fmt.Errorf("alerting: encode the state: %w", err)
	}
	if err := write(path, data); err != nil {
		return fmt.Errorf("alerting: write %s: %w", path, err)
	}
	return nil
}
