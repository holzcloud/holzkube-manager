// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package metrics_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/metrics"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

const (
	seriesEnabled = "holzkube_alerting_enabled"
	seriesFiring  = "holzkube_alerting_conditions_firing"
	seriesAge     = "holzkube_alerting_last_delivery_age_seconds"
	seriesFailing = "holzkube_alerting_delivery_failing"
)

func scrape(t *testing.T, alerting func() (metrics.ChannelStat, bool)) string {
	t.Helper()
	e := metrics.New(metrics.Deps{
		Machines:         func(context.Context) ([]inventory.MachineView, error) { return nil, nil },
		Clusters:         func(context.Context) ([]inventory.ClusterView, error) { return nil, nil },
		Jobs:             func(context.Context) ([]model.Job, error) { return nil, nil },
		AuditChainIntact: func() bool { return true },
		Alerting:         alerting,
	})
	var b strings.Builder
	if err := e.Write(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func channel(s metrics.ChannelStat) func() (metrics.ChannelStat, bool) {
	return func() (metrics.ChannelStat, bool) { return s, true }
}

// kindWords are the eight, one of them open twice.
func kindWords() map[string]int {
	return map[string]int{
		"node-unreachable": 2, "node-temperature": 0, "node-disk": 0, "host": 0,
		"backup-overdue": 0, "client-certificate": 0, "cluster-certificate": 0, "config-drift": 0,
	}
}

// samples are the lines of one series, without its HELP and TYPE.
func samples(out, name string) []string {
	var got []string
	for line := range strings.Lines(out) {
		line = strings.TrimSuffix(line, "\n")
		if strings.HasPrefix(line, name+" ") || strings.HasPrefix(line, name+"{") {
			got = append(got, line)
		}
	}
	return got
}

func TestAlertingSeriesAreWrittenForEveryKindIncludingZeros(t *testing.T) {
	t.Parallel()

	out := scrape(t, channel(metrics.ChannelStat{Active: true, Open: kindWords(), LastDeliveryAgeSeconds: 90}))

	want := []string{
		seriesFiring + `{kind="backup-overdue"} 0`,
		seriesFiring + `{kind="client-certificate"} 0`,
		seriesFiring + `{kind="cluster-certificate"} 0`,
		seriesFiring + `{kind="config-drift"} 0`,
		seriesFiring + `{kind="host"} 0`,
		seriesFiring + `{kind="node-disk"} 0`,
		seriesFiring + `{kind="node-temperature"} 0`,
		seriesFiring + `{kind="node-unreachable"} 2`,
	}
	if got := samples(out, seriesFiring); !slices.Equal(got, want) {
		t.Errorf("%s:\n%s\nwant every kind, sorted:\n%s", seriesFiring, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, name := range []string{seriesEnabled, seriesFiring, seriesAge, seriesFailing} {
		if !strings.Contains(out, "# TYPE "+name+" gauge\n") || !strings.Contains(out, "# HELP "+name+" ") {
			t.Errorf("%s has no HELP and TYPE gauge", name)
		}
	}
}

func TestTheDeliveryAgeIsAbsentWhenNothingWasEverDelivered(t *testing.T) {
	t.Parallel()

	never := scrape(t, channel(metrics.ChannelStat{Active: true, Open: kindWords(), LastDeliveryAgeSeconds: -1}))
	if got := samples(never, seriesAge); len(got) != 0 {
		t.Errorf("nothing was ever delivered, and there is a sample: %q", got)
	}
	once := scrape(t, channel(metrics.ChannelStat{Active: true, Open: kindWords(), LastDeliveryAgeSeconds: 90}))
	if got := samples(once, seriesAge); !slices.Equal(got, []string{seriesAge + " 90"}) {
		t.Errorf("delivered 90 s ago: %q", got)
	}
}

func TestEnabledIsOneOnlyForAnActiveChannel(t *testing.T) {
	t.Parallel()

	for active, want := range map[bool]string{true: seriesEnabled + " 1", false: seriesEnabled + " 0"} {
		out := scrape(t, channel(metrics.ChannelStat{Active: active, Open: kindWords(), LastDeliveryAgeSeconds: -1}))
		if got := samples(out, seriesEnabled); !slices.Equal(got, []string{want}) {
			t.Errorf("active %v: %q, want %q", active, got, want)
		}
	}
}

func TestFailingFollowsTheLastDelivery(t *testing.T) {
	t.Parallel()

	for failing, want := range map[bool]string{true: seriesFailing + " 1", false: seriesFailing + " 0"} {
		out := scrape(t, channel(metrics.ChannelStat{Failing: failing, Open: kindWords(), LastDeliveryAgeSeconds: -1}))
		if got := samples(out, seriesFailing); !slices.Equal(got, []string{want}) {
			t.Errorf("failing %v: %q, want %q", failing, got, want)
		}
	}
}

func TestNoAlertingSeriesWithoutTheFunction(t *testing.T) {
	t.Parallel()

	without := scrape(t, nil)
	refused := scrape(t, func() (metrics.ChannelStat, bool) { return metrics.ChannelStat{}, false })
	for name, out := range map[string]string{"no function": without, "false": refused} {
		if strings.Contains(out, "holzkube_alerting_") {
			t.Errorf("%s: there are alerting series:\n%s", name, out)
		}
	}
	// And the rest of the page is what it was.
	with := scrape(t, channel(metrics.ChannelStat{Open: kindWords(), LastDeliveryAgeSeconds: 1}))
	var rest strings.Builder
	for line := range strings.Lines(with) {
		if !strings.Contains(line, "holzkube_alerting_") {
			rest.WriteString(line)
		}
	}
	if rest.String() != without {
		t.Errorf("the other series changed:\n%s\nwithout:\n%s", rest.String(), without)
	}
}

// /metrics needs no session. Which node, which cluster and where the alerts go
// are not for whoever can reach it.
func TestAlertingSeriesCarryOnlyTheKindLabel(t *testing.T) {
	t.Parallel()

	out := scrape(t, channel(metrics.ChannelStat{Active: true, Open: kindWords(), LastDeliveryAgeSeconds: 3, Failing: true}))
	lines := 0
	for line := range strings.Lines(out) {
		line = strings.TrimSuffix(line, "\n")
		if !strings.HasPrefix(line, "holzkube_alerting_") {
			continue
		}
		lines++
		if i := strings.IndexByte(line, '{'); i >= 0 {
			inside := line[i+1 : strings.IndexByte(line, '}')]
			if !strings.HasPrefix(inside, `kind="`) || strings.Contains(inside, ",") {
				t.Errorf("a label other than kind: %s", line)
			}
		}
		for _, never := range []string{"://", "cluster=", "node="} {
			if strings.Contains(line, never) {
				t.Errorf("%q in %s", never, line)
			}
		}
	}
	if lines != 11 {
		t.Errorf("%d samples, want 11 (enabled, eight kinds, age, failing)", lines)
	}
}
