// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"cmp"
	"context"
	"crypto/rand"
	"sync"

	"github.com/autobrr/netronome/internal/types"
)

type runProgress struct {
	id        string
	scheduled bool
	send      func(types.SpeedUpdate)

	mu    sync.Mutex
	last  types.SpeedUpdate
	ended bool
}

func startRunProgress(opts *types.TestOptions, send func(types.SpeedUpdate)) *runProgress {
	run := &runProgress{id: cmp.Or(opts.RunID, rand.Text()), scheduled: opts.IsScheduled, send: send}
	run.report(types.SpeedUpdate{})
	return run
}

func (p *runProgress) report(update types.SpeedUpdate) {
	p.reportDuring(context.Background(), update)
}

func (p *runProgress) reportDuring(phase context.Context, update types.SpeedUpdate) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended || endError(phase) != nil {
		return
	}
	update.IsComplete = false
	p.deliver(update)
}

func (p *runProgress) complete() {
	p.mu.Lock()
	defer p.mu.Unlock()
	final := p.last
	final.IsComplete = true
	p.end(final)
}

func (p *runProgress) fail() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.end(types.SpeedUpdate{})
}

func (p *runProgress) end(final types.SpeedUpdate) {
	p.ended = true
	final.RunEnded = true
	p.deliver(final)
}

func (p *runProgress) deliver(update types.SpeedUpdate) {
	update.RunID = p.id
	update.Revision = p.last.Revision + 1
	update.IsScheduled = p.scheduled
	p.last = update
	p.send(update)
}
