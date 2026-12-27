// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/autobrr/netronome/internal/config"
	"github.com/autobrr/netronome/internal/database"
	"github.com/autobrr/netronome/internal/notifications"
	"github.com/autobrr/netronome/internal/types"
)

const (
	fixtureResponseDelay   = 50 * time.Millisecond
	libraryWorkerExitDelay = 16 * time.Second
)

type fixtureServer struct {
	id       string
	name     string
	sponsor  string
	distance float64
	refused  bool
	ping     http.HandlerFunc
	download http.HandlerFunc
	upload   http.HandlerFunc
	head     http.HandlerFunc
}

func (s *fixtureServer) host() string {
	return "server-" + s.id + ".test:8080"
}

type fixtureNetwork struct {
	mu       sync.Mutex
	servers  map[string]*fixtureServer
	requests map[string]int
	progress []types.SpeedUpdate
	web      *httptest.Server
	observe  func(types.SpeedUpdate)
	handle   func(http.ResponseWriter, *http.Request) (handled bool)
}

func newFixtureNetwork(t *testing.T, servers ...*fixtureServer) *fixtureNetwork {
	t.Helper()
	network := &fixtureNetwork{servers: make(map[string]*fixtureServer), requests: make(map[string]int)}
	for _, server := range servers {
		network.servers[server.host()] = server
	}
	network.web = httptest.NewTestServer(t, network)
	return network
}

func (n *fixtureNetwork) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if n.handle != nil && n.handle(w, r) {
		return
	}
	if r.Host == "www.speedtest.net" && r.URL.Path == "/api/js/servers" {
		n.serveCatalogue(w)
		return
	}
	server, ok := n.servers[r.Host]
	if !ok {
		http.Error(w, "unknown fixture host "+r.Host, http.StatusNotFound)
		return
	}

	kind, handler := "ping", server.ping
	switch {
	case r.Method == http.MethodHead:
		kind, handler = "head", server.head
	case path.Base(r.URL.Path) == "upload.php":
		kind, handler = "upload", server.upload
	case strings.HasSuffix(r.URL.Path, ".jpg"):
		kind, handler = "download", server.download
	}
	n.mu.Lock()
	n.requests[server.id+" "+kind]++
	n.mu.Unlock()
	time.Sleep(fixtureResponseDelay)
	if handler == nil {
		handler = status(http.StatusOK, "ok")
	}
	handler(w, r)
}

func (n *fixtureNetwork) serveCatalogue(w http.ResponseWriter) {
	type entry struct {
		ID       string  `json:"id"`
		Name     string  `json:"name"`
		Sponsor  string  `json:"sponsor"`
		Host     string  `json:"host"`
		URL      string  `json:"url"`
		Country  string  `json:"country"`
		Distance float64 `json:"distance"`
	}
	entries := make([]entry, 0, len(n.servers))
	for host, server := range n.servers {
		entries = append(entries, entry{
			ID: server.id, Name: server.name, Sponsor: server.sponsor, Host: host,
			URL: "http://" + host + "/speedtest/upload.php", Country: "Testland", Distance: server.distance,
		})
	}
	_ = json.NewEncoder(w).Encode(entries)
}

func (n *fixtureNetwork) requestCount(key string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.requests[key]
}

func (n *fixtureNetwork) recordProgress(update types.SpeedUpdate) {
	n.mu.Lock()
	n.progress = append(n.progress, update)
	n.mu.Unlock()
	if n.observe != nil {
		n.observe(update)
	}
}

func (n *fixtureNetwork) completedUpdates() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	completed := 0
	for _, update := range n.progress {
		if update.IsComplete {
			completed++
		}
	}
	return completed
}

func (n *fixtureNetwork) lastUpdate() types.SpeedUpdate {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.progress[len(n.progress)-1]
}

func (n *fixtureNetwork) configureTransport(transport *http.Transport) {
	web := n.web.Client().Transport.(*http.Transport)
	transport.Proxy = nil
	transport.DialTLSContext = web.DialTLSContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if server, ok := n.servers[address]; ok && server.refused {
			time.Sleep(fixtureResponseDelay)
			return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
		}
		return web.DialContext(ctx, network, address)
	}
}

func (n *fixtureNetwork) install(runner *SpeedtestNetRunner) {
	runner.configureTransport = n.configureTransport
}

func silentProgress() *runProgress {
	return startRunProgress(&types.TestOptions{}, func(types.SpeedUpdate) {})
}

type fixtureLink struct {
	mu             sync.Mutex
	bytesPerSecond float64
	freeAt         time.Time
}

func mbpsLink(mbps float64) *fixtureLink {
	return &fixtureLink{bytesPerSecond: mbps * 1e6 / 8}
}

func (l *fixtureLink) wait(n int) {
	l.mu.Lock()
	now := time.Now()
	if l.freeAt.Before(now) {
		l.freeAt = now
	}
	l.freeAt = l.freeAt.Add(time.Duration(float64(n) / l.bytesPerSecond * float64(time.Second)))
	until := l.freeAt
	l.mu.Unlock()
	time.Sleep(time.Until(until))
}

func (l *fixtureLink) serveDownload(w http.ResponseWriter, r *http.Request) {
	block := make([]byte, 1024)
	for range 2000 {
		l.wait(len(block))
		if _, err := w.Write(block); err != nil || r.Context().Err() != nil {
			return
		}
		_ = http.NewResponseController(w).Flush()
	}
}

func (l *fixtureLink) receive(r *http.Request) error {
	block := make([]byte, 1024)
	for {
		n, err := r.Body.Read(block)
		if n > 0 {
			l.wait(n)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (l *fixtureLink) serveUpload(w http.ResponseWriter, r *http.Request) {
	if l.receive(r) == nil {
		_, _ = io.WriteString(w, "size=500")
	}
}

func status(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

func healthyServer(id, sponsor string, distance, mbps float64) *fixtureServer {
	return &fixtureServer{
		id: id, name: sponsor + " City", sponsor: sponsor, distance: distance,
		download: mbpsLink(mbps).serveDownload,
		upload:   mbpsLink(mbps).serveUpload,
	}
}

func brokenServer(id, sponsor string, distance float64, body string) *fixtureServer {
	broken := status(http.StatusInternalServerError, body)
	return &fixtureServer{
		id: id, name: sponsor + " City", sponsor: sponsor, distance: distance,
		ping: broken, download: broken, upload: broken, head: broken,
	}
}

type serviceFixture struct {
	service *service
	db      database.Service
	network *fixtureNetwork
	mu      sync.Mutex
	events  map[string][]string
	onEvent func(event string)
}

var thresholdEvents = []string{
	database.NotificationEventSpeedtestPingHigh,
	database.NotificationEventSpeedtestDownloadLow,
	database.NotificationEventSpeedtestUploadLow,
}

func withServiceFixture(t *testing.T, cfg config.SpeedTestConfig, servers []*fixtureServer, run func(*testing.T, *serviceFixture)) {
	t.Helper()
	fixture := &serviceFixture{events: make(map[string][]string)}

	receiver := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		message, _ := io.ReadAll(r.Body)
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		event := path.Base(r.URL.Path)
		if fixture.onEvent != nil {
			fixture.onEvent(event)
		}
		fixture.events[event] = append(fixture.events[event], string(message))
	}))
	receiver.Config.SetKeepAlivesEnabled(false)
	receiver.Start()
	t.Cleanup(receiver.Close)

	fixture.db = database.New(config.DatabaseConfig{Type: config.SQLite, Path: t.TempDir() + "/netronome.db"})
	t.Cleanup(func() { _ = fixture.db.Close() })
	require.NoError(t, fixture.db.InitializeTables(t.Context()))

	notificationStore := fixture.db.(database.NotificationService)
	addRule := func(event string, threshold *float64, operator *string) {
		stored, err := notificationStore.GetEventByType(database.NotificationCategorySpeedtest, event)
		require.NoError(t, err)
		channel, err := notificationStore.CreateChannel(database.NotificationChannelInput{
			Name: event,
			URL:  "generic://" + strings.TrimPrefix(receiver.URL, "http://") + "/" + event + "?disabletls=yes",
		})
		require.NoError(t, err)
		_, err = notificationStore.CreateRule(database.NotificationRuleInput{
			ChannelID: channel.ID, EventID: stored.ID, Enabled: new(true),
			ThresholdValue: threshold, ThresholdOperator: operator,
		})
		require.NoError(t, err)
	}
	addRule(database.NotificationEventSpeedtestComplete, nil, nil)
	addRule(database.NotificationEventSpeedtestFailed, nil, nil)
	addRule(database.NotificationEventSpeedtestPingHigh, new(1.0), new("gt"))
	addRule(database.NotificationEventSpeedtestDownloadLow, new(1000.0), new("lt"))
	addRule(database.NotificationEventSpeedtestUploadLow, new(1000.0), new("lt"))

	notifier, err := notifications.NewNotifier(notificationStore)
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		fixture.network = newFixtureNetwork(t, servers...)
		fixture.service = New(fixture.db, cfg, notifier, &config.Config{}).(*service)
		fixture.network.install(fixture.service.speedtestNetRunner)
		fixture.service.SetBroadcastUpdate(fixture.network.recordProgress)
		defer time.Sleep(libraryWorkerExitDelay)
		run(t, fixture)
	})
}

func (f *serviceFixture) eventCount(event string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.events[event])
}

func (f *serviceFixture) history(t *testing.T) []types.SpeedTestResult {
	t.Helper()
	page, err := f.db.GetSpeedTests(t.Context(), "all", 1, 1000)
	require.NoError(t, err)
	require.Len(t, page.Data, page.Total)
	return page.Data
}

func fixtureConfig() config.SpeedTestConfig {
	return config.SpeedTestConfig{Timeout: 30, Connections: 8}
}
