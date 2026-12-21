package testdock

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/n-r-w/ctxlog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPostgresTemplateCloneUsesParentSlots verifies the Docker-resolved port does not bypass the parent limiter.
func TestPostgresTemplateCloneUsesParentSlots(t *testing.T) {
	// Arrange.
	source := NewPostgresTemplate(t, DefaultPostgresDSN, WithPostgresTemplateOptions(
		WithMode(RunModeDocker), WithDockerImage(testPostgresImage), WithMaxParallelOperations(1)))
	state := source.source.concurrencyState()
	launched := make(chan struct{})
	cloned := make(chan struct{})
	finished := make(chan struct{})

	// Act: Hold the parent slot while the child requests a clone.
	require.NoError(t, state.runDatabaseOperation(func() error {
		go func() {
			defer close(finished)
			t.Run("child", func(t *testing.T) {
				close(launched)
				pool, _ := source.GetPgxPool(t)
				close(cloned)
				require.NoError(t, pool.Ping(t.Context()))
			})
		}()
		<-launched
		const blockedObservation = 350 * time.Millisecond
		select {
		case <-cloned:
			t.Error("child cloned while the parent slot was held")
		case <-time.After(blockedObservation):
		}
		return nil
	}))

	// Assert: Releasing the original slot allows the child to finish.
	<-finished
	select {
	case <-cloned:
	default:
		assert.Fail(t, "child did not clone after the parent slot was released")
	}
}

// TestPostgresTemplateVersionZero checks zero, future, and nonversioned inputs for both reusable template APIs.
func TestPostgresTemplateVersionZero(t *testing.T) {
	t.Parallel()
	for _, versioned := range []bool{false, true} {
		name := "shared"
		if versioned {
			name = "cascade"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange.
			dir := t.TempDir()
			var builds int
			write := func(name, sql string) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(sql), 0o600))
			}
			write("0_start.up.sql", "CREATE TABLE zero_seed (value text); INSERT INTO zero_seed VALUES ('old');")
			write("1_end.up.sql", "SELECT 1;")
			write("2_next.up.sql", "SELECT 2;")
			factory := func(tb testing.TB, dsn, dir string, logger ctxlog.ILogger) (Migrator, error) {
				builds++
				return GolangMigrateFactory(tb, dsn, dir, logger)
			}
			get := func(version int64) *pgxpool.Pool {
				opts := []Option{WithMode(RunModeDocker), WithDockerImage(testPostgresImage)}
				if versioned {
					descriptor := NewPostgresVersionedTemplates(DefaultPostgresDSN, dir, factory,
						WithVersionedTemplateKey(t.Name()), WithVersionedTemplateOptions(opts...))
					pool, _ := descriptor.GetPgxPool(t, version)
					return pool
				}
				opts = append(opts, WithMigrationsToVersion(dir, factory, version))
				descriptor := NewSharedPostgresTemplate(DefaultPostgresDSN, WithPostgresTemplateKey(t.Name()), WithPostgresTemplateOptions(opts...))
				pool, _ := descriptor.GetPgxPool(t)
				return pool
			}
			check := func(version int64, want string) {
				var got string
				require.NoError(t, get(version).QueryRow(t.Context(), "SELECT value FROM zero_seed").Scan(&got))
				require.Equal(t, want, got)
			}

			// Act and assert: A future edit doesn't rebuild v1. A v0 edit invalidates v1 and its use as a v2 prefix.
			check(1, "old")
			write("2_next.up.sql", "SELECT 20;")
			check(1, "old")
			require.Equal(t, 1, builds)
			write("0_start.up.sql", "CREATE TABLE zero_seed (value text); INSERT INTO zero_seed VALUES ('new');")
			check(2, "new")
			check(1, "new")
			require.Equal(t, 3, builds)
			write("metadata.txt", "custom factory input")
			check(1, "new")
			require.Equal(t, 4, builds)
		})
	}
}
