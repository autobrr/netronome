// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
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

type runEntryPoint struct {
	name string
	run  func(*serviceFixture, context.Context, *types.TestOptions) (*Result, error)
}

var runEntryPoints = []runEntryPoint{
	{"service", func(f *serviceFixture, ctx context.Context, opts *types.TestOptions) (*Result, error) {
		return f.service.RunTest(ctx, opts)
	}},
	{"runner", func(f *serviceFixture, ctx context.Context, opts *types.TestOptions) (*Result, error) {
		return f.service.speedtestNetRunner.RunTest(ctx, opts, startRunProgress(opts, f.service.sendUpdate))
	}},
}

const (
	requestServerList = "server list"
	requestLookup     = "explicit lookup"
	requestHead       = "redirect"
	requestPing       = "ping"
	requestDownload   = "download"
	requestUpload     = "upload"

	pingUpdatesOfAnAttempt = 11
)

func requestKind(r *http.Request) string {
	switch {
	case r.URL.Path == "/api/js/servers":
		return requestServerList
	case r.Host == "www.speedtest.net":
		return requestLookup
	case r.Method == http.MethodHead:
		return requestHead
	case strings.HasSuffix(r.URL.Path, ".jpg"):
		return requestDownload
	case path.Base(r.URL.Path) == "upload.php":
		return requestUpload
	default:
		return requestPing
	}
}

const drainOfFixtureLink = 3 * time.Second

type requestWatch struct {
	total  atomic.Int32
	active atomic.Int32
	mu     sync.Mutex
	kinds  map[string]int
}

func watchRequests(network *fixtureNetwork, intercept func(kind string, nth int, w http.ResponseWriter, r *http.Request) bool) *requestWatch {
	watch := &requestWatch{kinds: make(map[string]int)}
	network.handle = func(w http.ResponseWriter, r *http.Request) bool {
		kind := requestKind(r)
		watch.total.Add(1)
		watch.mu.Lock()
		watch.kinds[kind]++
		nth := watch.kinds[kind]
		watch.mu.Unlock()
		watch.active.Add(1)
		context.AfterFunc(r.Context(), func() { watch.active.Add(-1) })
		return intercept != nil && intercept(kind, nth, w, r)
	}
	return watch
}

func hang(_ http.ResponseWriter, r *http.Request) {
	if _, err := io.Copy(io.Discard, r.Body); err == nil {
		<-r.Context().Done()
	}
}

func (f *serviceFixture) requireNoTrace(t *testing.T) {
	t.Helper()
	assert.Empty(t, f.history(t), "stored results")
	assert.Zero(t, f.network.completedUpdates(), "completed progress updates")
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Empty(t, f.events, "notifications")
}

func TestCancelledRunLeavesNoTrace(t *testing.T) {
	hangOn := func(wanted string, from int) func(string, int, context.CancelFunc) bool {
		return func(kind string, nth int, cancel context.CancelFunc) bool {
			if kind != wanted || nth < from {
				return false
			}
			time.AfterFunc(time.Second, cancel)
			return true
		}
	}
	afterBytes := func(phase string) func(int32, types.SpeedUpdate) bool {
		return func(_ int32, update types.SpeedUpdate) bool { return update.Type == phase && update.Speed > 0 }
	}
	const discoveryPings = 2
	afterPingResult := func(nth int32, _ types.SpeedUpdate) bool { return nth == pingUpdatesOfAnAttempt }
	pingOnly := &types.TestOptions{}
	unlisted := &types.TestOptions{ServerIDs: []string{"404", "405"}}
	tests := []struct {
		name     string
		phase    speedtestNetPhase
		options  *types.TestOptions
		hang     func(kind string, nth int, cancel context.CancelFunc) bool
		cancelAt func(nth int32, update types.SpeedUpdate) bool
	}{
		{name: "server list", phase: phaseDiscovery, options: fullTest(), hang: hangOn(requestServerList, 1)},
		{name: "discovery probe", phase: phaseDiscovery, options: fullTest(), hang: hangOn(requestPing, 1)},
		{name: "explicit lookup", phase: phaseDiscovery, options: unlisted, hang: hangOn(requestLookup, 1)},
		{name: "redirect", phase: phasePing, options: fullTest(), hang: hangOn(requestHead, 1)},
		{name: "test ping", phase: phasePing, options: fullTest(), hang: hangOn(requestPing, discoveryPings+4)},
		{name: "first download request", phase: phaseDownload, options: fullTest(), hang: hangOn(requestDownload, 1)},
		{name: "download that moved bytes", phase: phaseDownload, options: fullTest(), cancelAt: afterBytes("download")},
		{name: "upload probe", phase: phaseUpload, options: fullTest(), hang: hangOn(requestUpload, 1)},
		{name: "upload that moved bytes", phase: phaseUpload, options: fullTest(), cancelAt: afterBytes("upload")},
		{name: "after the last measurement", phase: phasePing, options: pingOnly, cancelAt: afterPingResult},
	}
	for _, tt := range tests {
		for _, entry := range runEntryPoints {
			t.Run(tt.name+", "+entry.name, func(t *testing.T) {
				server := healthyServer("73569", "Hostinger", 1, 8)
				withServiceFixture(t, fixtureConfig(), []*fixtureServer{server}, func(t *testing.T, fixture *serviceFixture) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					var cancelledAt time.Time
					var once sync.Once
					stop := func() { once.Do(func() { cancelledAt = time.Now(); cancel() }) }
					watch := watchRequests(fixture.network, func(kind string, nth int, w http.ResponseWriter, r *http.Request) bool {
						if tt.hang == nil || !tt.hang(kind, nth, stop) {
							return false
						}
						hang(w, r)
						return true
					})
					var updates atomic.Int32
					fixture.network.observe = func(update types.SpeedUpdate) {
						if update.Type == "" {
							return
						}
						if nth := updates.Add(1); tt.cancelAt != nil && tt.cancelAt(nth, update) {
							stop()
						}
					}

					result, err := entry.run(fixture, ctx, tt.options)

					assert.Nil(t, result)
					require.ErrorIs(t, err, errRunCancelled)
					failure, ok := errors.AsType[*speedtestNetError](err)
					require.True(t, ok)
					assert.Equal(t, tt.phase, failure.Phase)
					assert.Less(t, time.Since(cancelledAt), 300*time.Millisecond, "time to stop")
					requests, progress := watch.total.Load(), updates.Load()
					time.Sleep(drainOfFixtureLink)
					assert.Zero(t, watch.active.Load(), "requests that outlived the run")
					time.Sleep(libraryWorkerExitDelay)
					assert.Equal(t, requests, watch.total.Load(), "requests after the cancellation")
					assert.Equal(t, progress, updates.Load(), "progress after the cancellation")
					fixture.requireNoTrace(t)
				})
			})
		}
	}
}

func TestCancellationWinsOverAServerFailure(t *testing.T) {
	server := healthyServer("73569", "Hostinger", 1, 8)
	withServiceFixture(t, fixtureConfig(), []*fixtureServer{server}, func(t *testing.T, fixture *serviceFixture) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		const allPings = 13
		watchRequests(fixture.network, func(kind string, nth int, w http.ResponseWriter, _ *http.Request) bool {
			if kind != requestPing {
				return false
			}
			if nth == allPings {
				cancel()
			}
			w.WriteHeader(http.StatusInternalServerError)
			return true
		})
		_, err := fixture.service.RunTest(ctx, fullTest())
		require.ErrorIs(t, err, errRunCancelled)
		fixture.requireNoTrace(t)
	})
}

func TestRunReportsAnExhaustedDeadlineOnce(t *testing.T) {
	tests := []struct {
		name    string
		phase   speedtestNetPhase
		server  string
		hangOn  string
		allowed time.Duration
	}{
		{"during discovery", phaseDiscovery, "Unknown", requestServerList, 3 * time.Second},
		{"during a discovery probe", phaseDiscovery, "Unknown", requestPing, 3 * time.Second},
		{"during the test", phaseDownload, "Hostinger (73569)", "", 10 * time.Second},
	}
	for _, tt := range tests {
		for _, entry := range runEntryPoints {
			t.Run(tt.name+", "+entry.name, func(t *testing.T) {
				server := healthyServer("73569", "Hostinger", 1, 8)
				withServiceFixture(t, fixtureConfig(), []*fixtureServer{server}, func(t *testing.T, fixture *serviceFixture) {
					watchRequests(fixture.network, func(kind string, _ int, w http.ResponseWriter, r *http.Request) bool {
						if kind != tt.hangOn {
							return false
						}
						hang(w, r)
						return true
					})
					ctx, cancel := context.WithTimeout(t.Context(), tt.allowed)
					defer cancel()
					started := time.Now()

					result, err := entry.run(fixture, ctx, fullTest())

					assert.Nil(t, result)
					require.ErrorIs(t, err, errRunDeadline)
					assert.InDelta(t, tt.allowed.Seconds(), time.Since(started).Seconds(), 0.1)
					if entry.name == "service" {
						fixture.requireSingleFailure(t, tt.server, "Phase: **"+string(tt.phase)+"**", "Reason: the test reached its overall time limit")
					} else {
						fixture.requireNoTrace(t)
					}
				})
			})
		}
	}
}

func TestRunWithoutACallerDeadlineEndsAfterFiveMinutes(t *testing.T) {
	server := healthyServer("73569", "Hostinger", 1, 8)
	withServiceFixture(t, fixtureConfig(), []*fixtureServer{server}, func(t *testing.T, fixture *serviceFixture) {
		pings := 0
		fixture.network.observe = func(update types.SpeedUpdate) {
			if update.Type != "ping" {
				return
			}
			if pings++; pings == pingUpdatesOfAnAttempt {
				time.Sleep(4*time.Minute + 50*time.Second)
			}
		}
		started := time.Now()
		_, err := fixture.service.RunTest(t.Context(), fullTest())
		require.ErrorIs(t, err, errRunDeadline)
		assert.Equal(t, 5*time.Minute, time.Since(started))
		fixture.requireSingleFailure(t, "Hostinger (73569)", "Phase: **download**", "overall time limit")
	})
}

func TestDeadlineWinsOverASimultaneousPhaseTimeout(t *testing.T) {
	const transferLimit = 5 * time.Second
	measure := func(t *testing.T, limit time.Duration) (downloadStart time.Duration, err error) {
		cfg := config.SpeedTestConfig{Timeout: int(transferLimit.Seconds()), Connections: 4}
		withServiceFixture(t, cfg, []*fixtureServer{healthyServer("73569", "Hostinger", 1, 8)}, func(t *testing.T, fixture *serviceFixture) {
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			started := time.Now()
			fixture.network.observe = func(update types.SpeedUpdate) {
				if update.Type == "ping" {
					downloadStart = time.Since(started)
				}
			}
			_, err = fixture.service.RunTest(ctx, fullTest())
			assert.Equal(t, downloadStart+transferLimit, time.Since(started))
			fixture.requireSingleFailure(t, "Phase: **download**")
		})
		return downloadStart, err
	}

	downloadStart, err := measure(t, time.Hour)
	require.ErrorContains(t, err, "timed out after 5s")
	require.NotErrorIs(t, err, errRunDeadline)
	_, err = measure(t, downloadStart+transferLimit)
	require.ErrorIs(t, err, errRunDeadline)
}

type lateTimerContext struct{ deadline time.Time }

func (c lateTimerContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (lateTimerContext) Done() <-chan struct{}         { return nil }
func (lateTimerContext) Err() error                    { return nil }
func (lateTimerContext) Value(any) any                 { return nil }

func TestPassedDeadlineWinsBeforeItsTimerFires(t *testing.T) {
	serverFailure := failuref("connection timed out")
	assert.Equal(t, errRunDeadline, runError(lateTimerContext{time.Now()}, serverFailure))
	assert.Equal(t, errRunDeadline, runError(lateTimerContext{time.Now()}, nil))
	assert.Equal(t, serverFailure, runError(lateTimerContext{time.Now().Add(time.Hour)}, serverFailure))
	require.ErrorContains(t, phaseError(lateTimerContext{time.Now()}, time.Second, nil), "timed out after 1s")
	require.NoError(t, phaseError(lateTimerContext{time.Now().Add(time.Hour)}, time.Second, nil))

	var updates []types.SpeedUpdate
	progress := &runProgress{send: func(update types.SpeedUpdate) { updates = append(updates, update) }}
	attempt := &speedtestNetAttempt{server: &st.Server{}, progress: progress}
	attempt.report(lateTimerContext{time.Now()}, types.SpeedUpdate{Type: "late"})
	attempt.report(lateTimerContext{time.Now().Add(time.Hour)}, types.SpeedUpdate{Type: "in time"})
	assert.Equal(t, []types.SpeedUpdate{{Revision: 1, Type: "in time", TestType: "speedtest"}}, updates)
}

func TestDiscoveryFailureIsReportedOnce(t *testing.T) {
	tests := []struct {
		name    string
		hangOn  string
		reason  string
		limit   time.Duration
		options *types.TestOptions
	}{
		{"rejected server list", "", "see the Netronome log", time.Second, fullTest()},
		{"server list without an answer", requestServerList, "timed out after 30s", 30 * time.Second, fullTest()},
		{"lookup without an answer", requestLookup, "timed out after 30s", 30 * time.Second, &types.TestOptions{ServerIDs: []string{"404"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := healthyServer("73569", "Hostinger", 1, 8)
			withServiceFixture(t, fixtureConfig(), []*fixtureServer{server}, func(t *testing.T, fixture *serviceFixture) {
				watchRequests(fixture.network, func(kind string, _ int, w http.ResponseWriter, r *http.Request) bool {
					switch {
					case kind == tt.hangOn:
						hang(w, r)
					case tt.hangOn == "" && kind == requestServerList:
						status(http.StatusBadGateway, "bad gateway")(w, r)
					default:
						return false
					}
					return true
				})
				started := time.Now()
				_, err := fixture.service.RunTest(t.Context(), tt.options)
				assert.LessOrEqual(t, time.Since(started), tt.limit)
				failure, ok := errors.AsType[*speedtestNetError](err)
				require.True(t, ok, "%v", err)
				assert.Equal(t, phaseDiscovery, failure.Phase)
				require.NotErrorIs(t, err, errRunDeadline)
				require.NotErrorIs(t, err, errRunCancelled)
				fixture.requireSingleFailure(t, "Phase: **server discovery**", tt.reason)
				assert.Zero(t, fixture.network.requestCount("73569 download"))
			})
		})
	}
}

func TestHealthyTestCanTakeLongerThanOneTransferLimit(t *testing.T) {
	for _, uplink := range []float64{0.6, 0.8, 1} {
		t.Run(fmt.Sprintf("%g Mbps uplink", uplink), func(t *testing.T) {
			server := healthyServer("73569", "Hostinger", 1, 8)
			server.upload = mbpsLink(uplink).serveUpload
			withServiceFixture(t, fixtureConfig(), []*fixtureServer{server}, func(t *testing.T, fixture *serviceFixture) {
				started := time.Now()
				result, err := fixture.service.RunTest(t.Context(), fullTest())
				require.NoError(t, err)
				elapsed := time.Since(started)
				t.Logf("took %s", elapsed)
				assert.Greater(t, elapsed, 30*time.Second)
				assert.Less(t, elapsed, time.Minute)
				assert.InEpsilon(t, uplink, result.UploadSpeed, 0.35)
				fixture.requireSingleSuccess(t, result)
				assert.Equal(t, 1, fixture.network.completedUpdates())
			})
		})
	}
}

type slowDatabase struct {
	database.Service

	beforeSave func()
}

func (d slowDatabase) SaveSpeedTest(ctx context.Context, result types.SpeedTestResult) (*types.SpeedTestResult, error) {
	d.beforeSave()
	return d.Service.SaveSpeedTest(ctx, result)
}

func TestRunThatEndsDuringStorageIsNotSaved(t *testing.T) {
	withSlowStorage := func(t *testing.T, limit time.Duration, beforeSave func(context.CancelFunc), check func(*testing.T, *serviceFixture, error)) {
		t.Helper()
		servers := []*fixtureServer{healthyServer("73569", "Hostinger", 1, 8)}
		withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			handler := fixture.service.resultHandler.(*DefaultResultHandler)
			handler.db = slowDatabase{Service: fixture.db, beforeSave: func() { beforeSave(cancel) }}
			result, err := fixture.service.RunTest(ctx, &types.TestOptions{})
			assert.Nil(t, result)
			check(t, fixture, err)
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		withSlowStorage(t, time.Hour, func(cancel context.CancelFunc) { cancel() }, func(t *testing.T, fixture *serviceFixture, err error) {
			require.ErrorIs(t, err, errRunCancelled)
			fixture.requireNoTrace(t)
		})
	})
	t.Run("caller deadline", func(t *testing.T) {
		withSlowStorage(t, 9*time.Second, func(context.CancelFunc) { time.Sleep(9 * time.Second) }, func(t *testing.T, fixture *serviceFixture, err error) {
			require.ErrorIs(t, err, errRunDeadline)
			fixture.requireSingleFailure(t, "Hostinger (73569)", "Phase: **storage**", "overall time limit")
		})
	})
	t.Run("save limit", func(t *testing.T) {
		withSlowStorage(t, time.Hour, func(context.CancelFunc) { time.Sleep(10 * time.Second) }, func(t *testing.T, fixture *serviceFixture, err error) {
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NotErrorIs(t, err, errRunDeadline)
			fixture.requireSingleFailure(t, "Hostinger (73569)", "Phase: **storage**", "the result was not saved")
		})
	})
}

func TestOverlappingRunsAreCancelledSeparately(t *testing.T) {
	server := healthyServer("73569", "Hostinger", 1, 8)
	withServiceFixture(t, fixtureConfig(), []*fixtureServer{server}, func(t *testing.T, fixture *serviceFixture) {
		var wg sync.WaitGroup
		for run := range 4 {
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				defer cancel()
				if run > 0 {
					time.AfterFunc(time.Duration(run)*6*time.Second, cancel)
				}
				_, err := fixture.service.RunTest(ctx, fullTest())
				if run > 0 {
					assert.ErrorIs(t, err, errRunCancelled)
					return
				}
				assert.NoError(t, err)
			})
		}
		wg.Wait()
		assert.Len(t, fixture.history(t), 1)
		assert.Equal(t, 1, fixture.eventCount(database.NotificationEventSpeedtestComplete))
		assert.Zero(t, fixture.eventCount(database.NotificationEventSpeedtestFailed))
	})
}

func TestOtherProvidersStillReportACancelledTest(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for name, options := range map[string]*types.TestOptions{
		"librespeed": {UseLibrespeed: true},
		"iperf3":     {UseIperf: true, ServerHost: "127.0.0.1", EnableDownload: true},
	} {
		t.Run(name, func(t *testing.T) {
			withServiceFixture(t, fixtureConfig(), nil, func(t *testing.T, fixture *serviceFixture) {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				_, err := fixture.service.RunTest(ctx, options)
				require.Error(t, err)
				fixture.requireSingleFailure(t)
			})
		})
	}
}
