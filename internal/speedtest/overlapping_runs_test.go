// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/autobrr/netronome/internal/config"
	"github.com/autobrr/netronome/internal/database"
	"github.com/autobrr/netronome/internal/scheduler"
	"github.com/autobrr/netronome/internal/server"
	"github.com/autobrr/netronome/internal/speedtest"
	"github.com/autobrr/netronome/internal/types"
)

const (
	followedRun = "followed"
	otherRun    = "other"
)

type recordedRuns struct {
	mu      sync.Mutex
	updates map[string][]types.SpeedUpdate
}

func (r *recordedRuns) record(update types.SpeedUpdate) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates[update.RunID] = append(r.updates[update.RunID], update)
}

func (r *recordedRuns) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.updates)
}

func newStatusAPI(service speedtest.Service, db database.Service) (http.Handler, *recordedRuns) {
	cfg := &config.Config{Auth: config.AuthConfig{Whitelist: []string{"0.0.0.0/0"}}}
	api := server.NewServer(service, db, nil, cfg, nil, nil, nil, nil, nil)
	api.RegisterRoutes()
	runs := &recordedRuns{updates: make(map[string][]types.SpeedUpdate)}
	service.SetBroadcastUpdate(func(update types.SpeedUpdate) {
		runs.record(update)
		api.BroadcastUpdate(update)
	})
	return api.Router, runs
}

func readStatus(t *testing.T, api http.Handler, query string) types.SpeedUpdate {
	t.Helper()
	recorder := httptest.NewRecorder()
	api.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/speedtest/status"+query, http.NoBody))
	require.Equal(t, http.StatusOK, recorder.Code)
	var update types.SpeedUpdate
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &update))
	return update
}

func postTest(t *testing.T, api http.Handler, runID, serverID, options string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"runId":"` + runID + `","serverIds":["` + serverID + `"],` + options + `}`
	recorder := httptest.NewRecorder()
	api.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/speedtest", strings.NewReader(body)))
	return recorder
}

func TestAutomaticAPIRequestRetriesOnAnotherServer(t *testing.T) {
	for name, body := range map[string]string{
		"no IDs":    `{"runId":"followed","enableDownload":true,"enableUpload":true}`,
		"empty IDs": `{"runId":"followed","serverIds":[],"enableDownload":true,"enableUpload":true}`,
	} {
		for _, bothFail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, both fail: %t", name, bothFail), func(t *testing.T) {
				speedtest.WithRejectedUploads(t, bothFail, func(t *testing.T, service speedtest.Service, db database.Service) {
					api, _ := newStatusAPI(service, db)
					response := httptest.NewRecorder()
					api.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/speedtest", strings.NewReader(body)))

					stored := httptest.NewRecorder()
					api.ServeHTTP(stored, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/speedtest/history?timeRange=all&page=1&limit=10", http.NoBody))
					require.Equal(t, http.StatusOK, stored.Code)
					var history types.PaginatedSpeedTests
					require.NoError(t, json.Unmarshal(stored.Body.Bytes(), &history))
					final := readStatus(t, api, "?runId="+followedRun)

					if bothFail {
						assert.Equal(t, http.StatusInternalServerError, response.Code)
						for _, server := range []string{speedtest.FixtureServerName, speedtest.OtherFixtureServerName} {
							assert.Contains(t, response.Body.String(), "upload failed on server "+server)
						}
						assert.Empty(t, history.Data)
						assert.Equal(t, types.SpeedUpdate{RunID: followedRun, Revision: final.Revision, RunEnded: final.RunEnded}, final)
						return
					}
					require.Equal(t, http.StatusOK, response.Code, response.Body.String())
					var result map[string]any
					require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
					assert.Equal(t, speedtest.OtherFixtureServerID, result["serverId"])
					assert.ElementsMatch(t, []string{
						"id", "timestamp", "server", "serverId", "serverHost", "serverCity", "downloadSpeed", "uploadSpeed", "latency", "jitter",
					}, slices.Collect(maps.Keys(result)))
					require.Len(t, history.Data, 1)
					assert.Equal(t, speedtest.OtherFixtureServerName, history.Data[0].ServerName)
					assert.InDelta(t, result["uploadSpeed"], history.Data[0].UploadSpeed, 1e-9)
					assert.True(t, final.IsComplete)
					assert.Equal(t, speedtest.OtherFixtureServerName, final.ServerName)
				})
			})
		}
	}
}

func TestScheduleRunsTheNextSlotWhenEveryServerFails(t *testing.T) {
	speedtest.WithRejectedUploads(t, true, func(t *testing.T, service speedtest.Service, db database.Service) {
		_, runs := newStatusAPI(service, db)
		const interval, maxJitter, tick = 5 * time.Minute, 5 * time.Minute, time.Minute
		slot := time.Now().UTC().Add(tick)
		_, err := db.CreateSchedule(t.Context(), types.Schedule{
			Interval: "5m", Enabled: true, NextRun: slot, Options: types.TestOptions{EnableDownload: true, EnableUpload: true},
		})
		require.NoError(t, err)
		slots := scheduler.New(db, service, nil, nil, nil)
		slots.Start(t.Context())
		defer slots.Stop()

		for run := range 4 {
			time.Sleep(time.Until(slot.Add(tick + time.Second)))
			require.Equal(t, run+1, runs.count(), "runs after the slot at %s", slot)
			stored, err := db.GetSchedules(t.Context())
			require.NoError(t, err)
			require.Len(t, stored, 1)
			require.GreaterOrEqual(t, stored[0].NextRun.Sub(slot), interval)
			require.LessOrEqual(t, stored[0].NextRun.Sub(slot), interval+maxJitter)
			slot = stored[0].NextRun
		}
		slots.Stop()
		time.Sleep(interval)

		runs.mu.Lock()
		defer runs.mu.Unlock()
		for id, updates := range runs.updates {
			last := updates[len(updates)-1]
			assert.True(t, last.RunEnded && last.IsScheduled && !last.IsComplete, "run %s: %+v", id, last)
		}
	})
}

func isRunning(ended <-chan struct{}) bool {
	select {
	case <-ended:
		return false
	default:
		return true
	}
}

func TestOverlappingRunsKeepTheirProgressSeparate(t *testing.T) {
	const (
		pingOnly     = `"enableDownload":false`
		downloadOnly = `"enableDownload":true`
		fullTest     = `"enableDownload":true,"enableUpload":true`
	)
	scheduled := func(download, upload bool) *types.TestOptions {
		return &types.TestOptions{
			IsScheduled: true, ServerIDs: []string{speedtest.OtherFixtureServerID}, EnableDownload: download, EnableUpload: upload,
		}
	}
	slowly := func(delay time.Duration, err error) func() error {
		return func() error { time.Sleep(delay); return err }
	}
	immediately := slowly(0, nil)
	unsaved := errors.New("database is locked")

	tests := []struct {
		name           string
		manual         string
		saveManual     func() error
		scheduled      *types.TestOptions
		otherManual    string
		saveOther      func() error
		manualEndsLast bool
		manualFails    bool
		otherFails     bool
	}{
		{name: "manual run ends first", manual: downloadOnly, saveManual: immediately, scheduled: scheduled(true, true), saveOther: immediately},
		{name: "scheduled run ends first", manual: fullTest, saveManual: immediately, scheduled: scheduled(true, false), saveOther: immediately, manualEndsLast: true},
		{name: "scheduled ping ends first", manual: fullTest, saveManual: immediately, scheduled: scheduled(false, false), saveOther: immediately, manualEndsLast: true},
		{name: "scheduled upload saves slowly", manual: fullTest, saveManual: slowly(5*time.Second, nil), scheduled: scheduled(false, true), saveOther: slowly(8*time.Second, nil), manualEndsLast: true},
		{name: "scheduled run fails first", manual: fullTest, saveManual: immediately, scheduled: scheduled(true, false), saveOther: slowly(0, unsaved), manualEndsLast: true, otherFails: true},
		{name: "manual run fails first after its upload", manual: fullTest, saveManual: slowly(0, unsaved), scheduled: scheduled(true, true), saveOther: slowly(5*time.Second, nil), manualFails: true},
		{name: "manual run fails last after its upload", manual: fullTest, saveManual: slowly(5*time.Second, unsaved), scheduled: scheduled(true, true), saveOther: immediately, manualEndsLast: true, manualFails: true},
		{name: "ping of another user ends late", manual: fullTest, saveManual: immediately, otherManual: pingOnly, saveOther: slowly(4*time.Second, nil), manualEndsLast: true},
		{name: "download of another user ends late", manual: downloadOnly, saveManual: slowly(5*time.Second, nil), otherManual: downloadOnly, saveOther: slowly(2*time.Second, nil), manualEndsLast: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			beforeSave := func(result types.SpeedTestResult) error {
				if result.ServerID == speedtest.FixtureServerID {
					return tt.saveManual()
				}
				return tt.saveOther()
			}
			speedtest.WithOverlappingDiscovery(t, beforeSave, func(t *testing.T, service speedtest.Service, db database.Service) {
				api, runs := newStatusAPI(service, db)
				manualEnded, otherEnded := make(chan struct{}), make(chan struct{})
				var response *httptest.ResponseRecorder
				go func() {
					defer close(manualEnded)
					response = postTest(t, api, followedRun, speedtest.FixtureServerID, tt.manual)
				}()
				go func() {
					defer close(otherEnded)
					if tt.scheduled == nil {
						recorder := postTest(t, api, otherRun, speedtest.OtherFixtureServerID, tt.otherManual)
						assert.Equal(t, http.StatusOK, recorder.Code)
						return
					}
					_, err := service.RunTest(t.Context(), tt.scheduled)
					assert.Equal(t, tt.otherFails, err != nil)
				}()

				synctest.Wait()
				phases := make(map[string]bool)
				followUntil := func(ended <-chan struct{}) {
					for {
						for _, query := range []string{"?runId=" + followedRun, ""} {
							if query == "" && tt.scheduled == nil {
								continue
							}
							update := readStatus(t, api, query)
							assert.Contains(t, []string{"", speedtest.FixtureServerName}, update.ServerName)
							assert.False(t, update.IsScheduled)
							phases[update.Type] = true
							if update.IsComplete {
								synctest.Wait()
								assert.False(t, isRunning(manualEnded), "completed before the test ended")
							}
						}
						if !isRunning(ended) {
							return
						}
						time.Sleep(250 * time.Millisecond)
					}
				}
				first, last := manualEnded, otherEnded
				if tt.manualEndsLast {
					first, last = last, first
				}
				followUntil(first)
				require.True(t, isRunning(last), "the runs ended in the wrong order")
				followUntil(last)
				assert.True(t, phases["download"], "download progress")

				final := readStatus(t, api, "?runId="+followedRun)
				if tt.manualFails {
					assert.Equal(t, http.StatusInternalServerError, response.Code)
					assert.Equal(t, types.SpeedUpdate{RunID: followedRun, Revision: final.Revision}, final)
				} else {
					require.Equal(t, http.StatusOK, response.Code, response.Body.String())
					var result speedtest.Result
					require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
					assert.True(t, final.IsComplete)
					assert.Equal(t, "complete", final.Type)
					if strings.Contains(tt.manual, "enableUpload") {
						assert.InDelta(t, result.UploadSpeed, final.Speed, 1e-9)
					} else {
						assert.InDelta(t, result.DownloadSpeed, final.Speed, 1e-9)
					}
					assert.Equal(t, speedtest.FixtureServerName, final.ServerName)
				}

				assert.Len(t, runs.updates, 2)
				for id, updates := range runs.updates {
					completed := 0
					for i, update := range updates {
						assert.Equal(t, i == len(updates)-1, update.RunEnded)
						assert.Equal(t, i+1, update.Revision)
						assert.Equal(t, tt.scheduled != nil && id != followedRun, update.IsScheduled)
						if update.IsComplete {
							completed++
						}
					}
					wanted := 1
					if id == followedRun && tt.manualFails || id != followedRun && tt.otherFails {
						wanted = 0
					}
					assert.Equal(t, wanted, completed, "completed updates of run %s", id)
				}
			})
		})
	}
}
