package testdock

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	_ "github.com/jackc/pgx/v5/stdlib" // pgx postgres driver
	_ "github.com/lib/pq"              // pq postgres driver
)

const (
	// pgxDriverName identifies the pgx database/sql driver and migration adapter.
	pgxDriverName = "pgx"
	// postgresName is the name used by lib/pq, the official Docker repository, and the server executable.
	postgresName = "postgres"
	// postgresDriverName identifies the lib/pq database/sql driver and migration adapter.
	postgresDriverName = postgresName
)

// GetPgxPool inits a test postgresql (pgx driver) database, applies migrations,
// and returns pgx connection pool to the database.
func GetPgxPool(tb testing.TB, dsn string, opt ...Option) (*pgxpool.Pool, Informer) {
	tb.Helper()

	ctx := context.Background()

	tDB := newTDB(ctx, tb, pgxDriverName, dsn, getPostgresOptions(tb, dsn, opt...))

	return tDB.openTestPgxPool(ctx)
}

// openTestPgxPool closes the returned pool before the database cleanup runs.
func (d *testDB) openTestPgxPool(ctx context.Context) (*pgxpool.Pool, Informer) {
	d.t.Helper()
	pool, err := d.connectPgxDB(ctx)
	if err != nil {
		d.t.Fatalf("cannot connect to postgres: %v", err)
	}

	d.t.Cleanup(func() {
		if closeErr := d.closePgxPool(pool, "pgxpool"); closeErr != nil {
			d.t.Errorf("%v", closeErr)
		}
	})
	return pool, d
}

// closePgxPool bounds release of PostgreSQL connections and reports outstanding leases.
func (d *testDB) closePgxPool(pool *pgxpool.Pool, label string) error {
	return closeResourceWithTimeout(d.closeTimeout, func() error {
		pool.Close()
		return nil
	}, func() string {
		return d.closeTimeoutDetails(label, snapshotPgxPoolStats(pool))
	})
}

// GetPqConn inits a test postgresql (pq driver) database, applies migrations,
// and returns sql connection to the database.
func GetPqConn(ctx context.Context, tb testing.TB, dsn string, opt ...Option) (*sql.DB, Informer) {
	tb.Helper()

	tDB := newTDB(ctx, tb, postgresDriverName, dsn, getPostgresOptions(tb, dsn, opt...))

	db, err := tDB.connectSQLDB(ctx, true)
	if err != nil {
		tb.Fatalf("cannot connect to postgres: %v", err)
	}

	tb.Cleanup(func() {
		if closeErr := closeResourceWithTimeout(tDB.closeTimeout, db.Close, func() string {
			return tDB.closeTimeoutDetails("postgres sql connection", nil)
		}); closeErr != nil {
			tb.Errorf("%v", closeErr)
		}
	})

	return db, tDB
}

// snapshotPgxPoolStats captures the pgxpool counters required for close-timeout diagnostics.
func snapshotPgxPoolStats(pool *pgxpool.Pool) *pgxPoolCloseStats {
	stats := pool.Stat()
	return &pgxPoolCloseStats{
		AcquiredConns:     stats.AcquiredConns(),
		IdleConns:         stats.IdleConns(),
		TotalConns:        stats.TotalConns(),
		ConstructingConns: stats.ConstructingConns(),
		MaxConns:          stats.MaxConns(),
	}
}

// connectPgxDB connects to the database with retries using pgx.
func (d *testDB) connectPgxDB(ctx context.Context) (*pgxpool.Pool, error) {
	var db *pgxpool.Pool
	dbURL := d.url.replaceDatabase(d.databaseName)
	d.logger.Info(ctx, "connecting to test database", "url", dbURL.string(true))

	dsn := dbURL.string(false)
	err := d.retryConnect(ctx, dsn, func() (err error) {
		db, err = pgxpool.New(ctx, dsn)
		if err != nil {
			return err
		}
		if err = db.Ping(ctx); err != nil {
			db.Close()
			return err
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("connect postgres url (%s): %w", dbURL.string(true), err)
	}

	return db, nil
}

// postgresDisconnectQuery terminates sessions that could block a database rename or drop.
const postgresDisconnectQuery = `SELECT pg_terminate_backend(pid)
	FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`

// disconnectUsers disconnects users before deleting the database.
func disconnectUsers(db *sql.DB, databaseName string) error {
	_, err := db.ExecContext(context.Background(), postgresDisconnectQuery, databaseName)
	return err
}

// postgresDockerCommand tunes disposable containers using the official Postgres image.
func postgresDockerCommand() []string {
	const setting = "-c"
	return []string{postgresName, setting, "max_connections=1000", setting, "fsync=off",
		setting, "full_page_writes=off", setting, "synchronous_commit=off", setting, "checkpoint_timeout=1h"}
}

// getPostgresOptions returns the options for the postgresql database.
func getPostgresOptions(tb testing.TB, dsn string, opt ...Option) []Option {
	tb.Helper()

	optPrepared := make([]Option, 0, len(opt))
	optPrepared = append(optPrepared,
		WithDockerRepository(postgresName),
		WithPrepareCleanUp(disconnectUsers),
	)

	// A Docker DSN supplies image initialization settings. Auto may instead use an external DSN
	// from the environment, so validate the input only after resolving the mode.
	if url, err := parseURL(dsn); err == nil {
		optPrepared = append(optPrepared, WithDockerEnv([]string{
			fmt.Sprintf("POSTGRES_USER=%s", url.User),
			fmt.Sprintf("POSTGRES_PASSWORD=%s", url.Password),
			fmt.Sprintf("POSTGRES_DB=%s", url.Database),
		}))
	}
	optPrepared = append(optPrepared, opt...)

	return optPrepared
}
