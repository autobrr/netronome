// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/autobrr/netronome/internal/database"
	"github.com/autobrr/netronome/internal/types"
)

const (
	FixtureServerID        = "1"
	FixtureServerName      = "Fixture Server"
	OtherFixtureServerID   = "2"
	OtherFixtureServerName = "Other Fixture Server"
)

func WithOverlappingDiscovery(
	t *testing.T, beforeSave func(types.SpeedTestResult) error, run func(*testing.T, Service, database.Service),
) {
	t.Helper()
	servers := []*fixtureServer{
		healthyServer(FixtureServerID, FixtureServerName, 1, 8),
		healthyServer(OtherFixtureServerID, OtherFixtureServerName, 1, 8),
	}
	withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
		var discoveries atomic.Int32
		bothRunsDiscover := make(chan struct{})
		watchRequests(fixture.network, func(kind string, _ int, _ http.ResponseWriter, _ *http.Request) bool {
			if kind == requestServerList {
				if discoveries.Add(1) == 2 {
					close(bothRunsDiscover)
				}
				<-bothRunsDiscover
			}
			return false
		})
		handler := fixture.service.resultHandler.(*DefaultResultHandler)
		handler.db = interceptedDatabase{Service: fixture.db, beforeSave: beforeSave}
		run(t, fixture.service, fixture.db)
	})
}

func WithRejectedUploads(t *testing.T, bothServers bool, run func(*testing.T, Service, database.Service)) {
	t.Helper()
	servers := []*fixtureServer{
		rejectingUploads(FixtureServerID, FixtureServerName, 1),
		healthyServer(OtherFixtureServerID, OtherFixtureServerName, 200, 8),
	}
	if bothServers {
		servers[1] = rejectingUploads(OtherFixtureServerID, OtherFixtureServerName, 200)
	}
	withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
		run(t, fixture.service, fixture.db)
	})
}

type interceptedDatabase struct {
	database.Service

	beforeSave func(types.SpeedTestResult) error
}

func (d interceptedDatabase) SaveSpeedTest(ctx context.Context, result types.SpeedTestResult) (*types.SpeedTestResult, error) {
	if err := d.beforeSave(result); err != nil {
		return nil, err
	}
	return d.Service.SaveSpeedTest(ctx, result)
}
