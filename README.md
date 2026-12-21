[![Go Reference](https://pkg.go.dev/badge/github.com/n-r-w/testdock.svg)](https://pkg.go.dev/github.com/n-r-w/testdock/v2)
[![Go Coverage](https://github.com/n-r-w/testdock/wiki/coverage.svg)](https://raw.githack.com/wiki/n-r-w/testdock/coverage.html)
![CI Status](https://github.com/n-r-w/testdock/actions/workflows/go.yml/badge.svg)

# TestDock

TestDock is a Go library that simplifies database testing by providing an easy way to create and manage test databases in realistic scenarios, instead of using mocks. It supports running tests against both Docker containers and external databases, with built-in support for MongoDB and various SQL databases.

## Features

- **Multiple Database Support**
  - MongoDB: `GetMongoDatabase` function
  - PostgreSQL: `GetPgxPool`, `GetPqConn`, and reusable migrated templates for `pgx` tests
  - MySQL: `GetMySQLConn` function
  - Any other SQL database supported by `database/sql` <https://go.dev/wiki/SQLDrivers>: `GetSQLConn` function

- **Flexible Test Environment**
  - Docker container support for isolated testing
  - External database support for CI/CD environments
  - Auto-mode that switches based on environment variables

- **Database Migration Support**
  - Integration with [goose](https://github.com/pressly/goose)
  - Integration with [golang-migrate](https://github.com/golang-migrate/migrate)
  - User provided migration tool
  - Automatic migration application during test setup

- **Robust Connection Handling**
  - Automatic retry mechanisms
  - Automatic selection of a free host port when deploying containers
  - Graceful cleanup after tests

## Installation

```bash
go get github.com/n-r-w/testdock/v2@latest
```

## Core Functions

- `GetPgxPool`: PostgreSQL connection pool (pgx driver)
- `NewPostgresTemplate`: Parent-owned migrated PostgreSQL source for fast physical clones
- `GetPqConn`: PostgreSQL connection (libpq driver)
- `GetMySQLConn`: MySQL connection
- `GetSQLConn`: Generic SQL database connection
- `GetMongoDatabase`: MongoDB database

## Usage

### Connection string format

The connection string format is driver-specific. For example:

- For PostgreSQL: `postgres://user:password@localhost:5432/database?sslmode=disable`
- For MySQL: `root:password@tcp(localhost:3306)/database?parseTime=true`
- For MongoDB: `mongodb://user:password@localhost:27017/database`

### Connection string purpose

Depending on the chosen mode (`WithMode`), the connection string is used differently:

#### `RunModeExternal`

- The connection string is used directly to connect to the database

#### `RunModeDocker`

- The connection string is used to generate the Docker container configuration
- The port value is used 1) as the port inside the container, 2) as the external access port to the database
- If this port is already taken on the host, then TestDock tries to find a free port by incrementing its value by 1 until a free port is found

#### `RunModeAuto` (used by default)

- If the environment variable `TESTDOCK_DSN_<DRIVER_NAME>` is not set, then TestDock chooses
the `RunModeDocker` mode and uses the input string as the container configuration
- If the environment variable `TESTDOCK_DSN_<DRIVER_NAME>` is set, then TestDock chooses
the `RunModeExternal` mode and uses the string from the environment variable to connect to the external database. In this case, the `dsn` parameter of the constructor function is ignored.
Thus, in this mode, the `dsn` parameter is used as a fallback if the environment variable is not set.

### Parallel tests

Each `Get...` call creates an independent temporary database, so the call can be made inside a test that uses `t.Parallel()`. Keep the returned resource in that test; do not share it with other tests. TestDock registers cleanup through `testing.TB.Cleanup`.

In Docker mode, calls with the same resolved DSN reuse one container and Docker assigns its host port. Use the returned `Informer` for the actual port. By default, TestDock admits up to four concurrent database lifecycle operations per DSN and test process. Separate `go test` package processes do not share the limiter.

When a parent test has many PostgreSQL children with identical migrations and initial data, use `NewPostgresTemplate`. The parent prepares one source database, and each child receives an isolated physical clone through `PostgresTemplate.GetPgxPool`. The source remains alive until the parent and all its subtests complete.

### PostgreSQL Example (using pgx)

```go
import (
    "testing"

    "github.com/n-r-w/testdock/v2"
)

func TestDatabase(t *testing.T) {
    t.Parallel()

    pool, _ := testdock.GetPgxPool(t,
        testdock.DefaultPostgresDSN,
        testdock.WithMigrations("migrations", testdock.GooseMigrateFactoryPGX),
    )

    // Prepare isolated data, run the code under test, and assert through pool.
    // The pool and temporary database are cleaned up automatically.
}
```

### Reusing PostgreSQL migrations across parallel tests

```go
import (
    "testing"

    "github.com/jackc/pgx/v5/pgxpool"
    "github.com/n-r-w/testdock/v2"
)

func TestDatabaseGroup(t *testing.T) {
    template := testdock.NewPostgresTemplate(
        t,
        testdock.DefaultPostgresDSN,
        testdock.WithPostgresTemplateOptions(
            testdock.WithMigrations("migrations", testdock.GooseMigrateFactoryPGX),
        ),
        testdock.WithPostgresTemplateSetup(func(
            tb testing.TB,
            pool *pgxpool.Pool,
            _ testdock.Informer,
        ) {
            // Add shared seed data once. The setup pool is closed before cloning starts.
        }),
    )

    for _, name := range []string{"first", "second"} {
        t.Run(name, func(t *testing.T) {
            t.Parallel()

            pool, _ := template.GetPgxPool(t)
            // Mutations are isolated from every other clone.
        })
    }
}
```

`WithPostgresTemplateOptions` applies existing database options only to the source. Automatic migrations and `WithPostgresTemplateSetup` run once. PostgreSQL requires the source database to have no open connections while it is copied, so TestDock closes the setup pool before returning the template.

`CREATE DATABASE ... TEMPLATE` copies database objects and data, but PostgreSQL does not copy database-level `GRANT` permissions or settings created through `ALTER DATABASE`.

#### Sharing PostgreSQL templates across top-level tests

Keep a `NewSharedPostgresTemplate(dsn, options...)` descriptor at package scope and call its `GetPgxPool(t)` from each test. Use `RunMain` to retain the Docker server across sequential tests. To share templates across processes, point all processes at the same external PostgreSQL server and admin database; an advisory lock coordinates publication there. Supply `WithPostgresTemplateKey(key)` when using `WithPostgresTemplateSetup`. A cold setup holds one database-operation slot; seed using the supplied pool instead of calling database helpers on the same DSN from the callback.

For tests at different migration boundaries, use `NewPostgresVersionedTemplates(dsn, dir, factory, options...)` and call `GetPgxPool(t, version)`. A new version copies the highest matching earlier template known to the process and applies only pending migrations through the requested version. The factory must support `UpTo` and respect the copied migration history. Pass database options through `WithVersionedTemplateOptions` and identity through `WithVersionedTemplateKey`.

Template names include the migration file contents and configured admin database. Use distinct template keys for different migration factories or setup behavior on the same files. In both Docker and external mode, each test's clone is dropped when it ends. Published templates remain on the server for reuse; use a test-only external server and remove unused `td_tpl_*` databases when no tests are using them.

### MongoDB Example

```go
import (
    "testing"
    "github.com/n-r-w/testdock/v2"
)

func TestMongoDB(t *testing.T) {
    // Get a connection to a test database
    db, _ := testdock.GetMongoDatabase(t, testdock.DefaultMongoDSN,
        testdock.WithMode(testdock.RunModeDocker),
        testdock.WithMigrations("migrations", testdock.GolangMigrateFactory),
    )

    // Use the database for your tests
    // The database will be automatically cleaned up after the test
}
```

## Configuration

### Environment Variables, used by `RunModeAuto`

- `TESTDOCK_DSN_PGX`, `TESTDOCK_DSN_POSTGRES` - PostgreSQL-specific connection strings
- `TESTDOCK_DSN_MYSQL` - MySQL-specific connection string
- `TESTDOCK_DSN_MONGODB` - MongoDB-specific connection string
- `TESTDOCK_DSN_<DRIVER_NAME>` - Custom connection string for a specific driver

### Retry and Connection Handling

- `WithRetryTimeout(duration)`: Cap the exponential backoff interval before jitter (default 3s). Must be less than the total retry duration.
- `WithTotalRetryDuration(duration)`: Configure total retry duration (default 30s). Must be greater than retryTimeout
- `WithCloseTimeout(duration)`: Configure cleanup timeout for closing returned resources (default 30s). Must be greater than 0. It covers `pgxpool.Pool.Close`, `sql.DB.Close`, and `mongo.Client.Disconnect`. It does not cover SQL `DROP DATABASE`, MongoDB `Drop`, or Docker cleanup.

Readiness backoff starts at up to 50 ms. PostgreSQL operations retry capacity errors (`53300`), and template cloning and publication retry busy-source errors (`55006`). Migration execution itself is never retried. Exhausted database cleanup errors are logged without changing the test result.

### Docker Configuration

- `WithDockerSocketEndpoint(endpoint)`: Custom Docker daemon socket
- `WithDockerPort(port)`: Override the container-side port; the host port is assigned dynamically.
- `WithDockerCmd(cmd)`: Override the container command. Use `WithDockerCmd(nil)` to retain the image's CMD.
- `WithDockerTmpfs(mounts)`: Specify tmpfs mounts by container path.
- `WithUnsetProxyEnv(bool)`: Unset proxy environment variables

Only PostgreSQL drivers using the official `postgres` repository get the default disposable-container tuning: `max_connections=1000`, `fsync=off`, `full_page_writes=off`, `synchronous_commit=off`, and `checkpoint_timeout=1h`. These settings trade crash durability for speed and do not apply to external servers or custom images.

Use `func TestMain(m *testing.M) { os.Exit(testdock.RunMain(m)) }` to reuse containers across sequential tests. Completed test databases are still dropped; published templates remain available until the container is removed. If you already manage the lifecycle in `TestMain`, call `KeepDockerResources()` before the tests and `CloseDockerResources()` after their cleanups.

If close timeout is reached, the test fails and later cleanup functions continue. A timeout usually means the test leaked a connection: `Rows` was not closed, `QueryRow` was used without `Scan`, or a transaction was not finished.

### Database Options

- `WithMaxParallelOperations(n)`: Override the per-DSN limit with a positive value. A positive `TESTDOCK_MAX_PARALLEL_OPERATIONS` sets the default instead of `DefaultMaxParallelDatabaseOperations` (4). Explicit overrides apply to all callers sharing that DSN.
- `WithConnectDatabase(name)`: Override connection database
- `WithPrepareCleanUp(func)`: Custom cleanup handlers. The default is empty, but `GetPgxPool` and `GetPqConn` functions use it to automatically apply cleanup handlers to disconnect all users from the database before cleaning up.
- `WithLogger(logger)`: Custom logging implementation

### Default connection strings

- `DefaultPostgresDSN`: Default PostgreSQL connection string
- `DefaultMySQLDSN`: Default MySQL connection string
- `DefaultMongoDSN`: Default MongoDB connection string

## Migrations

Goose and golang-migrate verbose output is disabled by default. Set `TESTDOCK_VERBOSE_MIGRATIONS=1` to enable it, or override the environment with `GooseMigrateFactoryWithVerbose` or `NewGolangMigrateLoggerWithVerbose`.

### Goose Migrations (SQL databases only)

<https://github.com/pressly/goose>

Parallel tests must not use Goose package-level state APIs such as `goose.SetDialect`, `goose.SetBaseFS`, `goose.Up*`, or `goose.Down*`. Use `WithMigrations`, `WithMigrationsToVersion`, `ApplyMigrations`, `ApplyMigrationsToVersion`, `RollbackMigrations`, or `RollbackMigrationsToVersion`. Each built-in Goose operation uses a separate provider for its temporary database.

```go
 db, _ := GetPqConn(t,
    "postgres://postgres:secret@127.0.0.1:5432/postgres?sslmode=disable",
    testdock.WithMigrations("migrations/pg/goose", testdock.GooseMigrateFactoryPQ),
    testdock.WithDockerImage("17.2"),
 )
```

### Golang-Migrate Migrations (SQL databases and MongoDB)

<https://github.com/golang-migrate/migrate>

```go
db, _ := GetMongoDatabase(t,
    testdock.DefaultMongoDSN,
    testdock.WithDockerRepository("mongo"),
    testdock.WithDockerImage("6.0.20"),
    testdock.WithMigrations("migrations/mongodb", testdock.GolangMigrateFactory),
 )
```

### Rolling back migrations

Use rollback helpers to test down scripts in a temporary SQL database created by TestDock. Rollback is not required for cleanup: TestDock drops the temporary database after the test. These helpers are not intended for MongoDB or databases created outside TestDock.

- `RollbackMigrations(t, dsn, migrationsDir, factory)` rolls back all applied migrations in reverse order.
- `RollbackMigrationsToVersion(t, dsn, migrationsDir, factory, version)` rolls back migrations newer than `version`. The version must be a positive numeric file prefix, including timestamp prefixes. Use `RollbackMigrations` for a full rollback rather than passing zero.

Both helpers support the built-in Goose and golang-migrate factories. A target at or above the database version does not apply migrations. Repeating a full rollback on an empty migration history succeeds. If a target below the database version is missing from the migration files, the selected migration library determines the result.

```go
func TestMigrationRollback(t *testing.T) {
    t.Parallel()

    _, info := testdock.GetPgxPool(t, testdock.DefaultPostgresDSN,
        testdock.WithMigrations("migrations", testdock.GooseMigrateFactoryPGX),
    )

    // Keep migration 1 and roll back all newer migrations.
    testdock.RollbackMigrationsToVersion(t, info.DSN(), "migrations", testdock.GooseMigrateFactoryPGX, 1)

    // Roll back the remaining migration, then apply the complete schema again.
    testdock.RollbackMigrations(t, info.DSN(), "migrations", testdock.GooseMigrateFactoryPGX)
    testdock.ApplyMigrations(t, info.DSN(), "migrations", testdock.GooseMigrateFactoryPGX)
}
```

Invalid inputs, unsupported custom migrators, and rollback or close failures fail the test with the cause. Built-in rollback operations close their migration resources before returning or failing the test, including after SQL errors. Migration and close errors are preserved together. Rollback helpers retry PostgreSQL connection setup on SQLSTATE `53300` with the default retry settings; they never retry migration execution.

### Custom Migrations

You can also use a custom migration tool implementing the `testdock.MigrateFactory` interface.

Custom factories used for rollback must return a migrator that also implements `testdock.RollbackMigrator`:

```go
type RollbackMigrator interface {
    Down(ctx context.Context) error
    DownTo(ctx context.Context, version int64) error
}
```

`Down` and `DownTo` must close their resources before returning, including on failure, and preserve migration and close errors with `errors.Join`. Do not defer resource release to `testing.TB.Cleanup`, because open migration connections can prevent database deletion. `DownTo` must never apply migrations. Existing factories that implement only `Migrator` or `VersionedMigrator` remain usable for applying migrations; rollback helpers fail with a diagnostic naming `RollbackMigrator`.

## Requirements

- Go 1.26 or higher
- Docker (when using `RunModeDocker` or `RunModeAuto`)

## License

MIT License - see LICENSE for details
