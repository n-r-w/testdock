package testdock

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresVersionedTemplates describes a cascade of PostgreSQL snapshots at migration boundaries.
// Different migration factories on the same files must use distinct template keys.
type PostgresVersionedTemplates struct {
	dsn            string                          // unresolved server connection string
	migrationsDir  string                          // directory whose version prefixes define each snapshot
	migrateFactory MigrateFactory                  // factory that applies pending migrations through UpTo
	config         postgresVersionedTemplateConfig // immutable preparation and identity options
}

// NewPostgresVersionedTemplates describes incremental templates without opening any connections.
// The migrateFactory must supply a VersionedMigrator that respects the copied migration history.
func NewPostgresVersionedTemplates(
	dsn, migrationsDir string, migrateFactory MigrateFactory, options ...PostgresVersionedTemplateOption,
) *PostgresVersionedTemplates {
	var config postgresVersionedTemplateConfig
	for _, option := range options {
		option(&config)
	}
	return &PostgresVersionedTemplates{
		dsn: dsn, migrationsDir: migrationsDir, migrateFactory: migrateFactory, config: config,
	}
}

// GetPgxPool creates an isolated clone at version and drops it when tb completes.
func (t *PostgresVersionedTemplates) GetPgxPool(tb testing.TB, version int64) (*pgxpool.Pool, Informer) {
	tb.Helper()
	if err := validateMigrationVersion(version); err != nil {
		tb.Fatalf("cannot configure versioned postgres template: %v", err)
	}
	if t.migrationsDir == "" || t.migrateFactory == nil {
		tb.Fatal("versioned postgres templates require a migrations directory and migration factory")
	}
	directory, err := filepath.Abs(t.migrationsDir)
	if err != nil {
		tb.Fatalf("cannot resolve postgres migrations directory: %v", err)
	}
	migrations := WithMigrationsToVersion(directory, t.migrateFactory, version)
	options := append(slices.Clone(t.config.databaseOptions), migrations)
	db := resolveReusablePostgres(tb, t.dsn, options)
	files, err := db.readTemplateMigrations()
	if err != nil {
		tb.Fatalf("cannot read versioned postgres template migrations: %v", err)
	}
	cascade := versionedTemplateBuild{
		key:     t.config.key,
		version: version,
		prefix:  db.templateFingerprint(t.config.key, files, version, false),
		files:   files,
	}
	name := cascade.databaseName()
	ctx := tb.Context()
	state := db.concurrencyState()
	if err = db.prepareInfrastructure(ctx, state); err != nil {
		tb.Fatalf("cannot prepare versioned postgres template server: %v", err)
	}

	key := reusableTemplateKey{server: db.templateServerKey(), name: name}
	scope := templateBuildKey{server: key.server, scope: directory}
	// The lock key depends on the published name, even if equivalent files live at a different path.
	lock := templateDigest(sha256.Sum256([]byte(name))).lockKey()
	if err = db.ensureReusableTemplate(ctx, state, key, scope, lock, nil, &cascade); err != nil {
		tb.Fatalf("cannot prepare versioned postgres template: %v", err)
	}
	return db.openTemplateClone(ctx, state, name)
}

// PostgresVersionedTemplateOption configures versioned snapshot preparation.
type PostgresVersionedTemplateOption func(*postgresVersionedTemplateConfig)

// postgresVersionedTemplateConfig stores template preparation and identity options.
type postgresVersionedTemplateConfig struct {
	databaseOptions []Option // database options inherited by snapshots and clones
	key             string   // identity of migration behavior not captured by the files
}

// WithVersionedTemplateOptions passes database options to a versioned template descriptor.
// The constructor's migration directory and factory and the requested version control migration execution.
func WithVersionedTemplateOptions(options ...Option) PostgresVersionedTemplateOption {
	options = slices.Clone(options)
	return func(config *postgresVersionedTemplateConfig) {
		config.databaseOptions = append(config.databaseOptions, options...)
	}
}

// WithVersionedTemplateKey assigns a stable identity to the migration factory's behavior.
// Use a distinct key if a different factory would produce different database state from the same files.
func WithVersionedTemplateKey(key string) PostgresVersionedTemplateOption {
	return func(config *postgresVersionedTemplateConfig) { config.key = key }
}

// builtTemplateVersion records the file prefix inherited by a published template.
type builtTemplateVersion struct {
	version int64          // numeric migration boundary
	prefix  templateDigest // fingerprint of files and configuration through that boundary
}

// versionedTemplateBuild identifies the current target and its candidate migration prefixes.
type versionedTemplateBuild struct {
	key     string              // caller-provided migration identity
	version int64               // current target version
	prefix  templateDigest      // fingerprint for the current target
	files   []templateMigration // snapshot of files through the target version
}

// databaseName derives a PostgreSQL identifier from the prefix and migration version.
func (b *versionedTemplateBuild) databaseName() string {
	const versionPrefixLength = 12
	return fmt.Sprintf("td_tpl_%s_v%d", b.prefix.short(versionPrefixLength), b.version)
}

// record registers an existing or newly published version as a source for later builds.
func (b *versionedTemplateBuild) record(state *templateBuildState, name string) {
	if state.versions == nil {
		state.versions = make(map[string]builtTemplateVersion)
	}
	state.versions[name] = builtTemplateVersion{version: b.version, prefix: b.prefix}
}

// previousTemplate selects the highest published version whose entire prefix still matches.
func (b *versionedTemplateBuild) previousTemplate(
	ctx context.Context, conn *sql.Conn, db *testDB, state *templateBuildState,
) (string, error) {
	names := make([]string, 0, len(state.versions))
	for name, candidate := range state.versions {
		if candidate.version < b.version {
			names = append(names, name)
		}
	}
	slices.SortFunc(names, func(a, c string) int {
		return cmp.Compare(state.versions[c].version, state.versions[a].version)
	})
	for _, name := range names {
		candidate := state.versions[name]
		if candidate.prefix != db.templateFingerprint(b.key, b.files, candidate.version, false) {
			continue
		}
		exists, err := postgresDatabaseExists(ctx, conn, name)
		if err != nil {
			return "", err
		}
		if exists {
			return name, nil
		}
		delete(state.versions, name)
	}
	return "", nil
}
