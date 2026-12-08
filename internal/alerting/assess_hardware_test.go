// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/health"
	"github.com/holzcloud/holzkube-manager/internal/host"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

func temperature(label string, celsius float64) inventory.HardwareTemperature {
	return inventory.HardwareTemperature{
		Chip: "k10temp", Kind: "cpu", Label: label, Celsius: celsius, WarnC: 80, DangerC: 95,
	}
}

func filesystem(mount string, used, size uint64) inventory.HardwareFilesystem {
	return inventory.HardwareFilesystem{Mount: mount, Device: "/dev/" + addrMarker, UsedBytes: used, SizeBytes: size}
}

// reading is one node with a fresh hardware reading.
func reading(r alerting.HardwareReading) alerting.Input {
	in := oneNode(health.StageWatching)
	if r.At.IsZero() {
		r.At = now
	}
	in.Hardware = map[model.MachineID]alerting.HardwareReading{"m1": r}
	return in
}

// wasFiring answers the hysteresis question for the given keys.
func wasFiring(keys ...string) func(string) bool {
	return func(key string) bool {
		for _, k := range keys {
			if k == key {
				return true
			}
		}
		return false
	}
}

var (
	tempKey = "node-temperature/" + nid("m1") + "/k10temp/Tctl"
	diskKey = "node-disk/" + nid("m1") + "//var"
)

func TestATemperatureOnTheLineDoesNotFlap(t *testing.T) {
	firing := false
	for i, step := range []struct {
		celsius  float64
		verdict  alerting.Verdict
		severity alerting.Severity
		sentence string
	}{
		{79, alerting.OK, "", "cp-1 (homelab): k10temp Tctl is back to 79.0 °C."},
		{80, alerting.Firing, alerting.SeverityWarning, "cp-1 (homelab): k10temp Tctl is 80.0 °C, above its 80 °C line."},
		// Below the line and inside the hysteresis: still firing, and the
		// sentence must not claim it is above the line.
		{78, alerting.Firing, alerting.SeverityWarning, "cp-1 (homelab): k10temp Tctl is 78.0 °C, not yet clear of its 80 °C line."},
		{77, alerting.Firing, alerting.SeverityWarning, "cp-1 (homelab): k10temp Tctl is 77.0 °C, not yet clear of its 80 °C line."},
		{76, alerting.OK, "", "cp-1 (homelab): k10temp Tctl is back to 76.0 °C."},
		{78, alerting.OK, "", "cp-1 (homelab): k10temp Tctl is back to 78.0 °C."},
	} {
		in := reading(alerting.HardwareReading{Temperatures: []inventory.HardwareTemperature{temperature("Tctl", step.celsius)}})
		if firing {
			in.Firing = wasFiring(tempKey)
		}
		c := mustFind(t, alerting.Assess(in), tempKey)
		if c.Verdict != step.verdict || c.Severity != step.severity || c.Sentence != step.sentence {
			t.Errorf("step %d at %v °C: verdict %v severity %q sentence %q, want %v %q %q",
				i, step.celsius, c.Verdict, c.Severity, c.Sentence, step.verdict, step.severity, step.sentence)
		}
		firing = c.Verdict == alerting.Firing
	}
}

func TestACriticalTemperature(t *testing.T) {
	a := alerting.Assess(reading(alerting.HardwareReading{
		Temperatures: []inventory.HardwareTemperature{temperature("Tctl", 95)},
	}))
	c := mustFind(t, a, tempKey)
	if c.Verdict != alerting.Firing || c.Severity != alerting.SeverityCritical ||
		c.Sentence != "cp-1 (homelab): k10temp Tctl is 95.0 °C, above its 95 °C line, critical." {
		t.Errorf("%+v", c)
	}
	want := alerting.Hold{ForWarning: 30 * time.Minute, ForCritical: 5 * time.Minute, Clear: 5 * time.Minute}
	if c.Hold != want {
		t.Errorf("hold %+v, want %+v", c.Hold, want)
	}
	if c.Kind != alerting.KindNodeTemperature ||
		c.Scope != (alerting.Scope{Kind: alerting.KindNodeTemperature, Subject: "m1"}) ||
		c.Node != (alerting.Ref{ID: nid("m1"), Name: "cp-1"}) || c.Cluster.Name != "homelab" {
		t.Errorf("scope %+v node %+v cluster %+v", c.Scope, c.Node, c.Cluster)
	}
}

// Two drives of one model report the same chip and label. They are one key, and
// the worse one speaks: two conditions under one key would alert and recover in
// turn on every pass.
func TestTwoSensorsOfOneNameAreOneCondition(t *testing.T) {
	hot, cool := temperature("Tctl", 90), temperature("Tctl", 40)
	for _, temps := range [][]inventory.HardwareTemperature{{hot, cool}, {cool, hot}} {
		a := alerting.Assess(reading(alerting.HardwareReading{Temperatures: temps}))
		got := ofKind(a, alerting.KindNodeTemperature)
		if len(got) != 1 {
			t.Fatalf("%d conditions under one key: %v", len(got), keys(a))
		}
		if got[0].Verdict != alerting.Firing || !strings.Contains(got[0].Sentence, "90.0 °C") {
			t.Errorf("%+v", got[0])
		}
	}
}

func TestADiskLines(t *testing.T) {
	for _, tt := range []struct {
		name      string
		used      uint64
		wasFiring bool
		verdict   alerting.Verdict
		severity  alerting.Severity
		percent   string
	}{
		{"exactly 80", 8000, false, alerting.Firing, alerting.SeverityWarning, "80%"},
		{"79.99, which prints as 80", 7999, false, alerting.OK, "", "80%"},
		{"79.01, which prints as 80", 7901, false, alerting.OK, "", "80%"},
		{"exactly 90", 9000, false, alerting.Firing, alerting.SeverityCritical, "90%"},
		{"89.99", 8999, false, alerting.Firing, alerting.SeverityWarning, "90%"},
		{"77 while firing", 7700, true, alerting.Firing, alerting.SeverityWarning, "77%"},
		{"77 while not firing", 7700, false, alerting.OK, "", "77%"},
		{"exactly 75 while firing", 7500, true, alerting.Firing, alerting.SeverityWarning, "75%"},
		{"74 while firing", 7400, true, alerting.OK, "", "74%"},
		{"more used than there is", 20000, false, alerting.Firing, alerting.SeverityCritical, "100%"},
	} {
		in := reading(alerting.HardwareReading{Filesystems: []inventory.HardwareFilesystem{filesystem("/var", tt.used, 10000)}})
		if tt.wasFiring {
			in.Firing = wasFiring(diskKey)
		}
		c := mustFind(t, alerting.Assess(in), diskKey)
		sentence := "cp-1 (homelab): /var is " + tt.percent + " full."
		if tt.verdict == alerting.OK {
			sentence = "cp-1 (homelab): /var is back to " + tt.percent + " full."
		}
		if c.Verdict != tt.verdict || c.Severity != tt.severity || c.Sentence != sentence {
			t.Errorf("%s: verdict %v severity %q sentence %q, want %v %q %q",
				tt.name, c.Verdict, c.Severity, c.Sentence, tt.verdict, tt.severity, sentence)
		}
		want := alerting.Hold{ForWarning: 15 * time.Minute, ForCritical: 15 * time.Minute, Clear: 5 * time.Minute}
		if c.Hold != want || c.Scope != (alerting.Scope{Kind: alerting.KindNodeDisk, Subject: "m1"}) {
			t.Errorf("%s: hold %+v scope %+v", tt.name, c.Hold, c.Scope)
		}
	}

	// Sizes past 64 bits once multiplied by a hundred.
	huge := reading(alerting.HardwareReading{Filesystems: []inventory.HardwareFilesystem{
		filesystem("/var", 1<<62, 1<<63),
	}})
	if c := mustFind(t, alerting.Assess(huge), diskKey); c.Verdict != alerting.OK {
		t.Errorf("half of a huge filesystem: %+v", c)
	}

	empty := alerting.Assess(reading(alerting.HardwareReading{
		Filesystems: []inventory.HardwareFilesystem{filesystem("/var", 0, 0)},
	}))
	if got := ofKind(empty, alerting.KindNodeDisk); len(got) != 0 {
		t.Errorf("a filesystem without a size: %+v", got)
	}
}

// hotAndFull would fire in both kinds if it were believed.
func hotAndFull(at time.Time, failed bool) alerting.HardwareReading {
	return alerting.HardwareReading{
		At: at, Failed: failed,
		Temperatures: []inventory.HardwareTemperature{temperature("Tctl", 99)},
		Filesystems:  []inventory.HardwareFilesystem{filesystem("/var", 99, 100)},
	}
}

func notLookedAtHardware(t *testing.T, name string, in alerting.Input) {
	t.Helper()
	a := alerting.Assess(in)
	if n := len(ofKind(a, alerting.KindNodeTemperature)) + len(ofKind(a, alerting.KindNodeDisk)); n != 0 {
		t.Errorf("%s: %d conditions from it: %v", name, n, keys(a))
	}
	if looked(a, alerting.KindNodeTemperature, "m1") || looked(a, alerting.KindNodeDisk, "m1") {
		t.Errorf("%s: marked as looked at, so an earlier entry would vanish", name)
	}
	if len(a.GoneAfter) != 0 {
		t.Errorf("%s: counts as a look a sensor can be missing from: %v", name, a.GoneAfter)
	}
	if !a.Subjects["m1"] {
		t.Errorf("%s: the node is not a subject", name)
	}
}

func TestAnOldHardwareReadingIsUnknown(t *testing.T) {
	if alerting.HardwareFreshFor != 45*time.Second {
		t.Fatalf("HardwareFreshFor = %v, want three passes of the sampler", alerting.HardwareFreshFor)
	}
	notLookedAtHardware(t, "old", reading(hotAndFull(now.Add(-alerting.HardwareFreshFor-time.Nanosecond), false)))
	notLookedAtHardware(t, "an hour old", reading(hotAndFull(now.Add(-time.Hour), false)))
	notLookedAtHardware(t, "none at all", oneNode(health.StageWatching))

	a := alerting.Assess(reading(hotAndFull(now.Add(-alerting.HardwareFreshFor), false)))
	if !looked(a, alerting.KindNodeDisk, "m1") {
		t.Error("three passes old is still good")
	}
}

func TestAFailedHardwareReadIsUnknown(t *testing.T) {
	notLookedAtHardware(t, "failed", reading(hotAndFull(now, true)))
	notLookedAtHardware(t, "failed and empty", reading(alerting.HardwareReading{Failed: true}))
}

func TestAFreshReadingLooksAtItsScope(t *testing.T) {
	a := alerting.Assess(reading(alerting.HardwareReading{}))
	if !looked(a, alerting.KindNodeDisk, "m1") {
		t.Error("a fresh reading without a filesystem says it is gone, and is not marked")
	}
	temps := alerting.Scope{Kind: alerting.KindNodeTemperature, Subject: "m1"}
	if a.Looked[temps] || a.GoneAfter[temps] != time.Hour {
		t.Errorf("a sensor is gone after an hour of readings without it, got looked %v and %v",
			a.Looked[temps], a.GoneAfter[temps])
	}
}

func TestASwitchedOffNodeHasNoHardwareAlarm(t *testing.T) {
	node := reading(hotAndFull(now, false))
	node.Records.Machines[0].Disabled = true
	cluster := reading(hotAndFull(now, false))
	cluster.Records.Clusters[0].Disabled = true
	loose := reading(hotAndFull(now, false))
	loose.Records.Machines[0].Cluster, loose.Machines[0].Cluster = "", ""

	for name, in := range map[string]alerting.Input{"node": node, "cluster": cluster, "no cluster": loose} {
		a := alerting.Assess(in)
		if n := len(ofKind(a, alerting.KindNodeTemperature)) + len(ofKind(a, alerting.KindNodeDisk)); n != 0 {
			t.Errorf("%s: %v", name, keys(a))
		}
		if !looked(a, alerting.KindNodeTemperature, "m1") || !looked(a, alerting.KindNodeDisk, "m1") {
			t.Errorf("%s: not marked as looked at", name)
		}
	}
}

// The markers of a host: its own name, and the path its data lives under.
const (
	hostNameMarker = "hostname-marker"
	hostPathMarker = "path-marker"
)

func hostSensors(temps ...inventory.HardwareTemperature) host.Reading[host.Sensors] {
	return host.Read(host.Sensors{Temperatures: temps})
}

func hostRow(mount, role string, used, total uint64) host.Filesystem {
	return host.Filesystem{
		Mount: mount, Roles: []string{role},
		Usage: host.Read(host.FSUsage{SizeBytes: total, UsedBytes: used, AvailableBytes: total - used}),
	}
}

// withHost is an installation whose host sampler read this a moment ago. The
// reading goes through host.Assess, as the real one does.
func withHost(at time.Time, l host.Live) alerting.Input {
	s := host.Snapshot{At: at, Name: hostNameMarker, Health: host.Assess(l)}
	return alerting.Input{Now: now, Host: &alerting.HostReading{At: s.At, Health: s.Health}}
}

func hotHost() host.Live {
	return host.Live{
		Sensors: hostSensors(inventory.HardwareTemperature{Chip: "cpu_thermal", Label: "temp1", Celsius: 86, WarnC: 80, DangerC: 110}),
		Filesystems: []host.Filesystem{
			hostRow("/", "root", 92, 100),
			hostRow("/srv/"+hostPathMarker, "data directory", 50, 100),
		},
	}
}

func TestHostConditions(t *testing.T) {
	a := alerting.Assess(withHost(now, hotHost()))
	for key, want := range map[string]struct {
		verdict  alerting.Verdict
		severity alerting.Severity
		sentence string
		hold     time.Duration
	}{
		"host/temperature/cpu_thermal/temp1": {alerting.Firing, alerting.SeverityWarning,
			"This host: cpu_thermal is 86.0 °C, above its 80 °C line.", 30 * time.Minute},
		"host/filesystem/root": {alerting.Firing, alerting.SeverityCritical,
			"This host: / is 92% full.", 15 * time.Minute},
		"host/filesystem/data-directory": {alerting.OK, "",
			"This host: data directory is back to 50% full.", 15 * time.Minute},
	} {
		c := mustFind(t, a, key)
		if c.Verdict != want.verdict || c.Severity != want.severity || c.Sentence != want.sentence {
			t.Errorf("%s: verdict %v severity %q sentence %q", key, c.Verdict, c.Severity, c.Sentence)
		}
		if c.Hold.ForWarning != want.hold {
			t.Errorf("%s: hold %+v", key, c.Hold)
		}
		if c.Kind != alerting.KindHost || c.Scope != (alerting.Scope{Kind: alerting.KindHost, Subject: "host"}) ||
			c.Cluster != (alerting.Ref{}) || c.Node != (alerting.Ref{}) {
			t.Errorf("%s: scope %+v cluster %+v node %+v", key, c.Scope, c.Cluster, c.Node)
		}
	}
	if !a.Subjects["host"] || !looked(a, alerting.KindHost, "host") {
		t.Errorf("subjects %v looked %v", a.Subjects, a.Looked)
	}
	noMarker(t, a, hostNameMarker, hostPathMarker, "/srv")

	// The hysteresis is the nodes'.
	l := hotHost()
	l.Sensors = hostSensors(inventory.HardwareTemperature{Chip: "cpu_thermal", Label: "temp1", Celsius: 78, WarnC: 80, DangerC: 110})
	l.Filesystems = []host.Filesystem{hostRow("/", "root", 77, 100)}
	in := withHost(now, l)
	in.Firing = wasFiring("host/temperature/cpu_thermal/temp1", "host/filesystem/root")
	a = alerting.Assess(in)
	for _, key := range []string{"host/temperature/cpu_thermal/temp1", "host/filesystem/root"} {
		if c := mustFind(t, a, key); c.Verdict != alerting.Firing {
			t.Errorf("%s inside the hysteresis: %+v", key, c)
		}
	}
}

func notLookedAtHost(t *testing.T, in alerting.Input) {
	t.Helper()
	a := alerting.Assess(in)
	if len(a.Conditions) != 0 {
		t.Errorf("conditions: %v", keys(a))
	}
	if looked(a, alerting.KindHost, "host") {
		t.Error("marked as looked at, so an earlier entry would vanish")
	}
	if !a.Subjects["host"] {
		t.Error("the host is not a subject, so its entries would be dropped")
	}
}

func TestAHostSnapshotIsStaleAfterThreePasses(t *testing.T) {
	notLookedAtHost(t, withHost(now.Add(-alerting.HardwareFreshFor-time.Nanosecond), hotHost()))
	a := alerting.Assess(withHost(now.Add(-alerting.HardwareFreshFor), hotHost()))
	if len(a.Conditions) != 3 {
		t.Errorf("three passes old is still good: %v", keys(a))
	}
}

func TestAHostReaderWithoutASnapshotYetKeepsItsEntries(t *testing.T) {
	notLookedAtHost(t, alerting.Input{Now: now, Host: &alerting.HostReading{}})
}

func TestWithoutAHostReaderThereIsNoHostAlarm(t *testing.T) {
	a := alerting.Assess(alerting.Input{Now: now})
	if len(a.Conditions) != 0 || a.Subjects["host"] {
		t.Errorf("conditions %v subjects %v", keys(a), a.Subjects)
	}
}

func TestAHostWithUnreadableValuesFreezesItsAbsentKeys(t *testing.T) {
	l := hotHost()
	l.Sensors = host.Hidden[host.Sensors](host.Reason{Message: "open /srv/" + hostPathMarker + ": denied"})
	in := withHost(now, l)
	if len(in.Host.Health.Unreadable) == 0 {
		t.Fatal("nothing is unreadable in this reading")
	}
	a := alerting.Assess(in)
	if looked(a, alerting.KindHost, "host") {
		t.Error("marked as looked at although the temperatures were not read")
	}
	if c := mustFind(t, a, "host/filesystem/root"); c.Verdict != alerting.Firing {
		t.Errorf("what was read is still judged: %+v", c)
	}
	noMarker(t, a, hostNameMarker, hostPathMarker)
}

func TestHardwareCacheNeverBlocksAndCopies(t *testing.T) {
	clock := now
	c := alerting.NewHardwareCache(func() time.Time { return clock })

	view := inventory.HardwareView{
		Temperatures: []inventory.HardwareTemperature{temperature("Tctl", 50)},
		Filesystems:  []inventory.HardwareFilesystem{filesystem("/var", 10, 100)},
	}
	c.Observe("m1", view, nil)
	view.Temperatures[0].Celsius = 999
	view.Filesystems[0].UsedBytes = 999

	got := c.Snapshot()["m1"]
	if !got.At.Equal(now) || got.Failed || len(got.Temperatures) != 1 || len(got.Filesystems) != 1 ||
		got.Temperatures[0].Celsius != 50 || got.Filesystems[0].UsedBytes != 10 {
		t.Fatalf("the cache shares what it was given: %+v", got)
	}
	got.Temperatures[0].Celsius = 999
	got.Filesystems[0].UsedBytes = 999
	again := c.Snapshot()["m1"]
	if again.Temperatures[0].Celsius != 50 || again.Filesystems[0].UsedBytes != 10 {
		t.Errorf("the cache shares what it hands out: %+v", again)
	}

	clock = now.Add(time.Minute)
	c.Observe("m1", view, errors.New("dial tcp 192.168.1.10:50000: refused"))
	failed := c.Snapshot()["m1"]
	if !failed.Failed || !failed.At.Equal(clock) || len(failed.Temperatures) != 0 || len(failed.Filesystems) != 0 {
		t.Errorf("a failed read: %+v", failed)
	}

	c.Observe("m2", view, nil)
	c.Prune(map[model.MachineID]bool{"m2": true})
	if left := c.Snapshot(); len(left) != 1 || !reflect.DeepEqual(left["m2"].Temperatures, view.Temperatures) {
		t.Errorf("after Prune: %+v", left)
	}

	// The sampler calls Observe on its own beat while the evaluator reads.
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for range 200 {
					c.Observe("m1", view, nil)
				}
			})
			wg.Go(func() {
				for range 200 {
					_ = c.Snapshot()
					c.Prune(map[model.MachineID]bool{"m1": true})
				}
			})
		}
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Observe, Snapshot and Prune did not finish: something holds the lock")
	}
}

// A node's disk lines exist in the browser only. The alarm repeats them, so
// this reads the screens' source to keep the two from saying different things.
func TestTheDiskLinesAreTheScreensLines(t *testing.T) {
	if alerting.DiskWarnPercent != 80 || alerting.DiskDangerPercent != 90 || alerting.DiskClearPercent != 75 {
		t.Errorf("the alarm's disk lines are %d, %d and %d: the screens turn amber at 80 and red at 90, "+
			"and the alarm would contradict them", alerting.DiskWarnPercent, alerting.DiskDangerPercent, alerting.DiskClearPercent)
	}
	// With the property and the closing brace: "size_bytes * 0.9" alone is also
	// part of "size_bytes * 0.95", and amber and red could swap unnoticed.
	for path, lines := range map[string][]string{
		"../../web/src/components/NodeHardware.tsx": {"warn={f.size_bytes * 0.8}", "danger={f.size_bytes * 0.9}"},
		"../../web/src/routes/host.tsx":             {"warn={ceiling * 0.8}", "danger={ceiling * 0.9}"},
	} {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range lines {
			if !strings.Contains(string(src), line) {
				t.Errorf("%s no longer says %q: a line of the alarm would contradict the screen", path, line)
			}
		}
	}
}

func TestTheHostWarnLineIsTheDiskWarnLine(t *testing.T) {
	for used, warns := range map[uint64]bool{
		alerting.DiskWarnPercent * 100:   true,
		alerting.DiskWarnPercent*100 - 1: false,
	} {
		l := host.Live{Sensors: hostSensors(), Filesystems: []host.Filesystem{hostRow("/", "root", used, 10000)}}
		in := withHost(now, l)
		onThePage := len(in.Host.Health.Warnings) == 1
		alarm := mustFind(t, alerting.Assess(in), "host/filesystem/root").Verdict == alerting.Firing
		if onThePage != warns || alarm != warns {
			t.Errorf("%d of 10000 used: the page warns %v, the alarm fires %v, want %v", used, onThePage, alarm, warns)
		}
	}
}
