// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"slices"
	"sync"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/model"
)

// HardwareCache keeps the last hardware read of each node.
//
// A node's temperatures and disks are in no stored view: they are read when
// somebody asks, and the history sampler asks every fifteen seconds. This is
// handed what the sampler read, so that there is no second reader and no second
// answer to how warm a node is.
//
// Observe runs on the sampler's beat and must never hold it up: memory under a
// mutex, no file, no network, no log.
type HardwareCache struct {
	now func() time.Time

	mu       sync.Mutex
	readings map[model.MachineID]HardwareReading
}

// NewHardwareCache builds an empty cache. A nil clock is time.Now.
func NewHardwareCache(now func() time.Time) *HardwareCache {
	if now == nil {
		now = time.Now
	}
	return &HardwareCache{now: now, readings: map[model.MachineID]HardwareReading{}}
}

// Observe records one read of one node. A failed read is recorded as one: it
// says that nothing is known now, which an old reading left standing would not.
func (c *HardwareCache) Observe(id model.MachineID, v inventory.HardwareView, err error) {
	r := HardwareReading{At: c.now(), Failed: err != nil}
	if err == nil {
		r.Temperatures = slices.Clone(v.Temperatures)
		r.Filesystems = slices.Clone(v.Filesystems)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readings[id] = r
}

// Snapshot returns a copy of every node's last reading.
func (c *HardwareCache) Snapshot() map[model.MachineID]HardwareReading {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[model.MachineID]HardwareReading, len(c.readings))
	for id, r := range c.readings {
		r.Temperatures = slices.Clone(r.Temperatures)
		r.Filesystems = slices.Clone(r.Filesystems)
		out[id] = r
	}
	return out
}

// Prune forgets every node that is not in keep.
func (c *HardwareCache) Prune(keep map[model.MachineID]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.readings {
		if !keep[id] {
			delete(c.readings, id)
		}
	}
}
