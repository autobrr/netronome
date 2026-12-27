// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/autobrr/netronome/internal/config"
	"github.com/autobrr/netronome/internal/speedtest"
	"github.com/autobrr/netronome/internal/types"
)

func manualUpdate(id, phase string) types.SpeedUpdate {
	return types.SpeedUpdate{RunID: id, Type: phase, Speed: 1, Progress: 50}
}

func scheduledUpdate(id, phase string) types.SpeedUpdate {
	return types.SpeedUpdate{RunID: id, Type: phase, Speed: 2, Progress: 50, IsScheduled: true}
}

func completed(update types.SpeedUpdate) types.SpeedUpdate {
	update.Progress, update.IsComplete, update.RunEnded = 100, true, true
	return update
}

func failed(update types.SpeedUpdate) types.SpeedUpdate {
	return types.SpeedUpdate{RunID: update.RunID, IsScheduled: update.IsScheduled, RunEnded: true}
}

func TestStatusFollowsTheRequestedRun(t *testing.T) {
	var runs speedTestRuns
	assert.Equal(t, types.SpeedUpdate{}, runs.status("manual"))
	require.True(t, runs.reserve("manual", namedRun))
	assert.Equal(t, types.SpeedUpdate{RunID: "manual"}, runs.status("manual"))

	upload := manualUpdate("manual", "upload")
	runs.record(upload)
	runs.record(scheduledUpdate("scheduled", "download"))
	unlabeled := types.SpeedUpdate{Type: "upload", Speed: 7, Progress: 100, IsComplete: true}
	runs.record(unlabeled)
	require.True(t, runs.reserve("other", namedRun))
	runs.record(completed(manualUpdate("other", "complete")))
	runs.record(failed(scheduledUpdate("scheduled", "")))
	assert.Equal(t, upload, runs.status("manual"))

	reset := types.SpeedUpdate{RunID: "manual"}
	runs.record(reset)
	assert.Equal(t, reset, runs.status("manual"))

	runs.record(upload)
	runs.record(failed(upload))
	runs.record(upload)
	assert.Equal(t, failed(upload), runs.status("manual"), "a late update restored the progress")
	assert.Equal(t, types.SpeedUpdate{}, runs.status("unknown"))
}

func TestStatusWithoutARunPrefersTheManualRun(t *testing.T) {
	var runs speedTestRuns
	scheduled := scheduledUpdate("early schedule", "upload")
	runs.record(scheduled)
	assert.Equal(t, scheduled, runs.status(""))

	require.True(t, runs.reserve("manual", namedRun))
	runs.record(scheduled)
	runs.record(scheduledUpdate("late schedule", "download"))
	assert.Equal(t, types.SpeedUpdate{RunID: "manual"}, runs.status(""))

	final := completed(manualUpdate("manual", "complete"))
	runs.record(final)
	runs.record(completed(scheduled))
	runs.record(scheduledUpdate("late schedule", "upload"))
	assert.Equal(t, final, runs.status(""))

	runs.release("manual")
	next := scheduledUpdate("next schedule", "ping")
	runs.record(next)
	assert.Equal(t, next, runs.status(""))
}

func TestStatusWithoutARunFollowsTheTestWithoutARunID(t *testing.T) {
	var runs speedTestRuns
	require.True(t, runs.reserve("before", namedRun))
	require.True(t, runs.reserve("generated", unnamedRun))
	require.True(t, runs.reserve("after", namedRun))
	runs.record(completed(manualUpdate("after", "complete")))
	upload := manualUpdate("generated", "upload")
	runs.record(upload)
	runs.record(scheduledUpdate("scheduled", "ping"))
	assert.Equal(t, upload, runs.status(""))
	final := completed(manualUpdate("generated", "complete"))
	runs.record(final)
	runs.record(scheduledUpdate("next scheduled", "ping"))
	assert.Equal(t, final, runs.status(""))
}

func TestScheduledRunRevealsTheManualRunBehindAnEndedOne(t *testing.T) {
	var runs speedTestRuns
	require.True(t, runs.reserve("generated", unnamedRun))
	require.True(t, runs.reserve("manual", namedRun))
	upload := manualUpdate("manual", "upload")
	runs.record(upload)
	final := completed(manualUpdate("generated", "complete"))
	runs.record(final)
	runs.release("generated")
	assert.Equal(t, final, runs.status(""), "the client without a run ID reads its outcome")

	runs.record(scheduledUpdate("scheduled", "ping"))
	assert.Equal(t, upload, runs.status(""))
	runs.record(completed(scheduledUpdate("scheduled", "complete")))
	assert.Equal(t, upload, runs.status(""))
	last := completed(manualUpdate("manual", "complete"))
	runs.record(last)
	assert.Equal(t, last, runs.status(""))
}

func TestRunIDStaysReservedUntilItsRequestEnds(t *testing.T) {
	var runs speedTestRuns
	require.True(t, runs.reserve("run", namedRun))
	runs.record(failed(manualUpdate("run", "upload")))
	assert.False(t, runs.reserve("run", namedRun))
	runs.release("run")
	assert.True(t, runs.reserve("run", namedRun))
	runs.record(manualUpdate("run", "upload"))
	runs.release("run")
	assert.Equal(t, types.SpeedUpdate{RunID: "run"}, runs.status("run"), "a request without a final update")
}

func TestActiveScheduledRunKeepsItsID(t *testing.T) {
	var runs speedTestRuns
	scheduled := scheduledUpdate("scheduled", "upload")
	runs.record(scheduled)
	assert.False(t, runs.reserve("scheduled", namedRun))
	assert.Equal(t, scheduled, runs.status("scheduled"))
	runs.record(completed(scheduled))
	assert.True(t, runs.reserve("scheduled", namedRun))
}

func TestScheduledRunDoesNotReplaceAFailedTestDuringItsAlert(t *testing.T) {
	var runs speedTestRuns
	require.True(t, runs.reserve("generated", unnamedRun))
	cleared := failed(manualUpdate("generated", "upload"))
	runs.record(cleared)
	runs.record(completed(scheduledUpdate("scheduled", "complete")))
	assert.Equal(t, cleared, runs.status(""))
	runs.release("generated")
	next := scheduledUpdate("next scheduled", "ping")
	runs.record(next)
	assert.Equal(t, next, runs.status(""))
}

func TestEndedRunsAreForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var runs speedTestRuns
		require.True(t, runs.reserve("active", namedRun))
		require.True(t, runs.reserve("slow alert", namedRun))
		runs.record(failed(manualUpdate("slow alert", "upload")))
		require.True(t, runs.reserve("ended", namedRun))
		runs.record(completed(manualUpdate("ended", "complete")))
		runs.release("ended")
		assert.True(t, runs.status("ended").IsComplete)

		time.Sleep(endedRunRetention + time.Second)
		require.True(t, runs.reserve("next", namedRun))
		require.True(t, runs.reserve("last", namedRun))
		assert.Equal(t, types.SpeedUpdate{}, runs.status("ended"))
		assert.False(t, runs.reserve("slow alert", namedRun))
		assert.Equal(t, "active", runs.status("active").RunID)
		assert.Len(t, runs.byID, 4)
	})
}

type blockedSpeedtest struct {
	speedtest.Service

	started chan *types.TestOptions
	release chan error
}

func (s *blockedSpeedtest) RunTest(_ context.Context, opts *types.TestOptions) (*speedtest.Result, error) {
	s.started <- opts
	return nil, <-s.release
}

func TestActiveRunIDIsRejected(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &blockedSpeedtest{started: make(chan *types.TestOptions), release: make(chan error)}
	server := &Server{speedtest: service, config: &config.Config{}}
	router := gin.New()
	router.Use(ErrorHandlerMiddleware())
	router.POST("/speedtest", server.handleSpeedTest)
	router.GET("/speedtest/status", server.handleSpeedTestStatus)
	request := func(method, target string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(`{"runId":"run","enableUpload":true}`)))
		return recorder
	}

	ended := make(chan int)
	go func() { ended <- request(http.MethodPost, "/speedtest").Code }()
	opts := <-service.started
	assert.Equal(t, "run", opts.RunID)
	assert.True(t, opts.EnableUpload)
	stored, err := json.Marshal(opts)
	require.NoError(t, err)
	assert.NotContains(t, string(stored), "run")

	assert.Equal(t, http.StatusConflict, request(http.MethodPost, "/speedtest").Code)
	assert.JSONEq(t, `{"runId":"run","type":"","serverName":"","speed":0,"progress":0,"isComplete":false,"isScheduled":false}`,
		request(http.MethodGet, "/speedtest/status?runId=run").Body.String())
	assert.Contains(t, request(http.MethodGet, "/speedtest/status?runId=other").Body.String(), `{"type":""`)

	service.release <- errors.New("upload failed")
	assert.Equal(t, http.StatusInternalServerError, <-ended)
}
