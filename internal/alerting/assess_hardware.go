// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"math"
	"math/bits"
	"strconv"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/model"
)

// hostSubject is the one subject of the host's conditions.
const hostSubject = "host"

// fresh reports whether a reading taken at `at` still says something.
func (p *pass) fresh(at time.Time) bool { return p.in.Now.Sub(at) <= HardwareFreshFor }

func (p *pass) firing(key string) bool { return p.in.Firing != nil && p.in.Firing(key) }

// temperature judges a sensor against its own lines, the ones the screens use.
// A sensor that was firing has to fall a little further to be fine, so that a
// value on the line is not an alarm and an all-clear in turns.
func (p *pass) temperature(key string, celsius, warn, danger float64) (Verdict, Severity) {
	line := warn
	if p.firing(key) {
		line -= TemperatureHysteresisC
	}
	switch {
	case celsius < line:
		return OK, ""
	case celsius >= danger:
		return Firing, SeverityCritical
	}
	return Firing, SeverityWarning
}

// disk judges a filesystem's usage, with the same kind of hysteresis.
func (p *pass) disk(key string, used, total uint64) (Verdict, Severity) {
	line := uint64(DiskWarnPercent)
	if p.firing(key) {
		line = DiskClearPercent
	}
	switch {
	case !percentAtLeast(used, total, line):
		return OK, ""
	case percentAtLeast(used, total, DiskDangerPercent):
		return Firing, SeverityCritical
	}
	return Firing, SeverityWarning
}

// percentAtLeast reports used*100 >= total*pct, in 128 bits. Never on a
// rounded percentage: df prints 79.01 % as "80%".
func percentAtLeast(used, total, pct uint64) bool {
	uh, ul := bits.Mul64(used, 100)
	th, tl := bits.Mul64(total, pct)
	return uh > th || (uh == th && ul >= tl)
}

// percentFull is the figure for a sentence: a whole percent rounded up, as df
// and the page print it. total must not be zero.
func percentFull(used, total uint64) string {
	used = min(used, total) // so that the division cannot overflow
	hi, lo := bits.Mul64(used, 100)
	q, r := bits.Div64(hi, lo, total)
	if r != 0 {
		q++
	}
	return strconv.FormatUint(q, 10) + "%"
}

func degrees(c float64) string { return strconv.FormatFloat(c, 'f', 1, 64) + " °C" }

// lineDegrees is a threshold, without decimals when it is whole.
func lineDegrees(c float64) string {
	if c == math.Trunc(c) {
		return strconv.FormatFloat(c, 'f', 0, 64) + " °C"
	}
	return degrees(c)
}

// worstByKey keeps one condition per key. Two chips of one name report two
// sensors under one key, and two conditions under one key would fire and
// recover in turns.
type worstByKey map[string]weighed

type weighed struct {
	c      Condition
	excess float64
}

func (w worstByKey) offer(c Condition, excess float64) {
	have, seen := w[c.Key]
	switch {
	case !seen,
		c.Verdict > have.c.Verdict,
		c.Verdict == have.c.Verdict && c.Severity.Rank() > have.c.Severity.Rank(),
		c.Verdict == have.c.Verdict && c.Severity == have.c.Severity && excess > have.excess:
		w[c.Key] = weighed{c: c, excess: excess}
	}
}

// addAll adds them; Assess sorts by key afterwards.
func (p *pass) addAll(w worstByKey) {
	for _, x := range w {
		p.add(x.c)
	}
}

// nodeHardware adds the temperature and disk conditions of one watched node.
// Without a fresh, successful reading there are none, and neither scope is
// looked at: what was remembered stands.
//
// The two differ in what a missing one means. The filesystems come in one
// answer, so one that is not in it is not mounted. The sensors are read file by
// file, and a file the node refuses -- a sensor with an I/O error does that --
// is left out of an answer that otherwise succeeded.
func (p *pass) nodeHardware(rec model.Machine, cluster model.Cluster) {
	r, ok := p.in.Hardware[rec.ID]
	if !ok || r.Failed || !p.fresh(r.At) {
		return
	}
	id := string(rec.ID)
	temps := Scope{Kind: KindNodeTemperature, Subject: id}
	disks := Scope{Kind: KindNodeDisk, Subject: id}
	p.out.GoneAfter[temps] = SensorGoneAfter
	p.out.Looked[disks] = true

	node, in := p.nodeRef(rec), clusterRef(cluster)
	name := nodeName(node, in) + ": "
	found := worstByKey{}

	for _, t := range r.Temperatures {
		c := Condition{
			Key:  string(KindNodeTemperature) + "/" + node.ID + "/" + t.Chip + "/" + t.Label,
			Kind: KindNodeTemperature, Scope: temps, Cluster: in, Node: node,
			Hold: temperatureHold(),
		}
		c.Verdict, c.Severity = p.temperature(c.Key, t.Celsius, t.WarnC, t.DangerC)
		sensor := t.Chip
		if t.Label != "" {
			sensor += " " + t.Label
		}
		c.Sentence = name + temperatureSentence(c.Verdict, c.Severity, sensor, t.Celsius, t.WarnC, t.DangerC)
		found.offer(c, t.Celsius-t.WarnC)
	}

	for _, f := range r.Filesystems {
		if f.SizeBytes == 0 {
			continue
		}
		c := Condition{
			Key:  string(KindNodeDisk) + "/" + node.ID + "/" + f.Mount,
			Kind: KindNodeDisk, Scope: disks, Cluster: in, Node: node,
			Hold: diskHold(),
		}
		c.Verdict, c.Severity = p.disk(c.Key, f.UsedBytes, f.SizeBytes)
		c.Sentence = name + diskSentence(c.Verdict, f.Mount, f.UsedBytes, f.SizeBytes)
		found.offer(c, float64(f.UsedBytes)/float64(f.SizeBytes))
	}
	p.addAll(found)
}

func temperatureSentence(v Verdict, s Severity, sensor string, celsius, warn, danger float64) string {
	switch {
	case v == OK:
		return sensor + " is back to " + degrees(celsius) + "."
	case s == SeverityCritical:
		return sensor + " is " + degrees(celsius) + ", above its " + lineDegrees(danger) + " line, critical."
	// Firing below the line is the hysteresis.
	case celsius < warn:
		return sensor + " is " + degrees(celsius) + ", not yet clear of its " + lineDegrees(warn) + " line."
	}
	return sensor + " is " + degrees(celsius) + ", above its " + lineDegrees(warn) + " line."
}

func diskSentence(v Verdict, what string, used, total uint64) string {
	if v == OK {
		return what + " is back to " + percentFull(used, total) + " full."
	}
	return what + " is " + percentFull(used, total) + " full."
}

// host adds the conditions of the machine this daemon runs on, from the values
// the host page, the navigation and the wall are judged by. It is named "This
// host" and its filesystems by their role: its name and its paths stay here.
func (p *pass) host() {
	h := p.in.Host
	if h == nil {
		return // no host reader, so no host in this installation
	}
	p.out.Subjects[hostSubject] = true
	if h.At.IsZero() || !p.fresh(h.At) {
		return
	}
	scope := Scope{Kind: KindHost, Subject: hostSubject}
	// With a value unread, a missing key is not a key that is gone.
	p.out.Looked[scope] = len(h.Health.Unreadable) == 0

	found := worstByKey{}
	condition := func(key string, hold Hold) Condition {
		return Condition{Key: string(KindHost) + "/" + key, Kind: KindHost, Scope: scope, Hold: hold}
	}
	for _, t := range h.Health.Rated.Temperatures {
		c := condition(t.Key, temperatureHold())
		c.Verdict, c.Severity = p.temperature(c.Key, t.Celsius, t.WarnC, t.DangerC)
		c.Sentence = "This host: " + temperatureSentence(c.Verdict, c.Severity, t.Name, t.Celsius, t.WarnC, t.DangerC)
		found.offer(c, t.Celsius-t.WarnC)
	}
	for _, f := range h.Health.Rated.Filesystems {
		if f.TotalBytes == 0 {
			continue
		}
		c := condition(f.Key, diskHold())
		c.Verdict, c.Severity = p.disk(c.Key, f.UsedBytes, f.TotalBytes)
		c.Sentence = "This host: " + diskSentence(c.Verdict, f.Name, f.UsedBytes, f.TotalBytes)
		found.offer(c, float64(f.UsedBytes)/float64(f.TotalBytes))
	}
	p.addAll(found)
}
