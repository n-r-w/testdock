package testdock

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
)

// GetSQLConn inits a test database, applies migrations, and returns sql connection to the database.
// driver: https://go.dev/wiki/SQLDrivers.
// Do not forget to import corresponding driver package.
func GetSQLConn(tb testing.TB, driver, dsn string, opt ...Option) (*sql.DB, Informer) {
	tb.Helper()

	ctx := context.Background()
	tDB := newTDB(ctx, tb, driver, dsn, opt)

	db, err := tDB.connectSQLDB(ctx, true)
	if err != nil {
		tb.Fatalf("cannot connect to database: %v", err)
	}

	tb.Cleanup(func() {
		if closeErr := closeResourceWithTimeout(tDB.closeTimeout, db.Close, func() string {
			return tDB.closeTimeoutDetails("sql connection", nil)
		}); closeErr != nil {
			tb.Errorf("%v", closeErr)
		}
	})

	return db, tDB
}

// connectSQLDB connects to the database with retries using database/sql.
// testDatabase: if true, will be connected to the temporary test database.
func (d *testDB) connectSQLDB(ctx context.Context, testDatabase bool) (*sql.DB, error) {
	var dbURL *dbURL
	if testDatabase {
		dbURL = d.url.replaceDatabase(d.databaseName)
	} else {
		dbURL = d.url.replaceDatabase(d.connectDatabase)
	}

	d.logger.Info(ctx, "connecting to test database", "url", dbURL.string(true))

	dsn := dbURL.string(false)
	var db *sql.DB
	err := d.retryConnect(ctx, dsn, func() (err error) {
		db, err = sql.Open(d.driver, dsn)
		if err != nil {
			return err
		}
		if err = db.PingContext(ctx); err != nil {
			_ = db.Close()
			return err
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("connect url (%s): %w", dbURL.string(true), err)
	}

	return db, nil
}

// createSQLDatabase creates an empty database or copies a prepared PostgreSQL source.
func (d *testDB) createSQLDatabase(ctx context.Context) error {
	d.logger.Info(ctx, "creating new test sql database", "dsn", d.dsnNoPass, "database", d.databaseName)

	db, err := d.connectSQLDB(ctx, false)
	if err != nil {
		return err
	}
	defer db.Close() //nolint:errcheck // Close only releases setup connection; keep ExecContext result.

	if err = d.executeCreateDatabase(ctx, db.ExecContext); err != nil {
		return err
	}
	d.logger.Info(ctx, "new test sql database created", "dsn", d.dsnNoPass, "database", d.databaseName)
	return nil
}

// executeCreateDatabase executes generated database DDL on an admin pool or pinned connection.
func (d *testDB) executeCreateDatabase(
	ctx context.Context, exec func(context.Context, string, ...any) (sql.Result, error),
) error {
	// A template clone inherits the prepared schema and data without rerunning migrations.
	createDatabaseQuery := fmt.Sprintf("CREATE DATABASE %s", d.databaseName)
	if d.databaseTemplate != "" {
		createDatabaseQuery += fmt.Sprintf(" TEMPLATE %s", d.databaseTemplate)
	}

	create := func() error {
		_, execErr := exec(ctx, createDatabaseQuery)
		return execErr
	}
	var err error
	switch {
	case d.databaseTemplate != "":
		err = retryPostgresOperation(ctx, d.logger, d.retryTimeout, d.totalRetryDuration,
			"clone database", create, postgresObjectInUseSQLState)
	case d.driver == pgxDriverName || d.driver == postgresDriverName:
		err = retryPostgresOperation(ctx, d.logger, d.retryTimeout, d.totalRetryDuration, "create database", create)
	default:
		err = create()
	}
	if err != nil {
		return fmt.Errorf("create db: %w", err)
	}

	return nil
}
