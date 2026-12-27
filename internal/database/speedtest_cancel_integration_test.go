// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package database

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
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
		requireOnlyLaterSaveStored(t, td, td.Service)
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

		require.Eventually(t, func() bool { return td.DB.Stats().InUse == 0 }, 5*time.Second, 10*time.Millisecond, "the transaction ends")
		requireOnlyLaterSaveStored(t, td, td.Service)
	})
}

type cancelledAtTheLastCheck struct{ endableContext }

func (c cancelledAtTheLastCheck) Deadline() (time.Time, bool) {
	close(c.done)
	return c.endableContext.Deadline()
}

func TestSaveCancelledRightBeforeTheCommitStoresNothing(t *testing.T) {
	RunTestWithBothDatabases(t, func(t *testing.T, td *TestDatabase) {
		ctx := cancelledAtTheLastCheck{endableContext{done: make(chan struct{}), err: context.Canceled}}
		_, err := td.Service.SaveSpeedTest(ctx, types.SpeedTestResult{ServerName: "a", ServerID: "1", TestType: "speedtest"})
		require.ErrorIs(t, err, context.Canceled)
		requireOnlyLaterSaveStored(t, td, td.Service)
	})
}

func requireOnlyLaterSaveStored(t *testing.T, td *TestDatabase, saver Service) {
	t.Helper()
	page, err := td.Service.GetSpeedTests(t.Context(), "all", 1, 10)
	require.NoError(t, err)
	require.Zero(t, page.Total, "rows of the cancelled save")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	later, err := saver.SaveSpeedTest(ctx, types.SpeedTestResult{ServerName: "later", ServerID: "2", TestType: "speedtest"})
	require.NoError(t, err)
	page, err = td.Service.GetSpeedTests(t.Context(), "all", 1, 10)
	require.NoError(t, err)
	require.Len(t, page.Data, 1)
	assert.Equal(t, later.ID, page.Data[0].ID)
	assert.Equal(t, "later", page.Data[0].ServerName)
}

type endableContext struct {
	done chan struct{}
	err  error
}

func (endableContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c endableContext) Done() <-chan struct{}     { return c.done }
func (endableContext) Value(any) any               { return nil }
func (c endableContext) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

type replyStall struct {
	net.Dialer

	request          []byte
	stalled, release chan struct{}
	once             sync.Once
}

func (d *replyStall) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

func (d *replyStall) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return d.DialContext(ctx, network, address)
}

func (d *replyStall) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := d.Dialer.DialContext(ctx, network, address)
	return &replyStallConn{Conn: conn, stall: d}, err
}

type replyStallConn struct {
	net.Conn

	stall    *replyStall
	withheld atomic.Bool
}

func (c *replyStallConn) Write(data []byte) (int, error) {
	if bytes.Contains(data, c.stall.request) {
		c.withheld.Store(true)
	}
	return c.Conn.Write(data)
}

func (c *replyStallConn) Read(data []byte) (int, error) {
	n, err := c.Conn.Read(data)
	if c.withheld.Load() {
		c.stall.once.Do(func() { close(c.stall.stalled) })
		<-c.stall.release
	}
	return n, err
}

func TestSaveReturnsWhilePostgreSQLWithholdsItsReply(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("needs PostgreSQL")
	}
	const boundToTheInsert = "withheld save"
	for _, request := range []string{"BEGIN", boundToTheInsert} {
		for _, end := range []error{context.Canceled, context.DeadlineExceeded} {
			t.Run(request+", "+end.Error(), func(t *testing.T) {
				td := SetupTestDatabase(t, config.Postgres)
				defer td.Close()
				c := td.Config
				connector, err := pq.NewConnector(fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
					c.Host, c.Port, c.User, c.Password, c.DBName, c.SSLMode))
				require.NoError(t, err)
				stall := &replyStall{request: []byte(request), stalled: make(chan struct{}), release: make(chan struct{})}
				connector.Dialer(stall)
				db := sql.OpenDB(connector)
				defer db.Close()
				release := sync.OnceFunc(func() { close(stall.release) })
				defer release()
				saver := &service{db: db, config: c, sqlBuilder: sq.StatementBuilder.PlaceholderFormat(sq.Dollar)}

				ctx := endableContext{done: make(chan struct{}), err: end}
				saved := make(chan error, 1)
				go func() {
					_, err := saver.SaveSpeedTest(ctx, types.SpeedTestResult{ServerName: boundToTheInsert, ServerID: "1", TestType: "speedtest"})
					saved <- err
				}()
				select {
				case <-stall.stalled:
				case <-time.After(10 * time.Second):
					require.Fail(t, "PostgreSQL never replied to the request")
				}
				close(ctx.done)
				select {
				case err := <-saved:
					require.ErrorIs(t, err, end)
				case <-time.After(5 * time.Second):
					require.Fail(t, "the save still waits for the withheld reply")
				}
				assert.Equal(t, 1, db.Stats().InUse, "the reply is still withheld")

				release()
				require.Eventually(t, func() bool { return db.Stats().InUse == 0 }, 5*time.Second, 10*time.Millisecond, "the abandoned transaction ends")
				requireOnlyLaterSaveStored(t, td, saver)
			})
		}
	}
}

func TestCommitIsFinalOnceSent(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("needs PostgreSQL")
	}
	for _, end := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(end.Error(), func(t *testing.T) {
			td := SetupTestDatabase(t, config.Postgres)
			t.Cleanup(func() { _ = td.Close() })
			releaseCommit := holdCommits(t, td.DB)

			ctx := endableContext{done: make(chan struct{}), err: end}
			type outcome struct {
				result *types.SpeedTestResult
				err    error
			}
			saved := make(chan outcome, 1)
			go func() {
				result, err := td.Service.SaveSpeedTest(ctx, types.SpeedTestResult{ServerName: "a", ServerID: "1", TestType: "speedtest"})
				saved <- outcome{result, err}
			}()
			require.Eventually(t, func() bool {
				var waiting int
				err := td.DB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted").Scan(&waiting)
				return err == nil && waiting == 1
			}, 10*time.Second, 5*time.Millisecond, "PostgreSQL works on the commit")
			close(ctx.done)
			select {
			case early := <-saved:
				require.Fail(t, "the caller ended a commit in flight", "%v", early.err)
			case <-time.After(500 * time.Millisecond):
			}

			releaseCommit()
			select {
			case committed := <-saved:
				require.NoError(t, committed.err)
				page, err := td.Service.GetSpeedTests(t.Context(), "all", 1, 10)
				require.NoError(t, err)
				require.Len(t, page.Data, 1)
				assert.Equal(t, committed.result.ID, page.Data[0].ID)
			case <-time.After(5 * time.Second):
				require.Fail(t, "the commit never ended")
			}
		})
	}
}

func holdCommits(t *testing.T, db *sql.DB) (release func()) {
	t.Helper()
	exec := func(statement string) {
		_, err := db.ExecContext(context.WithoutCancel(t.Context()), statement)
		require.NoError(t, err)
	}
	exec(`CREATE FUNCTION wait_at_commit() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN PERFORM pg_advisory_xact_lock(394); RETURN NULL; END $$`)
	t.Cleanup(func() { exec("DROP FUNCTION wait_at_commit CASCADE") })
	exec(`CREATE CONSTRAINT TRIGGER wait_at_commit AFTER INSERT ON speed_tests
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION wait_at_commit()`)

	holder, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = holder.ExecContext(t.Context(), "SELECT pg_advisory_xact_lock(394)")
	require.NoError(t, err)
	release = sync.OnceFunc(func() { _ = holder.Rollback() })
	t.Cleanup(release)
	return release
}
