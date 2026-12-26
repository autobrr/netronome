// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	st "github.com/showwin/speedtest-go/speedtest"

	"github.com/autobrr/netronome/internal/types"
)

const (
	minUploadChunk       = 4 << 10
	libraryUploadChunk   = 999_490
	uploadChunkGrowth    = 4
	uploadProbes         = 4
	uploadGrowthLimit    = time.Second
	uploadRoundTarget    = 3 * time.Second
	defaultUploadWorkers = 8
	maxRedirects         = 10

	pingTimeout           = serverCatalogueFetchTimeout
	expiredRequestBackoff = 10 * time.Millisecond
)

type speedtestNetPhase string

const (
	phaseDiscovery speedtestNetPhase = "server discovery"
	phaseSelection speedtestNetPhase = "server selection"
	phasePing      speedtestNetPhase = "ping"
	phaseDownload  speedtestNetPhase = "download"
	phaseUpload    speedtestNetPhase = "upload"
	phaseStorage   speedtestNetPhase = "storage"
)

type speedtestNetError struct {
	ServerID   string
	ServerName string
	ServerHost string
	Phase      speedtestNetPhase
	Reason     error
}

func (e *speedtestNetError) Error() string {
	if server := e.server(); server != "" {
		return fmt.Sprintf("%s failed on server %s: %v", e.Phase, server, e.Reason)
	}
	return fmt.Sprintf("%s failed: %v", e.Phase, e.Reason)
}

func (e *speedtestNetError) Unwrap() error {
	return e.Reason
}

func (e *speedtestNetError) server() string {
	if e.ServerName == "" || e.ServerID == "" {
		return e.ServerName + e.ServerID
	}
	return fmt.Sprintf("%s (%s)", e.ServerName, e.ServerID)
}

type rawPing struct {
	latency     time.Duration
	jitter      time.Duration
	err         error
	lastFailure error
}

type rawTransfer struct {
	bytes       int64
	rate        st.ByteRate
	err         error
	lastFailure error
}

type validPing struct {
	latency time.Duration
	jitter  time.Duration
}

type validTransfer struct {
	mbps float64
}

type speedtestNetMeasurement struct {
	startedAt time.Time
	server    *st.Server
	ping      validPing
	download  validTransfer
	upload    validTransfer
}

func (p rawPing) validate() (validPing, error) {
	if p.err != nil {
		return validPing{}, p.err
	}
	if p.latency <= 0 {
		return validPing{}, withLastFailure(errors.New("no successful ping response"), p.lastFailure)
	}
	return validPing{latency: p.latency, jitter: p.jitter}, nil
}

func (t rawTransfer) validate() (validTransfer, error) {
	if t.err != nil {
		return validTransfer{}, t.err
	}
	if t.bytes <= 0 {
		return validTransfer{}, withLastFailure(errors.New("no data was transferred"), t.lastFailure)
	}
	mbps := t.rate.Mbps()
	if mbps <= 0 || math.IsNaN(mbps) || math.IsInf(mbps, 0) {
		return validTransfer{}, withLastFailure(fmt.Errorf("invalid rate of %f Mbps", mbps), t.lastFailure)
	}
	return validTransfer{mbps: mbps}, nil
}

func withLastFailure(err, lastFailure error) error {
	if lastFailure == nil {
		return err
	}
	return fmt.Errorf("%w: %w", err, lastFailure)
}

func (m speedtestNetMeasurement) result() *Result {
	return &Result{
		Timestamp:     m.startedAt,
		Server:        m.server.Sponsor,
		ServerID:      m.server.ID,
		ServerHost:    m.server.Host,
		ServerCity:    m.server.Name,
		Latency:       m.ping.latency.String(),
		Jitter:        m.ping.jitter.Seconds() * 1000,
		DownloadSpeed: m.download.mbps,
		UploadSpeed:   m.upload.mbps,
	}
}

type speedtestNetAttempt struct {
	server          *st.Server
	client          *speedtestNetClient
	responses       *measurementTransport
	transferTimeout time.Duration
	connections     int
	progress        func(types.SpeedUpdate)
}

func (r *SpeedtestNetRunner) newAttempt(selected *st.Server, isScheduled bool) *speedtestNetAttempt {
	client := newSpeedtestNetClient(r.config.Connections, r.configureTransport)
	responses := &measurementTransport{next: client.http.Transport}
	client.http.Transport = responses
	client.http.CheckRedirect = checkMeasurementRedirect

	server := *selected
	server.Context = client.Speedtest
	server.Latency = 0
	server.Jitter = 0

	return &speedtestNetAttempt{
		server:          &server,
		client:          client,
		responses:       responses,
		transferTimeout: time.Duration(r.config.Timeout) * time.Second,
		connections:     r.config.Connections,
		progress: func(update types.SpeedUpdate) {
			if r.progressCallback == nil {
				return
			}
			update.ServerName = server.Sponsor
			update.IsScheduled = isScheduled
			update.TestType = "speedtest"
			r.progressCallback(update)
		},
	}
}

func (a *speedtestNetAttempt) run(ctx context.Context, opts *types.TestOptions) (speedtestNetMeasurement, error) {
	defer a.client.transport.CloseIdleConnections()

	var err error
	measurement := speedtestNetMeasurement{startedAt: time.Now(), server: a.server}
	resolveServerURL(ctx, a.client.http, a.server)

	if measurement.ping, err = a.ping(ctx).validate(); err != nil {
		return speedtestNetMeasurement{}, a.fail(phasePing, err)
	}
	a.progress(types.SpeedUpdate{Type: "ping", Latency: measurement.ping.latency.String(), Progress: 100})

	if opts.EnableDownload {
		if measurement.download, err = a.download(ctx).validate(); err != nil {
			return speedtestNetMeasurement{}, a.fail(phaseDownload, err)
		}
		a.progress(types.SpeedUpdate{Type: "download", Speed: measurement.download.mbps, Progress: 100})
	}

	if opts.EnableUpload {
		if measurement.upload, err = a.upload(ctx).validate(); err != nil {
			return speedtestNetMeasurement{}, a.fail(phaseUpload, err)
		}
		a.progress(types.SpeedUpdate{Type: "upload", Speed: measurement.upload.mbps, Progress: 100})
	}
	return measurement, nil
}

func (a *speedtestNetAttempt) fail(phase speedtestNetPhase, reason error) error {
	return &speedtestNetError{
		ServerID:   a.server.ID,
		ServerName: a.server.Sponsor,
		ServerHost: a.server.Host,
		Phase:      phase,
		Reason:     reason,
	}
}

func phaseContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

func phaseError(ctx context.Context, timeout time.Duration, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("timed out after %s", timeout)
	}
	return err
}

func (a *speedtestNetAttempt) ping(ctx context.Context) rawPing {
	ctx, cancel := phaseContext(ctx, pingTimeout)
	defer cancel()

	err := a.server.PingTestContext(ctx, func(latency time.Duration) {
		a.progress(types.SpeedUpdate{Type: "ping", Latency: latency.String(), Progress: 100})
	})
	if errors.Is(err, st.ErrConnectTimeout) {
		err = nil
	}
	return rawPing{
		latency:     a.server.Latency,
		jitter:      a.server.Jitter,
		err:         phaseError(ctx, pingTimeout, err),
		lastFailure: a.responses.takeFailure(),
	}
}

func (a *speedtestNetAttempt) download(ctx context.Context) rawTransfer {
	ctx, cancel := phaseContext(ctx, a.transferTimeout)
	defer cancel()

	a.client.SetCallbackDownload(a.transferProgress("download"))
	err := a.server.DownloadTestContext(ctx)
	return rawTransfer{
		bytes:       a.client.GetTotalDownload(),
		rate:        a.server.DLSpeed,
		err:         phaseError(ctx, a.transferTimeout, err),
		lastFailure: a.responses.takeFailure(),
	}
}

func (a *speedtestNetAttempt) upload(ctx context.Context) rawTransfer {
	ctx, cancel := phaseContext(ctx, a.transferTimeout)
	defer cancel()

	resolveServerURL(ctx, a.client.http, a.server)
	var chunk atomic.Int64
	chunk.Store(a.probeUploadChunk(ctx))

	a.client.SetCallbackUpload(a.transferProgress("upload"))
	captureCtx, stopCapture := context.WithCancel(ctx)
	defer stopCapture()
	a.client.RegisterUploadHandler(func() {
		size := chunk.Load()
		started := time.Now()
		if err := a.sendUpload(captureCtx, size); err != nil {
			return
		}
		a.client.AddTotalUpload(size)
		if time.Since(started) < uploadGrowthLimit {
			chunk.CompareAndSwap(size, min(size*uploadChunkGrowth, libraryUploadChunk))
		}
	}).Start(stopCapture, 0)

	return rawTransfer{
		bytes:       a.client.GetTotalUpload(),
		rate:        st.ByteRate(a.client.GetEWMAUploadRate()),
		err:         phaseError(ctx, a.transferTimeout, nil),
		lastFailure: a.responses.takeFailure(),
	}
}

func (a *speedtestNetAttempt) probeUploadChunk(ctx context.Context) int64 {
	var bytesPerSecond float64
	size := int64(minUploadChunk)
	for range uploadProbes {
		started := time.Now()
		if err := a.sendUpload(ctx, size); err != nil {
			break
		}
		elapsed := max(time.Since(started), time.Millisecond)
		bytesPerSecond = float64(size) / elapsed.Seconds()
		if elapsed >= uploadGrowthLimit {
			break
		}
		size *= uploadChunkGrowth
	}
	if bytesPerSecond == 0 {
		return libraryUploadChunk
	}

	workers := a.connections
	if workers < 1 {
		workers = min(runtime.NumCPU(), defaultUploadWorkers)
	}
	perWorker := int64(bytesPerSecond * uploadRoundTarget.Seconds() / float64(workers))
	return min(max(perWorker, minUploadChunk), libraryUploadChunk)
}

func (a *speedtestNetAttempt) sendUpload(ctx context.Context, size int64) (err error) {
	defer func() { a.responses.recordFailure(ctx, err) }()

	body := a.client.NewChunk().UploadHandler(size)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.server.URL, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := a.client.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return err
	}
	if !isSuccess(resp) {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	return nil
}

func (a *speedtestNetAttempt) transferProgress(phase string) func(st.ByteRate) {
	var startedAt, reportedAt time.Time
	return func(speed st.ByteRate) {
		now := time.Now()
		if startedAt.IsZero() {
			startedAt = now
			return
		}
		if now.Sub(reportedAt) < time.Second {
			return
		}
		reportedAt = now
		a.progress(types.SpeedUpdate{
			Type:     phase,
			Speed:    speed.Mbps(),
			Progress: math.Min(100, now.Sub(startedAt).Seconds()/10*100),
		})
	}
}

type requestFailure struct {
	err error
}

type measurementTransport struct {
	next    http.RoundTripper
	failure atomic.Pointer[requestFailure]
}

func (t *measurementTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		time.Sleep(expiredRequestBackoff)
		return nil, err
	}
	resp, err := t.next.RoundTrip(req)
	if err == nil && req.Method != http.MethodHead && !isSuccess(resp) && !isFollowedRedirect(resp) {
		_ = resp.Body.Close()
		resp, err = nil, fmt.Errorf("HTTP %s", resp.Status)
	}
	t.recordFailure(req.Context(), err)
	return resp, err
}

func (t *measurementTransport) recordFailure(ctx context.Context, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	if requestErr, ok := errors.AsType[*url.Error](err); ok {
		err = requestErr.Err
	}
	t.failure.Store(&requestFailure{err: err})
}

func (t *measurementTransport) takeFailure() error {
	if failure := t.failure.Swap(nil); failure != nil {
		return failure.err
	}
	return nil
}

func isSuccess(resp *http.Response) bool {
	return resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices
}

func isFollowedRedirect(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return resp.Header.Get("Location") != ""
	default:
		return false
	}
}

func checkMeasurementRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if via[0].Method == http.MethodPost && req.Method != http.MethodPost {
		return fmt.Errorf("server redirected the upload to a %s request", req.Method)
	}
	return nil
}

type speedtestNetClient struct {
	*st.Speedtest

	http      *http.Client
	transport *http.Transport
}

func newSpeedtestNetClient(connections int, configureTransport func(*http.Transport)) *speedtestNetClient {
	httpClient := &http.Client{}
	userConfig := &st.UserConfig{UserAgent: st.DefaultUserAgent, MaxConnections: connections}
	library := &st.Speedtest{Manager: st.NewDataManager()}
	st.WithDoer(httpClient)(library)
	st.WithUserConfig(userConfig)(library)
	if configureTransport != nil {
		configureTransport(userConfig.T)
	}
	return &speedtestNetClient{Speedtest: library, http: httpClient, transport: userConfig.T}
}

func detachSpeedtestLibraryFromDefaultClient() {
	if _, ok := http.DefaultClient.Transport.(*st.Speedtest); ok {
		http.DefaultClient.Transport = nil
	}
}

func logSpeedtestNetFailure(err error, opts *types.TestOptions) {
	event := log.Error().Err(err).Bool("is_scheduled", opts.IsScheduled)
	if failure, ok := errors.AsType[*speedtestNetError](err); ok {
		event = event.
			Str("server_id", failure.ServerID).
			Str("server_name", failure.ServerName).
			Str("server_host", failure.ServerHost).
			Str("phase", string(failure.Phase)).
			AnErr("reason", failure.Reason)
	}
	event.Msg("Speedtest.net test failed")
}
