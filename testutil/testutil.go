// Package testutil helps integration tests use the test database.
//
// The integration tests of all packages run at the same time against one
// database, so each package keeps to ids of its own and deletes only its
// own rows:
//
//   - scorer: 1000-9999, deleted with CleanupTestData
//   - ntpdb: 90000-90999, 93000-93099, 95000-96999
//   - server: 91000-91999
//   - selector: 92000-92999, 93100-94999
//
// Addresses and monitor names must not be shared either: servers.ip,
// monitors (ip, is_current) and monitors (tls_name, ip_version) are unique.
//
// The scorer scores the log_scores of every server, so its tests use
// NewExclusiveTestDB and run while no other test uses the database.
package testutil

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.ntppool.org/monitor/ntpdb"
)

// TestDB represents a test database connection with utilities
type TestDB struct {
	*pgxpool.Pool
	queries *ntpdb.Queries
	ctx     context.Context
	t       *testing.T
	// lock holds the advisory lock that NewTestDB takes shared and
	// NewExclusiveTestDB exclusive, until Close
	lock *pgx.Conn
}

// testDBLockKey is the key of the advisory lock that keeps tests from
// using the database during an exclusive test.
const testDBLockKey = 0x6e74706d6f6e // "ntpmon"

// lockNotAvailable is the SQLSTATE of a lock wait that ran into
// lock_timeout.
const lockNotAvailable = "55P03"

const (
	sharedLockQuery    = "SELECT pg_advisory_lock_shared($1)"
	exclusiveLockQuery = "SELECT pg_advisory_lock($1)"
)

// testDBLockTimeout bounds the wait for the advisory lock, so a test that
// hangs while it holds the lock fails the tests waiting for it before go
// test's 10 minute timeout, and they say why. The scorer's exclusive tests
// take a few seconds each.
const testDBLockTimeout = 2 * time.Minute

// NewTestDB creates a new test database connection. Tests of other
// packages use the database at the same time.
func NewTestDB(t *testing.T) *TestDB {
	return newTestDB(t, false)
}

// NewExclusiveTestDB creates a new test database connection that no other
// test uses until Close. It waits for the tests using the database to
// finish, and makes new ones wait.
func NewExclusiveTestDB(t *testing.T) *TestDB {
	return newTestDB(t, true)
}

func newTestDB(t *testing.T, exclusive bool) *TestDB {
	t.Helper()
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set, skipping integration test")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("Failed to connect to test database: %v", err)
	}

	// The lock is held by a session of its own, outside the pool, and
	// released when Close ends that session.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		pool.Close()
		t.Fatalf("Failed to get a connection for the test database lock: %v", err)
	}
	lock := conn.Hijack()

	lockQuery := sharedLockQuery
	if exclusive {
		lockQuery = exclusiveLockQuery
	}
	timeout := fmt.Sprintf("SET lock_timeout = %d", testDBLockTimeout.Milliseconds())
	if _, err := lock.Exec(ctx, timeout); err != nil {
		err = errors.Join(err, lock.Close(ctx))
		pool.Close()
		t.Fatalf("Failed to set the test database lock timeout: %v", err)
	}
	if _, err := lock.Exec(ctx, lockQuery, int64(testDBLockKey)); err != nil {
		var pgErr *pgconn.PgError
		timedOut := errors.As(err, &pgErr) && pgErr.Code == lockNotAvailable
		err = errors.Join(err, lock.Close(ctx))
		pool.Close()
		if timedOut {
			t.Fatalf("Timed out after %s waiting for the integration test database advisory lock (key %#x): another test holds it: %v",
				testDBLockTimeout, testDBLockKey, err)
		}
		t.Fatalf("Failed to lock the test database: %v", err)
	}

	return &TestDB{
		Pool:    pool,
		queries: ntpdb.New(pool),
		ctx:     ctx,
		t:       t,
		lock:    lock,
	}
}

// Close closes the database connection and releases the test database
// lock.
func (tdb *TestDB) Close() {
	tdb.Pool.Close()
	if err := tdb.lock.Close(tdb.ctx); err != nil {
		tdb.t.Errorf("Failed to release the test database lock: %v", err)
	}
}

// Queries returns the ntpdb queries instance
func (tdb *TestDB) Queries() *ntpdb.Queries {
	return tdb.queries
}

// Context returns the test context
func (tdb *TestDB) Context() context.Context {
	return tdb.ctx
}

// CleanupTestData removes the rows of servers, monitors and accounts with
// ids in 1000-9999, and the test system settings.
func (tdb *TestDB) CleanupTestData(t *testing.T) {
	// In dependency order. server_scores and log_scores are deleted by the
	// server and monitor they belong to: their own ids come from a
	// sequence and belong to whichever test inserted the row.
	queries := []string{
		"DELETE FROM scorer_status WHERE scorer_id >= 1000 AND scorer_id <= 9999",
		"DELETE FROM server_scores WHERE (server_id >= 1000 AND server_id <= 9999) OR (monitor_id >= 1000 AND monitor_id <= 9999)",
		"DELETE FROM log_scores WHERE (server_id >= 1000 AND server_id <= 9999) OR (monitor_id >= 1000 AND monitor_id <= 9999)",
		"DELETE FROM servers_monitor_review WHERE server_id >= 1000 AND server_id <= 9999",
		"DELETE FROM servers WHERE id >= 1000 AND id <= 9999",
		"DELETE FROM monitors WHERE (id >= 1000 AND id <= 9999) OR (account_id >= 1000 AND account_id <= 9999)",
		"DELETE FROM accounts WHERE id >= 1000 AND id <= 9999",
	}
	for _, query := range queries {
		if _, err := tdb.Exec(tdb.ctx, query); err != nil {
			t.Logf("Error cleaning up: %s: %v", query, err)
		}
	}

	// Clean up test system settings
	_, err := tdb.Exec(tdb.ctx, `DELETE FROM system_settings WHERE "key" LIKE 'test_%'`)
	if err != nil {
		t.Logf("Error cleaning up system_settings: %v", err)
	}
}

// TimeController allows controlling time in tests
type TimeController struct {
	frozen  bool
	current time.Time
	offset  time.Duration
}

// NewTimeController creates a new time controller
func NewTimeController() *TimeController {
	return &TimeController{
		frozen:  false,
		current: time.Now(),
		offset:  0,
	}
}

// Freeze freezes time at the current moment
func (tc *TimeController) Freeze() {
	tc.frozen = true
	tc.current = time.Now().Add(tc.offset)
}

// Unfreeze unfreezes time
func (tc *TimeController) Unfreeze() {
	tc.frozen = false
	tc.offset = 0
}

// SetTime sets the current time
func (tc *TimeController) SetTime(t time.Time) {
	tc.current = t
	tc.offset = -time.Until(t)
	tc.frozen = true
}

// Advance advances time by the given duration
func (tc *TimeController) Advance(d time.Duration) {
	if tc.frozen {
		tc.current = tc.current.Add(d)
	} else {
		tc.offset += d
	}
}

// Now returns the current controlled time
func (tc *TimeController) Now() time.Time {
	if tc.frozen {
		return tc.current
	}
	return time.Now().Add(tc.offset)
}

// DataFactory helps generate realistic test data
type DataFactory struct {
	tdb *TestDB
}

// NewDataFactory creates a new data factory
func NewDataFactory(tdb *TestDB) *DataFactory {
	return &DataFactory{tdb: tdb}
}

// CreateTestAccount creates a test account
func (df *DataFactory) CreateTestAccount(t *testing.T, id int64, email string) {
	query := `
		INSERT INTO accounts (id, name, created_on)
		VALUES ($1, $2, NOW())
		ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name
	`
	_, err := df.tdb.Exec(df.tdb.ctx, query, id, email)
	if err != nil {
		t.Fatalf("Failed to create test account: %v", err)
	}
}

// CreateTestMonitor creates a test monitor
func (df *DataFactory) CreateTestMonitor(t *testing.T, id int64, tlsName string, accountID int64, ip string, status string) {
	df.CreateTestMonitorWithType(t, id, tlsName, accountID, ip, status, "monitor")
}

// CreateTestMonitorWithType creates a test monitor with specified type
func (df *DataFactory) CreateTestMonitorWithType(t *testing.T, id int64, tlsName string, accountID int64, ip string, status string, monitorType string) {
	// A regular monitor gets the IP version of its address, like a
	// registered one; the selector only sees rows where it matches the
	// server's. Score monitors have none.
	query := `
		INSERT INTO monitors (id, tls_name, account_id, ip, ip_version, status, type, config, created_on)
		VALUES ($1, $2, $3, $4, $7, $5, $6, '{}', NOW())
		ON CONFLICT (id) DO UPDATE SET
			tls_name = EXCLUDED.tls_name,
			account_id = EXCLUDED.account_id,
			ip = EXCLUDED.ip,
			ip_version = EXCLUDED.ip_version,
			status = EXCLUDED.status,
			type = EXCLUDED.type
	`
	var ipVersion *string
	if monitorType == "monitor" {
		v := "v4"
		if strings.Contains(ip, ":") {
			v = "v6"
		}
		ipVersion = &v
	}
	_, err := df.tdb.Exec(df.tdb.ctx, query, id, tlsName, accountID, ip, status, monitorType, ipVersion)
	if err != nil {
		t.Fatalf("Failed to create test monitor: %v", err)
	}
}

// CreateTestServer creates a test server
func (df *DataFactory) CreateTestServer(t *testing.T, id int64, ip string, ipVersion string, accountID *int64) {
	query := `
		INSERT INTO servers (id, ip, ip_version, account_id, created_on)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (id) DO UPDATE SET
			ip = EXCLUDED.ip,
			ip_version = EXCLUDED.ip_version,
			account_id = EXCLUDED.account_id
	`
	_, err := df.tdb.Exec(df.tdb.ctx, query, id, ip, ipVersion, accountID)
	if err != nil {
		t.Fatalf("Failed to create test server: %v", err)
	}
}

// CreateTestServerScore creates a test server score
func (df *DataFactory) CreateTestServerScore(t *testing.T, serverID, monitorID int64, status string, scoreRaw float64) {
	query := `
		INSERT INTO server_scores (server_id, monitor_id, status, score_raw, created_on)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (server_id, monitor_id) DO UPDATE SET
			status = EXCLUDED.status,
			score_raw = EXCLUDED.score_raw
	`
	_, err := df.tdb.Exec(df.tdb.ctx, query, serverID, monitorID, status, scoreRaw)
	if err != nil {
		t.Fatalf("Failed to create test server score: %v", err)
	}
}

// CreateTestLogScore creates a test log score
func (df *DataFactory) CreateTestLogScore(t *testing.T, serverID, monitorID int64, score, step float64, rtt *int32, ts time.Time) {
	query := `
		INSERT INTO log_scores (server_id, monitor_id, ts, score, step, rtt)
		VALUES ($1, $2, $3, $4, $5, $6)
	`
	_, err := df.tdb.Exec(df.tdb.ctx, query, serverID, monitorID, ts, score, step, rtt)
	if err != nil {
		t.Fatalf("Failed to create test log score: %v", err)
	}
}

// SetSystemSetting sets a system setting for tests
func (df *DataFactory) SetSystemSetting(t *testing.T, key, value string) {
	query := `
		INSERT INTO system_settings (key, value, created_on)
		VALUES ($1, $2, NOW())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value
	`
	_, err := df.tdb.Exec(df.tdb.ctx, query, key, value)
	if err != nil {
		t.Fatalf("Failed to set system setting: %v", err)
	}
}

// TestLogger creates a test logger that outputs to testing.T
type TestLogger struct {
	t      *testing.T
	logger *slog.Logger
}

// NewTestLogger creates a test logger
func NewTestLogger(t *testing.T) *TestLogger {
	handler := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	})
	logger := slog.New(handler)

	return &TestLogger{
		t:      t,
		logger: logger,
	}
}

// Logger returns the slog.Logger instance
func (tl *TestLogger) Logger() *slog.Logger {
	return tl.logger
}

// AssertNoError is a helper to assert no error occurred
func AssertNoError(t *testing.T, err error, msg string, args ...interface{}) {
	if err != nil {
		t.Fatalf(msg+": %v", append(args, err)...)
	}
}

// AssertError is a helper to assert an error occurred
func AssertError(t *testing.T, err error, msg string, args ...interface{}) {
	if err == nil {
		t.Fatalf(msg, args...)
	}
}

// AssertEqual is a helper to assert two values are equal
func AssertEqual[T comparable](t *testing.T, expected, actual T, msg string, args ...interface{}) {
	if expected != actual {
		t.Fatalf(msg+" - expected: %v, actual: %v", append(args, expected, actual)...)
	}
}

// AssertNotEqual is a helper to assert two values are not equal
func AssertNotEqual[T comparable](t *testing.T, expected, actual T, msg string, args ...interface{}) {
	if expected == actual {
		t.Fatalf(msg+" - both values equal: %v", append(args, expected)...)
	}
}

// AssertTrue is a helper to assert a boolean is true
func AssertTrue(t *testing.T, condition bool, msg string, args ...interface{}) {
	if !condition {
		t.Fatalf(msg, args...)
	}
}

// AssertFalse is a helper to assert a boolean is false
func AssertFalse(t *testing.T, condition bool, msg string, args ...interface{}) {
	if condition {
		t.Fatalf(msg, args...)
	}
}
