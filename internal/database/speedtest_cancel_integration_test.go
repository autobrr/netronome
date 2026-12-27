// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package database

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/autobrr/netronome/internal/config"
	"github.com/autobrr/netronome/internal/types"
)

func holdSpeedTestLock(t *testing.T, td *TestDatabase) (release func()) {
	t.Helper()
	if td.Config.Type == config.Postgres {
		tx, err := td.DB.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		_, err = tx.ExecContext(t.Context(), "LOCK TABLE speed_tests IN EXCLUSIVE MODE")
		require.NoError(t, err)
		return func() { _ = tx.Rollback() }
	}
	other, err := sql.Open("sqlite", "file:"+td.Config.Path)
	require.NoError(t, err)
	conn, err := other.Conn(t.Context())
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	require.NoError(t, err)
	return func() {
		_, _ = conn.ExecContext(context.WithoutCancel(t.Context()), "ROLLBACK")
		_ = conn.Close()
		_ = other.Close()
	}
}

func TestCancelledSaveStoresNothing(t *testing.T) {
	RunTestWithBothDatabases(t, func(t *testing.T, td *TestDatabase) {
		release := holdSpeedTestLock(t, td)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		started := time.Now()
		_, err := td.Service.SaveSpeedTest(ctx, types.SpeedTestResult{ServerName: "a", ServerID: "1", TestType: "speedtest"})
		require.Error(t, err)
		assert.Less(t, time.Since(started), 2*time.Second)
		release()

		page, err := td.Service.GetSpeedTests(t.Context(), "all", 1, 10)
		require.NoError(t, err)
		assert.Zero(t, page.Total)
	})
}

func TestSaveNeverHidesACommittedRow(t *testing.T) {
	const attempts = 400
	RunTestWithBothDatabases(t, func(t *testing.T, td *TestDatabase) {
		result := types.SpeedTestResult{ServerName: "a", ServerID: "1", TestType: "speedtest"}
		saved := 0
		var typical time.Duration
		for range 20 {
			started := time.Now()
			_, err := td.Service.SaveSpeedTest(t.Context(), result)
			require.NoError(t, err)
			saved++
			typical = time.Since(started)
		}
		window := 3 * typical
		if td.Config.Type == config.Postgres {
			const reconnectAfterCancellation = 10 * time.Millisecond
			window = reconnectAfterCancellation
		}
		for attempt := range attempts {
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(window*time.Duration(attempt)/attempts, cancel)
			if _, err := td.Service.SaveSpeedTest(ctx, result); err == nil {
				saved++
			}
			cancel()
		}
		page, err := td.Service.GetSpeedTests(t.Context(), "all", 1, 10)
		require.NoError(t, err)
		assert.Equal(t, saved, page.Total)
		t.Logf("a save takes %s, %d of %d saves committed", typical, saved, attempts+20)
	})
}

type lateTimerContext struct{ deadline time.Time }

func (c lateTimerContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (lateTimerContext) Done() <-chan struct{}         { return nil }
func (lateTimerContext) Err() error                    { return nil }
func (lateTimerContext) Value(any) any                 { return nil }

func TestSaveAfterTheDeadlineStoresNothingBeforeItsTimerFires(t *testing.T) {
	RunTestWithBothDatabases(t, func(t *testing.T, td *TestDatabase) {
		ctx := lateTimerContext{time.Now()}
		_, err := td.Service.SaveSpeedTest(ctx, types.SpeedTestResult{ServerName: "a", ServerID: "1", TestType: "speedtest"})
		require.ErrorIs(t, err, context.DeadlineExceeded)

		page, err := td.Service.GetSpeedTests(t.Context(), "all", 1, 10)
		require.NoError(t, err)
		assert.Zero(t, page.Total)
	})
}

type stalledBeginDialer struct {
	net.Dialer

	stalled, release chan struct{}
}

func (d *stalledBeginDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

func (d *stalledBeginDialer) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return d.DialContext(ctx, network, address)
}

func (d *stalledBeginDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := d.Dialer.DialContext(ctx, network, address)
	return stalledBeginConn{conn, d}, err
}

type stalledBeginConn struct {
	net.Conn

	dialer *stalledBeginDialer
}

func (c stalledBeginConn) Write(data []byte) (int, error) {
	if bytes.Contains(data, []byte("BEGIN")) {
		close(c.dialer.stalled)
		<-c.dialer.release
	}
	return c.Conn.Write(data)
}

func TestSaveStopsWhileTheTransactionStarts(t *testing.T) {
	RunTestWithBothDatabases(t, func(t *testing.T, td *TestDatabase) {
		if td.Config.Type != config.Postgres {
			t.Skip("SQLite starts a transaction without a network")
		}
		c := td.Config
		connector, err := pq.NewConnector(fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
			c.Host, c.Port, c.User, c.Password, c.DBName, c.SSLMode))
		require.NoError(t, err)
		dialer := &stalledBeginDialer{stalled: make(chan struct{}), release: make(chan struct{})}
		connector.Dialer(dialer)
		db := sql.OpenDB(connector)
		defer db.Close()
		stalled := &service{db: db, config: c, sqlBuilder: sq.StatementBuilder.PlaceholderFormat(sq.Dollar)}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		saved := make(chan error, 1)
		go func() {
			_, err := stalled.SaveSpeedTest(ctx, types.SpeedTestResult{ServerName: "a", ServerID: "1", TestType: "speedtest"})
			saved <- err
		}()
		<-dialer.stalled
		cancel()
		select {
		case err := <-saved:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			assert.Fail(t, "the save still waits for the transaction")
		}

		close(dialer.release)
		require.Eventually(t, func() bool { return db.Stats().InUse == 0 }, 5*time.Second, 10*time.Millisecond, "the late transaction ends")
		page, err := td.Service.GetSpeedTests(t.Context(), "all", 1, 10)
		require.NoError(t, err)
		assert.Zero(t, page.Total)
	})
}
