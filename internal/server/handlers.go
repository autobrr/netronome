// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"github.com/autobrr/netronome/internal/speedtest"
	"github.com/autobrr/netronome/internal/types"
)

func (s *Server) handleSpeedTest(c *gin.Context) {
	var request struct {
		types.TestOptions

		RunID string `json:"runId"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		c.Status(http.StatusBadRequest)
		_ = c.Error(fmt.Errorf("invalid request body: %w", err))
		return
	}
	opts := request.TestOptions
	opts.RunID = cmp.Or(request.RunID, rand.Text())
	owner := namedRun
	if request.RunID == "" {
		owner = unnamedRun
	}
	if !s.speedTestRuns.reserve(opts.RunID, owner) {
		c.Status(http.StatusConflict)
		_ = c.Error(fmt.Errorf("speed test run %q is still in progress", opts.RunID))
		return
	}
	defer s.speedTestRuns.release(opts.RunID)

	ctx := c.Request.Context()
	if !opts.UsesSpeedtestNet() {
		timeout := time.Duration(s.config.SpeedTest.Timeout) * time.Second
		if opts.UseLibrespeed {
			timeout = time.Duration(s.config.SpeedTest.Librespeed.Timeout) * time.Second
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	result, err := s.speedtest.RunTest(ctx, &opts)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("failed to run speed test: %w", err))
		return
	}

	select {
	case <-ctx.Done():
		c.Status(http.StatusGatewayTimeout)
		_ = c.Error(fmt.Errorf("speed test timeout: %w", ctx.Err()))
		return
	default:
		c.JSON(http.StatusOK, result)
	}
}

// historyPageLimit is the largest page of history that one response returns.
// The packet loss and DNS history endpoints use the same cap.
const historyPageLimit = 100

// queryValueOrDefault returns a query value that is a positive integer, or
// fallback when the value is missing, malformed, or not positive.
func queryValueOrDefault(c *gin.Context, name string, fallback int) int {
	if fallback < 1 {
		fallback = 1
	}
	value, err := strconv.Atoi(c.Query(name))
	if err != nil || value < 1 {
		return fallback
	}
	return value
}

// historyPageParams returns the page and the limit for one history request,
// both kept in range. Without this clamp, a negative limit reaches the database
// as a very large uint64 and returns every stored row.
func historyPageParams(c *gin.Context, defaultPage, defaultLimit int) (page, limit int) {
	page = queryValueOrDefault(c, "page", defaultPage)
	limit = min(queryValueOrDefault(c, "limit", defaultLimit), historyPageLimit)
	if limit > 1 {
		if maxPage := math.MaxInt/limit + 1; page > maxPage {
			page = maxPage
		}
	}
	return page, limit
}

func (s *Server) handleSpeedTestHistory(c *gin.Context) {
	timeRange := c.DefaultQuery("timeRange", s.config.Pagination.DefaultTimeRange)
	page, limit := historyPageParams(c, s.config.Pagination.DefaultPage, s.config.Pagination.DefaultLimit)

	results, err := s.db.GetSpeedTests(c.Request.Context(), timeRange, page, limit)
	if err != nil {
		log.Error().Err(err).
			Str("timeRange", timeRange).
			Int("page", page).
			Int("limit", limit).
			Msg("Failed to retrieve speed test history")
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("failed to retrieve speed test history: %w", err))
		return
	}

	c.JSON(http.StatusOK, results)
}

func (s *Server) handlePublicSpeedTestHistory(c *gin.Context) {
	timeRange := c.DefaultQuery("timeRange", s.config.Pagination.DefaultTimeRange)
	page, limit := historyPageParams(c, s.config.Pagination.DefaultPage, s.config.Pagination.DefaultLimit)

	results, err := s.db.GetSpeedTests(c.Request.Context(), timeRange, page, limit)
	if err != nil {
		log.Error().Err(err).
			Str("timeRange", timeRange).
			Int("page", page).
			Int("limit", limit).
			Msg("Failed to retrieve speed test history")
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("failed to retrieve speed test history: %w", err))
		return
	}

	c.JSON(http.StatusOK, results)
}

func (s *Server) handleGetServers(c *gin.Context) {
	testType := c.DefaultQuery("testType", "speedtest")
	options, err := parseServerListOptions(
		c.Query("global"),
		c.Query("latitude"),
		c.Query("longitude"),
		c.Query("refresh"),
	)
	if err != nil {
		c.Status(http.StatusBadRequest)
		_ = c.Error(err)
		return
	}

	servers, err := s.speedtest.GetServers(c.Request.Context(), testType, options)
	if err != nil {
		if partialErr, ok := errors.AsType[*speedtest.PartialServerCatalogueError](err); ok {
			c.JSON(http.StatusOK, gin.H{
				"servers":  servers,
				"warnings": partialErr.WarningMessages(),
			})
			return
		}
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("failed to get servers: %w", err))
		return
	}
	c.JSON(http.StatusOK, servers)
}

func (s *Server) handleGetServerCatalogueStatus(c *gin.Context) {
	options, err := parseServerListOptions(
		c.Query("global"),
		c.Query("latitude"),
		c.Query("longitude"),
		"",
	)
	if err != nil {
		c.Status(http.StatusBadRequest)
		_ = c.Error(err)
		return
	}

	status, err := s.speedtest.GetSpeedtestServerCatalogueStatus(c.Request.Context(), options)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("failed to get server catalogue status: %w", err))
		return
	}
	c.JSON(http.StatusOK, status)
}

func parseServerListOptions(global, latitude, longitude, refresh string) (speedtest.ServerListOptions, error) {
	var options speedtest.ServerListOptions
	if global != "" {
		value, err := strconv.ParseBool(global)
		if err != nil {
			return options, fmt.Errorf("invalid global value %q: %w", global, err)
		}
		options.Global = value
	}
	if refresh != "" {
		value, err := strconv.ParseBool(refresh)
		if err != nil {
			return options, fmt.Errorf("invalid refresh value %q: %w", refresh, err)
		}
		options.Refresh = value
	}

	if latitude == "" && longitude == "" {
		return options, nil
	}
	if latitude == "" || longitude == "" {
		return options, errors.New("latitude and longitude must be provided together")
	}
	if options.Global {
		return options, errors.New("global and coordinate server searches are mutually exclusive")
	}

	lat, err := strconv.ParseFloat(latitude, 64)
	if err != nil || math.IsNaN(lat) || math.IsInf(lat, 0) || lat < -90 || lat > 90 {
		return options, errors.New("latitude must be a finite number between -90 and 90")
	}
	lon, err := strconv.ParseFloat(longitude, 64)
	if err != nil || math.IsNaN(lon) || math.IsInf(lon, 0) || lon < -180 || lon > 180 {
		return options, errors.New("longitude must be a finite number between -180 and 180")
	}

	options.Location = &speedtest.ServerLocation{Latitude: lat, Longitude: lon}
	return options, nil
}

func (s *Server) handleSpeedTestStatus(c *gin.Context) {
	c.JSON(http.StatusOK, s.speedTestRuns.status(c.Query("runId")))
}

func (s *Server) handleGetSchedules(c *gin.Context) {
	schedules, err := s.db.GetSchedules(c.Request.Context())
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("failed to get schedules: %w", err))
		return
	}
	c.JSON(http.StatusOK, schedules)
}

func (s *Server) handleCreateSchedule(c *gin.Context) {
	var schedule types.Schedule
	if err := c.ShouldBindJSON(&schedule); err != nil {
		log.Debug().Err(err).Msg("Failed to bind JSON for schedule creation")
		c.Status(http.StatusBadRequest)
		_ = c.Error(fmt.Errorf("invalid schedule data: %w", err))
		return
	}

	// Calculate next_run using UTC (frontend sends UTC times)
	now := time.Now().UTC()
	nextRun := s.scheduler.CalculateNextRun(schedule.Interval, now)
	schedule.NextRun = nextRun

	createdSchedule, err := s.db.CreateSchedule(c.Request.Context(), schedule)
	if err != nil {
		log.Error().Err(err).
			Interface("schedule", schedule).
			Msg("Failed to create schedule")
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("failed to create schedule: %w", err))
		return
	}

	c.JSON(http.StatusCreated, createdSchedule)
}

func (s *Server) handleUpdateSchedule(c *gin.Context) {
	var schedule types.Schedule
	if err := c.ShouldBindJSON(&schedule); err != nil {
		c.Status(http.StatusBadRequest)
		_ = c.Error(fmt.Errorf("invalid schedule data: %w", err))
		return
	}

	// Calculate next_run using UTC (frontend sends UTC times)
	now := time.Now().UTC()
	nextRun := s.scheduler.CalculateNextRun(schedule.Interval, now)
	schedule.NextRun = nextRun

	err := s.db.UpdateSchedule(c.Request.Context(), schedule)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("failed to update schedule: %w", err))
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Schedule updated successfully"})
}

func (s *Server) handleDeleteSchedule(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.Status(http.StatusBadRequest)
		_ = c.Error(fmt.Errorf("invalid schedule ID: %w", err))
		return
	}

	err = s.db.DeleteSchedule(c.Request.Context(), int64(id))
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("failed to delete schedule: %w", err))
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Schedule deleted successfully"})
}

func (s *Server) handleTraceroute(c *gin.Context) {
	host := c.Query("host")
	if host == "" {
		c.Status(http.StatusBadRequest)
		_ = c.Error(errors.New("host parameter is required"))
		return
	}

	// Reset lastTracerouteUpdate before starting new traceroute
	s.mu.Lock()
	s.lastTracerouteUpdate = &types.TracerouteUpdate{
		Type: "traceroute",
		Host: host,
	}
	s.mu.Unlock()

	// Create a timeout context for the traceroute
	timeout := 90 * time.Second // Extended timeout for traceroute
	ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
	defer cancel()

	result, err := s.speedtest.RunTraceroute(ctx, host)
	if err != nil {
		// Update status with error
		s.mu.Lock()
		s.lastTracerouteUpdate.IsComplete = true
		s.mu.Unlock()

		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("failed to run traceroute: %w", err))
		return
	}

	// Ensure final update is set
	s.mu.Lock()
	s.lastTracerouteUpdate.IsComplete = true
	s.lastTracerouteUpdate.Progress = 100.0
	s.lastTracerouteUpdate.TotalHops = result.TotalHops
	s.mu.Unlock()

	c.JSON(http.StatusOK, result)
}

func (s *Server) handleTracerouteStatus(c *gin.Context) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	log.Trace().
		Interface("lastTracerouteUpdate", s.lastTracerouteUpdate).
		Msg("Sending traceroute status update")

	if s.lastTracerouteUpdate == nil {
		c.JSON(http.StatusOK, &types.TracerouteUpdate{})
		return
	}

	c.JSON(http.StatusOK, s.lastTracerouteUpdate)
}
