// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"maps"
	"sync"
	"time"

	"github.com/autobrr/netronome/internal/types"
)

const endedRunRetention = time.Minute

type runOwner int

const (
	scheduledRun runOwner = iota
	namedRun
	unnamedRun
)

type speedTestRun struct {
	owner    runOwner
	update   types.SpeedUpdate
	endedAt  time.Time
	reserved bool
}

func (r speedTestRun) ended() bool {
	return !r.endedAt.IsZero()
}

func (r speedTestRun) active() bool {
	return r.reserved || !r.ended()
}

type speedTestRuns struct {
	mu        sync.Mutex
	byID      map[string]speedTestRun
	defaultID string
}

func (r *speedTestRuns) reserve(id string, owner runOwner) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run, known := r.byID[id]; known && run.active() {
		return false
	}
	r.add(speedTestRun{owner: owner, update: types.SpeedUpdate{RunID: id}, reserved: true})
	return true
}

func (r *speedTestRuns) release(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run := r.byID[id]
	run.reserved = false
	if !run.ended() {
		run.update = types.SpeedUpdate{RunID: id}
		run.endedAt = time.Now()
	}
	r.byID[id] = run
}

func (r *speedTestRuns) record(update types.SpeedUpdate) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, known := r.byID[update.RunID]; !known {
		r.add(speedTestRun{owner: scheduledRun, update: update})
	}
	run := r.byID[update.RunID]
	if run.ended() {
		return
	}
	run.update = update
	if update.RunEnded {
		run.endedAt = time.Now()
	}
	r.byID[update.RunID] = run
}

func (r *speedTestRuns) add(added speedTestRun) {
	maps.DeleteFunc(r.byID, func(id string, run speedTestRun) bool {
		return id != r.defaultID && !run.active() && time.Since(run.endedAt) > endedRunRetention
	})
	if r.byID == nil {
		r.byID = make(map[string]speedTestRun)
	}
	if !r.runsFor(added.owner + 1) {
		r.defaultID = added.update.RunID
	}
	r.byID[added.update.RunID] = added
}

func (r *speedTestRuns) runsFor(lowest runOwner) bool {
	for _, run := range r.byID {
		if run.owner >= lowest && run.active() {
			return true
		}
	}
	return false
}

func (r *speedTestRuns) status(id string) types.SpeedUpdate {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id == "" {
		id = r.defaultID
	}
	return r.byID[id].update
}
