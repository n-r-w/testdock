package testdock

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/n-r-w/ctxlog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testInvalidMigrationVersion = int64(0)
	testValidMigrationVersion   = int64(1)
	testTooManyClientsSQLState  = "53300"
)

// TestRetryPostgresOperationRetriesTooManyClients verifies that temporary PostgreSQL saturation
// waits for capacity.
func TestRetryPostgresOperationRetriesTooManyClients(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		// ARRANGE: Fail two connection attempts with the PostgreSQL capacity error.
		attempts := 0
		logger := ctxlog.Must(ctxlog.WithTesting(t))
		var timestamps []time.Time

		// ACT: Retry the cleanup operation until the third connection attempt succeeds.
		err := retryPostgresOperation(
			t.Context(), logger, time.Second, 10*time.Second, "drop database", func() error {
				attempts++
				timestamps = append(timestamps, time.Now())
				if attempts < 3 {
					return fmt.Errorf("execute postgres operation: %w", testSQLStateError{state: testTooManyClientsSQLState})
				}
				return nil
			},
		)

		// ASSERT: Only PostgreSQL capacity errors are repeated.
		require.NoError(t, err)
		require.Equal(t, 3, attempts)
		first, second := timestamps[1].Sub(timestamps[0]), timestamps[2].Sub(timestamps[1])
		assert.Less(t, first, 75*time.Millisecond)
		assert.Greater(t, second, first)
	})
}

// TestRetryPostgresOperationReturnsOtherErrors verifies that unrelated operation failures are not retried.
func TestRetryPostgresOperationReturnsOtherErrors(t *testing.T) {
	t.Parallel()

	// ARRANGE: Use an error without the PostgreSQL capacity SQLSTATE.
	expectedErr := errors.New("authentication failed")
	attempts := 0
	logger := ctxlog.Must(ctxlog.WithTesting(t))

	// ACT: Execute cleanup with the non-retryable error.
	err := retryPostgresOperation(
		t.Context(), logger, time.Second, 10*time.Second, "drop database", func() error {
			attempts++
			return expectedErr
		},
	)

	// ASSERT: The original error is returned after one attempt.
	require.ErrorIs(t, err, expectedErr)
	assert.Equal(t, 1, attempts)
}

// TestCreateSQLDatabaseRetriesTemplateInUse verifies object-in-use retry is limited to template clones.
func TestCreateSQLDatabaseRetriesTemplateInUse(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"", "seed"} {
		t.Run("source="+source, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				// Arrange.
				db := newDatabaseConfig(t, pgxDriverName, DefaultPostgresDSN)
				db.databaseName = "child"
				db.databaseTemplate = source
				attempts := 0

				// Act.
				err := db.executeCreateDatabase(t.Context(), func(context.Context, string, ...any) (sql.Result, error) {
					attempts++
					if attempts == 1 {
						return nil, testSQLStateError{state: postgresObjectInUseSQLState}
					}
					return driver.RowsAffected(0), nil
				})

				// Assert.
				if source == "" {
					require.Error(t, err)
					assert.Equal(t, 1, attempts)
				} else {
					require.NoError(t, err)
					assert.Equal(t, 2, attempts)
				}
			})
		})
	}
}

// testSQLStateError represents a driver error that exposes its PostgreSQL SQLSTATE.
type testSQLStateError struct {
	state string
}

// Error implements error for connection retry tests.
func (e testSQLStateError) Error() string {
	return "SQLSTATE " + e.state
}

// SQLState exposes the PostgreSQL error code through the driver-independent contract.
func (e testSQLStateError) SQLState() string {
	return e.state
}

// TestWithMigrationsToVersionRejectsInvalidVersion verifies early validation before migrations run.
func TestWithMigrationsToVersionRejectsInvalidVersion(t *testing.T) {
	t.Parallel()

	db := &testDB{
		t:                         nil,
		logger:                    nil,
		databaseName:              "",
		databaseTemplate:          "",
		url:                       nil,
		dsnNoPass:                 "",
		driver:                    pgxDriverName,
		mode:                      RunModeExternal,
		dsn:                       DefaultPostgresDSN,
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

	err := db.prepareOptions(pgxDriverName, []Option{
		WithMigrationsToVersion("migrations/pg/goose", GooseMigrateFactoryPGX, testInvalidMigrationVersion),
	})
	require.ErrorContains(t, err, "migration target version")
	require.ErrorContains(t, err, "migration version must be greater than 0")
}

// TestMigrationOpenErrorsMaskDSN verifies the factory does not expose a credential in an open error.
func TestMigrationOpenErrorsMaskDSN(t *testing.T) {
	t.Parallel()

	// Arrange.
	factory := GooseMigrateFactory("postgres", "unknown-testdock-driver")
	const dsn = "postgres://test:hide-me@localhost:5432/postgres"

	// Act.
	_, err := factory(t, dsn, ".", ctxlog.Must(ctxlog.WithTesting(t)))

	// Assert.
	require.ErrorContains(t, err, "unknown driver")
	require.NotContains(t, err.Error(), "hide-me")
}

// TestMigrateUpToVersionRequiresVersionedMigrator verifies the custom factory contract.
func TestMigrateUpToVersionRequiresVersionedMigrator(t *testing.T) {
	t.Parallel()

	err := migrateUpToVersion(context.Background(), upOnlyMigrator{}, testValidMigrationVersion)
	require.ErrorContains(t, err, "WithMigrationsToVersion")
	require.ErrorContains(t, err, "VersionedMigrator")
}

// upOnlyMigrator simulates a custom factory result that supports full migration only.
type upOnlyMigrator struct{}

// Up implements the existing Migrator contract without version-limited migration support.
func (upOnlyMigrator) Up(_ context.Context) error {
	return nil
}
