// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	st "github.com/showwin/speedtest-go/speedtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/autobrr/netronome/internal/database"
	"github.com/autobrr/netronome/internal/types"
)

const (
	pingsOfDiscovery   = 2
	pingsOfAnAttempt   = 11
	firstMbps          = 16
	secondMbps         = 4
	firstServerID      = "62028"
	secondServerID     = "73569"
	bothServersFailed  = "[FAIL] Speed Test Failed - Provider: **speedtest** | Server: **ORANGE FRANCE (62028)** | Phase: **upload** | Reason: no data was transferred: HTTP 500 Internal Server Error"
	secondServerFailed = " | Retry Server: **Hostinger (73569)**"
)

func dropConnection(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func servePings(allowed int32, rest http.HandlerFunc) http.HandlerFunc {
	var served atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		if served.Add(1) <= allowed {
			_, _ = io.WriteString(w, "ok")
			return
		}
		rest(w, r)
	}
}

func missDiscovery(server *fixtureServer) *fixtureServer {
	var requests atomic.Int32
	server.ping = func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) <= pingsOfDiscovery {
			dropConnection(w, r)
		}
		_, _ = io.WriteString(w, "ok")
	}
	return server
}

func rejectingUploads(id, sponsor string, distance float64) *fixtureServer {
	server := healthyServer(id, sponsor, distance, firstMbps)
	server.upload = status(http.StatusInternalServerError, "")
	return server
}

func (f *serviceFixture) attempted(id string) bool {
	return f.network.requestCount(id+" ping") > pingsOfDiscovery
}

func (f *serviceFixture) failurePayloads() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events[database.NotificationEventSpeedtestFailed])
}

func updatesByRun(network *fixtureNetwork) map[string][]types.SpeedUpdate {
	network.mu.Lock()
	defer network.mu.Unlock()
	byRun := make(map[string][]types.SpeedUpdate)
	for _, update := range network.progress {
		byRun[update.RunID] = append(byRun[update.RunID], update)
	}
	return byRun
}

func onReset(act func()) func(types.SpeedUpdate) {
	return func(update types.SpeedUpdate) {
		if update.Type == "" && update.Revision > 1 && !update.RunEnded {
			act()
		}
	}
}

func TestAutomaticRunRepeatsTheWholeTestOnAnotherServer(t *testing.T) {
	tests := []struct {
		name     string
		sabotage func(*fixtureServer)
		phases   []string
	}{
		{"upload rejected after a valid download", func(s *fixtureServer) { s.upload = status(500, "") }, []string{"ping", "download"}},
		{"upload without an answer", func(s *fixtureServer) { s.upload = hang }, []string{"ping", "download"}},
		{"invalid download", func(s *fixtureServer) { s.download = status(200, "") }, []string{"ping"}},
		{"download without an answer", func(s *fixtureServer) { s.download = hang }, []string{"ping"}},
		{"rejected test ping", func(s *fixtureServer) { s.ping = servePings(pingsOfDiscovery, status(503, "")) }, nil},
		{"lost connection", func(s *fixtureServer) { s.ping = servePings(pingsOfDiscovery, dropConnection) }, nil},
	}
	for _, tt := range tests {
		for _, entry := range runEntryPoints {
			t.Run(tt.name+", "+entry.name, func(t *testing.T) {
				first := healthyServer(firstServerID, "ORANGE FRANCE", 1, firstMbps)
				tt.sabotage(first)
				servers := []*fixtureServer{first, healthyServer(secondServerID, "Hostinger", 200, secondMbps)}
				withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
					watch := watchRequests(fixture.network, nil)
					var retriedAt time.Time
					fixture.network.observe = onReset(func() { retriedAt = time.Now() })

					result, err := entry.run(fixture, t.Context(), fullTest())

					require.NoError(t, err)
					assert.Equal(t, secondServerID, result.ServerID)
					assert.Equal(t, "Hostinger", result.Server)
					assert.Equal(t, "server-73569.test:8080", result.ServerHost)
					assert.InEpsilon(t, secondMbps, result.DownloadSpeed, 0.35)
					assert.InEpsilon(t, secondMbps, result.UploadSpeed, 0.35)
					assert.False(t, result.Timestamp.Before(retriedAt), "the result starts before the retry")

					assert.Equal(t, 1, watch.kinds[requestServerList], "server list requests")
					assert.Equal(t, pingsOfDiscovery+pingsOfAnAttempt, fixture.network.requestCount("73569 ping"))
					assert.Positive(t, fixture.network.requestCount("73569 download"))
					assert.Positive(t, fixture.network.requestCount("73569 upload"))

					var phases [][]string
					for i, update := range fixture.network.progress {
						assert.Equal(t, i+1, update.Revision)
						switch {
						case update.Type == "":
							assert.Equal(t, types.SpeedUpdate{RunID: update.RunID, Revision: update.Revision}, update)
							phases = append(phases, nil)
						case !slices.Contains(phases[len(phases)-1], update.Type):
							phases[len(phases)-1] = append(phases[len(phases)-1], update.Type)
						}
						if update.Type != "" {
							assert.Equal(t, []string{"ORANGE FRANCE", "Hostinger"}[len(phases)-1], update.ServerName)
						}
					}
					require.Len(t, phases, 2, "progress of each attempt")
					assert.Subset(t, phases[0], tt.phases)
					if entry.name == "runner" {
						assert.Equal(t, []string{"ping", "download", "upload"}, phases[1])
						return
					}
					assert.Equal(t, []string{"ping", "download", "upload", "complete"}, phases[1])
					assert.Equal(t, 1, fixture.network.completedUpdates())
					fixture.requireSingleSuccess(t, result)
					for _, event := range append([]string{database.NotificationEventSpeedtestComplete}, thresholdEvents...) {
						require.Equal(t, 1, fixture.eventCount(event), event)
						assert.Contains(t, fixture.events[event][0], "Hostinger", event)
						assert.NotContains(t, fixture.events[event][0], "ORANGE", event)
					}
				})
			})
		}
	}
}

func TestAutomaticRunStopsAfterTwoFailures(t *testing.T) {
	for _, entry := range runEntryPoints {
		t.Run(entry.name, func(t *testing.T) {
			second := healthyServer(secondServerID, "Hostinger", 200, secondMbps)
			second.ping = servePings(pingsOfDiscovery, status(http.StatusServiceUnavailable, "private text"))
			servers := []*fixtureServer{
				rejectingUploads(firstServerID, "ORANGE FRANCE", 1), second, healthyServer("3", "Healthy", 300, 8),
			}
			withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
				_, err := entry.run(fixture, t.Context(), &types.TestOptions{EnableDownload: true, EnableUpload: true, IsScheduled: true})

				failures, ok := errors.AsType[speedtestNetErrors](err)
				require.True(t, ok, "%v", err)
				require.Len(t, failures, 2)
				assert.Equal(t, []string{firstServerID, secondServerID}, []string{failures[0].ServerID, failures[1].ServerID})
				require.ErrorContains(t, err, "upload failed on server ORANGE FRANCE (62028): no data was transferred: HTTP 500 Internal Server Error; "+
					"ping failed on server Hostinger (73569): no successful ping response: HTTP 503 Service Unavailable")
				assert.False(t, fixture.attempted("3"), "third attempt")
				if entry.name == "runner" {
					fixture.requireNoTrace(t)
					return
				}
				fixture.requireSingleFailure(t)
				assert.Equal(t, []string{bothServersFailed + secondServerFailed +
					" | Phase: **ping** | Reason: no successful ping response: HTTP 503 Service Unavailable"}, fixture.failurePayloads())
				last := fixture.network.lastUpdate()
				assert.Equal(t, types.SpeedUpdate{RunID: last.RunID, Revision: last.Revision, IsScheduled: true, RunEnded: true}, last)
			})
		})
	}
}

func TestAutomaticRunNeverRepeatsAServer(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		t.Run(map[bool]string{false: "single candidate", true: "repeated ID"}[repeated], func(t *testing.T) {
			servers := []*fixtureServer{rejectingUploads(firstServerID, "ORANGE FRANCE", 1)}
			withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
				runner := fixture.service.speedtestNetRunner
				if repeated {
					list := runner.listServers
					runner.listServers = func(ctx context.Context, client *st.Speedtest) (st.Servers, error) {
						listed, err := list(ctx, client)
						again := *listed[0]
						again.Name, again.Distance = "Another entry", 9
						return append(listed, &again), err
					}
				}
				_, err := fixture.service.RunTest(t.Context(), fullTest())
				require.Error(t, err)
				fixture.requireSingleFailure(t)
				assert.Equal(t, []string{bothServersFailed}, fixture.failurePayloads())
				assert.Equal(t, pingsOfDiscovery+pingsOfAnAttempt, fixture.network.requestCount("62028 ping"))
			})
		})
	}
}

func TestAutomaticSelectionOrder(t *testing.T) {
	delayed := func(server *fixtureServer, delay time.Duration) *fixtureServer {
		server.ping = func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(delay)
			_, _ = io.WriteString(w, "ok")
		}
		return server
	}
	const slow, fast = 200 * time.Millisecond, 10 * time.Millisecond
	healthy := func(id string, distance float64) *fixtureServer { return healthyServer(id, "Server "+id, distance, 8) }
	broken := func(id string, distance float64) *fixtureServer { return rejectingUploads(id, "Server "+id, distance) }
	unreachable := func(id string, distance float64) *fixtureServer {
		return &fixtureServer{id: id, sponsor: "Server " + id, distance: distance, refused: true}
	}
	rejected := func(id string, distance float64) *fixtureServer {
		return brokenServer(id, "Server "+id, distance, "error page")
	}
	tests := []struct {
		name      string
		servers   []*fixtureServer
		attempted []string
		fails     bool
	}{
		{"nearest", []*fixtureServer{delayed(healthy("1", 1), slow), delayed(healthy("2", 6.1), fast)}, []string{"1"}, false},
		{"lowest latency at the same distance", []*fixtureServer{delayed(healthy("1", 1), slow), delayed(healthy("2", 1), fast)}, []string{"2"}, false},
		{"lowest latency within 5 km", []*fixtureServer{delayed(healthy("1", 1), slow), delayed(healthy("2", 6), fast)}, []string{"2"}, false},
		{"farther server that responded", []*fixtureServer{missDiscovery(healthy("1", 1)), healthy("2", 900)}, []string{"2"}, false},
		{
			"retry measures the 5 km from the nearest remaining server",
			[]*fixtureServer{broken("1", 1), delayed(healthy("2", 10), slow), delayed(healthy("3", 15), fast), delayed(healthy("4", 16), 0)},
			[]string{"1", "3"}, false,
		},
		{"every probe missed", []*fixtureServer{missDiscovery(healthy("1", 7)), missDiscovery(healthy("2", 8))}, []string{"1"}, false},
		{"every probe missed, nearest fails", []*fixtureServer{missDiscovery(broken("1", 7)), missDiscovery(healthy("2", 8)), missDiscovery(healthy("3", 9))}, []string{"1", "2"}, false},
		{"retry on a server that missed its probe", []*fixtureServer{broken("1", 7), missDiscovery(healthy("2", 3))}, []string{"1", "2"}, false},
		{"nearer servers answered with an HTTP error", []*fixtureServer{rejected("1", 1), rejected("2", 2), healthy("3", 200)}, []string{"3"}, false},
		{"fast HTTP error within 5 km", []*fixtureServer{rejected("1", 2), delayed(healthy("2", 1), slow)}, []string{"2"}, false},
		{"both unreachable", []*fixtureServer{unreachable("1", 7), unreachable("2", 8)}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withServiceFixture(t, fixtureConfig(), tt.servers, func(t *testing.T, fixture *serviceFixture) {
				result, err := fixture.service.RunTest(t.Context(), fullTest())
				if tt.fails {
					require.Error(t, err)
					fixture.requireSingleFailure(t, "Server 1 (1)", "Server 2 (2)", "Reason: no successful ping response: connection refused")
					return
				}
				require.NoError(t, err)
				fixture.requireSingleSuccess(t, result)
				assert.Equal(t, tt.attempted[len(tt.attempted)-1], result.ServerID)
				for _, server := range tt.servers {
					wanted := pingsOfDiscovery
					if slices.Contains(tt.attempted, server.id) {
						wanted += pingsOfAnAttempt
					}
					assert.Equal(t, wanted, fixture.network.requestCount(server.id+" ping"), "pings of server %s", server.id)
					assert.Equal(t, slices.Contains(tt.attempted, server.id), fixture.network.requestCount(server.id+" download") > 0)
				}
			})
		})
	}
}

func TestExplicitSelectionIsNeverReplaced(t *testing.T) {
	unlisted := func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<settings><servers><server url="http://server-62028.test:8080/speedtest/upload.php" id="62028" sponsor="ORANGE FRANCE"/></servers></settings>`)
	}
	tests := []struct {
		name   string
		ids    []string
		lookup bool
	}{
		{"one ID", []string{firstServerID}, false},
		{"first of two IDs", []string{firstServerID, secondServerID}, false},
		{"direct lookup", []string{firstServerID}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			servers := []*fixtureServer{rejectingUploads(firstServerID, "ORANGE FRANCE", 1), healthyServer(secondServerID, "Hostinger", 200, 8)}
			withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
				if tt.lookup {
					runner := fixture.service.speedtestNetRunner
					list := runner.listServers
					runner.listServers = func(ctx context.Context, client *st.Speedtest) (st.Servers, error) {
						listed, err := list(ctx, client)
						return listed.Filter(func(server *st.Server) bool { return server.ID != firstServerID }), err
					}
					watchRequests(fixture.network, func(kind string, _ int, w http.ResponseWriter, r *http.Request) bool {
						if kind == requestLookup {
							unlisted(w, r)
						}
						return kind == requestLookup
					})
				}
				options := fullTest()
				options.ServerIDs = tt.ids
				_, err := fixture.service.RunTest(t.Context(), options)
				require.Error(t, err)
				fixture.requireSingleFailure(t)
				assert.Equal(t, []string{bothServersFailed}, fixture.failurePayloads())
				assert.Equal(t, pingsOfDiscovery, fixture.network.requestCount("73569 ping"), "only discovery contacts the other server")
			})
		})
	}
}

func TestValidResultIsNotRetried(t *testing.T) {
	servers := []*fixtureServer{healthyServer(firstServerID, "ORANGE FRANCE", 1, 0.1), healthyServer(secondServerID, "Hostinger", 200, 100)}
	withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
		result, err := fixture.service.RunTest(t.Context(), fullTest())
		require.NoError(t, err)
		assert.InEpsilon(t, 0.1, result.DownloadSpeed, 0.35)
		assert.False(t, fixture.attempted(secondServerID))
	})
}

func TestFailedSaveIsNotRetried(t *testing.T) {
	servers := []*fixtureServer{
		rejectingUploads(firstServerID, "ORANGE FRANCE", 1),
		healthyServer(secondServerID, "Hostinger", 200, 8), healthyServer("3", "Healthy", 300, 8),
	}
	withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
		saves := 0
		handler := fixture.service.resultHandler.(*DefaultResultHandler)
		handler.db = interceptedDatabase{Service: fixture.db, beforeSave: func(types.SpeedTestResult) error {
			saves++
			return errors.New("database is locked")
		}}
		_, err := fixture.service.RunTest(t.Context(), fullTest())
		require.ErrorContains(t, err, "database is locked")
		assert.Equal(t, 1, saves)
		assert.False(t, fixture.attempted("3"))
		fixture.requireSingleFailure(t)
		assert.Equal(t, []string{bothServersFailed + secondServerFailed +
			" | Phase: **storage** | Reason: the result was not saved: see the Netronome log"}, fixture.failurePayloads())
	})
}

func TestRetryStopsWithItsRun(t *testing.T) {
	type observer = func(types.SpeedUpdate)
	cancelInDownloadOf := func(server string) func(context.Context, func()) observer {
		return func(_ context.Context, cancel func()) observer {
			var once sync.Once
			return func(update types.SpeedUpdate) {
				if update.ServerName == server && update.Type == "download" && update.Speed > 0 {
					once.Do(cancel)
				}
			}
		}
	}
	unobserved := func(context.Context, func()) observer { return nil }
	overallLimit := "Reason: the test reached its overall time limit"
	tests := []struct {
		name     string
		observe  func(ctx context.Context, cancel func()) observer
		limit    time.Duration
		retried  bool
		failures int
		payload  string
	}{
		{name: "cancelled during the first attempt", observe: cancelInDownloadOf("ORANGE FRANCE"), limit: time.Hour, failures: 1},
		{name: "cancelled between the attempts", observe: func(_ context.Context, cancel func()) observer { return onReset(cancel) }, limit: time.Hour, failures: 2},
		{name: "cancelled during the retry", observe: cancelInDownloadOf("Hostinger"), limit: time.Hour, retried: true, failures: 2},
		{
			name: "deadline during the first attempt", observe: unobserved, limit: 10 * time.Second, failures: 1,
			payload: "[FAIL] Speed Test Failed - Provider: **speedtest** | Server: **ORANGE FRANCE (62028)** | Phase: **download** | " + overallLimit,
		},
		{
			name: "deadline between the attempts", limit: 40 * time.Second, failures: 2,
			observe: func(ctx context.Context, _ func()) observer { return onReset(func() { <-ctx.Done() }) },
			payload: bothServersFailed + " | Phase: **server selection** | " + overallLimit,
		},
		{
			name: "deadline during the retry", observe: unobserved, limit: 40 * time.Second, retried: true, failures: 2,
			payload: bothServersFailed + secondServerFailed + " | Phase: **upload** | " + overallLimit,
		},
		{
			name: "five minutes during the retry", retried: true, failures: 2,
			observe: func(context.Context, func()) observer {
				started := time.Now()
				return onReset(func() { time.Sleep(speedtestNetRunLimit - 5*time.Second - time.Since(started)) })
			},
			payload: bothServersFailed + secondServerFailed + " | Phase: **download** | " + overallLimit,
		},
	}
	for _, tt := range tests {
		for _, entry := range runEntryPoints {
			t.Run(tt.name+", "+entry.name, func(t *testing.T) {
				servers := []*fixtureServer{rejectingUploads(firstServerID, "ORANGE FRANCE", 1), healthyServer(secondServerID, "Hostinger", 200, secondMbps)}
				withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
					ctx, cancel := context.WithTimeout(t.Context(), cmp.Or(tt.limit, time.Hour))
					defer cancel()
					watch := watchRequests(fixture.network, nil)
					var cancelledAt time.Time
					fixture.network.observe = tt.observe(ctx, func() { cancelledAt = time.Now(); cancel() })
					started := time.Now()

					result, err := entry.run(fixture, ctx, fullTest())

					assert.Nil(t, result)
					if tt.payload == "" {
						require.ErrorIs(t, err, errRunCancelled)
						assert.Less(t, time.Since(cancelledAt), 300*time.Millisecond, "time to stop")
					} else {
						require.ErrorIs(t, err, errRunDeadline)
						assert.InDelta(t, cmp.Or(tt.limit, speedtestNetRunLimit).Seconds(), time.Since(started).Seconds(), 0.1)
					}
					assert.Len(t, speedtestNetFailures(err), tt.failures)
					assert.Equal(t, tt.retried, fixture.attempted(secondServerID))

					synctest.Wait()
					progress, requests := len(fixture.network.progress), watch.total.Load()
					time.Sleep(libraryWorkerExitDelay)
					assert.Equal(t, requests, watch.total.Load(), "requests after the run")
					assert.Len(t, fixture.network.progress, progress, "progress after the run")
					if tt.payload == "" || entry.name == "runner" {
						fixture.requireNoTrace(t)
					} else {
						fixture.requireSingleFailure(t)
						assert.Equal(t, []string{tt.payload}, fixture.failurePayloads())
					}
					if entry.name == "service" {
						last := fixture.network.lastUpdate()
						assert.Equal(t, types.SpeedUpdate{RunID: last.RunID, Revision: last.Revision, RunEnded: true}, last)
					}
				})
			})
		}
	}
}

func TestScheduledRetryLeavesAManualRunAlone(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(map[bool]string{false: "completed retry", true: "cancelled retry"}[cancelled], func(t *testing.T) {
			servers := []*fixtureServer{rejectingUploads(firstServerID, "ORANGE FRANCE", 1), healthyServer(secondServerID, "Hostinger", 200, 8)}
			withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
				scheduledCtx, cancelScheduled := context.WithCancel(t.Context())
				defer cancelScheduled()
				retried := make(chan struct{})
				var manualRunning, manualRanDuringReset atomic.Bool
				fixture.network.observe = func(update types.SpeedUpdate) {
					onReset(func() {
						if update.RunID == "scheduled" {
							manualRanDuringReset.Store(manualRunning.Load())
							close(retried)
						}
					})(update)
					if cancelled && update.IsScheduled && update.ServerName == "Hostinger" && update.Type == "download" {
						cancelScheduled()
					}
				}

				var runs sync.WaitGroup
				runs.Go(func() {
					options := fullTest()
					options.RunID, options.IsScheduled = "scheduled", true
					_, err := fixture.service.RunTest(scheduledCtx, options)
					if cancelled {
						assert.ErrorIs(t, err, errRunCancelled)
					} else {
						assert.NoError(t, err)
					}
				})
				runs.Go(func() {
					time.Sleep(10 * time.Second)
					manualRunning.Store(true)
					defer manualRunning.Store(false)
					options := fullTest()
					options.RunID, options.ServerIDs = "manual", []string{secondServerID}
					_, err := fixture.service.RunTest(t.Context(), options)
					assert.NoError(t, err)
				})
				runs.Wait()
				<-retried
				assert.True(t, manualRanDuringReset.Load(), "the runs did not overlap during the retry")

				byRun := updatesByRun(fixture.network)
				require.Len(t, byRun, 2)
				for runID, wanted := range map[string]int{"manual": 1, "scheduled": 2} {
					resets := 0
					for i, update := range byRun[runID] {
						assert.Equal(t, i+1, update.Revision)
						assert.Equal(t, runID == "scheduled", update.IsScheduled)
						assert.Equal(t, i == len(byRun[runID])-1, update.RunEnded)
						if update.Type == "" && !update.RunEnded {
							resets++
						}
						if runID == "manual" && i > 0 {
							assert.Equal(t, "Hostinger", update.ServerName)
						}
					}
					assert.Equal(t, wanted, resets, "empty updates of the %s run", runID)
				}
				scheduled := byRun["scheduled"][len(byRun["scheduled"])-1]
				assert.True(t, byRun["manual"][len(byRun["manual"])-1].IsComplete)
				assert.Equal(t, !cancelled, scheduled.IsComplete)
				completed := 2
				if cancelled {
					completed = 1
					assert.Equal(t, types.SpeedUpdate{RunID: "scheduled", Revision: scheduled.Revision, IsScheduled: true, RunEnded: true}, scheduled)
				}
				history := fixture.history(t)
				require.Len(t, history, completed)
				for _, stored := range history {
					assert.Equal(t, secondServerID, stored.ServerID)
				}
				assert.Equal(t, completed, fixture.eventCount(database.NotificationEventSpeedtestComplete))
				assert.Empty(t, fixture.failurePayloads())
			})
		})
	}
}
