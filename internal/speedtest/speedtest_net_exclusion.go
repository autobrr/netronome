// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"sync"
	"time"

	st "github.com/showwin/speedtest-go/speedtest"
)

const serverExclusionPeriod = 24 * time.Hour

type serverAssessment struct {
	startedAt time.Time
	failedAt  time.Time
}

func (a serverAssessment) excludes(now time.Time) bool {
	return !a.failedAt.IsZero() && now.Sub(a.failedAt) < serverExclusionPeriod
}

type serverExclusions struct {
	mu     sync.Mutex
	latest map[string]serverAssessment
}

func (e *serverExclusions) recordFailure(serverID string, startedAt time.Time) (recorded bool) {
	return e.record(serverID, serverAssessment{startedAt: startedAt, failedAt: time.Now()})
}

func (e *serverExclusions) recordFullSuccess(serverID string, startedAt time.Time) {
	e.record(serverID, serverAssessment{startedAt: startedAt})
}

func (e *serverExclusions) record(serverID string, assessment serverAssessment) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if assessment.startedAt.Before(e.latest[serverID].startedAt) {
		return false
	}
	if e.latest == nil {
		e.latest = make(map[string]serverAssessment)
	}
	e.latest[serverID] = assessment
	return true
}

func (e *serverExclusions) eligible(candidates st.Servers) st.Servers {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	available := candidates.Filter(func(server *st.Server) bool { return !e.latest[server.ID].excludes(now) })
	if len(available) > 0 || len(candidates) == 0 {
		return available
	}
	leastRecent := candidates[0]
	for _, server := range candidates[1:] {
		if e.latest[server.ID].failedAt.Before(e.latest[leastRecent.ID].failedAt) {
			leastRecent = server
		}
	}
	return st.Servers{leastRecent}
}
