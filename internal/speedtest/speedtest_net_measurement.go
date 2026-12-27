// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	st "github.com/showwin/speedtest-go/speedtest"

	"github.com/autobrr/netronome/internal/types"
)

const (
	minUploadChunk       = 4 << 10
	parallelUploadProbe  = 14_000 // Fits with its headers in the initial TCP window of 10 segments.
	libraryUploadChunk   = 999_490
	uploadChunkGrowth    = 4
	uploadProbes         = 4
	uploadProbeTarget    = 3500 * time.Millisecond
	uploadProbeLimit     = 8 * time.Second
	uploadProbeWindow    = 2 * time.Second
	slowProbeDelay       = 500 * time.Millisecond
	largeProbeDelay      = 2 * time.Second
	minTransferDivisor   = 16
	uploadGrowthLimit    = time.Second
	steepGrowthLimit     = uploadGrowthLimit / uploadChunkGrowth
	steepGrowthWorkers   = 2
	uploadRoundTarget    = 3 * time.Second
	uploadRoundLimit     = 8 * time.Second
	defaultUploadWorkers = 8
	maxRedirects         = 10

	measurementUserAgent = "Mozilla/5.0 (compatible; Netronome; +https://netrono.me)"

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

func (e *speedtestNetError) endedRun() bool {
	return errors.Is(e.Reason, errRunCancelled) || errors.Is(e.Reason, errRunDeadline)
}

// speedtestNetErrors holds the failures of one run in the order of its attempts.
type speedtestNetErrors []*speedtestNetError

func (e speedtestNetErrors) Error() string {
	messages := make([]string, 0, len(e))
	for _, failure := range e {
		messages = append(messages, failure.Error())
	}
	return strings.Join(messages, "; ")
}

func (e speedtestNetErrors) Unwrap() []error {
	failures := make([]error, 0, len(e))
	for _, failure := range e {
		failures = append(failures, failure)
	}
	return failures
}

func speedtestNetFailures(err error) speedtestNetErrors {
	if failures, ok := errors.AsType[speedtestNetErrors](err); ok {
		return failures
	}
	if failure, ok := errors.AsType[*speedtestNetError](err); ok {
		return speedtestNetErrors{failure}
	}
	return nil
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
		return validPing{}, &measurementError{summary: "no successful ping response", cause: p.lastFailure}
	}
	return validPing{latency: p.latency, jitter: p.jitter}, nil
}

func (t rawTransfer) validate() (validTransfer, error) {
	if t.err != nil {
		return validTransfer{}, t.err
	}
	if t.bytes <= 0 {
		return validTransfer{}, &measurementError{summary: "no data was transferred", cause: t.lastFailure}
	}
	mbps := t.rate.Mbps()
	if mbps <= 0 || math.IsNaN(mbps) || math.IsInf(mbps, 0) {
		return validTransfer{}, &measurementError{summary: fmt.Sprintf("invalid rate of %f Mbps", mbps), cause: t.lastFailure}
	}
	return validTransfer{mbps: mbps}, nil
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
	progress        *runProgress
}

func (r *SpeedtestNetRunner) newAttempt(selected *st.Server, progress *runProgress) *speedtestNetAttempt {
	client := newSpeedtestNetClient(measurementUserAgent, r.config.Connections, r.configureTransport)
	client.transport.DialContext = discardUnsentOnClose(client.transport.DialContext)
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
		progress:        progress,
	}
}

func (a *speedtestNetAttempt) run(ctx context.Context, opts *types.TestOptions) (speedtestNetMeasurement, *speedtestNetError) {
	defer a.client.transport.CloseIdleConnections()

	var err error
	measurement := speedtestNetMeasurement{startedAt: time.Now(), server: a.server}
	phase := phasePing
	resolveServerURL(ctx, a.client.http, a.server)

	if measurement.ping, err = a.ping(ctx).validate(); err != nil {
		return speedtestNetMeasurement{}, a.fail(ctx, phase, err)
	}
	a.report(ctx, types.SpeedUpdate{Type: "ping", Latency: measurement.ping.latency.String(), Progress: 100})

	if opts.EnableDownload {
		phase = phaseDownload
		if measurement.download, err = a.download(ctx).validate(); err != nil {
			return speedtestNetMeasurement{}, a.fail(ctx, phase, err)
		}
		a.report(ctx, types.SpeedUpdate{Type: "download", Speed: measurement.download.mbps, Progress: 100})
	}

	if opts.EnableUpload {
		phase = phaseUpload
		if measurement.upload, err = a.upload(ctx).validate(); err != nil {
			return speedtestNetMeasurement{}, a.fail(ctx, phase, err)
		}
		a.report(ctx, types.SpeedUpdate{Type: "upload", Speed: measurement.upload.mbps, Progress: 100})
	}
	if runError(ctx, nil) != nil {
		return speedtestNetMeasurement{}, a.fail(ctx, phase, nil)
	}
	return measurement, nil
}

func (a *speedtestNetAttempt) report(ctx context.Context, update types.SpeedUpdate) {
	update.ServerName = a.server.Sponsor
	update.TestType = "speedtest"
	a.progress.reportDuring(ctx, update)
}

func (a *speedtestNetAttempt) fail(ctx context.Context, phase speedtestNetPhase, reason error) *speedtestNetError {
	return &speedtestNetError{
		ServerID:   a.server.ID,
		ServerName: a.server.Sponsor,
		ServerHost: a.server.Host,
		Phase:      phase,
		Reason:     runError(ctx, reason),
	}
}

func (a *speedtestNetAttempt) ping(ctx context.Context) rawPing {
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()

	err := a.server.PingTestContext(ctx, func(latency time.Duration) {
		a.report(ctx, types.SpeedUpdate{Type: "ping", Latency: latency.String(), Progress: 100})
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
	ctx, cancel := context.WithTimeout(ctx, a.transferTimeout)
	defer cancel()

	a.client.SetCallbackDownload(a.transferProgress(ctx, "download"))
	err := captureUntilDone(ctx, a.transferTimeout, func() error { return a.server.DownloadTestContext(ctx) })
	if err != nil {
		return rawTransfer{err: err}
	}
	return rawTransfer{
		bytes:       a.client.GetTotalDownload(),
		rate:        a.server.DLSpeed,
		lastFailure: a.responses.takeFailure(),
	}
}

func (a *speedtestNetAttempt) upload(ctx context.Context) rawTransfer {
	ctx, cancel := context.WithTimeout(ctx, a.transferTimeout)
	defer cancel()

	var chunk atomic.Int64
	estimate := a.probeUpload(ctx)
	if err := phaseError(ctx, a.transferTimeout, nil); err != nil {
		return rawTransfer{err: err}
	}
	chunk.Store(estimate.chunk)

	a.client.SetCallbackUpload(a.transferProgress(ctx, "upload"))
	captureCtx, stopCapture := context.WithCancel(ctx)
	defer stopCapture()
	uploads := a.client.RegisterUploadHandler(func() {
		size := chunk.Load()
		started := time.Now()
		if err := a.sendUpload(captureCtx, size); err != nil {
			return
		}
		a.client.AddTotalUpload(size)
		chunk.CompareAndSwap(size, min(size*estimate.growth(time.Since(started)), libraryUploadChunk))
	})
	err := captureUntilDone(ctx, a.transferTimeout, func() error {
		uploads.Start(stopCapture, 0)
		return nil
	})
	if err != nil {
		return rawTransfer{err: err}
	}
	return rawTransfer{
		bytes:       a.client.GetTotalUpload(),
		rate:        st.ByteRate(a.client.GetEWMAUploadRate()),
		lastFailure: a.responses.takeFailure(),
	}
}

type uploadProbe struct {
	size    int64
	elapsed time.Duration
	err     error
}

// transferTime estimates the part of elapsed that grows with the size. It assumes that p and smaller
// have the same latency. The zero value of smaller gives the full elapsed time.
func (p uploadProbe) transferTime(smaller uploadProbe) time.Duration {
	perByte := float64(p.elapsed-smaller.elapsed) / float64(p.size-smaller.size)
	return min(max(time.Duration(perByte*float64(p.size)), p.elapsed/minTransferDivisor), p.elapsed)
}

type uploadEstimate struct {
	workers int
	chunk   int64
	latency time.Duration
	steady  time.Duration
}

// growth returns the factor for the next request size after a request took elapsed. The steep factor
// needs probes of different sizes with a steady latency. It compares with the fastest of them, because
// uneven latency can only make that transfer time look longer.
func (e uploadEstimate) growth(elapsed time.Duration) int64 {
	switch {
	case e.workers <= steepGrowthWorkers && elapsed-e.steady < steepGrowthLimit:
		return uploadChunkGrowth * uploadChunkGrowth
	case elapsed-e.latency < uploadGrowthLimit:
		return uploadChunkGrowth
	default:
		return 1
	}
}

// probeUpload estimates the size of the first measured upload requests and the request latency.
// It sends one probe at a time while the server answers quickly. If the first answer is slow, it sends
// other probes in parallel, but never more requests at once than the configured connections.
func (a *speedtestNetAttempt) probeUpload(ctx context.Context) uploadEstimate {
	workers := a.connections
	if workers < 1 {
		workers = min(runtime.NumCPU(), defaultUploadWorkers)
	}
	ctx, cancel := context.WithTimeout(ctx, uploadProbeLimit)
	defer cancel()

	started := time.Now()
	results := make(chan uploadProbe, uploadProbes)
	send := func(size int64) {
		go func() {
			sent := time.Now()
			err := a.sendUpload(ctx, size)
			results <- uploadProbe{size: size, elapsed: max(time.Since(sent), time.Millisecond), err: err}
		}()
	}

	var roundBytes float64
	var latency, steady time.Duration
	var fastest uploadProbe
	size := int64(minUploadChunk)
	for range uploadProbes {
		send(size)
		var slow <-chan time.Time
		if workers > 1 && fastest.size == 0 {
			slow = time.After(slowProbeDelay)
		}
		var probe uploadProbe
		select {
		case probe = <-results:
		case <-slow:
			return probeInParallel(results, send, cancel, started, workers)
		}
		if probe.err != nil {
			continue
		}

		transfer := probe.transferTime(fastest)
		latency = probe.elapsed - transfer
		roundBytes = float64(size) * min(
			uploadRoundTarget.Seconds()/transfer.Seconds(),
			uploadRoundLimit.Seconds()/probe.elapsed.Seconds(),
		)

		hasReference := fastest.size > 0
		steady = steadyLatency(probe.elapsed, fastest.elapsed)
		if hasReference && (transfer >= uploadGrowthLimit || time.Since(started) >= uploadProbeTarget) {
			break
		}
		if !hasReference || probe.elapsed < fastest.elapsed {
			fastest = probe
		}
		size *= uploadChunkGrowth
	}
	return uploadEstimate{workers: workers, chunk: uploadChunkFor(roundBytes, workers), latency: latency, steady: steady}
}

// steadyLatency returns the shorter of two elapsed times if they are almost equal, and otherwise 0.
func steadyLatency(a, b time.Duration) time.Duration {
	if (a - b).Abs() >= steepGrowthLimit {
		return 0
	}
	return min(a, b)
}

func uploadChunkFor(roundBytes float64, workers int) int64 {
	return min(max(int64(roundBytes/float64(workers)), minUploadChunk), libraryUploadChunk)
}

// probeInParallel continues after a first probe that has no answer yet. It adds a small probe, and then
// a large one: at once if both answers are late, or else in the size that both answers predict will
// finish in time. It receives one result for each probe, so no probe is active when it returns.
func probeInParallel(
	results <-chan uploadProbe, send func(int64), cancel context.CancelFunc, started time.Time, workers int,
) uploadEstimate {
	send(parallelUploadProbe)
	pending := 2
	var late, window <-chan time.Time
	if workers > pending {
		late = time.After(largeProbeDelay - time.Since(started))
	}
	var confirmed []uploadProbe
	var large int64
	unfinished := false
	sendLarge := func(size int64) {
		large, unfinished, window = size, true, nil
		pending++
		send(size)
	}
	for pending > 0 {
		select {
		case <-window:
			cancel()
		case <-late:
			if len(confirmed) == 0 {
				sendLarge(libraryUploadChunk)
			}
		case probe := <-results:
			pending--
			if probe.err != nil {
				continue
			}
			confirmed = append(confirmed, probe)
			switch {
			case probe.size == large:
				unfinished = false
				cancel()
			case large > 0:
			case len(confirmed) == 1:
				window = time.After(max(uploadProbeWindow, uploadProbeTarget-time.Since(started)))
			default:
				if size := largeProbeSize(confirmed[0], probe, uploadProbeLimit-time.Since(started)); size > 0 {
					sendLarge(size)
				}
			}
		}
	}
	return estimateParallel(confirmed, unfinished, workers)
}

// largeProbeSize returns the size that needs half of the time that remains after one more latency.
// It returns 0 if that size is too small to add information.
func largeProbeSize(first, second uploadProbe, remaining time.Duration) int64 {
	spare := remaining - second.elapsed
	if spare <= 0 {
		return 0
	}
	transfer := second.elapsed - first.elapsed
	if transfer <= 0 || second.size < first.size {
		return libraryUploadChunk
	}
	size := second.size + int64(float64(second.size-first.size)*spare.Seconds()/transfer.Seconds()/2)
	if size < parallelUploadProbe*uploadChunkGrowth {
		return 0
	}
	return min(size, libraryUploadChunk)
}

// estimateParallel sizes a round from probes that ran in parallel. The limit counts all elapsed time
// as transfer time, so uneven latency cannot make a slow link look fast. An unfinished large probe
// halves the round, because the link is slower than the small probes predicted.
func estimateParallel(confirmed []uploadProbe, unfinished bool, workers int) uploadEstimate {
	if len(confirmed) == 0 {
		return uploadEstimate{workers: workers, chunk: minUploadChunk}
	}
	var bytes int64
	fastest, slowest := confirmed[0].elapsed, confirmed[0].elapsed
	for _, probe := range confirmed {
		bytes += probe.size
		fastest, slowest = min(fastest, probe.elapsed), max(slowest, probe.elapsed)
	}
	transfer := max(slowest-fastest, slowest/minTransferDivisor)
	if len(confirmed) == 1 {
		fastest, transfer = 0, slowest/2 // One probe cannot separate latency from transfer time.
	}
	roundBytes := float64(bytes) * min(
		uploadRoundTarget.Seconds()/transfer.Seconds(),
		uploadRoundLimit.Seconds()/slowest.Seconds(),
	)
	if unfinished {
		roundBytes /= 2
	}
	return uploadEstimate{
		workers: workers,
		chunk:   uploadChunkFor(roundBytes, workers),
		latency: slowest - transfer,
		steady:  steadyLatency(fastest, slowest),
	}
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
		return &httpStatusError{code: resp.StatusCode, status: resp.Status}
	}
	return nil
}

func (a *speedtestNetAttempt) transferProgress(ctx context.Context, phase string) func(st.ByteRate) {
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
		a.report(ctx, types.SpeedUpdate{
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
		resp, err = nil, &httpStatusError{code: resp.StatusCode, status: resp.Status}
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
		return failuref("stopped after %d redirects", maxRedirects)
	}
	if via[0].Method == http.MethodPost && req.Method != http.MethodPost {
		return failuref("server redirected the upload to a %s request", req.Method)
	}
	return nil
}

type speedtestNetClient struct {
	*st.Speedtest

	http      *http.Client
	transport *http.Transport
}

func newSpeedtestNetClient(userAgent string, connections int, configureTransport func(*http.Transport)) *speedtestNetClient {
	httpClient := &http.Client{}
	userConfig := &st.UserConfig{UserAgent: userAgent, MaxConnections: connections}
	library := &st.Speedtest{Manager: st.NewDataManager()}
	st.WithDoer(httpClient)(library)
	st.WithUserConfig(userConfig)(library)
	if configureTransport != nil {
		configureTransport(userConfig.T)
	}
	return &speedtestNetClient{Speedtest: library, http: httpClient, transport: userConfig.T}
}

type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// discardUnsentOnClose drops the data that the kernel still holds for a cancelled upload. Without it,
// that data uses a slow uplink for several seconds after the cancellation.
func discardUnsentOnClose(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0)
		}
		return conn, err
	}
}

func detachSpeedtestLibraryFromDefaultClient() {
	if _, ok := http.DefaultClient.Transport.(*st.Speedtest); ok {
		http.DefaultClient.Transport = nil
	}
}

func logSpeedtestNetFailure(err error, opts *types.TestOptions) {
	if errors.Is(err, errRunCancelled) {
		log.Info().Err(err).Bool("is_scheduled", opts.IsScheduled).Msg("Speedtest.net test cancelled")
		return
	}
	event := log.Error().Err(err).Bool("is_scheduled", opts.IsScheduled)
	if failure, ok := errors.AsType[*speedtestNetError](err); ok {
		event = event.
			Str("server_id", failure.ServerID).
			Str("server_name", failure.ServerName).
			Str("server_host", failure.ServerHost).
			Str("phase", string(failure.Phase)).
			AnErr("reason", failure.Reason)
	}
	event.Msg("Speedtest.net attempt failed")
}
