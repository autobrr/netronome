// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	st "github.com/showwin/speedtest-go/speedtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/autobrr/netronome/internal/types"
)

const netronomeUserAgent = "Mozilla/5.0 (compatible; Netronome; +https://netrono.me)"

type rejectingServers struct {
	t         *testing.T
	measuring atomic.Bool
}

func (s *rejectingServers) head(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.measuring.Store(true)
		s.serve(next)(w, r)
	}
}

func (s *rejectingServers) serve(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		want := st.DefaultUserAgent
		if s.measuring.Load() {
			want = netronomeUserAgent
		}
		assert.Equal(s.t, []string{want}, r.Header.Values("User-Agent"), "%s %s", r.Method, r.URL)
		if r.UserAgent() != netronomeUserAgent {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		next(w, r)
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
	const measured, redirected = "1", "2"
	ok := status(http.StatusOK, "ok")
	tests := []struct {
		name         string
		head         http.HandlerFunc
		downloadOnly bool
		transfers    string
		redirected   bool
	}{
		{name: "direct", head: ok, transfers: measured},
		{name: "HEAD is not found", head: status(http.StatusNotFound, ""), transfers: measured},
		{name: "redirect resolved before the test", head: redirect, transfers: redirected, redirected: true},
		{name: "redirect resolved by the second request", head: dropFirstThenRedirect, transfers: redirected, redirected: true},
		{name: "each request follows the redirect", head: ok, downloadOnly: true, transfers: redirected, redirected: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			servers := &rejectingServers{t: t}
			target := healthyServer(redirected, "Target", 100, 8)
			target.head = servers.head(ok)
			target.ping = servers.serve(ok)
			target.download = servers.serve(target.download)
			target.upload = servers.serve(target.upload)

			source := &fixtureServer{
				id: measured, name: "Paris", sponsor: "Source", distance: 1,
				head: servers.head(tt.head), ping: target.ping, download: target.download, upload: target.upload,
			}
			if tt.redirected {
				source.ping, source.download, source.upload = servers.serve(redirect), servers.serve(redirect), servers.serve(redirect)
			}
			options := &types.TestOptions{EnableDownload: true, EnableUpload: !tt.downloadOnly, ServerIDs: []string{measured}}
			withServiceFixture(t, fixtureConfig(), []*fixtureServer{source, target}, func(t *testing.T, fixture *serviceFixture) {
				result, err := fixture.service.RunTest(t.Context(), options)
				require.NoError(t, err)
				stored := fixture.requireSingleSuccess(t, result)
				assert.Equal(t, measured, stored.ServerID)
				assert.InEpsilon(t, 8, stored.DownloadSpeed, 0.35)
				assert.Positive(t, fixture.network.requestCount(tt.transfers+" download"))
				if options.EnableUpload {
					assert.InEpsilon(t, 8, stored.UploadSpeed, 0.35)
					assert.Positive(t, fixture.network.requestCount(tt.transfers+" upload"))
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
	measurement := runner.newAttempt(&st.Server{}, silentProgress()).client
	var discovery *st.Speedtest
	runner.listServers = func(_ context.Context, client *st.Speedtest) (st.Servers, error) {
		discovery = client
		return nil, nil
	}
	_, err := runner.candidateServers(t.Context(), &types.TestOptions{})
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
