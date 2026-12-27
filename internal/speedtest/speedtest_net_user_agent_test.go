// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	st "github.com/showwin/speedtest-go/speedtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/autobrr/netronome/internal/types"
)

const netronomeUserAgent = "Mozilla/5.0 (compatible; Netronome; +https://netrono.me)"

func rejectLibraryUserAgents(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.UserAgent(), "showwin/speedtest-go") || strings.HasPrefix(r.UserAgent(), "Go-http-client/") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		next(w, r)
	}
}

func requireNetronomeUserAgent(t *testing.T, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, []string{netronomeUserAgent}, r.Header.Values("User-Agent"), "%s %s", r.Method, r.URL)
		rejectLibraryUserAgents(next)(w, r)
	}
}

func TestServersThatRejectTheLibraryUserAgentStillWork(t *testing.T) {
	redirect := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://server-2.test:8080"+r.URL.Path, http.StatusTemporaryRedirect)
	}
	var heads atomic.Int32
	dropFirstThenRedirect := func(w http.ResponseWriter, r *http.Request) {
		if heads.Add(1) == 1 {
			panic(http.ErrAbortHandler)
		}
		redirect(w, r)
	}
	ok := status(http.StatusOK, "ok")
	tests := []struct {
		name     string
		head     http.HandlerFunc
		options  *types.TestOptions
		direct   bool
		resolved bool
	}{
		{name: "direct", head: ok, options: fullTest(), direct: true},
		{name: "redirect resolved before the test", head: redirect, options: fullTest(), resolved: true},
		{name: "redirect resolved by the second request", head: dropFirstThenRedirect, options: fullTest(), resolved: true},
		{name: "each request follows the redirect", head: ok, options: &types.TestOptions{EnableDownload: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := healthyServer("2", "Target", 100, 8)
			target.head = requireNetronomeUserAgent(t, ok)
			target.ping = rejectLibraryUserAgents(ok)
			target.download = requireNetronomeUserAgent(t, target.download)
			target.upload = requireNetronomeUserAgent(t, target.upload)

			source := &fixtureServer{
				id: "1", name: "Paris", sponsor: "Source", distance: 1,
				head:     requireNetronomeUserAgent(t, tt.head),
				ping:     rejectLibraryUserAgents(redirect),
				download: requireNetronomeUserAgent(t, redirect),
				upload:   requireNetronomeUserAgent(t, redirect),
			}
			if tt.direct {
				source.ping, source.download, source.upload = target.ping, target.download, target.upload
			}
			withServiceFixture(t, fixtureConfig(), []*fixtureServer{source, target}, func(t *testing.T, fixture *serviceFixture) {
				result, err := fixture.service.RunTest(t.Context(), tt.options)
				require.NoError(t, err)
				stored := fixture.requireSingleSuccess(t, result)
				assert.Equal(t, "1", stored.ServerID)
				assert.InEpsilon(t, 8, stored.DownloadSpeed, 0.35)
				if tt.options.EnableUpload {
					assert.InEpsilon(t, 8, stored.UploadSpeed, 0.35)
				}
				if tt.resolved {
					assert.Positive(t, fixture.network.requestCount("2 head"))
					assert.Zero(t, fixture.network.requestCount("1 download"))
				}
			})
		})
	}
}

func TestOnlyMeasurementRequestsIdentifyNetronome(t *testing.T) {
	received := make(chan []string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		received <- r.Header.Values("User-Agent")
	}))
	t.Cleanup(server.Close)

	runner := NewSpeedtestNetRunner(fixtureConfig(), &memoryServerCatalogueStore{})
	measurement := runner.newAttempt(&st.Server{}, false).client
	var discovery *st.Speedtest
	runner.listServers = func(_ context.Context, client *st.Speedtest) (st.Servers, error) {
		discovery = client
		return nil, nil
	}
	_, err := runner.selectServer(t.Context(), &types.TestOptions{})
	require.Error(t, err)

	tests := []struct {
		name      string
		transport http.RoundTripper
		want      string
	}{
		{"measurement", measurement.http.Transport, netronomeUserAgent},
		{"discovery", discovery, st.DefaultUserAgent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &http.Client{Transport: tt.transport, Timeout: 5 * time.Second}
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
			require.NoError(t, err)
			response, err := client.Do(request)
			require.NoError(t, err)
			_, _ = io.Copy(io.Discard, response.Body)
			response.Body.Close()
			assert.Equal(t, []string{tt.want}, <-received)
		})
	}
}
