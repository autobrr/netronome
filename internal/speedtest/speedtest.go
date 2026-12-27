// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/rs/zerolog/log"

	"github.com/autobrr/netronome/internal/config"
	"github.com/autobrr/netronome/internal/database"
	"github.com/autobrr/netronome/internal/notifications"
	"github.com/autobrr/netronome/internal/types"
)

// Service coordinates speed tests, server discovery, result handling, and traceroutes.
type Service interface {
	RunTest(ctx context.Context, opts *types.TestOptions) (*Result, error)
	// GetServers returns servers for a test provider and applies Speedtest.net-only catalogue options.
	GetServers(ctx context.Context, testType string, options ServerListOptions) ([]ServerResponse, error)
	// GetSpeedtestServerCatalogueStatus reports whether the selected Speedtest.net source is stored.
	GetSpeedtestServerCatalogueStatus(ctx context.Context, options ServerListOptions) (ServerCatalogueStatus, error)
	GetLibrespeedServers() ([]ServerResponse, error)
	RunTraceroute(ctx context.Context, host string) (*TracerouteResult, error)
	SetBroadcastUpdate(broadcastUpdate func(types.SpeedUpdate))
	SetBroadcastTracerouteUpdate(broadcastUpdate func(types.TracerouteUpdate))
	GetNotifier() *notifications.Notifier
}

type service struct {
	db                        database.Service
	config                    config.SpeedTestConfig
	fullConfig                *config.Config
	notifier                  *notifications.Notifier
	broadcastUpdate           atomic.Pointer[func(types.SpeedUpdate)]
	broadcastTracerouteUpdate func(types.TracerouteUpdate)

	// New architecture components
	speedtestNetRunner *SpeedtestNetRunner
	iperfRunner        *IperfRunner
	librespeedRunner   *LibrespeedRunner
	resultHandler      ResultHandler
}

func New(db database.Service, cfg config.SpeedTestConfig, notifier *notifications.Notifier, fullConfig *config.Config) Service {
	svc := &service{
		db:         db,
		config:     cfg,
		fullConfig: fullConfig,
		notifier:   notifier,
	}

	// Initialize new architecture components
	svc.resultHandler = NewResultHandler(db, notifier)
	svc.speedtestNetRunner = NewSpeedtestNetRunner(cfg, db)
	svc.iperfRunner = NewIperfRunner(cfg.IPerf)
	svc.librespeedRunner = NewLibrespeedRunner(cfg.Librespeed)

	// Initialize GeoIP databases for all speedtest features (traceroute, MTR, etc.)
	svc.initGeoIP()

	// log.Debug().Msg("Initialized speedtest service")
	return svc
}

func (s *service) SetBroadcastUpdate(broadcastUpdate func(types.SpeedUpdate)) {
	s.broadcastUpdate.Store(&broadcastUpdate)
}

func (s *service) sendUpdate(update types.SpeedUpdate) {
	if broadcast := s.broadcastUpdate.Load(); broadcast != nil && *broadcast != nil {
		(*broadcast)(update)
	}
}

func (s *service) SetBroadcastTracerouteUpdate(broadcastUpdate func(types.TracerouteUpdate)) {
	s.broadcastTracerouteUpdate = broadcastUpdate
}

func (s *service) GetNotifier() *notifications.Notifier {
	return s.notifier
}

func (s *service) GetLibrespeedServers() ([]ServerResponse, error) {
	return s.librespeedRunner.GetServers()
}

func (s *service) runLibrespeedTest(ctx context.Context, opts *types.TestOptions, progress *runProgress) (*Result, error) {
	result, err := s.librespeedRunner.RunTest(ctx, opts, progress.report)
	if err != nil {
		return nil, err
	}

	// Save result using the result handler
	if err := s.resultHandler.SaveResult(ctx, result, "librespeed", opts); err != nil {
		log.Error().Err(err).Msg("Failed to save librespeed result")
	}

	return result, nil
}

// RunTest runs a speed test and saves the result. If the test fails, it sends
// the failed speed test notification, unless the caller cancelled a Speedtest.net test.
func (s *service) RunTest(ctx context.Context, opts *types.TestOptions) (*Result, error) {
	progress := startRunProgress(opts, s.sendUpdate)
	result, err := s.runTest(ctx, opts, progress)
	if err == nil {
		progress.complete()
		return result, nil
	}
	progress.fail()
	if !errors.Is(err, errRunCancelled) {
		s.notifyFailure(opts, err)
	}
	return result, err
}

func (s *service) notifyFailure(opts *types.TestOptions, err error) {
	if s.notifier == nil {
		return
	}

	failed := &notifications.SpeedTestResult{
		ServerName: "Unknown",
		Provider:   "speedtest",
		Failed:     true,
	}
	if len(opts.ServerIDs) > 0 {
		failed.ServerName = opts.ServerIDs[0]
	}
	if opts.UseIperf {
		failed.Provider = "iperf"
	} else if opts.UseLibrespeed {
		failed.Provider = "librespeed"
	}
	for _, failure := range speedtestNetFailures(err) {
		failed.Failures = append(failed.Failures, notifications.SpeedTestFailure{
			ServerName: failure.server(),
			Phase:      string(failure.Phase),
			Reason:     alertReason(failure.Reason),
		})
	}
	if len(failed.Failures) > 0 {
		failed.ServerName = cmp.Or(failed.Failures[0].ServerName, failed.ServerName)
	}

	if err := s.notifier.SendSpeedTestNotification(failed); err != nil {
		log.Error().Err(err).Msg("Failed to send speedtest failure notification")
	}
}

func (s *service) runTest(ctx context.Context, opts *types.TestOptions, progress *runProgress) (*Result, error) {
	log.Debug().
		Bool("isScheduled", opts.IsScheduled).
		Bool("useIperf", opts.UseIperf).
		Bool("useLibrespeed", opts.UseLibrespeed).
		Str("server_ids", fmt.Sprintf("%v", opts.ServerIDs)).
		Str("server_host", opts.ServerHost).
		Msg("Starting speed test coordination")

	if opts.UseLibrespeed {
		log.Info().Msg("Using librespeed runner (handles ping natively)")
		return s.runLibrespeedTest(ctx, opts, progress)
	}

	if !opts.UsesSpeedtestNet() {
		log.Info().Str("server_host", opts.ServerHost).Msg("Using iperf3 runner")

		// Only iperf3 needs a separate ping test since it doesn't handle ping natively
		pingResult, err := s.RunPingTest(ctx, opts.ServerHost)
		if err != nil {
			log.Warn().Err(err).
				Str("server_host", opts.ServerHost).
				Msg("Ping test failed, continuing with speed tests")
		} else {
			log.Debug().
				Str("latency", pingResult.FormatLatency()).
				Float64("packet_loss", pingResult.PacketLoss).
				Str("server_host", opts.ServerHost).
				Msg("Ping test completed successfully")
		}

		// Use the new iperf runner
		result, err := s.iperfRunner.RunTest(ctx, opts, pingResult, progress.report)
		if err != nil {
			return nil, fmt.Errorf("iperf3 test failed: %w", err)
		}

		// Save the result
		if err := s.resultHandler.SaveResult(ctx, result, "iperf3", opts); err != nil {
			log.Error().Err(err).Msg("Failed to save iperf3 result")
		}

		return result, nil
	}

	// Default to speedtest.net runner
	log.Info().Msg("Using speedtest.net runner (handles ping natively)")
	ctx, cancel := context.WithTimeout(ctx, speedtestNetRunLimit)
	defer cancel()
	result, err := s.speedtestNetRunner.RunTest(ctx, opts, progress)
	if err != nil {
		return nil, fmt.Errorf("speedtest.net test failed: %w", err)
	}

	if err := s.resultHandler.SaveResult(ctx, result, "speedtest", opts); err != nil {
		return nil, fmt.Errorf("speedtest.net test failed: %w", append(result.failedAttempts, &speedtestNetError{
			ServerID:   result.ServerID,
			ServerName: result.Server,
			ServerHost: result.ServerHost,
			Phase:      phaseStorage,
			Reason:     runError(ctx, &measurementError{summary: "the result was not saved", cause: err}),
		}))
	}
	progress.report(speedtestNetCompletion(result, opts))

	return result, nil
}

func speedtestNetCompletion(result *Result, opts *types.TestOptions) types.SpeedUpdate {
	speed := result.UploadSpeed
	if !opts.EnableUpload {
		speed = result.DownloadSpeed
	}
	return types.SpeedUpdate{
		Type:       "complete",
		ServerName: result.Server,
		Speed:      speed,
		Progress:   100,
		TestType:   "speedtest",
	}
}

// GetServers returns selectable servers for a provider, applying discovery options to Speedtest.net.
func (s *service) GetServers(ctx context.Context, testType string, options ServerListOptions) ([]ServerResponse, error) {
	switch testType {
	case "librespeed":
		return s.GetLibrespeedServers()
	case "iperf3":
		return s.iperfRunner.GetServers()
	default:
		return s.speedtestNetRunner.GetServersWithOptions(ctx, options)
	}
}

// GetSpeedtestServerCatalogueStatus returns durable source metadata without starting discovery.
func (s *service) GetSpeedtestServerCatalogueStatus(ctx context.Context, options ServerListOptions) (ServerCatalogueStatus, error) {
	return s.speedtestNetRunner.GetServerCatalogueStatus(ctx, options)
}
