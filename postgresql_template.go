package testdock

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresTemplate owns a prepared PostgreSQL source for cloned test databases.
// The testing.TB passed to NewPostgresTemplate controls the source lifetime.
type PostgresTemplate struct {
	source *testDB // immutable source whose testing.TB also owns shared Docker infrastructure
}

// PostgresTemplateOption configures one-time source database preparation.
type PostgresTemplateOption func(*postgresTemplateConfig)

// PostgresTemplateSetup prepares source data after automatic migrations finish.
type PostgresTemplateSetup func(testing.TB, *pgxpool.Pool, Informer)

// postgresTemplateConfig defines source preparation and reusable-template identity.
type postgresTemplateConfig struct {
	databaseOptions []Option              // source options; reusable clones inherit lifecycle settings
	setup           PostgresTemplateSetup // optional state preparation copied into every clone
	key             string                // stable identity for shared preparation behavior
}

// WithPostgresTemplateOptions configures the source database.
// Reusable templates also use the server and lifecycle options for their clones.
// Clones inherit the migrated state without applying migrations again.
func WithPostgresTemplateOptions(options ...Option) PostgresTemplateOption {
	return func(config *postgresTemplateConfig) {
		config.databaseOptions = append(config.databaseOptions, options...)
	}
}

// WithPostgresTemplateSetup registers one-time source preparation after automatic migrations.
// A shared template holds an operation slot during setup; use its supplied pool rather than calling
// database helpers on the same DSN from the callback.
func WithPostgresTemplateSetup(setup PostgresTemplateSetup) PostgresTemplateOption {
	return func(config *postgresTemplateConfig) {
		config.setup = setup
	}
}

// NewPostgresTemplate prepares a parent-owned PostgreSQL source database and closes every source
// connection before allowing clones. Source cleanup runs after the parent and all its subtests end.
func NewPostgresTemplate(
	tb testing.TB,
	dsn string,
	options ...PostgresTemplateOption,
) *PostgresTemplate {
	tb.Helper()

	// Resolve template-only options before creating the source database.
	config := postgresTemplateConfig{
		databaseOptions: nil,
		setup:           nil,
		key:             "",
	}
	for _, option := range options {
		option(&config)
	}

	// Reuse the standard PostgreSQL lifecycle so Docker and external modes behave consistently.
	ctx := context.Background()
	source := newTDB(ctx, tb, pgxDriverName, dsn, getPostgresOptions(tb, dsn, config.databaseOptions...))

	// The setup pool is never exposed because PostgreSQL requires a connection-free source database.
	setupPool, err := source.connectPgxDB(ctx)
	if err != nil {
		tb.Fatalf("cannot connect to postgres template: %v", err)
	}
	defer func() {
		if closeErr := source.closePgxPool(setupPool, "postgres template pgxpool"); closeErr != nil {
			tb.Fatalf("cannot close postgres template pool: %v", closeErr)
		}
	}()

	// Additional source state is created once and becomes part of every clone.
	if config.setup != nil {
		config.setup(tb, setupPool, source)
	}

	return &PostgresTemplate{source: source}
}

// GetPgxPool creates an isolated physical clone and returns a pool owned by the child test.
func (template *PostgresTemplate) GetPgxPool(tb testing.TB) (*pgxpool.Pool, Informer) {
	tb.Helper()

	// The parent source keeps Docker infrastructure alive, so clones use its resolved server as an
	// external PostgreSQL instance and drop their own databases during child cleanup.
	resolvedDSN := template.source.url.string(false)
	cloneOptions := getPostgresOptions(tb, resolvedDSN,
		WithMode(RunModeExternal),
		WithConnectDatabase(template.source.connectDatabase),
		WithRetryTimeout(template.source.retryTimeout),
		WithTotalRetryDuration(template.source.totalRetryDuration),
		WithCloseTimeout(template.source.closeTimeout),
	)

	ctx := context.Background()
	clone := newDatabaseConfig(tb, pgxDriverName, resolvedDSN)
	clone.databaseTemplate = template.source.databaseName
	if err := clone.prepareOptions(pgxDriverName, cloneOptions); err != nil {
		tb.Fatalf("cannot configure postgres clone: %v", err)
	}

	// The assigned Docker port must not create a separate limiter or reset the parent's live limit.
	clone.maxParallelOperations = template.source.maxParallelOperations
	clone.operationState = template.source.operationState
	if err := clone.prepareDatabase(ctx, clone.operationState); err != nil {
		tb.Fatalf("cannot create postgres template clone: %v", err)
	}
	return clone.openTestPgxPool(ctx)
}
