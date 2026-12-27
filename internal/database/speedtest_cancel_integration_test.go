// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package database

import (
	"context"
	"database/sql"
	"testing"
	"time"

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
