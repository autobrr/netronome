// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"context"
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

type timedSpeedtest struct {
	speedtest.Service

	duration time.Duration
	ended    chan error
}

func (s *timedSpeedtest) RunTest(ctx context.Context, _ *types.TestOptions) (*speedtest.Result, error) {
	time.Sleep(s.duration)
	s.ended <- ctx.Err()
	return &speedtest.Result{ID: 7}, nil
}

func TestManualTestTimeLimits(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name     string
		body     string
		duration time.Duration
		status   int
	}{
		{"Speedtest.net over 30 seconds", `{"enableDownload":true,"enableUpload":true}`, 33 * time.Second, http.StatusOK},
		{"iperf3 without a host runs Speedtest.net", `{"useIperf":true}`, 33 * time.Second, http.StatusOK},
		{"iperf3 within its limit", `{"useIperf":true,"serverHost":"host"}`, 29 * time.Second, http.StatusOK},
		{"iperf3 over its limit", `{"useIperf":true,"serverHost":"host"}`, 33 * time.Second, http.StatusGatewayTimeout},
		{"LibreSpeed within its limit", `{"useLibrespeed":true}`, 59 * time.Second, http.StatusOK},
		{"LibreSpeed over its limit", `{"useLibrespeed":true}`, 61 * time.Second, http.StatusGatewayTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service := &timedSpeedtest{duration: tt.duration, ended: make(chan error, 1)}
				server := &Server{speedtest: service, config: &config.Config{SpeedTest: config.SpeedTestConfig{
					Timeout: 30, Librespeed: config.LibrespeedConfig{Timeout: 60},
				}}}
				router := gin.New()
				router.Use(ErrorHandlerMiddleware())
				router.POST("/speedtest", server.handleSpeedTest)
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/speedtest", strings.NewReader(tt.body)))

				assert.Equal(t, tt.status, recorder.Code, recorder.Body.String())
				assert.Equal(t, tt.status == http.StatusOK, <-service.ended == nil)
			})
		})
	}
}

func TestClosedRequestCancelsTheTest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	synctest.Test(t, func(t *testing.T) {
		service := &timedSpeedtest{duration: 10 * time.Second, ended: make(chan error, 1)}
		server := &Server{speedtest: service, config: &config.Config{}}
		router := gin.New()
		router.POST("/speedtest", server.handleSpeedTest)
		web := httptest.NewTestServer(t, router)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://netronome.test/speedtest", strings.NewReader(`{}`))
		require.NoError(t, err)
		_, err = web.Client().Do(request)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.ErrorIs(t, <-service.ended, context.Canceled)
	})
}
