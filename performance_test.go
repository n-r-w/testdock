package testdock

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/n-r-w/ctxlog"
	"github.com/ory/dockertest/v3"
	"github.com/ory/dockertest/v3/docker"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// runMainProbeEnv supplies a file where the subprocess can report its Docker container ID.
const runMainProbeEnv = "TESTDOCK_RUNMAIN_PROBE"

// TestMain exercises RunMain when launched as a probe, leaving normal package tests unchanged.
func TestMain(m *testing.M) {
	if os.Getenv(runMainProbeEnv) != "" {
		os.Exit(RunMain(m))
	}
	os.Exit(m.Run())
}

// TestRunMainReleasesDockerResources checks that subprocess shutdown removes the retained container.
func TestRunMainReleasesDockerResources(t *testing.T) {
	if file := os.Getenv(runMainProbeEnv); file != "" {
		// In the subprocess the first test releases its lease before the second starts.
		t.Run("create", func(t *testing.T) {
			_, info := GetPgxPool(t, DefaultPostgresDSN, WithMode(RunModeDocker), WithDockerImage(testPostgresImage))
			require.NoError(t, os.WriteFile(file, []byte(info.(*testDB).dockerContainerID), 0o600))
		})
		t.Run("reuse", func(t *testing.T) {
			id, err := os.ReadFile(file)
			require.NoError(t, err)
			_, info := GetPgxPool(t, DefaultPostgresDSN, WithMode(RunModeDocker), WithDockerImage(testPostgresImage))
			require.Equal(t, string(id), info.(*testDB).dockerContainerID)
		})
		return
	}

	// Arrange.
	file := filepath.Join(t.TempDir(), "container")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRunMainReleasesDockerResources$")
	cmd.Env = append(os.Environ(), runMainProbeEnv+"="+file)

	// Act.
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)

	// Assert.
	id, err := os.ReadFile(file)
	require.NoError(t, err)
	dockerPool, err := dockertest.NewPool("")
	require.NoError(t, err)
	_, err = dockerPool.Client.InspectContainer(string(id))
	require.ErrorAs(t, err, new(*docker.NoSuchContainer))
}

// TestDockerPerformanceOptions verifies port assignment, server flags and retained leases.
func TestDockerPerformanceOptions(t *testing.T) {
	// Arrange.
	KeepDockerResources()
	defer CloseDockerResources()
	var port int
	var containerID, previousDatabase string
	options := []Option{WithMode(RunModeDocker), WithDockerImage(testPostgresImage),
		WithDockerCmd([]string{"postgres", "-c", "max_connections=123"}),
		WithDockerTmpfs(map[string]string{"/run/testdock": "rw"})}

	// Act.
	t.Run("first", func(t *testing.T) {
		pool, info := GetPgxPool(t, DefaultPostgresDSN, options...)
		port = info.Port()
		containerID = info.(*testDB).dockerContainerID
		previousDatabase = info.DatabaseName()
		var capacity string
		require.NoError(t, pool.QueryRow(t.Context(), "SHOW max_connections").Scan(&capacity))
		require.Equal(t, "123", capacity)
	})
	t.Run("second", func(t *testing.T) {
		pool, info := GetPgxPool(t, DefaultPostgresDSN, options...)
		// Assert.
		require.NotEqual(t, 5432, port)
		require.Equal(t, port, info.Port())
		require.Equal(t, containerID, info.(*testDB).dockerContainerID)
		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			"SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", previousDatabase).Scan(&exists))
		require.False(t, exists)
	})

	dockerPool, err := dockertest.NewPool("")
	require.NoError(t, err)
	container, err := dockerPool.Client.InspectContainer(containerID)
	require.NoError(t, err)
	require.Equal(t, "rw", container.HostConfig.Tmpfs["/run/testdock"])
	CloseDockerResources()
	_, err = dockerPool.Client.InspectContainer(containerID)
	require.Error(t, err)
}

// TestSharedPostgresTemplateReusesSetup verifies independent descriptors share setup but not child data.
func TestSharedPostgresTemplateReusesSetup(t *testing.T) {
	// Arrange.
	KeepDockerResources()
	t.Cleanup(CloseDockerResources)
	var calls atomic.Int32
	makeTemplate := func(key string) *SharedPostgresTemplate {
		return NewSharedPostgresTemplate(DefaultPostgresDSN, WithPostgresTemplateKey(key),
			WithPostgresTemplateOptions(WithMode(RunModeDocker), WithDockerImage(testPostgresImage), WithMaxParallelOperations(1)),
			WithPostgresTemplateSetup(func(tb testing.TB, p *pgxpool.Pool, _ Informer) {
				calls.Add(1)
				_, err := p.Exec(tb.Context(), "CREATE TABLE seed (id int); INSERT INTO seed VALUES (1)")
				require.NoError(tb, err)
			}))
	}
	first, second := makeTemplate(t.Name()), makeTemplate(t.Name())

	// Act.
	t.Run("parallel", func(t *testing.T) {
		for _, descriptor := range []*SharedPostgresTemplate{first, second, makeTemplate(t.Name())} {
			t.Run("clone", func(t *testing.T) {
				t.Parallel()
				pool, _ := descriptor.GetPgxPool(t)
				var count int
				require.NoError(t, pool.QueryRow(t.Context(), "SELECT count(*) FROM seed").Scan(&count))
				require.Equal(t, 1, count)
				_, err := pool.Exec(t.Context(), "DELETE FROM seed")
				require.NoError(t, err)
			})
		}
	})

	// Assert.
	require.EqualValues(t, 2, calls.Load())
	makeTemplate(t.Name() + "-changed").GetPgxPool(t)
	require.EqualValues(t, 3, calls.Load())
}

// TestPostgresVersionedTemplatesCascade verifies delta migrations inherit the preceding database.
func TestPostgresVersionedTemplatesCascade(t *testing.T) {
	t.Parallel()

	// Arrange.
	dir := t.TempDir()
	scripts := map[string]string{
		"1_base.sql":  "CREATE TABLE chain (id int); INSERT INTO chain VALUES (1);",
		"2_delta.sql": "INSERT INTO chain VALUES (2);",
		"3_delta.sql": "INSERT INTO chain VALUES (3);",
	}
	for name, script := range scripts {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("-- +goose Up\n"+script), 0o600))
	}
	var previousVersions []int64
	factory := func(tb testing.TB, dsn, migrationsDir string, logger ctxlog.ILogger) (Migrator, error) {
		previousVersions = append(previousVersions, gooseHistoryVersion(tb, dsn))
		return GooseMigrateFactoryPGX(tb, dsn, migrationsDir, logger)
	}
	template := NewPostgresVersionedTemplates(DefaultPostgresDSN, dir, factory,
		WithVersionedTemplateKey(t.Name()),
		WithVersionedTemplateOptions(WithMode(RunModeDocker), WithDockerImage(testPostgresImage)))

	// Act: Build the chain before taking more clones of its highest version.
	for _, version := range []int64{1, 2, 3} {
		checkVersionedClone(t, template, version)
	}
	for range 2 {
		t.Run("clone", func(t *testing.T) {
			t.Parallel()
			checkVersionedClone(t, template, 3)
		})
	}

	// Assert: Only version 1 starts empty; subsequent migrations inherit the prior history.
	t.Cleanup(func() { require.Equal(t, []int64{0, 1, 2}, previousVersions) })
}

// gooseHistoryVersion examines the state present before a migration factory runs.
func gooseHistoryVersion(tb testing.TB, dsn string) int64 {
	tb.Helper()
	conn, err := pgx.Connect(tb.Context(), dsn)
	require.NoError(tb, err)
	defer func() { _ = conn.Close(context.Background()) }()

	var hasHistory bool
	require.NoError(tb, conn.QueryRow(tb.Context(), "SELECT to_regclass('goose_db_version') IS NOT NULL").Scan(&hasHistory))
	if !hasHistory {
		return 0
	}
	var version int64
	require.NoError(tb, conn.QueryRow(tb.Context(), "SELECT max(version_id) FROM goose_db_version").Scan(&version))
	return version
}

// checkVersionedClone verifies an isolated clone retains precisely the requested migration boundary.
func checkVersionedClone(t *testing.T, template *PostgresVersionedTemplates, version int64) {
	t.Helper()
	pool, _ := template.GetPgxPool(t, version)
	var count int64
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT count(*) FROM chain").Scan(&count))
	assert.Equal(t, version, count)
	_, err := pool.Exec(t.Context(), "DELETE FROM chain")
	require.NoError(t, err)
}

// TestMigrationVerbosity verifies default silence, environment opt-in and explicit override.
func TestMigrationVerbosity(t *testing.T) {
	// Arrange.
	t.Setenv("TESTDOCK_VERBOSE_MIGRATIONS", "")

	// Act and assert.
	require.False(t, NewGolangMigrateLogger(nil).Verbose())
	t.Setenv("TESTDOCK_VERBOSE_MIGRATIONS", "1")
	require.True(t, NewGolangMigrateLogger(nil).Verbose())
	require.False(t, NewGolangMigrateLoggerWithVerbose(nil, false).Verbose())
}

// TestGooseMigrationVerbosity verifies both explicit and environment-driven Goose output.
func TestGooseMigrationVerbosity(t *testing.T) {
	// Arrange.
	_, info := GetPgxPool(t, DefaultPostgresDSN, WithMode(RunModeDocker), WithDockerImage(testPostgresImage))
	const directory = "migrations/pg/goose"
	buffer := &zaptest.Buffer{}
	logger := ctxlog.Must(ctxlog.WithTesting(t), ctxlog.WithTestBuffer(buffer))
	defaultFactory := GooseMigrateFactory(goose.DialectPostgres, pgxDriverName)
	explicitFactory := GooseMigrateFactoryWithVerbose(goose.DialectPostgres, pgxDriverName, true)
	t.Setenv("TESTDOCK_VERBOSE_MIGRATIONS", "")

	// Act and assert: an empty destination applies pending migrations without logging by default.
	migrator, err := defaultFactory(t, info.DSN(), directory, logger)
	require.NoError(t, err)
	require.NoError(t, migrator.Up(t.Context()))
	require.Empty(t, buffer.String())

	// Use new destinations so each opt-in applies pending migrations.
	for _, factory := range []MigrateFactory{explicitFactory, defaultFactory} {
		_, target := GetPgxPool(t, DefaultPostgresDSN, WithMode(RunModeDocker), WithDockerImage(testPostgresImage))
		migrator, err = factory(t, target.DSN(), directory, logger)
		require.NoError(t, err)
		require.NoError(t, migrator.Up(t.Context()))
		require.NotEmpty(t, buffer.String())
		buffer.Reset()
		t.Setenv("TESTDOCK_VERBOSE_MIGRATIONS", "1")
	}
}

// TestParallelOperationOptions verifies environment defaults and explicit validation.
func TestParallelOperationOptions(t *testing.T) {
	// Arrange.
	t.Setenv("TESTDOCK_MAX_PARALLEL_OPERATIONS", "2")

	// Act and assert.
	db := newDatabaseConfig(t, pgxDriverName, DefaultPostgresDSN)
	require.NoError(t, db.prepareOptions(pgxDriverName, []Option{WithMode(RunModeExternal)}))
	require.Equal(t, 2, db.maxParallelOperations)
	require.NoError(t, db.prepareOptions(pgxDriverName, []Option{WithMaxParallelOperations(1)}))
	require.Equal(t, 1, db.maxParallelOperations)
	require.Error(t, db.prepareOptions(pgxDriverName, []Option{WithMaxParallelOperations(0)}))
}
