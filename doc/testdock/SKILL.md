---
name: testdock
description: "Applies when writing, changing, or reviewing Go database tests using github.com/n-r-w/testdock/v2."
metadata:
  version: "1.6"
---

<testdock name="github.com/n-r-w/testdock/v2 guidelines">

<core>
1. Choose `GetPgxPool`, `GetPqConn`, `GetMySQLConn`, `GetSQLConn`, `GetMongoDatabase`, or `GetMongoDatabaseV2` according to the database driver.
2. Each `Get...` call creates an isolated temporary database with a unique name, so calling `Get...` from `t.Parallel()` tests is safe without state conflicts.
3. Do not add manual cleanup for resources returned by `Get...`: `testdock` registers `tb.Cleanup` to close connections and drop the temporary database automatically, so down migrations are not required for test cleanup.
4. Use the returned `Informer` when a test needs the real `DSN`, `Host`, `Port`, or `DatabaseName`.
5. `RunModeAuto` is the default: `TESTDOCK_DSN_<DRIVER_NAME>` selects an external database; otherwise `testdock` starts Docker. Use `WithMode` only when a test must force `RunModeDocker` or `RunModeExternal`.
</core>

<migrations>
1. Use `WithMigrations(dir, factory)` to apply all migrations on creation, or `WithMigrationsToVersion(dir, factory, version)` to stop at a target version.
2. Use `ApplyMigrations(t, dsn, dir, factory)` to apply all pending migrations to an existing temporary database, or `ApplyMigrationsToVersion(t, dsn, dir, factory, version)` to apply pending migrations up to and including `version`.
3. Pass `migrationsDir` and `MigrateFactory` together; use `GooseMigrateFactoryPGX`, `GooseMigrateFactoryPQ`, `GooseMigrateFactoryMySQL`, `GolangMigrateFactory`, or a custom `MigrateFactory`.
4. To enable verbose migration output, set `TESTDOCK_VERBOSE_MIGRATIONS=1`; to override the environment explicitly, use `GooseMigrateFactoryWithVerbose` or `NewGolangMigrateLoggerWithVerbose`.
5. In parallel tests, do not use Goose package-level state APIs (`goose.SetDialect`, `goose.SetBaseFS`, `goose.Up*`, `goose.Down*`). Use `WithMigrations`, `WithMigrationsToVersion`, `ApplyMigrations`, `ApplyMigrationsToVersion`, `RollbackMigrations`, or `RollbackMigrationsToVersion` instead; built-in Goose operations use a separate provider per temporary database.
6. Use `RollbackMigrations(t, dsn, dir, factory)` to run all down scripts in a `testdock` temporary SQL database, or `RollbackMigrationsToVersion(t, dsn, dir, factory, version)` to retain migrations at or below a positive numeric file prefix (including timestamps). A target at or above the current database version does not apply forward migrations; use `RollbackMigrations` instead of version `0`.
7. Built-in rollback helpers support built-in Goose and `golang-migrate` factories, close rollback resources before returning or failing the test, preserve rollback and close errors together, and retry PostgreSQL connection setup on SQLSTATE `53300` with default retry settings (never retrying migration execution). MongoDB and databases created outside `testdock` are outside their scope.
8. Custom factories used for rollback must return a `RollbackMigrator` implementing `Down(ctx) error` and `DownTo(ctx, version int64) error`. Each operation must close its resources before returning, preserve operation and close errors with `errors.Join`, and never apply forward migrations. Do not register migrator cleanup with `tb.Cleanup` because retained connections can prevent database deletion. Factories without `RollbackMigrator` remain usable for applying migrations; rollback helpers fail with a clear diagnostic.
</migrations>

<docker_and_runtime>
1. Use Docker override options only when defaults are insufficient: `WithDockerRepository`, `WithDockerImage`, `WithDockerPort` (container side), `WithDockerSocketEndpoint`, `WithDockerEnv`, `WithDockerCmd`, `WithDockerTmpfs`, and `WithUnsetProxyEnv`. Read the Docker-assigned host port from `Informer`.
2. To reuse Docker containers across sequential tests, use `RunMain` in `TestMain`, or pair `KeepDockerResources` with `CloseDockerResources` before process exit.
3. Use `WithRetryTimeout` to cap the exponential backoff interval before jitter and `WithTotalRetryDuration` to bound retries. PostgreSQL retries SQLSTATE `53300` on capacity errors and `55006` during template cloning and publication; migration execution is never retried, and exhausted database cleanup errors are logged without failing the test.
4. Use `WithCloseTimeout` only for slow cleanup; the timeout must be greater than `0`.
5. Database creation, migrations, and cleanup share a per-process, per-DSN concurrency limit (default `4`). Override it explicitly with `WithMaxParallelOperations` or with a positive `TESTDOCK_MAX_PARALLEL_OPERATIONS`.
</docker_and_runtime>

<postgres_templates>
1. When child PostgreSQL `pgx` tests share identical migrations and initial data, create one `PostgresTemplate` with the parent `testing.TB` and pass one-time source options through `WithPostgresTemplateOptions`.
2. Use `WithPostgresTemplateSetup` for one-time shared seed data after automatic migrations. Do not retain source database connections after the callback returns because PostgreSQL requires a connection-free source while cloning.
3. Call `PostgresTemplate.GetPgxPool` with each child `testing.TB` to obtain an isolated physical clone with child cleanup; parallel child calls are safe.
4. Do not share one `PostgresTemplate` across tests that need different migration versions, initial data, or migration-transition state; use a separate template per starting state or the standard per-test helpers.
5. To reuse a PostgreSQL template across tests or processes, store a `NewSharedPostgresTemplate` descriptor at package scope and call `GetPgxPool` from each test, using `RunMain` for sequential Docker tests or a common external PostgreSQL server and admin database for cross-process reuse.
6. When combining `WithPostgresTemplateSetup` with a shared template, pass a non-empty `WithPostgresTemplateKey` and seed through the callback's supplied pool rather than calling database helpers on the same DSN.
7. For incremental migration snapshots, use `NewPostgresVersionedTemplates` and pass database options through `WithVersionedTemplateOptions`.
8. Use distinct `WithPostgresTemplateKey` or `WithVersionedTemplateKey` values when different migration factories or setup callbacks operate over the same migration files.
9. Each test's clone is dropped in both Docker and external mode, while published templates remain for reuse. Use test-only external servers and remove unused templates only when no tests are using them.
</postgres_templates>

<examples>
Paths in this skill are relative to this skill's directory.
Read `assets/examples.md` on demand for Go test examples (`GetPgxPool` with migrations and `PostgresTemplate` cloning for parallel subtests).
</examples>

</testdock>
