// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"cmp"
	"context"
	"errors"
	"fmt"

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
	RunLibrespeedTest(ctx context.Context, opts *types.TestOptions) (*Result, error)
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
	broadcastUpdate           func(types.SpeedUpdate)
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
	s.broadcastUpdate = broadcastUpdate
	s.speedtestNetRunner.SetProgressCallback(broadcastUpdate)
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

func (s *service) RunLibrespeedTest(ctx context.Context, opts *types.TestOptions) (*Result, error) {
	s.librespeedRunner.SetProgressCallback(s.broadcastUpdate)
	result, err := s.librespeedRunner.RunTest(ctx, opts)
	if err != nil {
		return nil, err
	}

	// Save result using the result handler
	if err := s.resultHandler.SaveResult(ctx, result, "librespeed", opts); err != nil {
		log.Error().Err(err).Msg("Failed to save librespeed result")
	}

	return result, nil
}

func (s *service) RunIperfTest(ctx context.Context, opts *types.TestOptions) (*types.SpeedTestResult, error) {
	s.iperfRunner.SetProgressCallback(s.broadcastUpdate)
	return s.iperfRunner.runSingleIperfTest(ctx, opts)
}

// RunTest runs a speed test and saves the result. If the test fails, it sends
// the failed speed test notification, unless the caller cancelled a Speedtest.net test.
func (s *service) RunTest(ctx context.Context, opts *types.TestOptions) (*Result, error) {
	result, err := s.runTest(ctx, opts)
	if err != nil && !errors.Is(err, errRunCancelled) {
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
	if failure, ok := errors.AsType[*speedtestNetError](err); ok {
		failed.ServerName = cmp.Or(failure.server(), failed.ServerName)
		failed.FailedPhase = string(failure.Phase)
		failed.FailureReason = alertReason(failure.Reason)
	}

	if err := s.notifier.SendSpeedTestNotification(failed); err != nil {
		log.Error().Err(err).Msg("Failed to send speedtest failure notification")
	}
}

func (s *service) runTest(ctx context.Context, opts *types.TestOptions) (*Result, error) {
	log.Debug().
		Bool("isScheduled", opts.IsScheduled).
		Bool("useIperf", opts.UseIperf).
		Bool("useLibrespeed", opts.UseLibrespeed).
		Str("server_ids", fmt.Sprintf("%v", opts.ServerIDs)).
		Str("server_host", opts.ServerHost).
		Msg("Starting speed test coordination")

	if opts.UseLibrespeed {
		log.Info().Msg("Using librespeed runner (handles ping natively)")
		return s.RunLibrespeedTest(ctx, opts)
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

			// Pass ping results to iperf runner
			s.iperfRunner.SetPingResult(pingResult)
		}

		// Use the new iperf runner
		s.iperfRunner.SetProgressCallback(s.broadcastUpdate)
		result, err := s.iperfRunner.RunTest(ctx, opts)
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
	result, err := s.speedtestNetRunner.RunTest(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("speedtest.net test failed: %w", err)
	}

	if err := s.resultHandler.SaveResult(ctx, result, "speedtest", opts); err != nil {
		return nil, fmt.Errorf("speedtest.net test failed: %w", &speedtestNetError{
			ServerID:   result.ServerID,
			ServerName: result.Server,
			ServerHost: result.ServerHost,
			Phase:      phaseStorage,
			Reason:     runError(ctx, &measurementError{summary: "the result was not saved", cause: err}),
		})
	}
	s.broadcastSpeedtestNetCompletion(result, opts)

	return result, nil
}

// broadcastSpeedtestNetCompletion sends the final update of a saved run. All runs share one status slot,
// and the web interface ends an overlapping manual run on each complete update except type "download" (#395).
func (s *service) broadcastSpeedtestNetCompletion(result *Result, opts *types.TestOptions) {
	pingOnly := !opts.EnableDownload && !opts.EnableUpload
	if s.broadcastUpdate == nil || opts.IsScheduled && pingOnly {
		return
	}
	update := types.SpeedUpdate{
		Type:        "complete",
		ServerName:  result.Server,
		Speed:       result.UploadSpeed,
		Progress:    100,
		IsComplete:  true,
		IsScheduled: opts.IsScheduled,
		TestType:    "speedtest",
	}
	if opts.EnableDownload && !opts.EnableUpload {
		update.Type, update.Speed = "download", result.DownloadSpeed
	}
	s.broadcastUpdate(update)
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
