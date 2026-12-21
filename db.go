package testdock

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v5"
	"github.com/n-r-w/ctxlog"
)

// Informer interface for database information.
type Informer interface {
	// DSN returns the real database connection string.
	DSN() string
	// Host returns the host of the database server.
	Host() string
	// Port returns the port of the database server.
	Port() int
	// DatabaseName returns the database name for testing.
	DatabaseName() string
}

const (
	// DefaultRetryTimeout is the default retry timeout.
	DefaultRetryTimeout = time.Second * 3
	// DefaultTotalRetryDuration is the default total retry duration.
	DefaultTotalRetryDuration = time.Second * 30
	// defaultCloseTimeout is the default timeout for closing returned resources during cleanup.
	defaultCloseTimeout = time.Second * 30
	// DefaultMaxParallelDatabaseOperations limits concurrent lifecycle operations per DSN.
	DefaultMaxParallelDatabaseOperations = 4
	// maxParallelDatabaseOperations is the built-in concurrency limit.
	maxParallelDatabaseOperations = DefaultMaxParallelDatabaseOperations
)

// PrepareCleanUp - function for prepare to delete temporary test database.
// For example, disconnect users.
type PrepareCleanUp func(db *sql.DB, databaseName string) error

// testDB represents a test database.
type testDB struct {
	t testing.TB // owner of cleanup and test diagnostics

	logger ctxlog.ILogger // unified way to logging

	databaseName     string // name of the test database
	databaseTemplate string // source database copied when creating a PostgreSQL clone
	url              *dbURL // parsed database connection string
	dsnNoPass        string // database connection string without password

	// options
	driver                    string                    // database driver (pgx, pq, etc)
	mode                      RunMode                   // run mode (docker or external)
	dsn                       string                    // database connection string
	retryTimeout              time.Duration             // retry timeout for connecting to the database
	totalRetryDuration        time.Duration             // total retry duration
	closeTimeout              time.Duration             // timeout for closing returned resources during cleanup
	migrationsDir             string                    // migrations directory
	migrationTargetVersion    int64                     // last numeric migration prefix to apply
	hasMigrationTargetVersion bool                      // selects migration through a specific version
	unsetProxyEnv             bool                      // unset HTTP_PROXY, HTTPS_PROXY etc. environment variables
	migrateFactory            MigrateFactory            // unified way to create migrations
	prepareCleanUp            []PrepareCleanUp          // function for prepare to delete temporary test database.
	connectDatabase           string                    // database name for connecting to the database server
	connectDatabaseOverride   bool                      // explicit admin database selection
	operationState            *databaseConcurrencyState // lifecycle coordination resolved before acquiring a lease
	maxParallelOperations     int                       // resolved maximum concurrent operations
	parallelOperationsSet     bool                      // distinguishes explicit overrides from defaults

	dockerPort           int               // docker port
	dockerRepository     string            // docker hub repository
	dockerImage          string            // docker hub image tag
	dockerSocketEndpoint string            // docker socket endpoint for connecting to the docker daemon
	dockerEnv            []string          // environment variables for the docker container
	dockerCmd            []string          // arguments for the container entrypoint
	dockerCmdOverride    bool              // caller explicitly chose the command, including an image default
	dockerTmpfs          map[string]string // temporary mounts keyed by container path
	dockerContainerID    string            // identity of the leased Docker container
}

// databaseConcurrencyState coordinates shared infrastructure and database lifecycle operations for one DSN.
type databaseConcurrencyState struct {
	infrastructureMu sync.Mutex // serializes container initialization
	operations       *sync.Cond // protects the limit and active count, and signals available capacity
	limit            int        // maximum admitted lifecycle operations
	active           int        // number of currently admitted operations
}

// newDatabaseConcurrencyState creates coordination state for one resolved database connection string.
func newDatabaseConcurrencyState() *databaseConcurrencyState {
	return &databaseConcurrencyState{
		infrastructureMu: sync.Mutex{},
		operations:       sync.NewCond(&sync.Mutex{}),
		limit:            maxParallelDatabaseOperations,
		active:           0,
	}
}

// initializeInfrastructure serializes shared Docker resource initialization without blocking later preparation.
func (s *databaseConcurrencyState) initializeInfrastructure(operation func() error) error {
	s.infrastructureMu.Lock()
	defer s.infrastructureMu.Unlock()

	return operation()
}

// setLimit updates capacity without interrupting admitted operations.
func (s *databaseConcurrencyState) setLimit(limit int) {
	s.operations.L.Lock()
	defer s.operations.L.Unlock()
	s.limit = limit
	s.operations.Broadcast()
}

// runDatabaseOperation executes one lifecycle operation under the per-DSN concurrency limit.
func (s *databaseConcurrencyState) runDatabaseOperation(operation func() error) error {
	s.operations.L.Lock()
	for s.active >= s.limit {
		s.operations.Wait()
	}
	s.active++
	s.operations.L.Unlock()
	defer func() {
		s.operations.L.Lock()
		s.active--
		s.operations.Signal()
		s.operations.L.Unlock()
	}()

	return operation()
}

// newDatabaseConfig creates a database descriptor with the built-in defaults.
func newDatabaseConfig(tb testing.TB, driver, dsn string) *testDB {
	return &testDB{
		t:                         tb,
		logger:                    ctxlog.Must(ctxlog.WithTesting(tb)),
		databaseName:              "",
		databaseTemplate:          "",
		url:                       nil,
		dsnNoPass:                 "",
		driver:                    driver,
		mode:                      RunModeAuto,
		dsn:                       dsn,
		retryTimeout:              DefaultRetryTimeout,
		totalRetryDuration:        DefaultTotalRetryDuration,
		closeTimeout:              defaultCloseTimeout,
		migrationsDir:             "",
		migrationTargetVersion:    0,
		hasMigrationTargetVersion: false,
		unsetProxyEnv:             false,
		migrateFactory:            nil,
		prepareCleanUp:            nil,
		connectDatabase:           "",
		connectDatabaseOverride:   false,
		dockerPort:                0,
		dockerRepository:          "",
		dockerImage:               "",
		dockerSocketEndpoint:      "",
		dockerEnv:                 nil,
		dockerCmd:                 nil,
		dockerCmdOverride:         false,
		operationState:            nil,
		dockerTmpfs:               nil,
		dockerContainerID:         "",
		maxParallelOperations:     maxParallelDatabaseOperations,
		parallelOperationsSet:     false,
	}
}

// newTDB creates a new test database and applies migrations.
func newTDB(ctx context.Context, tb testing.TB, driver, dsn string, opt []Option) *testDB {
	tb.Helper()
	db := newDatabaseConfig(tb, driver, dsn)
	var errResult error

	defer func() {
		if errResult != nil {
			tb.Fatalf("cannot create test database: %v", errResult)
		}
	}()

	if errResult = db.prepareOptions(driver, opt); errResult != nil {
		return nil
	}

	db.operationState = db.concurrencyState()
	if errResult = db.prepareInfrastructure(ctx, db.operationState); errResult != nil {
		return nil
	}
	if errResult = db.prepareDatabase(ctx, db.operationState); errResult != nil {
		return nil
	}
	return db
}

//nolint:gochecknoglobals // callers using the same resolved DSN share a limiter.
var (
	// globalDatabaseConcurrencyMu protects the DSN index.
	globalDatabaseConcurrencyMu sync.Mutex
	// globalDatabaseConcurrencyByDSN holds shared lifecycle coordination.
	globalDatabaseConcurrencyByDSN = make(map[string]*databaseConcurrencyState)
)

// concurrencyState resolves shared coordination before Docker replaces the DSN port.
func (d *testDB) concurrencyState() *databaseConcurrencyState {
	globalDatabaseConcurrencyMu.Lock()
	defer globalDatabaseConcurrencyMu.Unlock()
	state, ok := globalDatabaseConcurrencyByDSN[d.dsn]
	if !ok {
		state = newDatabaseConcurrencyState()
		globalDatabaseConcurrencyByDSN[d.dsn] = state
	}
	if !ok || d.parallelOperationsSet {
		state.setLimit(d.maxParallelOperations)
	}
	return state
}

// prepareInfrastructure acquires a container lease when Docker mode is selected.
func (d *testDB) prepareInfrastructure(ctx context.Context, state *databaseConcurrencyState) error {
	if d.mode == RunModeDocker {
		d.logger.Info(ctx, "using docker test database", "dsn", d.dsnNoPass)
		return state.initializeInfrastructure(func() error { return d.createDockerResources(ctx, state) })
	}
	d.logger.Info(ctx, "using real test database", "dsn", d.dsnNoPass)
	return nil
}

// prepareDatabase creates a database and schedules its cleanup under the shared limiter.
func (d *testDB) prepareDatabase(ctx context.Context, state *databaseConcurrencyState) error {
	err := state.runDatabaseOperation(func() error {
		if createErr := d.createTestDatabase(ctx); createErr != nil {
			return createErr
		}
		if d.migrationsDir != "" {
			return d.migrationsUp(ctx)
		}
		return nil
	})
	if err != nil {
		d.cleanupDatabase(state)
		return err
	}
	d.t.Cleanup(func() { d.cleanupDatabase(state) })
	return nil
}

// cleanupDatabase waits for a slot before opening an administrative connection.
func (d *testDB) cleanupDatabase(state *databaseConcurrencyState) {
	ctx := context.Background()
	if err := state.runDatabaseOperation(func() error { return d.close(ctx) }); err != nil {
		d.logger.Info(ctx, "failed to close test database", "dsn", d.dsnNoPass, "error", err)
	}
}

// migrationsUp applies migrations to the database.
func (d *testDB) migrationsUp(ctx context.Context) error {
	d.logger.Info(ctx, "migrations up start", "dsn", d.dsnNoPass)
	defer d.logger.Info(ctx, "migrations up end", "dsn", d.dsnNoPass)

	dsn := d.url.replaceDatabase(d.databaseName).string(false)
	return runMigrations(ctx, d.t, dsn, d.migrationsDir, d.migrateFactory, d.logger, migrationRunConfig{
		retryTimeout:       d.retryTimeout,
		totalRetryDuration: d.totalRetryDuration,
		targetVersion:      d.migrationTargetVersion,
		hasTargetVersion:   d.hasMigrationTargetVersion,
		rollback:           false,
	})
}

// close closes the test database.
func (d *testDB) close(ctx context.Context) error {
	if d.driver == mongoDriverName || !d.shouldDropDatabase() {
		return nil
	}

	// remove the database created before applying the migrations
	d.logger.Info(ctx, "deleting test database", "dsn", d.dsnNoPass, "database", d.databaseName)

	adminURL := d.url.replaceDatabase(d.connectDatabase)
	dsn := adminURL.string(false)
	db, err := sql.Open(d.driver, dsn)
	if err != nil {
		return fmt.Errorf("sql open url (%s): %w", adminURL.string(true), redactDSNError(dsn, err))
	}
	defer func() {
		_ = db.Close()
	}()

	for _, prepareCleanUp := range d.prepareCleanUp {
		if prepareErr := prepareCleanUp(db, d.databaseName); prepareErr != nil {
			d.logger.Info(ctx, "failed to prepare clean up", "dsn", d.dsnNoPass, "error", prepareErr)
		}
	}

	// PostgreSQL rejects the connection with SQLSTATE 53300 before executing DROP DATABASE.
	// Retrying after a delay avoids leaving the database behind during a short capacity spike.
	dropDatabase := func() error {
		// #nosec G701 -- The database identifier is generated by TestDock, never supplied by a caller.
		_, dropErr := db.ExecContext(ctx, fmt.Sprintf("DROP DATABASE %s", d.databaseName))
		return dropErr
	}
	switch d.driver {
	case pgxDriverName, postgresDriverName:
		err = retryPostgresOperation(
			ctx,
			d.logger,
			d.retryTimeout,
			d.totalRetryDuration,
			"drop database",
			dropDatabase,
		)
	default:
		err = dropDatabase()
	}
	if err != nil {
		return fmt.Errorf("drop db: %w", err)
	}

	d.logger.Info(ctx, "test database deleted", "dsn", d.dsnNoPass, "database", d.databaseName)

	return nil
}

// initDatabase creates a test database or connects to an existing one.
func (d *testDB) createTestDatabase(ctx context.Context) error {
	if d.driver == mongoDriverName {
		return nil
	}

	return d.createSQLDatabase(ctx)
}

// retryConnect connects to the database with retries.
func (d *testDB) retryConnect(ctx context.Context, dsn string, op func() error) error {
	var attempt int
	info := redactDSN(dsn)
	operation := func() (struct{}, error) {
		if err := op(); err != nil {
			err = redactDSNError(dsn, err)
			d.logger.Info(ctx, "retrying operation", "info", info, "attempt", attempt, "error", err)
			attempt++
			return struct{}{}, err
		}
		return struct{}{}, nil
	}

	_, err := backoff.Retry(
		ctx, operation,
		backoff.WithBackOff(newRetryBackoff(d.retryTimeout)),
		backoff.WithMaxElapsedTime(d.totalRetryDuration),
	)
	if err != nil {
		return fmt.Errorf("retry failed after %d attempts: %w", attempt, err)
	}

	return nil
}

// DSN returns the real database connection string.
func (d *testDB) DSN() string {
	return d.url.replaceDatabase(d.databaseName).string(false)
}

// Host returns the database host.
func (d *testDB) Host() string {
	return d.url.Host
}

// Port returns the database port.
func (d *testDB) Port() int {
	return d.url.Port
}

// DatabaseName returns the database name for testing.
func (d *testDB) DatabaseName() string {
	return d.databaseName
}
