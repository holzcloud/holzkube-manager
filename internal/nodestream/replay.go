// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package nodestream

import (
	"strings"
	"sync"
	"time"
)

// A log stream, of a service or of the kernel, starts at the oldest line the
// node still holds, so every time it is reopened -- a quiet node is enough for
// that -- the node sends everything again. What a topic has already carried is
// remembered here, so that only lines it has not carried are published.

const (
	// replayMemory is how many lines a topic remembers. It has to be more than
	// a node's log buffer holds, or the oldest lines are shown again.
	replayMemory = 20000

	// replaySlack is how far apart two readings of one line's timestamp can
	// be. A node works the timestamp out from an uptime counted in whole
	// seconds, afresh for every stream, so it is not the same text each time.
	// It is small against a reboot, after which the same boot message is a new
	// line.
	replaySlack = 2 * time.Second
)

type seenLine struct {
	at   time.Time
	pass int
}

type replay struct {
	mu    sync.Mutex
	pass  int
	lines map[string][]*seenLine
	order []string
}

// begin marks the start of a stream and returns its number.
func (r *replay) begin() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.pass++
	return r.pass
}

// empty reports whether the topic has carried no line.
func (r *replay) empty() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.order) == 0
}

// fresh reports whether a line is new to the topic, and remembers it.
//
// A line matches only one an earlier stream delivered, and each of those only
// once, so a message really written twice is shown twice.
func (r *replay) fresh(pass int, line string) bool {
	text, at := splitStamp(line)

	r.mu.Lock()
	defer r.mu.Unlock()

	for _, s := range r.lines[text] {
		if s.pass < pass && at.Sub(s.at).Abs() <= replaySlack {
			s.pass, s.at = pass, at
			return false
		}
	}

	if r.lines == nil {
		r.lines = map[string][]*seenLine{}
	}
	r.lines[text] = append(r.lines[text], &seenLine{at: at, pass: pass})
	r.order = append(r.order, text)

	if len(r.order) > replayMemory {
		oldest := r.order[0]
		r.order = r.order[1:]
		if rest := r.lines[oldest][1:]; len(rest) > 0 {
			r.lines[oldest] = rest
		} else {
			delete(r.lines, oldest)
		}
	}
	return true
}

// splitStamp separates a kernel log line, "facility: priority: [time]: message",
// into its text without the time and the time. A line that is not shaped like
// that is all text.
func splitStamp(line string) (string, time.Time) {
	head, rest, ok := strings.Cut(line, ": [")
	if !ok {
		return line, time.Time{}
	}
	stamp, message, ok := strings.Cut(rest, "]: ")
	if !ok {
		return line, time.Time{}
	}
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return line, time.Time{}
	}
	return head + ": " + message, at
}
