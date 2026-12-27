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

type speedTestRun struct {
	update  types.SpeedUpdate
	endedAt time.Time
}

func (r speedTestRun) ended() bool {
	return !r.endedAt.IsZero()
}

type speedTestRuns struct {
	mu        sync.Mutex
	byID      map[string]speedTestRun
	defaultID string
}

func (r *speedTestRuns) startManual(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run, known := r.byID[id]; known && !run.ended() {
		return false
	}
	r.add(types.SpeedUpdate{RunID: id})
	return true
}

func (r *speedTestRuns) record(update types.SpeedUpdate) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, known := r.byID[update.RunID]
	if run.ended() {
		return
	}
	if !known {
		r.add(update)
	}
	run.update = update
	if update.RunEnded {
		run.endedAt = time.Now()
	}
	r.byID[update.RunID] = run
}

func (r *speedTestRuns) add(update types.SpeedUpdate) {
	maps.DeleteFunc(r.byID, func(id string, run speedTestRun) bool {
		return id != r.defaultID && run.ended() && time.Since(run.endedAt) > endedRunRetention
	})
	if r.byID == nil {
		r.byID = make(map[string]speedTestRun)
	}
	if !update.IsScheduled || !r.manualRunActive() {
		r.defaultID = update.RunID
	}
	r.byID[update.RunID] = speedTestRun{update: update}
}

func (r *speedTestRuns) manualRunActive() bool {
	for _, run := range r.byID {
		if !run.ended() && !run.update.IsScheduled {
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
