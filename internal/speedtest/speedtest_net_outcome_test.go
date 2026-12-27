// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	st "github.com/showwin/speedtest-go/speedtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/autobrr/netronome/internal/config"
	"github.com/autobrr/netronome/internal/database"
	"github.com/autobrr/netronome/internal/types"
)

func fullTest() *types.TestOptions {
	return &types.TestOptions{EnableDownload: true, EnableUpload: true}
}

func (f *serviceFixture) requireSingleFailure(t *testing.T, details ...string) {
	t.Helper()
	assert.Empty(t, f.history(t), "stored results")
	assert.Zero(t, f.eventCount(database.NotificationEventSpeedtestComplete), "completion events")
	for _, event := range thresholdEvents {
		assert.Zero(t, f.eventCount(event), event)
	}
	assert.Zero(t, f.network.completedUpdates(), "completed progress updates")
	f.mu.Lock()
	defer f.mu.Unlock()
	failures := f.events[database.NotificationEventSpeedtestFailed]
	require.Len(t, failures, 1, "failure events")
	for _, detail := range details {
		assert.Contains(t, failures[0], detail)
	}
}

func (f *serviceFixture) requireSingleSuccess(t *testing.T, result *Result) types.SpeedTestResult {
	t.Helper()
	history := f.history(t)
	require.Len(t, history, 1, "stored results")
	stored := history[0]
	assert.Equal(t, result.ID, stored.ID)
	assert.Equal(t, result.Server, stored.ServerName)
	assert.Equal(t, result.ServerID, stored.ServerID)
	assert.Equal(t, result.Latency, stored.Latency)
	assert.InDelta(t, result.DownloadSpeed, stored.DownloadSpeed, 1e-9)
	assert.InDelta(t, result.UploadSpeed, stored.UploadSpeed, 1e-9)
	assert.Equal(t, 1, f.eventCount(database.NotificationEventSpeedtestComplete), "completion events")
	assert.Zero(t, f.eventCount(database.NotificationEventSpeedtestFailed), "failure events")
	return stored
}

func TestAutomaticRunsNeverStoreABrokenServer(t *testing.T) {
	const runs = 52
	servers := []*fixtureServer{brokenServer("62028", "ORANGE FRANCE", 1, "")}
	cfg := config.SpeedTestConfig{Timeout: 30, Connections: 2}
	withServiceFixture(t, cfg, servers, func(t *testing.T, fixture *serviceFixture) {
		existing, err := fixture.db.SaveSpeedTest(t.Context(), types.SpeedTestResult{
			ServerName: "ORANGE FRANCE", ServerID: "62028", TestType: "speedtest",
			DownloadSpeed: -0.000008, UploadSpeed: -0.000008, Latency: "38ms",
		})
		require.NoError(t, err)

		failures := 0
		for run := range runs {
			_, err := fixture.service.RunTest(t.Context(), &types.TestOptions{
				EnableDownload: true, EnableUpload: true, IsScheduled: run%2 == 0,
			})
			if err != nil {
				failures++
			}
		}

		assert.Equal(t, runs, failures, "returned failures")
		assert.Equal(t, runs, fixture.eventCount(database.NotificationEventSpeedtestFailed), "failure events")
		assert.Zero(t, fixture.eventCount(database.NotificationEventSpeedtestComplete), "completion events")
		for _, event := range thresholdEvents {
			assert.Zero(t, fixture.eventCount(event), event)
		}
		assert.Zero(t, fixture.network.completedUpdates(), "completed progress updates")
		history := fixture.history(t)
		require.Len(t, history, 1, "stored results")
		assert.Equal(t, existing.ID, history[0].ID)
		assert.InDelta(t, -0.000008, history[0].DownloadSpeed, 1e-12)
	})
}

func TestSlowConnectionsStillProduceAResult(t *testing.T) {
	tests := []struct {
		mbps        float64
		connections int
	}{
		{0.1, 8}, {3, 8}, {10, 32}, {20, 8},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%g Mbps over %d connections", tt.mbps, tt.connections), func(t *testing.T) {
			servers := []*fixtureServer{healthyServer("73569", "Hostinger", 1, tt.mbps)}
			cfg := config.SpeedTestConfig{Timeout: 30, Connections: tt.connections}
			withServiceFixture(t, cfg, servers, func(t *testing.T, fixture *serviceFixture) {
				result, err := fixture.service.RunTest(t.Context(), fullTest())
				require.NoError(t, err)
				assert.InEpsilon(t, tt.mbps, result.DownloadSpeed, 0.35)
				assert.InEpsilon(t, tt.mbps, result.UploadSpeed, 0.35)
				fixture.requireSingleSuccess(t, result)
				for _, event := range thresholdEvents {
					assert.Equal(t, 1, fixture.eventCount(event), event)
				}
			})
		})
	}
}

func TestInvalidMeasurementsFailTheWholeRun(t *testing.T) {
	largeError := strings.Repeat("error ", 3<<10)
	failAfter := func(allowed int32, failure http.HandlerFunc) http.HandlerFunc {
		var served atomic.Int32
		return func(w http.ResponseWriter, r *http.Request) {
			if served.Add(1) <= allowed {
				_, _ = io.WriteString(w, "ok")
				return
			}
			failure(w, r)
		}
	}
	dropConnection := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	hang := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	const discoveryAndWarmUpPings = 3

	tests := []struct {
		name     string
		sabotage func(*fixtureServer)
		options  *types.TestOptions
		timeout  int
		phase    string
		reason   string
	}{
		{name: "empty HTTP 500 pings", sabotage: func(s *fixtureServer) { s.ping = status(500, "") }, phase: "ping", reason: "HTTP 500"},
		{name: "nonempty HTTP 500 pings", sabotage: func(s *fixtureServer) { s.ping = status(500, largeError) }, phase: "ping", reason: "HTTP 500"},
		{
			name:     "only discovery and warm-up respond",
			sabotage: func(s *fixtureServer) { s.ping = failAfter(discoveryAndWarmUpPings, dropConnection) },
			phase:    "ping", reason: "no successful ping response",
		},
		{
			name:     "ping-only test without a ping",
			sabotage: func(s *fixtureServer) { s.ping = failAfter(discoveryAndWarmUpPings, status(503, "busy")) },
			options:  &types.TestOptions{}, phase: "ping", reason: "HTTP 503",
		},
		{name: "refused connections", sabotage: func(s *fixtureServer) { s.refused = true }, phase: "ping", reason: "connection refused"},
		{name: "ping without redirect target", sabotage: func(s *fixtureServer) { s.ping = status(302, "") }, phase: "ping", reason: "HTTP 302"},
		{name: "expired ping", sabotage: func(s *fixtureServer) { s.ping = failAfter(discoveryAndWarmUpPings, hang) }, timeout: 5, phase: "ping", reason: "timed out after 30s"},
		{name: "empty HTTP 500 downloads", sabotage: func(s *fixtureServer) { s.download = status(500, "") }, phase: "download", reason: "HTTP 500"},
		{name: "nonempty HTTP 500 downloads", sabotage: func(s *fixtureServer) { s.download = status(500, largeError) }, phase: "download", reason: "HTTP 500"},
		{name: "empty HTTP 200 downloads", sabotage: func(s *fixtureServer) { s.download = status(200, "") }, phase: "download", reason: "no data was transferred"},
		{name: "expired download with a positive rate", sabotage: func(*fixtureServer) {}, timeout: 5, phase: "download", reason: "timed out after 5s"},
		{
			name: "expired upload with a positive rate", sabotage: func(*fixtureServer) {}, timeout: 5,
			options: &types.TestOptions{EnableUpload: true}, phase: "upload", reason: "timed out after 5s",
		},
		{name: "upload rejected after a valid download", sabotage: func(s *fixtureServer) { s.upload = status(500, largeError) }, phase: "upload", reason: "HTTP 500"},
		{
			name: "upload redirected to GET", phase: "upload", reason: "redirected the upload to a GET request",
			sabotage: func(s *fixtureServer) {
				s.upload = func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						_, _ = io.Copy(io.Discard, r.Body)
						http.Redirect(w, r, "/speedtest/latency.txt", http.StatusFound)
					}
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := healthyServer("62028", "ORANGE FRANCE", 1, 8)
			tt.sabotage(server)
			cfg := config.SpeedTestConfig{Timeout: max(tt.timeout, 30), Connections: 4}
			if tt.timeout > 0 {
				cfg.Timeout = tt.timeout
			}
			options := tt.options
			if options == nil {
				options = fullTest()
			}
			withServiceFixture(t, cfg, []*fixtureServer{server}, func(t *testing.T, fixture *serviceFixture) {
				result, err := fixture.service.RunTest(t.Context(), options)
				assert.Nil(t, result)
				failure, ok := errors.AsType[*speedtestNetError](err)
				require.True(t, ok, "%v", err)
				assert.Equal(t, tt.phase, string(failure.Phase))
				assert.Equal(t, "62028", failure.ServerID)
				require.ErrorContains(t, err, tt.reason)
				fixture.requireSingleFailure(t, "ORANGE FRANCE (62028)", "Phase: **"+tt.phase+"**", tt.reason)
			})
		})
	}
}

func TestDisabledDirectionsAreIgnored(t *testing.T) {
	tests := []struct {
		name    string
		options *types.TestOptions
		kinds   []string
	}{
		{"ping only", &types.TestOptions{}, nil},
		{"download only", &types.TestOptions{EnableDownload: true}, []string{"download"}},
		{"upload only", &types.TestOptions{EnableUpload: true}, []string{"upload"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := healthyServer("73569", "Hostinger", 1, 8)
			if !tt.options.EnableDownload {
				server.download = status(500, "")
			}
			if !tt.options.EnableUpload {
				server.upload = status(500, "")
			}
			withServiceFixture(t, fixtureConfig(), []*fixtureServer{server}, func(t *testing.T, fixture *serviceFixture) {
				result, err := fixture.service.RunTest(t.Context(), tt.options)
				require.NoError(t, err)
				stored := fixture.requireSingleSuccess(t, result)
				assert.Equal(t, 1, fixture.network.completedUpdates(), "completed progress updates")
				assert.Equal(t, tt.options.EnableDownload, stored.DownloadSpeed > 0)
				assert.Equal(t, tt.options.EnableUpload, stored.UploadSpeed > 0)
				for _, kind := range []string{"download", "upload"} {
					assert.Equal(t, assert.ObjectsAreEqual([]string{kind}, tt.kinds), fixture.network.requestCount("73569 "+kind) > 0, kind)
				}
			})
		})
	}
}

func TestFinalUpdate(t *testing.T) {
	noSpeed := func(*Result) float64 { return 0 }
	downloadSpeed := func(result *Result) float64 { return result.DownloadSpeed }
	uploadSpeed := func(result *Result) float64 { return result.UploadSpeed }
	tests := []struct {
		name    string
		options *types.TestOptions
		speed   func(*Result) float64
	}{
		{"scheduled ping only", &types.TestOptions{IsScheduled: true}, noSpeed},
		{"scheduled download only", &types.TestOptions{IsScheduled: true, EnableDownload: true}, downloadSpeed},
		{"scheduled upload only", &types.TestOptions{IsScheduled: true, EnableUpload: true}, uploadSpeed},
		{"scheduled full test", &types.TestOptions{IsScheduled: true, EnableDownload: true, EnableUpload: true}, uploadSpeed},
		{"manual ping only", &types.TestOptions{}, noSpeed},
		{"manual download only", &types.TestOptions{EnableDownload: true}, downloadSpeed},
		{"manual upload only", &types.TestOptions{EnableUpload: true}, uploadSpeed},
		{"manual full test", fullTest(), uploadSpeed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			servers := []*fixtureServer{healthyServer("73569", "Hostinger", 1, 8)}
			withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
				result, err := fixture.service.RunTest(t.Context(), tt.options)
				require.NoError(t, err)
				fixture.requireSingleSuccess(t, result)

				last := fixture.network.lastUpdate()
				assert.Equal(t, "complete", last.Type)
				assert.True(t, last.IsComplete)
				assert.Equal(t, tt.options.IsScheduled, last.IsScheduled)
				assert.InDelta(t, tt.speed(result), last.Speed, 1e-9)
				assert.Equal(t, 1, fixture.network.completedUpdates())
			})
		})
	}
}

func TestPingOnlyRunIgnoresTheTransferLimit(t *testing.T) {
	servers := []*fixtureServer{healthyServer("73569", "Hostinger", 1, 8)}
	cfg := config.SpeedTestConfig{Timeout: 1, Connections: 2}
	withServiceFixture(t, cfg, servers, func(t *testing.T, fixture *serviceFixture) {
		started := time.Now()
		result, err := fixture.service.RunTest(t.Context(), &types.TestOptions{IsScheduled: true})
		require.NoError(t, err)
		assert.Greater(t, time.Since(started), 2*time.Second)
		stored := fixture.requireSingleSuccess(t, result)
		assert.True(t, stored.IsScheduled)
	})
}

func TestExplicitBrokenServerIsNotReplaced(t *testing.T) {
	servers := []*fixtureServer{
		brokenServer("62028", "ORANGE FRANCE", 1, ""),
		healthyServer("73569", "Hostinger", 2, 8),
	}
	withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
		options := fullTest()
		options.ServerIDs = []string{"62028"}
		_, err := fixture.service.RunTest(t.Context(), options)
		require.ErrorContains(t, err, "HTTP 500")
		fixture.requireSingleFailure(t, "ORANGE FRANCE (62028)")
		assert.Zero(t, fixture.network.requestCount("73569 download"))
		assert.Zero(t, fixture.network.requestCount("73569 upload"))
	})
}

func TestIndividualRequestErrorsAreTolerated(t *testing.T) {
	server := healthyServer("73569", "Hostinger", 1, 8)
	failEveryTenth := func(next http.HandlerFunc) http.HandlerFunc {
		var requests atomic.Int32
		return func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1)%10 == 2 {
				status(http.StatusBadGateway, "bad gateway")(w, r)
				return
			}
			next(w, r)
		}
	}
	server.ping = failEveryTenth(status(200, "ok"))
	server.download = failEveryTenth(server.download)
	server.upload = failEveryTenth(server.upload)
	withServiceFixture(t, fixtureConfig(), []*fixtureServer{server}, func(t *testing.T, fixture *serviceFixture) {
		result, err := fixture.service.RunTest(t.Context(), fullTest())
		require.NoError(t, err)
		assert.InEpsilon(t, 8, result.DownloadSpeed, 0.35)
		assert.InEpsilon(t, 8, result.UploadSpeed, 0.35)
		fixture.requireSingleSuccess(t, result)
	})
}

func TestErrorBodyAddsNoMeasuredBytes(t *testing.T) {
	const bodySize = 10_000
	server := healthyServer("73569", "Hostinger", 1, 8)
	var requests, succeeded, failed atomic.Int32
	server.download = func(w http.ResponseWriter, r *http.Request) {
		switch request := requests.Add(1); {
		case request == 50:
			failed.Add(1)
			status(http.StatusInternalServerError, strings.Repeat("e", 100*bodySize))(w, r)
		case request <= 100:
			succeeded.Add(1)
			_, _ = io.WriteString(w, strings.Repeat("d", bodySize))
		default:
			<-r.Context().Done()
		}
	}
	synctest.Test(t, func(t *testing.T) {
		network := newFixtureNetwork(t, server)
		runner := NewSpeedtestNetRunner(fixtureConfig(), &memoryServerCatalogueStore{})
		network.install(runner)
		attempt := runner.newAttempt(&st.Server{ID: server.id, URL: "http://" + server.host() + "/speedtest/upload.php"}, silentProgress())

		transfer := attempt.download(t.Context())

		require.NoError(t, transfer.err)
		assert.EqualValues(t, 1, failed.Load())
		assert.EqualValues(t, 99, succeeded.Load())
		assert.EqualValues(t, 99*bodySize, transfer.bytes)
	})
}

func TestRedirectedServersStillWork(t *testing.T) {
	redirect := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://server-2.test:8080"+r.URL.Path)
		w.WriteHeader(http.StatusFound)
	}
	tests := []struct {
		name    string
		head    http.HandlerFunc
		target  http.HandlerFunc
		options *types.TestOptions
	}{
		{"resolved before the test", redirect, nil, fullTest()},
		{"target rejects HEAD", redirect, status(http.StatusMethodNotAllowed, ""), fullTest()},
		{"each request follows the redirect", status(http.StatusOK, ""), nil, &types.TestOptions{EnableDownload: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := healthyServer("2", "Target", 100, 8)
			target.head = tt.target
			source := &fixtureServer{
				id: "1", name: "Paris", sponsor: "Source", distance: 1,
				head: tt.head, ping: redirect, download: redirect, upload: redirect,
			}
			withServiceFixture(t, fixtureConfig(), []*fixtureServer{source, target}, func(t *testing.T, fixture *serviceFixture) {
				result, err := fixture.service.RunTest(t.Context(), tt.options)
				require.NoError(t, err)
				stored := fixture.requireSingleSuccess(t, result)
				assert.Equal(t, "1", stored.ServerID)
				assert.Equal(t, "Source", stored.ServerName)
				assert.InEpsilon(t, 8, stored.DownloadSpeed, 0.35)
			})
		})
	}
}

func TestUploadSurvivesFailedFirstRequests(t *testing.T) {
	tests := []struct {
		mbps   float64
		failed int32
	}{
		{0.1, 1},
		{0.1, uploadProbes},
		{100, 1},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%g Mbps, %d failed", tt.mbps, tt.failed), func(t *testing.T) {
			server := healthyServer("73569", "Hostinger", 1, tt.mbps)
			receive := server.upload
			var requests atomic.Int32
			server.upload = func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) <= tt.failed {
					status(http.StatusBadGateway, "")(w, r)
					return
				}
				receive(w, r)
			}
			withServiceFixture(t, fixtureConfig(), []*fixtureServer{server}, func(t *testing.T, fixture *serviceFixture) {
				result, err := fixture.service.RunTest(t.Context(), &types.TestOptions{EnableUpload: true})
				require.NoError(t, err)
				assert.InEpsilon(t, tt.mbps, result.UploadSpeed, 0.35)
			})
		})
	}
}

func delayUpload(server *fixtureServer, delay func(request int32) time.Duration) {
	receive := server.upload
	var requests atomic.Int32
	server.upload = func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay(requests.Add(1)))
		receive(w, r)
	}
}

func withUploadAttempt(t *testing.T, server *fixtureServer, cfg config.SpeedTestConfig, run func(*testing.T, *speedtestNetAttempt)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		network := newFixtureNetwork(t, server)
		runner := NewSpeedtestNetRunner(cfg, &memoryServerCatalogueStore{})
		network.install(runner)
		run(t, runner.newAttempt(&st.Server{ID: server.id, URL: "http://" + server.host() + "/speedtest/upload.php"}, silentProgress()))
		time.Sleep(libraryWorkerExitDelay)
	})
}

func measureUpload(t *testing.T, server *fixtureServer, connections int) (mbps float64, elapsed time.Duration) {
	t.Helper()
	cfg := fixtureConfig()
	cfg.Connections = connections
	withUploadAttempt(t, server, cfg, func(t *testing.T, attempt *speedtestNetAttempt) {
		started := time.Now()
		upload, err := attempt.upload(t.Context()).validate()
		require.NoError(t, err)
		mbps, elapsed = upload.mbps, time.Since(started)
		assert.Less(t, elapsed, 25*time.Second)
	})
	return mbps, elapsed
}

func TestUploadLatencyIsNotTreatedAsLowBandwidth(t *testing.T) {
	const capacity = 100
	tests := []struct {
		name         string
		connections  int
		latency      time.Duration
		failFirst    bool
		libraryShare float64
	}{
		{"1 second", 8, time.Second, false, 0.8},
		{"1.5 seconds", 8, 1500 * time.Millisecond, false, 0.85},
		{"2 seconds", 8, 2 * time.Second, false, 0.8},
		{"3 seconds", 8, 3 * time.Second, false, 0.75},
		{"3 seconds and a failed first request", 8, 3 * time.Second, true, 0.75},
		{"4 seconds", 8, 4 * time.Second, false, 0.65},
		{"3 seconds, 1 connection", 1, 3 * time.Second, false, 0.55},
		{"3 seconds, 2 connections", 2, 3 * time.Second, false, 0.9},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := func() *fixtureServer {
				server := healthyServer("73569", "Hostinger", 1, capacity)
				receive := server.upload
				var requests atomic.Int32
				server.upload = func(w http.ResponseWriter, r *http.Request) {
					if requests.Add(1) == 1 && tt.failFirst {
						status(http.StatusBadGateway, "")(w, r)
						return
					}
					time.Sleep(tt.latency)
					receive(w, r)
				}
				return server
			}
			var library float64
			cfg := fixtureConfig()
			cfg.Connections = tt.connections
			withUploadAttempt(t, server(), cfg, func(t *testing.T, attempt *speedtestNetAttempt) {
				require.NoError(t, attempt.server.UploadTestContext(t.Context()))
				library = attempt.server.ULSpeed.Mbps()
			})

			got, _ := measureUpload(t, server(), tt.connections)
			assert.Greater(t, got, library*tt.libraryShare, "library: %f Mbps", library)
			assert.LessOrEqual(t, got, float64(capacity))
		})
	}
}

func TestSlowUploadSurvivesSlowAnswers(t *testing.T) {
	tests := []struct {
		name        string
		mbps        float64
		connections int
		first, rest time.Duration
		minimum     float64
	}{
		{"0.1 Mbps, slow first answer", 0.1, 8, 1800 * time.Millisecond, 200 * time.Millisecond, 0.01},
		{"0.1 Mbps, slow first answer, 1 connection", 0.1, 1, 1800 * time.Millisecond, 200 * time.Millisecond, 0.01},
		{"0.1 Mbps, slow later answers", 0.1, 8, 200 * time.Millisecond, 1800 * time.Millisecond, 0.01},
		{"0.1 Mbps, 2 connections", 0.1, 2, 3 * time.Second, 3 * time.Second, 0.03},
		{"0.1 Mbps, 3 connections", 0.1, 3, time.Second, time.Second, 0.05},
		{"0.05 Mbps, first answer hides the transfer time", 0.05, 2, 1800 * time.Millisecond, 200 * time.Millisecond, 0.01},
		{"0.3 Mbps, very slow first answer", 0.3, 8, 3 * time.Second, 100 * time.Millisecond, 0.05},
		{"3 Mbps, 2 connections", 3, 2, 3 * time.Second, 3 * time.Second, 0.3},
		{"3 Mbps, 8 connections", 3, 8, 3 * time.Second, 3 * time.Second, 0.3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := healthyServer("73569", "Hostinger", 1, tt.mbps)
			delayUpload(server, func(request int32) time.Duration {
				if request == 1 {
					return tt.first
				}
				return tt.rest
			})
			got, _ := measureUpload(t, server, tt.connections)
			assert.Greater(t, got, tt.minimum)
			assert.LessOrEqual(t, got, tt.mbps)
		})
	}
}

func TestSteepUploadGrowthNeedsSteadyProbes(t *testing.T) {
	const latency = 3 * time.Second
	tests := []struct {
		name    string
		workers int
		slowest time.Duration
		elapsed time.Duration
		want    int64
	}{
		{"steady latency", 2, latency, latency, 16},
		{"slow transfer", 2, latency, latency + 300*time.Millisecond, 4},
		{"uneven latency", 2, latency + time.Second, latency, 4},
		{"many workers", 3, latency, latency, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			estimate := estimateParallel([]uploadProbe{
				{size: minUploadChunk, elapsed: latency},
				{size: parallelUploadProbe, elapsed: tt.slowest},
			}, false, tt.workers)
			assert.Equal(t, tt.want, estimate.growth(tt.elapsed))
		})
	}
}

func TestStalledUploadProbesAreAbandoned(t *testing.T) {
	tests := []struct {
		name        string
		latency     time.Duration
		lastStalled int32
		limit       time.Duration
	}{
		{"one at a time", 0, 2, 25 * time.Second},
		{"in parallel", time.Second, 3, 20 * time.Second},
		{"in parallel after a successful large probe", 3 * time.Second, 2, 21 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := healthyServer("73569", "Hostinger", 1, 100)
			delayUpload(server, func(request int32) time.Duration {
				if request > 1 && request <= tt.lastStalled {
					return time.Minute
				}
				return tt.latency
			})
			got, elapsed := measureUpload(t, server, 8)
			assert.Greater(t, got, 5.0)
			assert.Less(t, elapsed, tt.limit)
		})
	}
}

func TestUploadKeepsToTheConfiguredConnections(t *testing.T) {
	for _, connections := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("%d connections", connections), func(t *testing.T) {
			server := healthyServer("73569", "Hostinger", 1, 100)
			delayUpload(server, func(int32) time.Duration { return time.Second })
			receive := server.upload
			var active atomic.Int32
			var reachedLimit, exceededLimit atomic.Bool
			server.upload = func(w http.ResponseWriter, r *http.Request) {
				switch now := int(active.Add(1)); {
				case now == connections:
					reachedLimit.Store(true)
				case now > connections:
					exceededLimit.Store(true)
				}
				defer active.Add(-1)
				receive(w, r)
			}
			measureUpload(t, server, connections)
			assert.True(t, reachedLimit.Load())
			assert.False(t, exceededLimit.Load())
		})
	}
}

func TestUploadTimeoutDuringProbesEndsTheTest(t *testing.T) {
	server := healthyServer("73569", "Hostinger", 1, 100)
	delayUpload(server, func(int32) time.Duration { return 5 * time.Second })
	cfg := fixtureConfig()
	cfg.Timeout = 2
	withUploadAttempt(t, server, cfg, func(t *testing.T, attempt *speedtestNetAttempt) {
		started := time.Now()
		_, err := attempt.upload(t.Context()).validate()
		require.ErrorContains(t, err, "timed out after 2s")
		assert.Less(t, time.Since(started), 3*time.Second)
	})
}

func TestOnlyMeasurementConnectionsDropUnsentData(t *testing.T) {
	runner := NewSpeedtestNetRunner(fixtureConfig(), &memoryServerCatalogueStore{})
	tests := []struct {
		name    string
		client  *speedtestNetClient
		readErr error
	}{
		{"measurement", runner.newAttempt(&st.Server{}, silentProgress()).client, syscall.ECONNRESET},
		{"discovery", newSpeedtestNetClient(st.DefaultUserAgent, 1, nil), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer listener.Close()
			conn, err := tt.client.transport.DialContext(t.Context(), "tcp", listener.Addr().String())
			require.NoError(t, err)
			peer, err := listener.Accept()
			require.NoError(t, err)
			defer peer.Close()

			require.NoError(t, conn.SetWriteDeadline(time.Now().Add(100*time.Millisecond)))
			for err == nil {
				_, err = conn.Write(make([]byte, 1<<20))
			}
			require.NoError(t, conn.Close())
			_, err = io.Copy(io.Discard, peer)
			assert.ErrorIs(t, err, tt.readErr)
		})
	}
}

func TestEveryPhaseUsesTheServerResolvedBeforeThePing(t *testing.T) {
	redirect := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://server-2.test:8080"+r.URL.Path)
		w.WriteHeader(http.StatusFound)
	}
	t.Run("a later redirect cannot move the upload", func(t *testing.T) {
		source, target := healthyServer("1", "Source", 1, 8), healthyServer("2", "Target", 100, 8)
		var heads atomic.Int32
		source.head = func(w http.ResponseWriter, r *http.Request) {
			if heads.Add(1) > 1 {
				redirect(w, r)
			}
		}
		withServiceFixture(t, fixtureConfig(), []*fixtureServer{source, target}, func(t *testing.T, fixture *serviceFixture) {
			result, err := fixture.service.RunTest(t.Context(), fullTest())
			require.NoError(t, err)
			assert.Equal(t, "1", fixture.requireSingleSuccess(t, result).ServerID)
			assert.Zero(t, fixture.network.requestCount("2 upload"))
			assert.Positive(t, fixture.network.requestCount("1 upload"))
		})
	})
	t.Run("one dropped request keeps the redirect", func(t *testing.T) {
		target := healthyServer("2", "Target", 100, 8)
		var heads atomic.Int32
		source := &fixtureServer{
			id: "1", name: "Paris", sponsor: "Source", distance: 1,
			ping: redirect, download: redirect, upload: redirect,
			head: func(w http.ResponseWriter, r *http.Request) {
				if heads.Add(1) == 1 {
					panic(http.ErrAbortHandler)
				}
				redirect(w, r)
			},
		}
		withServiceFixture(t, fixtureConfig(), []*fixtureServer{source, target}, func(t *testing.T, fixture *serviceFixture) {
			result, err := fixture.service.RunTest(t.Context(), fullTest())
			require.NoError(t, err)
			fixture.requireSingleSuccess(t, result)
			assert.Positive(t, fixture.network.requestCount("2 upload"))
		})
	})
}

func TestFastUploadsKeepTheLibraryChunkSize(t *testing.T) {
	server := healthyServer("73569", "Hostinger", 1, 100)
	receive := server.upload
	var mu sync.Mutex
	var sizes []int64
	server.upload = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sizes = append(sizes, r.ContentLength)
		mu.Unlock()
		receive(w, r)
	}
	withServiceFixture(t, fixtureConfig(), []*fixtureServer{server}, func(t *testing.T, fixture *serviceFixture) {
		result, err := fixture.service.RunTest(t.Context(), &types.TestOptions{EnableUpload: true})
		require.NoError(t, err)
		assert.InEpsilon(t, 100, result.UploadSpeed, 0.2)
		mu.Lock()
		defer mu.Unlock()
		require.Greater(t, len(sizes), uploadProbes)
		for _, size := range sizes[uploadProbes:] {
			assert.EqualValues(t, libraryUploadChunk, size)
		}
	})
}

type failingResultHandler struct {
	ResultHandler
}

func (failingResultHandler) SaveResult(context.Context, *Result, string, *types.TestOptions) error {
	return errors.New("disk is full")
}

func TestUnsavedMeasurementIsAFailedRun(t *testing.T) {
	servers := []*fixtureServer{healthyServer("73569", "Hostinger", 1, 8)}
	withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
		fixture.service.resultHandler = failingResultHandler{}
		result, err := fixture.service.RunTest(t.Context(), fullTest())
		assert.Nil(t, result)
		require.ErrorContains(t, err, "disk is full")
		fixture.requireSingleFailure(t, "Hostinger (73569)", "Phase: **storage**", "Reason: the result was not saved: see the Netronome log")
		assert.NotContains(t, fixture.events[database.NotificationEventSpeedtestFailed][0], "disk is full")
	})
}

func TestAlertReasonOmitsForeignText(t *testing.T) {
	const foreign = "[Fix it](http://evil.test) @everyone 10.0.0.1"
	httpFailure := &httpStatusError{code: 500, status: "500 " + foreign}
	refused := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 3128}, Err: syscall.ECONNREFUSED}
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"status text", httpFailure, "HTTP 500 Internal Server Error"},
		{"unknown status code", &httpStatusError{code: 599, status: "599 " + foreign}, "HTTP 599"},
		{"status after a summary", &measurementError{summary: "no data was transferred", cause: httpFailure}, "no data was transferred: HTTP 500 Internal Server Error"},
		{"wrapped redirect refusal", &url.Error{Op: "Post", URL: foreign, Err: failuref("stopped after %d redirects", 10)}, "stopped after 10 redirects"},
		{"refused by a private address", &url.Error{Op: "Get", URL: foreign, Err: refused}, "connection refused"},
		{"lookup", &net.DNSError{Err: foreign, Name: foreign, Server: "10.0.0.1:53"}, "server name lookup failed"},
		{"timeout", &url.Error{Op: "Get", URL: foreign, Err: context.DeadlineExceeded}, "connection timed out"},
		{"dropped", &url.Error{Op: "Get", URL: foreign, Err: io.EOF}, "server closed the connection"},
		{"malformed response", &url.Error{Op: "Get", URL: foreign, Err: errors.New(foreign)}, "see the Netronome log"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, alertReason(tt.err))
			assert.ErrorContains(t, &speedtestNetError{Phase: phasePing, Reason: tt.err}, tt.err.Error())
		})
	}
}

func TestTransferValidation(t *testing.T) {
	tests := []struct {
		name  string
		bytes int64
		rate  float64
		valid bool
	}{
		{"unavailable", 1, -1, false},
		{"zero", 1, 0, false},
		{"negative", 1, -1e6, false},
		{"not a number", 1, math.NaN(), false},
		{"positive infinity", 1, math.Inf(1), false},
		{"negative infinity", 1, math.Inf(-1), false},
		{"rate without bytes", 0, 1e6, false},
		{"rounds to zero", 1, 1, true},
		{"0.1 Mbps", 1, 12_500, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transfer, err := rawTransfer{bytes: tt.bytes, rate: st.ByteRate(tt.rate)}.validate()
			if tt.valid {
				require.NoError(t, err)
				assert.Positive(t, transfer.mbps)
				return
			}
			require.Error(t, err)
		})
	}
}

func TestSpeedtestLibraryLeavesTheDefaultClientAlone(t *testing.T) {
	var userAgent atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		userAgent.Store(r.Header.Values("User-Agent"))
	}))
	t.Cleanup(server.Close)

	runner := NewSpeedtestNetRunner(config.SpeedTestConfig{}, &memoryServerCatalogueStore{})
	runner.newAttempt(&st.Server{}, silentProgress())
	assert.Nil(t, http.DefaultClient.Transport)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	response.Body.Close()
	for _, value := range userAgent.Load().([]string) {
		assert.NotContains(t, value, "speedtest-go")
	}
}
