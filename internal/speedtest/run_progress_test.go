// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/autobrr/netronome/internal/config"
	"github.com/autobrr/netronome/internal/database"
	"github.com/autobrr/netronome/internal/types"
)

func TestEndedRunIgnoresLateCallbacks(t *testing.T) {
	for name, end := range map[string]func(*runProgress){"complete": (*runProgress).complete, "fail": (*runProgress).fail} {
		t.Run(name, func(t *testing.T) {
			var updates []types.SpeedUpdate
			run := startRunProgress(&types.TestOptions{RunID: "run"}, func(update types.SpeedUpdate) { updates = append(updates, update) })
			run.report(types.SpeedUpdate{Type: "upload", Speed: 9, Progress: 100, IsComplete: true})
			end(run)
			run.report(types.SpeedUpdate{Type: "upload", Speed: 5, Progress: 50})

			final := types.SpeedUpdate{RunID: "run", Revision: 3, RunEnded: true}
			if name == "complete" {
				final.Type, final.Speed, final.Progress, final.IsComplete = "upload", 9, 100, true
			}
			assert.Equal(t, []types.SpeedUpdate{
				{RunID: "run", Revision: 1},
				{RunID: "run", Revision: 2, Type: "upload", Speed: 9, Progress: 100},
				final,
			}, updates)
		})
	}
}

func TestEndedPhaseCannotOverwriteTheNextUpdate(t *testing.T) {
	var delivered []string
	firstIsSending, releaseFirst := make(chan struct{}), make(chan struct{})
	run := startRunProgress(&types.TestOptions{}, func(update types.SpeedUpdate) {
		if update.Type == "download" {
			close(firstIsSending)
			<-releaseFirst
		}
		delivered = append(delivered, update.Type)
	})
	download, endDownload := context.WithCancel(t.Context())
	var callbacks sync.WaitGroup
	callbacks.Go(func() { run.reportDuring(download, types.SpeedUpdate{Type: "download"}) })
	<-firstIsSending
	endDownload()
	callbacks.Go(func() { run.reportDuring(download, types.SpeedUpdate{Type: "late download"}) })
	callbacks.Go(func() { run.report(types.SpeedUpdate{}) })
	close(releaseFirst)
	callbacks.Wait()
	assert.Equal(t, []string{"", "download", ""}, delivered)
}

func TestFailedRunIsClearedBeforeItsAlert(t *testing.T) {
	servers := []*fixtureServer{brokenServer("62028", "ORANGE FRANCE", 1, "")}
	withServiceFixture(t, fixtureConfig(), servers, func(t *testing.T, fixture *serviceFixture) {
		var duringAlert types.SpeedUpdate
		fixture.onEvent = func(event string) {
			if event == database.NotificationEventSpeedtestFailed {
				duringAlert = fixture.network.lastUpdate()
			}
		}
		_, err := fixture.service.RunTest(t.Context(), &types.TestOptions{RunID: "run"})
		require.Error(t, err)
		assert.Equal(t, 1, fixture.eventCount(database.NotificationEventSpeedtestFailed))
		assert.Equal(t, types.SpeedUpdate{RunID: "run", Revision: duringAlert.Revision, RunEnded: true}, duringAlert)
	})
}

func installCommands(t *testing.T, scripts map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, script := range scripts {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700)) //nolint:gosec // executable
	}
	t.Setenv("PATH", dir)
}

func TestOverlappingRunsOfOtherProviders(t *testing.T) {
	installCommands(t, map[string]string{
		"ping": `#!/bin/sh
exit 1
`,
		"iperf3": `#!/bin/sh
[ "$1" = --help ] && { echo --json-stream; exit 0; }
rate=20000000
for arg; do [ "$arg" = -R ] && rate=10000000; done
echo "{\"event\":\"interval\",\"data\":{\"sum\":{\"bits_per_second\":$rate}}}"
echo "{\"event\":\"end\",\"data\":{\"sum_sent\":{\"bits_per_second\":$rate},\"sum_received\":{\"bits_per_second\":$rate}}}"
`,
		"librespeed-cli": `#!/bin/sh
echo '[{"server":{"name":"Libre","url":"http://libre.test"},"ping":5,"download":30,"upload":40}]'
`,
	})
	tests := []struct {
		name    string
		options types.TestOptions
		phases  []string
		speed   float64
	}{
		{"iperf3", types.TestOptions{UseIperf: true, ServerHost: "iperf.test", EnableDownload: true, EnableUpload: true}, []string{"download", "upload"}, 20},
		{"iperf3 download", types.TestOptions{UseIperf: true, ServerHost: "iperf.test", EnableDownload: true}, []string{"download"}, 10},
		{"librespeed", types.TestOptions{UseLibrespeed: true}, []string{"complete"}, 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.SpeedTestConfig{IPerf: config.IperfConfig{TestDuration: 1, ParallelConns: 1, Timeout: 30}}
			withServiceFixture(t, cfg, nil, func(t *testing.T, fixture *serviceFixture) {
				var runs sync.WaitGroup
				for _, runID := range []string{"manual", "scheduled"} {
					runs.Go(func() {
						options := tt.options
						options.RunID = runID
						options.IsScheduled = runID == "scheduled"
						fixture.service.SetBroadcastUpdate(fixture.network.recordProgress)
						_, err := fixture.service.RunTest(t.Context(), &options)
						assert.NoError(t, err)
					})
				}
				runs.Wait()

				byRun := make(map[string][]types.SpeedUpdate)
				for _, update := range fixture.network.progress {
					byRun[update.RunID] = append(byRun[update.RunID], update)
				}
				require.Len(t, byRun, 2)
				for runID, updates := range byRun {
					var phases []string
					for i, update := range updates {
						assert.Equal(t, runID == "scheduled", update.IsScheduled)
						assert.Equal(t, i == len(updates)-1, update.IsComplete)
						if update.Type != "" && (len(phases) == 0 || phases[len(phases)-1] != update.Type) {
							phases = append(phases, update.Type)
						}
					}
					assert.Equal(t, tt.phases, phases)
					final := updates[len(updates)-1]
					assert.InDelta(t, tt.speed, final.Speed, 1e-9)
					assert.InDelta(t, 100, final.Progress, 0)
				}
				assert.Len(t, fixture.history(t), 2)
			})
		})
	}
}

func TestIperfPhaseFollowedByAFailureNeverCompletes(t *testing.T) {
	installCommands(t, map[string]string{"iperf3": `#!/bin/sh
for arg; do [ "$arg" = -R ] && { echo '{"end":{"sum_received":{"bits_per_second":10000000}}}'; exit 0; }; done
exit 1
`})
	cfg := config.SpeedTestConfig{IPerf: config.IperfConfig{TestDuration: 1, ParallelConns: 1, Timeout: 30}}
	withServiceFixture(t, cfg, nil, func(t *testing.T, fixture *serviceFixture) {
		var downloaded bool
		fixture.network.observe = func(update types.SpeedUpdate) {
			downloaded = downloaded || update.Type == "download" && update.Progress == 100
		}
		_, err := fixture.service.RunTest(t.Context(), &types.TestOptions{
			RunID: "run", UseIperf: true, ServerHost: "iperf.test", EnableDownload: true, EnableUpload: true,
		})
		require.ErrorContains(t, err, "upload test failed")
		assert.True(t, downloaded)
		last := fixture.network.lastUpdate()
		assert.Equal(t, types.SpeedUpdate{RunID: "run", Revision: last.Revision, RunEnded: true}, last)
		fixture.requireSingleFailure(t)
	})
}
