package testdock

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const (
	// templateProbeModeEnv selects the setup behavior in the test subprocess.
	templateProbeModeEnv = "TESTDOCK_TEMPLATE_PROBE_MODE"
	// templateProbeDSNEnv points the subprocess at the parent's isolated server.
	templateProbeDSNEnv = "TESTDOCK_TEMPLATE_PROBE_DSN"
	// templateProbeKey identifies the shared source used by both processes.
	templateProbeKey = "testdock-subprocess-probe"
)

// TestSharedPostgresTemplateAcrossProcesses verifies publication is durable and failed setup leaves no staging database.
func TestSharedPostgresTemplateAcrossProcesses(t *testing.T) {
	if mode := os.Getenv(templateProbeModeEnv); mode != "" {
		runTemplateProbe(t, mode)
		return
	}

	// Arrange: Own a Docker lease while callers in other processes use the server in external mode.
	admin, info := GetPgxPool(t, DefaultPostgresDSN, WithDockerImage(testPostgresImage), WithMode(RunModeDocker))
	url, err := parseURL(info.DSN())
	require.NoError(t, err)
	dsn := url.replaceDatabase("postgres").string(false)
	probe := func(mode string) ([]byte, error) {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSharedPostgresTemplateAcrossProcesses$", "-test.timeout=30s")
		cmd.Env = append(os.Environ(), templateProbeModeEnv+"="+mode, templateProbeDSNEnv+"="+dsn, "TESTDOCK_DSN_PGX="+dsn)
		return cmd.CombinedOutput()
	}

	// Act and assert: A setup failure drops the staging database before the subprocess exits.
	output, err := probe("fail")
	require.Error(t, err)
	require.Contains(t, string(output), "intentional template setup failure")
	require.NotContains(t, string(output), "template lock left held")
	output, err = probe("nonfatal")
	require.Error(t, err)
	require.Contains(t, string(output), "intentional nonfatal template setup failure")
	require.NotContains(t, string(output), "template lock left held")
	var leftovers int
	require.NoError(t, admin.QueryRow(t.Context(),
		"SELECT count(*) FROM pg_database WHERE datname LIKE 'td_stg_%' OR datname LIKE 'td_tpl_%'").Scan(&leftovers))
	require.Zero(t, leftovers)

	// A later process can publish the same fingerprint and another process clones without running setup.
	output, err = probe("build")
	require.NoError(t, err, "%s", output)
	output, err = probe("reuse")
	require.NoError(t, err, "%s", output)
	output, err = probe("missing-key")
	require.Error(t, err)
	require.Contains(t, string(output), "requires a non-empty WithPostgresTemplateKey")
}

// runTemplateProbe exercises setup and cleanup from an independent test process.
func runTemplateProbe(t *testing.T, mode string) {
	t.Helper()
	dsn := os.Getenv(templateProbeDSNEnv)
	key := templateProbeKey
	if mode == "missing-key" {
		key = ""
	}
	if mode == "fail" || mode == "nonfatal" {
		// Check advisory locks before the process exits, which would otherwise release every session.
		t.Cleanup(func() {
			db := resolveReusablePostgres(t, dsn, []Option{WithMode(RunModeExternal)})
			// A leaked slot would block cleanup until the subprocess timeout.
			require.NoError(t, db.concurrencyState().runDatabaseOperation(func() error { return nil }))
			assertTemplateProbeUnlocked(t, dsn)
		})
	}
	descriptor := NewSharedPostgresTemplate("", WithPostgresTemplateKey(key),
		WithPostgresTemplateOptions(WithMaxParallelOperations(1)),
		WithPostgresTemplateSetup(func(tb testing.TB, p *pgxpool.Pool, _ Informer) {
			switch mode {
			case "fail":
				tb.Fatal("intentional template setup failure")
			case "nonfatal":
				tb.Errorf("intentional nonfatal template setup failure")
			case "build":
				_, err := p.Exec(tb.Context(), "CREATE TABLE probe (id int); INSERT INTO probe VALUES (1)")
				require.NoError(tb, err)
			default:
				tb.Fatal("unexpected template setup")
			}
		}))
	pool, _ := descriptor.GetPgxPool(t)
	var count int
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT count(*) FROM probe").Scan(&count))
	require.Equal(t, 1, count)
}

// assertTemplateProbeUnlocked checks that the failed setup released the exact publication lock.
func assertTemplateProbeUnlocked(t *testing.T, dsn string) {
	t.Helper()
	db := resolveReusablePostgres(t, dsn, []Option{WithMode(RunModeExternal)})
	digest := db.templateFingerprint(templateProbeKey, nil, 0, true)
	admin, err := sql.Open(pgxDriverName, dsn)
	require.NoError(t, err)
	defer admin.Close()
	var acquired bool
	require.NoError(t, admin.QueryRowContext(context.WithoutCancel(t.Context()), "SELECT pg_try_advisory_lock($1)", digest.lockKey()).Scan(&acquired))
	require.True(t, acquired, "template lock left held")
}

// TestSharedPostgresTemplateAcceptsConcurrentPublication verifies the catalog winner is cloned after a duplicate rename.
func TestSharedPostgresTemplateAcceptsConcurrentPublication(t *testing.T) {
	// Arrange: Simulate an independently published database after the initial catalog check.
	admin, info := GetPgxPool(t, DefaultPostgresDSN, WithMode(RunModeDocker), WithDockerImage(testPostgresImage))
	url, err := parseURL(info.DSN())
	require.NoError(t, err)
	dsn := url.replaceDatabase("postgres").string(false)
	db := resolveReusablePostgres(t, dsn, []Option{WithMode(RunModeExternal)})
	name := "td_tpl_" + db.templateFingerprint(t.Name(), nil, 0, true).short(templateNameDigestLength)
	var staging string
	descriptor := NewSharedPostgresTemplate(dsn, WithPostgresTemplateKey(t.Name()),
		WithPostgresTemplateOptions(WithMode(RunModeExternal)),
		WithPostgresTemplateSetup(func(tb testing.TB, _ *pgxpool.Pool, stage Informer) {
			staging = stage.DatabaseName()
			_, createErr := admin.Exec(tb.Context(), fmt.Sprintf("CREATE DATABASE %s", name))
			require.NoError(tb, createErr)
		}))

	// Act.
	var cloneName string
	t.Run("clone", func(t *testing.T) {
		_, clone := descriptor.GetPgxPool(t)
		cloneName = clone.DatabaseName()
	})

	// Assert: Only the independently published source survives child cleanup.
	var remaining int
	err = admin.QueryRow(t.Context(), "SELECT count(*) FROM pg_database WHERE datname IN ($1, $2, $3)",
		staging, cloneName, name).Scan(&remaining)
	require.NoError(t, err)
	require.NotEmpty(t, staging)
	require.Equal(t, 1, remaining)
	var exists bool
	require.NoError(t, admin.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists))
	require.True(t, exists)
}

// TestSharedPostgresTemplateTracksMigrationContents verifies changed files invalidate the ready cache.
func TestSharedPostgresTemplateTracksMigrationContents(t *testing.T) {
	t.Parallel()

	// Arrange.
	directory := t.TempDir()
	file := filepath.Join(directory, "1_seed.sql")
	const first = "-- +goose Up\nCREATE TABLE content_seed (value text);\n"
	require.NoError(t, os.WriteFile(file, []byte(first+"INSERT INTO content_seed VALUES ('initial');"), 0o600))
	template := NewSharedPostgresTemplate(DefaultPostgresDSN,
		WithPostgresTemplateKey(t.Name()),
		WithPostgresTemplateOptions(WithMode(RunModeDocker), WithDockerImage(testPostgresImage),
			WithMigrations(directory, GooseMigrateFactoryPGX)))
	before, _ := template.GetPgxPool(t)

	// Act: Change only the contents of the same migration at the same path.
	require.NoError(t, os.WriteFile(file, []byte(first+"INSERT INTO content_seed VALUES ('changed');"), 0o600))
	after, _ := template.GetPgxPool(t)

	// Assert.
	var value string
	require.NoError(t, before.QueryRow(t.Context(), "SELECT value FROM content_seed").Scan(&value))
	require.Equal(t, "initial", value)
	require.NoError(t, after.QueryRow(t.Context(), "SELECT value FROM content_seed").Scan(&value))
	require.Equal(t, "changed", value)
}
