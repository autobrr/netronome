// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	st "github.com/showwin/speedtest-go/speedtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/autobrr/netronome/internal/config"
	"github.com/autobrr/netronome/internal/database"
	"github.com/autobrr/netronome/internal/types"
)

type attemptLog struct {
	mu  sync.Mutex
	ids []string
}

func recordAttempts(network *fixtureNetwork) *attemptLog {
	attempts := &attemptLog{}
	network.handle = func(_ http.ResponseWriter, r *http.Request) bool {
		server := network.servers[r.Host]
		if r.Method == http.MethodHead && server != nil {
			attempts.mu.Lock()
			attempts.ids = append(attempts.ids, server.id)
			attempts.mu.Unlock()
		}
		return false
	}
	return attempts
}

func (l *attemptLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	taken := l.ids
	l.ids = nil
	return taken
}

func repairableServer(id, sponsor string, distance float64) (server *fixtureServer, broken *atomic.Bool) {
	broken = &atomic.Bool{}
	broken.Store(true)
	server = healthyServer(id, sponsor, distance, 8)
	accept, reject := server.upload, status(http.StatusInternalServerError, "")
	server.upload = func(w http.ResponseWriter, r *http.Request) {
		if broken.Load() {
			reject(w, r)
			return
		}
		accept(w, r)
	}
	return server, broken
}

func brokenPoitiersAndHostinger() []*fixtureServer {
	return []*fixtureServer{
		rejectingUploads(firstServerID, "ORANGE FRANCE", 1), healthyServer(secondServerID, "Hostinger", 200, 8),
	}
}

func explicitTest(id string) *types.TestOptions {
	options := fullTest()
	options.ServerIDs = []string{id}
	return options
}

func scheduledTest() *types.TestOptions {
	options := fullTest()
	options.IsScheduled = true
	return options
}

func TestFailedServerIsAvoidedFor24Hours(t *testing.T) {
	const day = 24 * time.Hour
	both, onlySecond := []string{firstServerID, secondServerID}, []string{secondServerID}
	tests := []struct {
		name      string
		renewed   bool
		after     time.Duration
		attempted []string
	}{
		{"one second before the end", false, day - time.Second, onlySecond},
		{"at the end", false, day, both},
		{"one second before the renewed end", true, day - time.Second, onlySecond},
		{"at the renewed end", true, day, both},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withServiceFixture(t, fixtureConfig(), brokenPoitiersAndHostinger(), func(t *testing.T, fixture *serviceFixture) {
				attempts := recordAttempts(fixture.network)
				var failedAt, selectAt time.Time
				fixture.network.observe = func(update types.SpeedUpdate) {
					if update.Type == "" && update.Revision > 1 {
						failedAt = time.Now()
					}
				}
				runner := fixture.service.speedtestNetRunner
				list := runner.listServers
				runner.listServers = func(ctx context.Context, client *st.Speedtest) (st.Servers, error) {
					servers, err := list(ctx, client)
					time.Sleep(time.Until(selectAt))
					if !selectAt.IsZero() {
						assert.Zero(t, time.Since(selectAt), "delay of the selection")
					}
					return servers, err
				}

				_, _ = fixture.service.RunTest(t.Context(), fullTest())
				require.Equal(t, both, attempts.take())
				_, _ = fixture.service.RunTest(t.Context(), fullTest())
				assert.Equal(t, onlySecond, attempts.take(), "immediately")
				if tt.renewed {
					first := failedAt
					time.Sleep(day / 2)
					_, _ = fixture.service.RunTest(t.Context(), explicitTest(firstServerID))
					require.Equal(t, []string{firstServerID}, attempts.take())
					require.Greater(t, failedAt.Sub(first), day/2)
				}

				selectAt = failedAt.Add(tt.after)
				time.Sleep(time.Until(selectAt.Add(-10 * time.Second)))
				_, _ = fixture.service.RunTest(t.Context(), scheduledTest())
				assert.Equal(t, tt.attempted, attempts.take())
			})
		})
	}
}

func TestOnlyServerFailuresExcludeAServer(t *testing.T) {
	both := []string{firstServerID, secondServerID}
	cancelDuringDownloadOf := func(sponsor string) func(*serviceFixture, func()) {
		return func(fixture *serviceFixture, cancel func()) {
			fixture.network.observe = func(update types.SpeedUpdate) {
				if update.ServerName == sponsor && update.Type == "download" {
					cancel()
				}
			}
		}
	}
	failDiscoveryOnce := func(fixture *serviceFixture, _ func()) {
		runner := fixture.service.speedtestNetRunner
		list := runner.listServers
		runner.listServers = func(context.Context, *st.Speedtest) (st.Servers, error) {
			runner.listServers = list
			return nil, errors.New("connection reset")
		}
	}
	tests := []struct {
		name      string
		sabotage  func(*fixtureServer)
		timeout   int
		interrupt func(fixture *serviceFixture, cancel func())
		limit     time.Duration
		attempted []string
		excluded  string
	}{
		{
			name: "rejected test ping", sabotage: func(s *fixtureServer) { s.ping = servePings(pingsOfDiscovery, status(503, "")) },
			attempted: both, excluded: "ping: no successful ping response: HTTP 503 Service Unavailable",
		},
		{
			name: "ping time limit", sabotage: func(s *fixtureServer) { s.ping = servePings(pingsOfDiscovery, hang) },
			attempted: both, excluded: "ping: timed out after 30s",
		},
		{
			name: "lost connection", sabotage: func(s *fixtureServer) { s.ping = servePings(pingsOfDiscovery, dropConnection) },
			attempted: both, excluded: "ping: no successful ping response: EOF",
		},
		{
			name: "empty download", sabotage: func(s *fixtureServer) { s.download = status(200, "") },
			attempted: both, excluded: "download: no data was transferred",
		},
		{
			name: "download time limit", sabotage: func(s *fixtureServer) { s.download = hang }, timeout: 5,
			attempted: both, excluded: "download: timed out after 5s",
		},
		{
			name: "rejected upload", sabotage: func(s *fixtureServer) { s.upload = status(500, "") },
			attempted: both, excluded: "upload: no data was transferred: HTTP 500 Internal Server Error",
		},
		{
			name: "upload time limit", sabotage: func(s *fixtureServer) { s.upload = hang }, timeout: 15,
			attempted: both, excluded: "upload: timed out after 15s",
		},
		{
			name: "server failure and then a cancelled retry", sabotage: func(s *fixtureServer) { s.upload = status(500, "") },
			interrupt: cancelDuringDownloadOf("Hostinger"),
			attempted: both, excluded: "upload: no data was transferred: HTTP 500 Internal Server Error",
		},
		{name: "missed discovery probe", sabotage: func(s *fixtureServer) { missDiscovery(s) }, attempted: []string{secondServerID}},
		{name: "failed discovery", interrupt: failDiscoveryOnce},
		{name: "cancelled test", interrupt: cancelDuringDownloadOf("ORANGE FRANCE"), attempted: []string{firstServerID}},
		{name: "overall deadline", limit: 10 * time.Second, attempted: []string{firstServerID}},
		{name: "overall deadline on a silent server", sabotage: func(s *fixtureServer) { s.download = hang }, limit: 10 * time.Second, attempted: []string{firstServerID}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first := healthyServer(firstServerID, "ORANGE FRANCE", 1, 8)
			if tt.sabotage != nil {
				tt.sabotage(first)
			}
			servers := []*fixtureServer{first, healthyServer(secondServerID, "Hostinger", 200, 8)}
			withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
				attempts := recordAttempts(fixture.network)
				ctx, cancel := context.WithTimeout(t.Context(), cmp.Or(tt.limit, time.Hour))
				defer cancel()
				if tt.timeout > 0 {
					runner := fixture.service.speedtestNetRunner
					usual := runner.config.Timeout
					runner.config.Timeout = tt.timeout
					fixture.network.observe = onReset(func() { runner.config.Timeout = usual })
				}
				if tt.interrupt != nil {
					tt.interrupt(fixture, cancel)
				}
				result, err := fixture.service.RunTest(ctx, fullTest())
				failures := speedtestNetFailures(err)
				if err == nil {
					failures = result.failedAttempts
				}
				require.Equal(t, tt.attempted, slices.Compact(attempts.take()))
				wanted := firstServerID
				if tt.excluded != "" {
					wanted = secondServerID
					require.NotEmpty(t, failures)
					require.Equal(t, firstServerID, failures[0].ServerID)
					require.Equal(t, tt.excluded, fmt.Sprintf("%s: %v", failures[0].Phase, failures[0].Reason))
				}

				fixture.network.observe = nil
				time.Sleep(libraryWorkerExitDelay)
				*first = *healthyServer(firstServerID, "ORANGE FRANCE", 1, 8)
				result, err = fixture.service.RunTest(t.Context(), fullTest())
				require.NoError(t, err)
				assert.Equal(t, []string{wanted}, attempts.take())
				assert.Equal(t, wanted, result.ServerID)
			})
		})
	}
}

func TestExclusionIsSharedByEveryRun(t *testing.T) {
	for name, failing := range map[string]*types.TestOptions{
		"after a schedule":             scheduledTest(),
		"after a manual run":           fullTest(),
		"after an explicit manual run": explicitTest(firstServerID),
	} {
		t.Run(name, func(t *testing.T) {
			withServiceFixture(t, fixtureConfig(), brokenPoitiersAndHostinger(), func(t *testing.T, fixture *serviceFixture) {
				attempts := recordAttempts(fixture.network)
				_, _ = fixture.service.RunTest(t.Context(), failing)
				require.Contains(t, attempts.take(), firstServerID)
				for _, options := range []*types.TestOptions{scheduledTest(), scheduledTest(), fullTest()} {
					_, err := fixture.service.RunTest(t.Context(), options)
					require.NoError(t, err)
					assert.Equal(t, []string{secondServerID}, attempts.take())
				}
			})
		})
	}
}

func TestOnlyAFullSuccessfulTestClearsAnExclusion(t *testing.T) {
	tests := []struct {
		name             string
		download, upload bool
		repaired         bool
		next             []string
	}{
		{"full test", true, true, true, []string{firstServerID}},
		{"ping only", false, false, true, []string{secondServerID}},
		{"download only", true, false, true, []string{secondServerID}},
		{"upload only", false, true, true, []string{secondServerID}},
		{"full test that fails", true, true, false, []string{secondServerID}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first, broken := repairableServer(firstServerID, "ORANGE FRANCE", 1)
			servers := []*fixtureServer{first, healthyServer(secondServerID, "Hostinger", 200, 8)}
			withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
				attempts := recordAttempts(fixture.network)
				_, err := fixture.service.RunTest(t.Context(), scheduledTest())
				require.NoError(t, err)
				require.Equal(t, []string{firstServerID, secondServerID}, attempts.take())

				broken.Store(!tt.repaired)
				options := explicitTest(firstServerID)
				options.EnableDownload, options.EnableUpload = tt.download, tt.upload
				result, err := fixture.service.RunTest(t.Context(), options)
				assert.Equal(t, []string{firstServerID}, attempts.take(), "explicit choice")
				if tt.repaired {
					require.NoError(t, err)
					assert.Equal(t, firstServerID, result.ServerID)
				} else {
					require.Error(t, err)
				}

				broken.Store(false)
				_, err = fixture.service.RunTest(t.Context(), scheduledTest())
				require.NoError(t, err)
				assert.Equal(t, tt.next, attempts.take())
			})
		})
	}
}

func TestRestartClearsExclusionsAndKeepsTheCatalogue(t *testing.T) {
	withServiceFixture(t, fixtureConfig(), brokenPoitiersAndHostinger(), func(t *testing.T, fixture *serviceFixture) {
		stored := []database.SpeedtestServer{
			{ID: firstServerID, Name: "Poitiers", Sponsor: "ORANGE FRANCE", ObservedAt: time.Now().UTC()},
			{ID: secondServerID, Name: "Paris", Sponsor: "Hostinger", ObservedAt: time.Now().UTC()},
		}
		source := &database.SpeedtestServerSource{Key: sourceKeyLocal, UpdatedAt: time.Now().UTC()}
		require.NoError(t, fixture.db.SaveSpeedtestServerCatalogue(t.Context(), stored, source))
		before, err := fixture.db.ListSpeedtestServers(t.Context())
		require.NoError(t, err)
		require.Len(t, before, len(stored))

		attempts := recordAttempts(fixture.network)
		for _, wanted := range [][]string{{firstServerID, secondServerID}, {secondServerID}} {
			_, err := fixture.service.RunTest(t.Context(), scheduledTest())
			require.NoError(t, err)
			require.Equal(t, wanted, attempts.take())
		}

		restarted := New(fixture.db, fixtureConfig(), nil, &config.Config{}).(*service)
		fixture.network.install(restarted.speedtestNetRunner)
		_, err = restarted.RunTest(t.Context(), scheduledTest())
		require.NoError(t, err)
		assert.Equal(t, []string{firstServerID, secondServerID}, attempts.take())
		after, err := fixture.db.ListSpeedtestServers(t.Context())
		require.NoError(t, err)
		assert.Equal(t, before, after)
	})
}

func TestSelectionWithExcludedServers(t *testing.T) {
	broken := func(id string, distance float64) *fixtureServer { return rejectingUploads(id, "Server "+id, distance) }
	healthy := func(id string, distance float64, delay time.Duration) *fixtureServer {
		server := healthyServer(id, "Server "+id, distance, 8)
		server.ping = func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(delay)
			_, _ = io.WriteString(w, "ok")
		}
		return server
	}
	withoutProbes := func(server *fixtureServer, runs int32) *fixtureServer {
		var requests atomic.Int32
		server.ping = func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) <= runs*pingsOfDiscovery {
				dropConnection(w, r)
			}
			_, _ = io.WriteString(w, "ok")
		}
		return server
	}
	const slow, fast = 200 * time.Millisecond, 10 * time.Millisecond
	tests := []struct {
		name      string
		servers   []*fixtureServer
		failFirst []string
		attempted [][]string
	}{
		{
			"every server excluded",
			[]*fixtureServer{broken("1", 1), broken("2", 2), broken("3", 300)},
			[]string{"3", "1", "2"},
			[][]string{{"3", "1"}, {"2", "3"}, {"1", "2"}},
		},
		{
			"retry on the only excluded server left",
			[]*fixtureServer{broken("1", 1), broken("2", 2)},
			[]string{"1"},
			[][]string{{"2", "1"}, {"2", "1"}},
		},
		{
			"5 km from the nearest server that is not excluded",
			[]*fixtureServer{broken("1", 1), healthy("2", 10, slow), healthy("3", 15, fast), healthy("4", 16, 0)},
			[]string{"1"},
			[][]string{{"3"}},
		},
		{
			"excluded server answers and the other one does not",
			[]*fixtureServer{broken("1", 1), withoutProbes(healthy("2", 200, 0), 2)},
			[]string{"1"},
			[][]string{{"2"}},
		},
		{
			"server that answers and is not excluded",
			[]*fixtureServer{broken("1", 1), withoutProbes(healthy("2", 2, 0), 2), healthy("3", 300, 0)},
			[]string{"1"},
			[][]string{{"3"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withServiceFixture(t, fixtureConfig(), tt.servers, func(t *testing.T, fixture *serviceFixture) {
				attempts := recordAttempts(fixture.network)
				for _, id := range tt.failFirst {
					_, err := fixture.service.RunTest(t.Context(), explicitTest(id))
					require.Error(t, err)
					require.Equal(t, []string{id}, attempts.take())
				}
				for run, wanted := range tt.attempted {
					_, _ = fixture.service.RunTest(t.Context(), scheduledTest())
					assert.Equal(t, wanted, attempts.take(), "run %d", run+1)
				}
			})
		})
	}
}

func TestLateOlderAssessmentDoesNotReplaceANewerOne(t *testing.T) {
	for _, newerFails := range []bool{true, false} {
		for _, lastToEnd := range []string{"older", "newer"} {
			t.Run(fmt.Sprintf("newer fails: %t, %s ends last", newerFails, lastToEnd), func(t *testing.T) {
				first, broken := repairableServer(firstServerID, "ORANGE FRANCE", 1)
				servers := []*fixtureServer{first, healthyServer(secondServerID, "Hostinger", 200, 8)}
				withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
					olderStarted, held, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
					var olderPings, heldPings atomic.Int32
					fixture.network.observe = func(update types.SpeedUpdate) {
						if update.Type != "ping" {
							return
						}
						if update.RunID == "older" && olderPings.Add(1) == 1 {
							close(olderStarted)
						}
						if update.RunID == lastToEnd && heldPings.Add(1) == pingUpdatesOfAnAttempt {
							close(held)
							<-release
						}
					}
					start := func(runID string) <-chan bool {
						failed := make(chan bool, 1)
						go func() {
							options := explicitTest(firstServerID)
							options.RunID = runID
							_, err := fixture.service.RunTest(t.Context(), options)
							failed <- err != nil
						}()
						return failed
					}
					fails := map[string]bool{"older": !newerFails, "newer": newerFails}
					firstToEnd := map[string]string{"older": "newer", "newer": "older"}[lastToEnd]

					broken.Store(fails[firstToEnd])
					ended := map[string]<-chan bool{"older": start("older")}
					<-olderStarted
					ended["newer"] = start("newer")
					<-held
					require.Equal(t, fails[firstToEnd], <-ended[firstToEnd])
					broken.Store(fails[lastToEnd])
					close(release)
					require.Equal(t, fails[lastToEnd], <-ended[lastToEnd])

					broken.Store(false)
					result, err := fixture.service.RunTest(t.Context(), scheduledTest())
					require.NoError(t, err)
					wanted := firstServerID
					if newerFails {
						wanted = secondServerID
					}
					assert.Equal(t, wanted, result.ServerID)
				})
			})
		}
	}
}

const (
	scheduledRuns = 52
	runInterval   = 5 * time.Minute
)

func (f *serviceFixture) saveEarlierResult(t *testing.T) int64 {
	t.Helper()
	saved, err := f.db.SaveSpeedTest(t.Context(), types.SpeedTestResult{
		ServerName: "Earlier", ServerID: "1", TestType: "speedtest", DownloadSpeed: 500, UploadSpeed: 400, Latency: "10ms",
	})
	require.NoError(t, err)
	return saved.ID
}

func TestRepeatedRunsAvoidABrokenServer(t *testing.T) {
	t.Parallel()
	withServiceFixture(t, fixtureConfig(), brokenPoitiersAndHostinger(), func(t *testing.T, fixture *serviceFixture) {
		attempts := recordAttempts(fixture.network)
		started := time.Now()
		transfers := 0
		for run := range scheduledRuns {
			time.Sleep(time.Until(started.Add(time.Duration(run) * runInterval)))
			_, err := fixture.service.RunTest(t.Context(), scheduledTest())
			require.NoError(t, err)
			if run == 0 {
				require.Equal(t, []string{firstServerID, secondServerID}, attempts.take())
				time.Sleep(libraryWorkerExitDelay)
				transfers = fixture.network.requestCount("62028 download") + fixture.network.requestCount("62028 upload")
				require.Positive(t, transfers)
				continue
			}
			require.Equal(t, []string{secondServerID}, attempts.take(), "run %d", run+1)
		}

		assert.Equal(t, transfers, fixture.network.requestCount("62028 download")+fixture.network.requestCount("62028 upload"), "transfers")
		assert.Equal(t, scheduledRuns*pingsOfDiscovery+pingsOfAnAttempt, fixture.network.requestCount("62028 ping"), "discovery and test pings")
		history := fixture.history(t)
		require.Len(t, history, scheduledRuns)
		for _, stored := range history {
			assert.Equal(t, secondServerID, stored.ServerID)
		}
		assert.Equal(t, scheduledRuns, fixture.eventCount(database.NotificationEventSpeedtestComplete))
		assert.Empty(t, fixture.failurePayloads())
	})
}

func TestRepeatedRunsWithOnlyBrokenServers(t *testing.T) {
	t.Parallel()
	servers := []*fixtureServer{
		rejectingUploads(firstServerID, "ORANGE FRANCE", 1),
		rejectingUploads(secondServerID, "Hostinger", 200),
		rejectingUploads("3", "Third", 300),
	}
	withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
		earlier := fixture.saveEarlierResult(t)
		attempts := recordAttempts(fixture.network)
		started := time.Now()
		for run := range scheduledRuns {
			time.Sleep(time.Until(started.Add(time.Duration(run) * runInterval)))
			_, err := fixture.service.RunTest(t.Context(), scheduledTest())
			failures := speedtestNetFailures(err)
			require.Len(t, failures, 2)
			attempted := attempts.take()
			require.Equal(t, []string{failures[0].ServerID, failures[1].ServerID}, attempted)
			require.NotEqual(t, attempted[0], attempted[1], "run %d", run+1)
			require.Equal(t, run+1, fixture.eventCount(database.NotificationEventSpeedtestFailed), "failure events")
		}

		for _, payload := range fixture.failurePayloads() {
			assert.Equal(t, 1, strings.Count(payload, "Retry Server"))
		}
		history := fixture.history(t)
		require.Len(t, history, 1)
		assert.Equal(t, earlier, history[0].ID)
		assert.Zero(t, fixture.eventCount(database.NotificationEventSpeedtestComplete))
		assert.Zero(t, fixture.network.completedUpdates())
	})
}
