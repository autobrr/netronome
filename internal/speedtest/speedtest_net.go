// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	st "github.com/showwin/speedtest-go/speedtest"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"

	"github.com/autobrr/netronome/internal/config"
	"github.com/autobrr/netronome/internal/database"
	"github.com/autobrr/netronome/internal/types"
)

const (
	// serverCatalogueFetchTimeout bounds each upstream server discovery request.
	serverCatalogueFetchTimeout     = 30 * time.Second
	serverCatalogueStoreTimeout     = 30 * time.Second
	serverCatalogueCoordinatePrefix = "location:"
	sourceKeyLocal                  = "local"
	sourceKeyGlobal                 = "global"
	speedtestNetHost                = "www.speedtest.net"
	speedtestServerListURL          = "https://" + speedtestNetHost + "/api/js/servers"
	// serverListAttempts limits the requests for one server list when Speedtest.net returns 429.
	serverListAttempts = 4
	// nearestServerLimit is how many retained servers the local and coordinate
	// views show, nearest first. The global view shows every retained server.
	nearestServerLimit = 10

	serverDistanceTieKm = 5.0
)

// serverCatalogueStore owns durable Speedtest.net servers and discovery-source status.
type serverCatalogueStore interface {
	ListSpeedtestServers(ctx context.Context) ([]database.SpeedtestServer, error)
	GetSpeedtestServerSource(ctx context.Context, key string) (database.SpeedtestServerSource, bool, error)
	SaveSpeedtestServerCatalogue(
		ctx context.Context,
		servers []database.SpeedtestServer,
		source *database.SpeedtestServerSource,
	) error
}

// SpeedtestNetRunner executes Speedtest.net tests, coalesces discovery, and persistently retains servers.
type SpeedtestNetRunner struct {
	listServers        func(context.Context, *st.Speedtest) (st.Servers, error)
	configureTransport func(*http.Transport)
	config             config.SpeedTestConfig
	catalogueStore     serverCatalogueStore
	serverFetches      singleflight.Group
	lastObservation    atomic.Int64
	exclusions         serverExclusions
	fetchServers       serverFetcher
	globalLocations    map[string]ServerLocation
}

func init() {
	detachSpeedtestLibraryFromDefaultClient()
}

type serverFetcher func(context.Context, *ServerLocation) ([]ServerResponse, *ServerLocation, error)

// NewSpeedtestNetRunner creates a runner whose server catalogue is backed by store.
func NewSpeedtestNetRunner(cfg config.SpeedTestConfig, store serverCatalogueStore) *SpeedtestNetRunner {
	runner := &SpeedtestNetRunner{
		listServers:     fetchSpeedtestNetServers,
		config:          cfg,
		catalogueStore:  store,
		fetchServers:    fetchSpeedtestServers,
		globalLocations: make(map[string]ServerLocation, len(st.Locations)),
	}
	for name, location := range st.Locations {
		if location != nil {
			runner.globalLocations[name] = ServerLocation{Latitude: location.Lat, Longitude: location.Lon}
		}
	}
	return runner
}

// RunTest executes a Speedtest.net test against a requested server or the nearest server that responds.
// Requested IDs omitted from the public list are looked up directly before the test is rejected.
// If an automatically selected server fails, RunTest repeats the whole test once on a different server
// within the same deadline. It never replaces a requested server. The result holds only validated
// measurements from one server. The error names each server that failed.
// Automatic selection avoids a server for 24 hours after it failed a test in this process, unless every
// remaining server failed. A later test of that server with ping, download and upload ends this early.
func (r *SpeedtestNetRunner) RunTest(ctx context.Context, opts *types.TestOptions, progress *runProgress) (*Result, error) {
	ctx, cancel := context.WithTimeout(ctx, speedtestNetRunLimit)
	defer cancel()

	log.Debug().
		Bool("isScheduled", opts.IsScheduled).
		Str("server_ids", fmt.Sprintf("%v", opts.ServerIDs)).
		Msg("Starting speedtest.net test")

	candidates, err := r.discoverServers(ctx, opts)
	if err != nil {
		logSpeedtestNetFailure(err, opts)
		return nil, err
	}

	var failures speedtestNetErrors
	for len(failures) < speedtestNetAttemptLimit && len(candidates) > 0 {
		if len(failures) > 0 {
			progress.report(types.SpeedUpdate{})
			if stopped := runError(ctx, nil); stopped != nil {
				failures = append(failures, &speedtestNetError{Phase: phaseSelection, Reason: stopped})
				break
			}
		}
		server := selectNearestServer(r.exclusions.eligible(candidates))
		result, failure := r.testServer(ctx, server, opts, progress)
		if failure == nil {
			result.failedAttempts = failures
			return result, nil
		}
		logSpeedtestNetFailure(failure, opts)
		failures = append(failures, failure)
		if failure.endedRun() {
			break
		}
		candidates = slices.DeleteFunc(candidates, func(candidate *st.Server) bool { return candidate.ID == server.ID })
	}
	return nil, failures
}

func (r *SpeedtestNetRunner) testServer(
	ctx context.Context, server *st.Server, opts *types.TestOptions, progress *runProgress,
) (*Result, *speedtestNetError) {
	log.Info().
		Str("server_ids", fmt.Sprintf("%v", opts.ServerIDs)).
		Str("server_id", server.ID).
		Str("server_name", server.Name).
		Str("server_host", server.Host).
		Str("server_country", server.Country).
		Str("provider", server.Sponsor).
		Bool("enable_download", opts.EnableDownload).
		Bool("enable_upload", opts.EnableUpload).
		Msg("Starting speedtest.net test")

	startedAt := time.Now()
	measurement, failure := r.newAttempt(server, progress).run(ctx, opts)
	r.assessServer(server, startedAt, opts, failure)
	if failure != nil {
		return nil, failure
	}

	result := measurement.result()
	log.Info().
		Str("server", server.Name).
		Str("server_host", server.Host).
		Str("server_country", server.Country).
		Str("provider", server.Sponsor).
		Str("server_url", measurement.server.URL).
		Str("latency", result.Latency).
		Float64("download_mbps", result.DownloadSpeed).
		Float64("upload_mbps", result.UploadSpeed).
		Msg("Speedtest.net test complete")
	return result, nil
}

func (r *SpeedtestNetRunner) assessServer(
	server *st.Server, startedAt time.Time, opts *types.TestOptions, failure *speedtestNetError,
) {
	switch {
	case failure == nil && opts.EnableDownload && opts.EnableUpload:
		r.exclusions.recordFullSuccess(server.ID, startedAt)
	case failure != nil && !failure.endedRun():
		if r.exclusions.recordFailure(server.ID, startedAt) {
			log.Info().
				Str("server_id", server.ID).
				Str("server_name", server.Sponsor).
				Time("excluded_until", time.Now().Add(serverExclusionPeriod)).
				Msg("Automatic speed tests avoid this server after a failure")
		}
	}
}

func (r *SpeedtestNetRunner) discoverServers(run context.Context, opts *types.TestOptions) (st.Servers, error) {
	ctx, cancel := context.WithTimeout(run, discoveryTimeout)
	defer cancel()

	servers, err := r.candidateServers(ctx, opts)
	if stopped := runError(run, phaseError(ctx, discoveryTimeout, nil)); stopped != nil {
		return nil, &speedtestNetError{Phase: phaseDiscovery, Reason: stopped}
	}
	return servers, err
}

// candidateServers returns every listed server for an automatic selection, or else only the requested one.
func (r *SpeedtestNetRunner) candidateServers(ctx context.Context, opts *types.TestOptions) (st.Servers, error) {
	requestedID := ""
	if len(opts.ServerIDs) > 0 {
		requestedID = opts.ServerIDs[0]
	}
	client := newSpeedtestNetClient(st.DefaultUserAgent, r.config.Connections, r.configureTransport)
	defer client.transport.CloseIdleConnections()
	client.http.Transport = cancelRequestsWith(ctx, rejectFailedProbes(client.http.Transport))

	candidates, err := r.listServers(ctx, client.Speedtest)
	if err != nil {
		return nil, &speedtestNetError{ServerID: requestedID, Phase: phaseDiscovery, Reason: err}
	}
	if len(opts.ServerIDs) > 0 {
		requested := requestedServer(ctx, client.Speedtest, candidates, opts.ServerIDs)
		if requested == nil {
			return nil, &speedtestNetError{
				ServerID: requestedID,
				Phase:    phaseSelection,
				Reason:   failuref("requested server(s) %v not found in public list or by direct lookup", opts.ServerIDs),
			}
		}
		candidates = st.Servers{requested}
	}
	if len(candidates) == 0 {
		return nil, &speedtestNetError{Phase: phaseSelection, Reason: failuref("no speedtest servers available")}
	}
	r.fillFromRetainedServers(ctx, candidates)
	return candidates, nil
}

func rejectFailedProbes(next http.RoundTripper) http.RoundTripper {
	probes := &measurementTransport{next: next}
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == speedtestNetHost {
			return next.RoundTrip(req)
		}
		return probes.RoundTrip(req)
	})
}

func requestedServer(ctx context.Context, client *st.Speedtest, listed st.Servers, ids []string) *st.Server {
	for _, server := range listed {
		if slices.Contains(ids, server.ID) {
			return server
		}
	}
	for _, id := range ids {
		server, err := client.FetchServerByIDContext(ctx, id)
		if err == nil && server != nil {
			log.Info().
				Str("server_id", id).
				Str("server_name", server.Name).
				Msg("Server not in public list, fetched directly by ID")
			return server
		}
		log.Debug().Err(err).Str("server_id", id).Msg("Failed to fetch server by ID")
	}
	return nil
}

func fetchSpeedtestNetServers(ctx context.Context, client *st.Speedtest) (st.Servers, error) {
	return client.FetchServerListContext(ctx)
}

func selectNearestServer(candidates st.Servers) *st.Server {
	servers := candidates.Filter(func(server *st.Server) bool { return server.Latency > 0 })
	if len(servers) == 0 {
		servers = slices.Clone(candidates)
	}
	if len(servers) == 0 {
		return nil
	}
	slices.SortStableFunc(servers, func(a, b *st.Server) int {
		return cmp.Compare(a.Distance, b.Distance)
	})
	best := servers[0]
	for _, server := range servers[1:] {
		if server.Distance > servers[0].Distance+serverDistanceTieKm {
			break
		}
		if server.Latency > 0 && server.Latency < best.Latency {
			best = server
		}
	}
	return best
}

// resolveServerURL replaces the server URL with the target of its redirects.
// Some servers redirect the HTTP URL to HTTPS. The library does not resolve
// the redirect for ping and download requests, so each one follows it again
// (showwin/speedtest-go#285). If the request fails twice, the
// URL does not change.
func resolveServerURL(ctx context.Context, client *http.Client, server *st.Server) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodHead, server.URL, nil)
	if err != nil {
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		resp, err = client.Do(req)
	}
	if err != nil {
		log.Debug().Err(err).Str("url", server.URL).Msg("Failed to resolve speedtest server URL")
		return
	}
	resp.Body.Close()

	if resolved := resp.Request.URL.String(); resolved != server.URL {
		log.Debug().Str("from", server.URL).Str("to", resolved).Msg("Resolved speedtest server URL")
		server.URL = resolved
	}
}

// GetServersWithOptions returns the durable Speedtest.net catalogue. An empty catalogue fetches
// from the selected source, while Refresh always fetches and persists before returning the update.
// Concurrent fetches for one local or coordinate source share work while each waiter observes its
// own context.
func (r *SpeedtestNetRunner) GetServersWithOptions(ctx context.Context, options ServerListOptions) ([]ServerResponse, error) {
	if options.Global && options.Location != nil {
		return nil, errors.New("global and coordinate server searches are mutually exclusive")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := serverCatalogueSourceKey(options)
	if !options.Refresh {
		stored, err := r.catalogueSourceStored(ctx, key)
		if err != nil {
			return nil, err
		}
		if stored {
			return r.loadRetainedServers(ctx, options.Location, viewLimit(options))
		}
	}
	if options.Global {
		return r.getGlobalServers(ctx)
	}
	return r.getServersForLocation(ctx, key, options.Location)
}

// viewLimit returns how many retained servers a source shows. Zero means all.
func viewLimit(options ServerListOptions) int {
	if options.Global {
		return 0
	}
	return nearestServerLimit
}

// GetServerCatalogueStatus returns durable fetch metadata without contacting Speedtest.net.
func (r *SpeedtestNetRunner) GetServerCatalogueStatus(ctx context.Context, options ServerListOptions) (ServerCatalogueStatus, error) {
	if options.Global && options.Location != nil {
		return ServerCatalogueStatus{}, errors.New("global and coordinate server searches are mutually exclusive")
	}
	if err := ctx.Err(); err != nil {
		return ServerCatalogueStatus{}, err
	}
	source, stored, err := r.catalogueStore.GetSpeedtestServerSource(ctx, serverCatalogueSourceKey(options))
	if err != nil {
		return ServerCatalogueStatus{}, fmt.Errorf("read speedtest server source status: %w", err)
	}
	if !stored {
		return ServerCatalogueStatus{}, nil
	}
	status := ServerCatalogueStatus{Stored: true, UpdatedAt: new(source.UpdatedAt)}
	if options.Global {
		status.FailedRegions = source.FailedRegions
		status.TotalRegions = source.TotalRegions
	}
	return status, nil
}

// serverCatalogueSourceKey returns the durable identity for one discovery origin.
func serverCatalogueSourceKey(options ServerListOptions) string {
	if options.Global {
		return sourceKeyGlobal
	}
	if options.Location != nil {
		return serverCatalogueCoordinatePrefix + strconv.FormatFloat(options.Location.Latitude, 'f', -1, 64) + "," +
			strconv.FormatFloat(options.Location.Longitude, 'f', -1, 64)
	}
	return sourceKeyLocal
}

// getServersForLocation fetches one local or coordinate source, coalescing concurrent fetches by key.
func (r *SpeedtestNetRunner) getServersForLocation(ctx context.Context, key string, location *ServerLocation) ([]ServerResponse, error) {
	result := r.serverFetches.DoChan(key, func() (any, error) {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serverCatalogueFetchTimeout)
		defer cancel()
		servers, userLocation, err := r.fetchServers(fetchCtx, location)
		if err != nil {
			return nil, err
		}
		persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), serverCatalogueStoreTimeout)
		defer persistCancel()
		err = r.updateServerCatalogue(persistCtx, servers, userLocation, key, r.nextCatalogueObservation(), 0, 0)
		if err != nil {
			return nil, err
		}
		retained, err := r.loadRetainedServers(persistCtx, location, nearestServerLimit)
		if err != nil {
			return nil, err
		}

		log.Debug().
			Str("source_key", key).
			Int("server_count", len(retained)).
			Msg("Retrieved and retained speedtest servers")
		return retained, nil
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case fetched := <-result:
		if fetched.Err != nil {
			return nil, fetched.Err
		}
		return slices.Clone(fetched.Val.([]ServerResponse)), nil
	}
}

// getGlobalServers fetches every regional source once for all concurrent callers.
// The fetch is detached from ctx, so a caller that leaves, for example behind a
// proxy timeout, does not stop it. A later read then finds the stored result.
func (r *SpeedtestNetRunner) getGlobalServers(ctx context.Context) ([]ServerResponse, error) {
	result := r.serverFetches.DoChan(sourceKeyGlobal, func() (any, error) {
		return r.fetchGlobalServers(context.WithoutCancel(ctx))
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case fetched := <-result:
		servers, _ := fetched.Val.([]ServerResponse)
		return slices.Clone(servers), fetched.Err
	}
}

// fetchGlobalServers retains successful regional results and reports any failed regions to the caller.
func (r *SpeedtestNetRunner) fetchGlobalServers(ctx context.Context) ([]ServerResponse, error) {
	_, localErr := r.getServersForLocation(ctx, sourceKeyLocal, nil)
	userLocation, ok, err := r.loadUserLocation(ctx)
	if err != nil {
		return nil, err
	}
	if !ok {
		if localErr != nil {
			return nil, fmt.Errorf("fetch local speedtest servers: %w", localErr)
		}
		return nil, errors.New("speedtest user location is unavailable")
	}

	locationNames := slices.Sorted(maps.Keys(r.globalLocations))
	failures := make([]error, 0, len(locationNames)+1)
	if localErr != nil {
		failures = append(failures, fmt.Errorf("fetch local speedtest servers: %w", localErr))
	}
	var discovered []ServerResponse
	successfulLocations := 0
	observedAt := r.nextCatalogueObservation()
	var resultMu sync.Mutex
	var regions errgroup.Group
	regions.SetLimit(4)

	for _, name := range locationNames {
		coordinates := r.globalLocations[name]
		regions.Go(func() error {
			fetchCtx, cancel := context.WithTimeout(ctx, serverCatalogueFetchTimeout)
			servers, _, fetchErr := r.fetchServers(fetchCtx, &coordinates)
			cancel()
			resultMu.Lock()
			defer resultMu.Unlock()
			if fetchErr != nil {
				failures = append(failures, fmt.Errorf("fetch servers near %s: %w", name, fetchErr))
				return nil
			}
			discovered = append(discovered, servers...)
			successfulLocations++
			return nil
		})
	}
	_ = regions.Wait() // Each region records its own failure.

	if successfulLocations == 0 {
		if err := errors.Join(failures...); err != nil {
			return nil, fmt.Errorf("fetch global speedtest servers: %w", err)
		}
		return nil, errors.New("no global speedtest locations configured")
	}
	// A partial result still marks the source as fetched. Otherwise every
	// later read would fetch the world again until all regions succeed.
	persistCtx, cancel := context.WithTimeout(ctx, serverCatalogueStoreTimeout)
	err = r.updateServerCatalogue(persistCtx, discovered, nil, sourceKeyGlobal, observedAt, len(locationNames)-successfulLocations, len(locationNames))
	cancel()
	if err != nil {
		return nil, err
	}

	retained, err := r.loadRetainedServers(ctx, &userLocation, 0)
	if err != nil {
		return nil, err
	}
	if len(failures) > 0 {
		partialErr := &PartialServerCatalogueError{
			successfulLocations: successfulLocations,
			totalLocations:      len(locationNames),
			failures:            failures,
		}
		log.Warn().Err(partialErr).Msg("Some global speedtest locations could not be fetched")
		return retained, partialErr
	}

	log.Info().
		Int("server_count", len(retained)).
		Int("locations", len(locationNames)).
		Msg("Retrieved global speedtest servers")
	return retained, nil
}

// fetchSpeedtestServers discovers nearby servers and returns the detected origin for local requests.
func fetchSpeedtestServers(ctx context.Context, location *ServerLocation) ([]ServerResponse, *ServerLocation, error) {
	client := newSpeedtestNetClient(st.DefaultUserAgent, 0, nil)
	defer client.transport.CloseIdleConnections()
	var userLocation *ServerLocation
	if location == nil {
		user, err := client.FetchUserInfoContext(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("fetch speedtest user info: %w", err)
		}
		latitude, latErr := strconv.ParseFloat(user.Lat, 64)
		longitude, lonErr := strconv.ParseFloat(user.Lon, 64)
		if latErr != nil || lonErr != nil {
			return nil, nil, fmt.Errorf("parse speedtest user location: %w", errors.Join(latErr, lonErr))
		}
		userLocation = &ServerLocation{Latitude: latitude, Longitude: longitude}
	}

	serverList, err := fetchSpeedtestServerList(ctx, speedtestServerListURL, location)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch speedtest servers: %w", err)
	}
	servers := serverResponses(serverList)
	if len(servers) == 0 {
		return nil, nil, errors.New("no speedtest servers found")
	}
	return servers, userLocation, nil
}

// fetchSpeedtestServerList retrieves discovery metadata without probing every returned server.
func fetchSpeedtestServerList(ctx context.Context, endpoint string, location *ServerLocation) (st.Servers, error) {
	serverURL, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("parse speedtest server URL: %w", err)
	}
	if location != nil {
		query := serverURL.Query()
		query.Set("lat", strconv.FormatFloat(location.Latitude, 'f', -1, 64))
		query.Set("lon", strconv.FormatFloat(location.Longitude, 'f', -1, 64))
		serverURL.RawQuery = query.Encode()
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, serverURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("create speedtest server request: %w", err)
	}
	request.Header.Set("User-Agent", st.DefaultUserAgent)

	// Speedtest.net returns 429 when a global fetch follows another one too soon.
	// The request waits as Retry-After says, or 1, 2, then 4 seconds.
	var response *http.Response
	for attempt := range serverListAttempts {
		response, err = http.DefaultClient.Do(request)
		if err != nil {
			return nil, fmt.Errorf("request speedtest servers: %w", err)
		}
		if response.StatusCode != http.StatusTooManyRequests || attempt == serverListAttempts-1 {
			break
		}
		response.Body.Close()
		wait := time.Second << attempt
		if seconds, err := strconv.Atoi(response.Header.Get("Retry-After")); err == nil {
			wait = time.Duration(seconds) * time.Second
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("request speedtest servers: status %s: %w", response.Status, ctx.Err())
		case <-time.After(wait):
		}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("request speedtest servers: status %s", response.Status)
	}

	var servers st.Servers
	if err := json.NewDecoder(response.Body).Decode(&servers); err != nil {
		return nil, fmt.Errorf("decode speedtest servers: %w", err)
	}
	return servers, nil
}

// serverResponses converts upstream discovery metadata into selectable servers.
func serverResponses(serverList st.Servers) []ServerResponse {
	response := make([]ServerResponse, 0, len(serverList))
	for _, server := range serverList {
		lat, _ := strconv.ParseFloat(server.Lat, 64)
		lon, _ := strconv.ParseFloat(server.Lon, 64)
		response = append(response, ServerResponse{
			ID:      server.ID,
			Name:    server.Name,
			Host:    server.Host,
			Country: server.Country,
			Sponsor: server.Sponsor,
			URL:     server.URL,
			Lat:     lat,
			Lon:     lon,
		})
	}
	return response
}

// sortServersFromOrigin recalculates distance and orders servers nearest-first.
func sortServersFromOrigin(origin ServerLocation, servers []ServerResponse) []ServerResponse {
	for i := range servers {
		servers[i].Distance = haversineDistance(origin.Latitude, origin.Longitude, servers[i].Lat, servers[i].Lon)
	}

	slices.SortFunc(servers, func(a, b ServerResponse) int {
		return cmp.Compare(a.Distance, b.Distance)
	})
	return servers
}

// haversineDistance returns the great-circle distance in kilometres between two coordinates.
func haversineDistance(lat1, lon1, lat2, lon2 float64) float64 {
	const earthRadiusKM = 6371
	lat1Rad := lat1 * math.Pi / 180
	lat2Rad := lat2 * math.Pi / 180
	deltaLat := (lat2 - lat1) * math.Pi / 180
	deltaLon := (lon2 - lon1) * math.Pi / 180

	a := math.Sin(deltaLat/2)*math.Sin(deltaLat/2) +
		math.Cos(lat1Rad)*math.Cos(lat2Rad)*math.Sin(deltaLon/2)*math.Sin(deltaLon/2)
	return earthRadiusKM * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// catalogueSourceStored reports whether a source has completed a fetch at any time.
func (r *SpeedtestNetRunner) catalogueSourceStored(ctx context.Context, key string) (bool, error) {
	_, ok, err := r.catalogueStore.GetSpeedtestServerSource(ctx, key)
	if err != nil {
		return false, fmt.Errorf("read speedtest server source %q: %w", key, err)
	}
	return ok, nil
}

// nextCatalogueObservation returns a process-local monotonic UTC timestamp for refresh ordering.
func (r *SpeedtestNetRunner) nextCatalogueObservation() time.Time {
	now := time.Now().UTC().UnixNano()
	for {
		previous := r.lastObservation.Load()
		if now <= previous {
			now = previous + 1
		}
		if r.lastObservation.CompareAndSwap(previous, now) {
			return time.Unix(0, now).UTC()
		}
	}
}

// updateServerCatalogue atomically retains an observed batch and marks its source as fetched.
// failedRegions and totalRegions record how many global regions the fetch missed and asked for.
func (r *SpeedtestNetRunner) updateServerCatalogue(
	ctx context.Context,
	servers []ServerResponse,
	detectedLocation *ServerLocation,
	sourceKey string,
	observedAt time.Time,
	failedRegions int,
	totalRegions int,
) error {
	storedServers := make([]database.SpeedtestServer, 0, len(servers))
	for _, server := range servers {
		storedServers = append(storedServers, database.SpeedtestServer{
			ID:         server.ID,
			Name:       server.Name,
			Host:       server.Host,
			Country:    server.Country,
			Sponsor:    server.Sponsor,
			URL:        server.URL,
			Latitude:   server.Lat,
			Longitude:  server.Lon,
			ObservedAt: observedAt,
		})
	}

	source := &database.SpeedtestServerSource{Key: sourceKey, UpdatedAt: observedAt, FailedRegions: failedRegions, TotalRegions: totalRegions}
	if detectedLocation != nil {
		source.Latitude = new(detectedLocation.Latitude)
		source.Longitude = new(detectedLocation.Longitude)
	}
	if err := r.catalogueStore.SaveSpeedtestServerCatalogue(ctx, storedServers, source); err != nil {
		return fmt.Errorf("write retained speedtest servers: %w", err)
	}
	return nil
}

// loadRetainedServers returns the retained servers sorted from origin. A limit
// above zero keeps only the nearest servers when an origin is known.
func (r *SpeedtestNetRunner) loadRetainedServers(ctx context.Context, origin *ServerLocation, limit int) ([]ServerResponse, error) {
	storedServers, err := r.catalogueStore.ListSpeedtestServers(ctx)
	if err != nil {
		return nil, fmt.Errorf("read retained speedtest servers: %w", err)
	}
	servers := make([]ServerResponse, 0, len(storedServers))
	for _, server := range storedServers {
		servers = append(servers, ServerResponse{
			ID:      server.ID,
			Name:    server.Name,
			Host:    server.Host,
			Country: server.Country,
			Sponsor: server.Sponsor,
			URL:     server.URL,
			Lat:     server.Latitude,
			Lon:     server.Longitude,
		})
	}
	if origin == nil {
		location, ok, err := r.loadUserLocation(ctx)
		if err != nil {
			return nil, err
		}
		if ok {
			origin = &location
		}
	}

	if origin != nil {
		servers = sortServersFromOrigin(*origin, servers)
		if limit > 0 {
			servers = servers[:min(limit, len(servers))]
		}
		return servers, nil
	}
	slices.SortFunc(servers, func(a, b ServerResponse) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return servers, nil
}

// fillFromRetainedServers adds missing identity details. The by-ID lookup at Speedtest.net returns no host.
func (r *SpeedtestNetRunner) fillFromRetainedServers(ctx context.Context, servers st.Servers) {
	retained, err := r.catalogueStore.ListSpeedtestServers(ctx)
	if err != nil {
		log.Debug().Err(err).Msg("Could not read retained speedtest servers")
		return
	}
	for _, server := range servers {
		// ponytail: linear scan over the retained pool, a store lookup if it grows past a few thousand rows
		i := slices.IndexFunc(retained, func(stored database.SpeedtestServer) bool { return stored.ID == server.ID })
		if i < 0 {
			continue
		}
		server.Host = cmp.Or(server.Host, retained[i].Host)
		server.Name = cmp.Or(server.Name, retained[i].Name)
		server.Country = cmp.Or(server.Country, retained[i].Country)
	}
}

// loadUserLocation returns the last durably detected local origin.
func (r *SpeedtestNetRunner) loadUserLocation(ctx context.Context) (ServerLocation, bool, error) {
	source, ok, err := r.catalogueStore.GetSpeedtestServerSource(ctx, sourceKeyLocal)
	if err != nil {
		return ServerLocation{}, false, fmt.Errorf("read local speedtest server source: %w", err)
	}
	if !ok || source.Latitude == nil || source.Longitude == nil {
		return ServerLocation{}, false, nil
	}
	return ServerLocation{Latitude: *source.Latitude, Longitude: *source.Longitude}, true, nil
}
