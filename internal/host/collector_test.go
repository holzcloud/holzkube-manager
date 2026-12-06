// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package host

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// fixedNow is the instant every fixture test reads at. Not UTC on purpose: the
// View has to convert it, and a zone that is already UTC would hide a missing
// conversion.
var fixedNow = time.Date(2026, 9, 28, 12, 0, 3, 0, time.FixedZone("CEST", 2*60*60))

func tracerSys() fakeSys {
	return fakeSys{uname: Uname{Nodename: "example-host", Release: "6.18.50+rpt-rpi-2712", Machine: "aarch64"}}
}

func newTestCollector(fsys fstest.MapFS, sys Sys) *Collector {
	return New(Config{FS: fsys, Sys: sys, Now: func() time.Time { return fixedNow }})
}

func TestTracerReadsUname(t *testing.T) {
	t.Parallel()

	v := newTestCollector(fstest.MapFS{}, tracerSys()).Read(context.Background())

	if !v.ObservedAt.Equal(fixedNow) || v.ObservedAt.Location() != time.UTC {
		t.Errorf("observed_at = %v, want %v in UTC", v.ObservedAt, fixedNow.UTC())
	}
	if !v.Device.Hostname.Readable || v.Device.Hostname.Value == nil || *v.Device.Hostname.Value != "example-host" {
		t.Errorf("hostname = %+v, want readable example-host", v.Device.Hostname)
	}
	if !v.Device.Kernel.Readable || v.Device.Kernel.Value == nil || *v.Device.Kernel.Value != "6.18.50+rpt-rpi-2712" {
		t.Errorf("kernel = %+v, want readable 6.18.50+rpt-rpi-2712", v.Device.Kernel)
	}

	device, _ := marshalView(t, v)["device"].(map[string]any)
	hostname, _ := device["hostname"].(map[string]any)
	if hostname["value"] != "example-host" || hostname["readable"] != true {
		t.Errorf("device.hostname on the wire = %v", hostname)
	}
}

func TestUnreadableUnameHasNoValue(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"a failing syscall", errors.New("operation not permitted"), CodeReadFailed},
		{"a platform that has none", errUnsupported, CodeUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := newTestCollector(fstest.MapFS{}, fakeSys{unameErr: tc.err}).Read(context.Background())
			device, _ := marshalView(t, v)["device"].(map[string]any)

			for _, key := range []string{"hostname", "kernel"} {
				r, _ := device[key].(map[string]any)
				if r["readable"] != false {
					t.Errorf("%s: readable = %v, want false", key, r["readable"])
				}
				if _, has := r["value"]; has {
					t.Errorf("%s carries a value key although it was not read: %v", key, r)
				}
				reason, _ := r["reason"].(map[string]any)
				if reason["code"] != tc.code {
					t.Errorf("%s: reason code = %v, want %s", key, reason["code"], tc.code)
				}
				if msg, _ := reason["message"].(string); msg == "" {
					t.Errorf("%s: the reason has no sentence", key)
				}
			}
		})
	}
}

// readingViews are the shapes the well-formedness walk runs over: everything
// readable, everything failing, and a recorded update run that failed --
// the one status with a null in it -- beside a sensor without limits.
func readingViews() map[string]View {
	failedRun := fstest.MapFS{
		"var/lib/holzkube-manager-update/status.json": {Data: []byte(`{"checked_at":"2026-09-28T09:00:00Z","installed":"0.1.0","latest":null,"outcome":"failed"}`)},
		"proc/self/mountinfo":                         {Data: []byte("22 1 179:2 / / rw shared:1 - ext4 /dev/mmcblk0p2 rw\n41 22 259:1 / /srv rw shared:41 - ext4 /dev/nvme0n1p1 rw\n")},
		// A chip that sets no limits: high_c and critical_c are null.
		"sys/class/hwmon/hwmon0/name":        {Data: []byte("cpu_thermal\n")},
		"sys/class/hwmon/hwmon0/temp1_input": {Data: []byte("64400\n")},
		"sys/class/hwmon/hwmon1/name":        {Data: []byte("nct6798\n")},
		"sys/class/hwmon/hwmon1/fan1_input":  {Data: []byte("0\n")},
		// A link without a speed, on a first read: speed and rates are null.
		"sys/class/net/eth0/device/vendor":       {Data: []byte("0x14e4\n")},
		"sys/class/net/eth0/operstate":           {Data: []byte("down\n")},
		"sys/class/net/eth0/statistics/rx_bytes": {Data: []byte("100\n")},
		"sys/class/net/eth0/statistics/tx_bytes": {Data: []byte("100\n")},
	}
	// Class directories that are files, not directories: listing them fails,
	// and live.sensors and live.network are readings with a reason.
	unlistable := fstest.MapFS{"sys/class/hwmon": {Data: []byte("x")}, "sys/class/net": {Data: []byte("x")}}
	statfs := map[string]FSStats{"/": piRootStatfs, "/srv/holzkube-manager": piRootStatfs}
	return map[string]View{
		"readable":   newTestCollector(fstest.MapFS{}, tracerSys()).Read(context.Background()),
		"unreadable": newTestCollector(unlistable, fakeSys{unameErr: errors.New("nope"), bootErr: errors.New("nope"), loadsErr: errors.New("nope")}).Read(context.Background()),
		"recorded failure, two filesystems": New(Config{
			FS: failedRun, Sys: fakeSys{uname: tracerSys().uname, statfs: statfs},
			Now: func() time.Time { return fixedNow }, DataDir: "/srv/holzkube-manager", Version: "0.1.0", Started: fixedNow,
		}).Read(context.Background()),
	}
}

// TestEveryReadingIsWellFormed holds the reading shape on the wire: every
// object that says whether it was read either carries a value and no reason, or
// a reason and no value. A zero standing in for an unread value is the one
// shape this rules out.
func TestEveryReadingIsWellFormed(t *testing.T) {
	t.Parallel()

	for name, v := range readingViews() {
		seen := 0
		walkJSON(marshalView(t, v), "", func(path string, obj map[string]any) {
			readable, has := obj["readable"]
			if !has {
				return
			}
			seen++
			_, hasValue := obj["value"]
			reason, hasReason := obj["reason"]
			switch readable {
			case true:
				if !hasValue || hasReason {
					t.Errorf("%s %s: readable:true needs a value and no reason: %v", name, path, obj)
				}
			case false:
				if hasValue {
					t.Errorf("%s %s: readable:false carries a value key: %v", name, path, obj)
				}
				if _, ok := reason.(map[string]any); !ok {
					t.Errorf("%s %s: readable:false has no reason object: %v", name, path, obj)
				}
			default:
				t.Errorf("%s %s: readable is %v, not a boolean", name, path, readable)
			}
		})
		if seen == 0 {
			t.Fatalf("%s: no reading was found in the view, so this test proves nothing", name)
		}
	}
}

// nullableKeys names every key that may be JSON null, with the reason. Every
// other null is a bug: a nil slice that marshals to null is exactly the default
// this guard exists to catch.
var nullableKeys = map[string]string{
	"rates_over_seconds": "null while there is no usable previous reading",
	"installed":          "null only for outcome failed, when the script could not know",
	"latest":             "null only for outcome failed, when the script could not know",
	"high_c":             "null when the chip sets no limit -- inventory.HardwareTemperature",
	"critical_c":         "null when the chip sets no limit -- inventory.HardwareTemperature",
	"speed_mbit":         "null when the link reports no speed -- down, or a kind of link without one",
	"rx_bytes_per_sec":   "null when this round has no rate for the link",
	"tx_bytes_per_sec":   "null when this round has no rate for the link",
	"order":              "null while this process has placed no host order since it started",
}

func TestNoNulls(t *testing.T) {
	t.Parallel()

	for name, v := range readingViews() {
		var nulls []string
		walkNulls(marshalView(t, v), "", func(path, key string) {
			if _, ok := nullableKeys[key]; !ok {
				nulls = append(nulls, path)
			}
		})
		if len(nulls) > 0 {
			sort.Strings(nulls)
			t.Errorf("%s: null where a value or an empty list belongs:\n  %s", name, strings.Join(nulls, "\n  "))
		}
	}
}

// walkJSON calls visit for every object in a decoded JSON tree.
func walkJSON(node any, path string, visit func(path string, obj map[string]any)) {
	switch n := node.(type) {
	case map[string]any:
		visit(path, n)
		for k, child := range n {
			walkJSON(child, path+"."+k, visit)
		}
	case []any:
		for _, child := range n {
			walkJSON(child, path+"[]", visit)
		}
	}
}

// walkNulls calls found for every null value, with the key it sits under.
func walkNulls(node any, path string, found func(path, key string)) {
	switch n := node.(type) {
	case map[string]any:
		for k, child := range n {
			if child == nil {
				found(path+"."+k, k)
				continue
			}
			walkNulls(child, path+"."+k, found)
		}
	case []any:
		for _, child := range n {
			if child == nil {
				found(path+"[]", "")
				continue
			}
			walkNulls(child, path+"[]", found)
		}
	}
}

// unsupportedSys is the darwin build's Sys: every syscall unsupported, and
// the marker that makes the collector read nothing else either.
type unsupportedSys struct{ fakeSys }

func (unsupportedSys) unsupportedPlatform() {}

func newUnsupportedSys() unsupportedSys {
	return unsupportedSys{fakeSys{
		unameErr: errUnsupported, bootErr: errUnsupported, loadsErr: errUnsupported,
		statfsErr: map[string]error{"/": errUnsupported, "/srv/holzkube-manager": errUnsupported},
	}}
}

// TestUnsupportedPlatformReadsNothing: on a platform without Linux's
// interfaces every reading is unsupported -- none readable, and none a read
// failure naming a Linux path. /sys and /proc are absent there, which the
// readers would otherwise report as "no sensors" and "no interfaces".
func TestUnsupportedPlatformReadsNothing(t *testing.T) {
	t.Parallel()

	c := New(Config{
		FS: fstest.MapFS{}, Sys: newUnsupportedSys(), Now: func() time.Time { return fixedNow },
		DataDir: "/srv/holzkube-manager", Version: "0.1.0", Started: fixedNow.Add(-time.Hour),
	})
	for round := range 2 {
		wire := marshalView(t, c.Read(context.Background()))
		readings := 0
		var walk func(path string, x any)
		walk = func(path string, x any) {
			switch v := x.(type) {
			case map[string]any:
				if _, has := v["readable"]; has {
					readings++
					reason, _ := v["reason"].(map[string]any)
					if v["readable"] != false || reason["code"] != CodeUnsupported {
						t.Errorf("round %d %s = %v, want not readable with code %s", round, path, v, CodeUnsupported)
					}
					return
				}
				for k, e := range v {
					walk(path+"."+k, e)
				}
			case []any:
				for i, e := range v {
					walk(fmt.Sprintf("%s[%d]", path, i), e)
				}
			}
		}
		walk("", wire)
		// device 7, service 2, live cpu 3 + memory + sensors + network, the
		// two filesystem rows, and the host helper's result.
		if readings != 18 {
			t.Errorf("round %d: %d readings on the page, want 18", round, readings)
		}
		svc, _ := wire["service"].(map[string]any)
		if svc["version"] != "0.1.0" || svc["uptime_seconds"] != 3600.0 {
			t.Errorf("round %d: service = %v, want the process's own version and uptime", round, svc)
		}
	}
}
