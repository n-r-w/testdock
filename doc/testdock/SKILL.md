---
name: testdock
description: Guidelines for using `github.com/n-r-w/testdock/v2` package.
metadata:
  version: "1.5"
---

<testdock name="github.com/n-r-w/testdock/v2 guidelines">
  <instructions>
    1. Use GetPgxPool, GetPqConn, GetMySQLConn, GetSQLConn, GetMongoDatabase, or GetMongoDatabaseV2 according to the database driver.
    2. Each Get... call creates a separate independent temporary database with a unique name.
    3. It is safe to call Get... from t.Parallel() tests; separate databases prevent database state conflicts between tests.
    4. Do not add manual cleanup for resources returned by Get...; testdock registers tb.Cleanup for database cleanup and connection closing. Down migrations are NOT REQUIRED - testdock automatically drops the temporary database after test completion.
    5. Use the returned Informer when the test needs the real DSN, Host, Port, or DatabaseName.
    6. RunModeAuto is the default: TESTDOCK_DSN_<DRIVER_NAME> selects an external database; otherwise testdock starts Docker.
    7. Use WithMode only when the test must force RunModeDocker or RunModeExternal.
    8. Use WithMigrations(dir, factory) to apply all migrations.
    9. Use WithMigrationsToVersion(dir, factory, version) to apply migrations only up to a target version.
    10. Use ApplyMigrations(t, dsn, dir, factory) to apply all pending migrations to an existing temporary database.
    11. Use ApplyMigrationsToVersion(t, dsn, dir, factory, version) to apply pending migrations up to and including version.
    12. Always pass migrationsDir and MigrateFactory together.
    13. Use GooseMigrateFactoryPGX, GooseMigrateFactoryPQ, GooseMigrateFactoryMySQL, GolangMigrateFactory, or a custom MigrateFactory.
    14. Use Docker options only to override defaults: WithDockerRepository, WithDockerImage, WithDockerPort (container side), WithDockerSocketEndpoint, WithDockerEnv, WithDockerCmd, WithDockerTmpfs, and WithUnsetProxyEnv. Get the Docker-assigned host port from Informer. Use RunMain in TestMain to reuse containers across sequential tests, or pair KeepDockerResources with CloseDockerResources before exiting.
    15. Use WithRetryTimeout to cap the exponential backoff interval before jitter and WithTotalRetryDuration to bound retries. PostgreSQL retries SQLSTATE 53300 on capacity errors and 55006 during template cloning and publication. Migration execution is never retried. Exhausted database cleanup errors are logged without failing the test.
    16. Use WithCloseTimeout only for slow cleanup; close timeout must be greater than 0.
    17. Parallel tests MUST NOT use Goose package-level state APIs (goose.SetDialect, goose.SetBaseFS, goose.Up*, goose.Down*). Use WithMigrations, WithMigrationsToVersion, ApplyMigrations, ApplyMigrationsToVersion, RollbackMigrations, or RollbackMigrationsToVersion instead. Built-in Goose operations use a separate provider for each temporary database.
    18. Use RollbackMigrations(t, dsn, dir, factory) to test all down scripts in a TestDock temporary SQL database. Use RollbackMigrationsToVersion(t, dsn, dir, factory, version) to retain migrations at or below a positive numeric file prefix, including timestamps. A target at or above the database version does not apply migrations. Use full rollback instead of version zero. Both helpers support built-in Goose and golang-migrate factories, close rollback resources before returning or failing the test, and preserve rollback and close errors together. They retry PostgreSQL connection setup on SQLSTATE 53300 with default retry settings, but never retry migration execution. MongoDB and databases created outside TestDock are outside their scope.
    19. When child PostgreSQL pgx tests use identical migrations and initial data, create one PostgresTemplate with the parent testing.TB. Pass source database options through WithPostgresTemplateOptions; they execute once.
    20. Use WithPostgresTemplateSetup for one-time shared seed data after automatic migrations. The callback MUST NOT retain source database connections after it returns because PostgreSQL requires a connection-free source while cloning.
    21. Call PostgresTemplate.GetPgxPool with each child testing.TB. Every call returns an isolated physical clone and registers child cleanup; parallel child calls are safe.
    22. Do not share one PostgresTemplate between tests that require different migration versions, initial data, or migration-transition state. Use a separate template for each identical starting state or the standard per-test helpers.
    23. Database creation, migrations, and cleanup share a per-process, per-DSN limit. Use WithMaxParallelOperations to override it explicitly or set a positive TESTDOCK_MAX_PARALLEL_OPERATIONS to override the default of four.
    24. Custom factories used for rollback MUST return a RollbackMigrator with Down(ctx) error and DownTo(ctx, version int64) error. Each operation MUST close its resources before returning, preserve operation and close errors with errors.Join, and never apply forward migrations. Do not register migrator cleanup with tb.Cleanup because retained connections can prevent database deletion. Factories without RollbackMigrator remain usable for applying migrations; rollback helpers fail with a clear diagnostic.
    25. To reuse a PostgreSQL template, store a NewSharedPostgresTemplate descriptor at package scope and call GetPgxPool from each test. Use RunMain for sequential Docker tests or a common external PostgreSQL server and admin database for cross-process reuse. WithPostgresTemplateSetup requires a non-empty WithPostgresTemplateKey; seed through its supplied pool rather than calling database helpers on the same DSN. Use NewPostgresVersionedTemplates for incremental snapshots and pass database options through WithVersionedTemplateOptions.
    26. Use distinct WithPostgresTemplateKey or WithVersionedTemplateKey values for different migration factories or setup behavior over the same files. Each test's clone is dropped in Docker and external mode; published templates remain for reuse. Use test-only external servers and remove unused templates only when no tests are using them.
    27. Set TESTDOCK_VERBOSE_MIGRATIONS=1 to enable verbose migration output. Use GooseMigrateFactoryWithVerbose or NewGolangMigrateLoggerWithVerbose to override the environment explicitly.
  </instructions>
  <examples>
    ```go
    func TestRepository(t *testing.T) {
        t.Parallel()

        pool, _ := testdock.GetPgxPool(
            t,
            testdock.DefaultPostgresDSN,
            testdock.WithMigrations("{migrations directory}", testdock.GooseMigrateFactoryPGX),
        )

        // {Prepare isolated test data through pool.}
        // {Run code under test with pool.}
        // {Assert results through pool.}
    }
    ```

    ```go
    func TestRepositoryGroup(t *testing.T) {
        template := testdock.NewPostgresTemplate(
            t,
            testdock.DefaultPostgresDSN,
            testdock.WithPostgresTemplateOptions(
                testdock.WithMigrations("{migrations directory}", testdock.GooseMigrateFactoryPGX),
            ),
        )

        for _, name := range []string{"first", "second"} {
            t.Run(name, func(t *testing.T) {
                t.Parallel()

                pool, _ := template.GetPgxPool(t)
                // {Run the test with an isolated clone through pool.}
            })
        }
    }
    ```
  </examples>
</testdock>
