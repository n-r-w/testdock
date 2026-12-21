package testdock

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SharedPostgresTemplate describes a prepared PostgreSQL database reusable across tests and processes.
// Different migration factories or setup behavior on the same files must use distinct template keys.
type SharedPostgresTemplate struct {
	dsn    string                 // unresolved server connection string
	config postgresTemplateConfig // immutable preparation and identity options
}

// NewSharedPostgresTemplate creates a descriptor without opening connections or running setup.
func NewSharedPostgresTemplate(dsn string, options ...PostgresTemplateOption) *SharedPostgresTemplate {
	var config postgresTemplateConfig
	for _, option := range options {
		option(&config)
	}
	return &SharedPostgresTemplate{dsn: dsn, config: config}
}

// GetPgxPool returns an isolated clone and drops it when tb completes.
func (t *SharedPostgresTemplate) GetPgxPool(tb testing.TB) (*pgxpool.Pool, Informer) {
	tb.Helper()
	if t.config.setup != nil && t.config.key == "" {
		tb.Fatal("WithPostgresTemplateSetup requires a non-empty WithPostgresTemplateKey for a shared template")
	}
	db := resolveReusablePostgres(tb, t.dsn, t.config.databaseOptions)
	files, err := db.readTemplateMigrations()
	if err != nil {
		tb.Fatalf("cannot read shared postgres template migrations: %v", err)
	}
	digest := db.templateFingerprint(t.config.key, files, db.migrationTargetVersion, true)
	name := "td_tpl_" + digest.short(templateNameDigestLength)
	ctx := tb.Context()
	state := db.concurrencyState()
	if err = db.prepareInfrastructure(ctx, state); err != nil {
		tb.Fatalf("cannot prepare shared postgres template server: %v", err)
	}

	key := reusableTemplateKey{server: db.templateServerKey(), name: name}
	buildScope := templateBuildKey{server: key.server, scope: key.name}
	if err = db.ensureReusableTemplate(ctx, state, key, buildScope, digest.lockKey(), t.config.setup, nil); err != nil {
		tb.Fatalf("cannot prepare shared postgres template: %v", err)
	}
	return db.openTemplateClone(ctx, state, name)
}

// WithPostgresTemplateKey assigns a stable identity to a shared template's migration and setup behavior.
// Use a distinct key if a different factory or setup would produce different database state.
func WithPostgresTemplateKey(key string) PostgresTemplateOption {
	return func(config *postgresTemplateConfig) { config.key = key }
}

// reusableTemplateKey identifies a published database on one server.
type reusableTemplateKey struct {
	server string // Docker container ID or resolved administrating DSN without password
	name   string // deterministic name of the published database
}

// templateBuildKey identifies the scope serialized during local builds.
type templateBuildKey struct {
	server string // server hosting the source databases
	scope  string // single template name or directory of a versioned cascade
}

// templateBuildState protects a group of builds and their prior version metadata.
type templateBuildState struct {
	mu       sync.Mutex                      // serializes build and registry use
	versions map[string]builtTemplateVersion // previously published candidates by database name
}

//nolint:gochecknoglobals // A process cache coordinates independent descriptors and top-level tests.
var (
	// templateRegistryMu protects the ready cache and build-state index.
	templateRegistryMu sync.RWMutex
	// sharedTemplateReady contains only fully published template names.
	sharedTemplateReady = make(map[reusableTemplateKey]struct{})
	// templateBuildStates indexes local build locks and version metadata.
	templateBuildStates = make(map[templateBuildKey]*templateBuildState)
)

// templateReady checks published state without taking the build lock or opening a connection.
func templateReady(key reusableTemplateKey) bool {
	templateRegistryMu.RLock()
	defer templateRegistryMu.RUnlock()
	_, ok := sharedTemplateReady[key]
	return ok
}

// templateBuildStateFor obtains the shared local lock for a build scope.
func templateBuildStateFor(key templateBuildKey) *templateBuildState {
	templateRegistryMu.Lock()
	defer templateRegistryMu.Unlock()
	state, ok := templateBuildStates[key]
	if !ok {
		state = &templateBuildState{mu: sync.Mutex{}, versions: nil}
		templateBuildStates[key] = state
	}
	return state
}

// resolveReusablePostgres builds a descriptor without acquiring a server lease or creating a database.
func resolveReusablePostgres(tb testing.TB, dsn string, options []Option) *testDB {
	tb.Helper()
	db := newDatabaseConfig(tb, pgxDriverName, dsn)
	if err := db.prepareOptions(pgxDriverName, getPostgresOptions(tb, dsn, options...)); err != nil {
		tb.Fatalf("cannot configure reusable postgres template: %v", err)
	}
	return db
}

// templateServerKey separates external DSNs from Docker containers, including container replacements.
func (d *testDB) templateServerKey() string {
	if d.mode == RunModeDocker {
		return "docker:" + d.dockerContainerID
	}
	return "ext:" + d.url.replaceDatabase(d.connectDatabase).string(true)
}

// openTemplateClone creates and drops physical clones in both run modes.
func (d *testDB) openTemplateClone(
	ctx context.Context, state *databaseConcurrencyState, source string,
) (*pgxpool.Pool, Informer) {
	d.t.Helper()
	clone := *d
	// The original descriptor's Docker lease outlives the clone's pool and database cleanup.
	clone.mode = RunModeExternal
	clone.databaseTemplate = source
	clone.migrationsDir = ""
	clone.migrateFactory = nil
	if err := clone.prepareDatabase(ctx, state); err != nil {
		d.t.Fatalf("cannot create postgres template clone: %v", err)
	}
	return clone.openTestPgxPool(ctx)
}

// ensureReusableTemplate publishes at most one database per identity, even across processes.
func (d *testDB) ensureReusableTemplate(
	ctx context.Context, state *databaseConcurrencyState, key reusableTemplateKey, scope templateBuildKey,
	lockKey int64, setup PostgresTemplateSetup, cascade *versionedTemplateBuild,
) error {
	if templateReady(key) {
		return nil
	}
	build := templateBuildStateFor(scope)
	build.mu.Lock()
	defer build.mu.Unlock()
	if templateReady(key) {
		return nil
	}
	// Admit before opening an admin session; release only after staging and session cleanup.
	err := state.runDatabaseOperation(func() error {
		return d.withTemplateAdvisoryLock(ctx, lockKey, func(conn *sql.Conn) error {
			exists, checkErr := postgresDatabaseExists(ctx, conn, key.name)
			if checkErr != nil || exists {
				return checkErr
			}
			var source string
			if cascade != nil {
				source, checkErr = cascade.previousTemplate(ctx, conn, d, build)
				if checkErr != nil {
					return checkErr
				}
			}
			return d.publishReusableTemplate(ctx, conn, key.name, source, setup)
		})
	})
	if err != nil {
		return err
	}
	if cascade != nil {
		cascade.record(build, key.name)
	}
	templateRegistryMu.Lock()
	sharedTemplateReady[key] = struct{}{}
	templateRegistryMu.Unlock()
	return nil
}

// withTemplateAdvisoryLock keeps acquisition, publication and release on a single SQL session.
func (d *testDB) withTemplateAdvisoryLock(ctx context.Context, key int64, operation func(*sql.Conn) error) error {
	admin, err := d.connectSQLDB(ctx, false)
	if err != nil {
		return err
	}
	defer admin.Close() //nolint:errcheck // The operation result takes priority over releasing a local handle.
	var conn *sql.Conn
	pin := func() error {
		var connErr error
		conn, connErr = admin.Conn(ctx)
		return connErr
	}
	err = retryPostgresOperation(ctx, d.logger, d.retryTimeout, d.totalRetryDuration, "pin postgres admin connection", pin)
	if err != nil {
		return fmt.Errorf("pin postgres admin connection: %w", err)
	}
	defer conn.Close() //nolint:errcheck // Closing the admin pool also releases the session.
	lock := func() error {
		_, lockErr := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", key)
		return lockErr
	}
	err = retryPostgresOperation(ctx, d.logger, d.retryTimeout, d.totalRetryDuration, "lock postgres template", lock)
	if err != nil {
		return fmt.Errorf("lock postgres template: %w", err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.totalRetryDuration)
		defer cancel()
		if _, unlockErr := conn.ExecContext(cleanupCtx, "SELECT pg_advisory_unlock($1)", key); unlockErr != nil {
			d.logger.Info(cleanupCtx, "failed to unlock postgres template", "error", unlockErr)
		}
	}()
	return operation(conn)
}

// postgresDatabaseExists checks the cluster catalog on a pinned admin session.
func postgresDatabaseExists(ctx context.Context, conn *sql.Conn, name string) (bool, error) {
	var exists bool
	err := conn.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check postgres database %s: %w", name, err)
	}
	return exists, nil
}

// stagingTemplateName creates a private database name safe to interpolate into DDL.
func stagingTemplateName(template string) string {
	const (
		prefixLength = 8
		uuidLength   = 12
	)
	identity := strings.TrimPrefix(template, "td_tpl_")
	id := strings.ReplaceAll(uuid.NewString(), "-", "")
	return "td_stg_" + identity[:prefixLength] + "_" + id[:uuidLength]
}

// publishReusableTemplate prepares and publishes a staging database using the caller's slot.
func (d *testDB) publishReusableTemplate(
	ctx context.Context, conn *sql.Conn, name, previous string, setup PostgresTemplateSetup,
) error {
	stage := *d
	stage.databaseName = stagingTemplateName(name)
	stage.databaseTemplate = previous
	if err := stage.executeCreateDatabase(ctx, conn.ExecContext); err != nil {
		return err
	}
	published := false
	defer func() {
		if published {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.totalRetryDuration)
		defer cancel()
		if err := stage.dropTemplateStage(cleanupCtx, conn); err != nil {
			d.logger.Info(cleanupCtx, "failed to drop postgres template staging database", "error", err)
		}
	}()
	if stage.migrationsDir != "" {
		if err := stage.migrationsUp(ctx); err != nil {
			return err
		}
	}
	if setup != nil {
		if err := stage.runTemplateSetup(ctx, setup); err != nil {
			return err
		}
	}
	if d.t.Failed() {
		return errors.New("owning test failed during postgres template preparation")
	}
	if err := stage.renameTemplateStage(ctx, conn, name); err != nil {
		return err
	}
	published = true
	return nil
}

// runTemplateSetup closes its pool even when setup terminates the current test goroutine.
func (d *testDB) runTemplateSetup(ctx context.Context, setup PostgresTemplateSetup) (result error) {
	pool, err := d.connectPgxDB(ctx)
	if err != nil {
		return err
	}
	defer func() { result = d.closePgxPool(pool, "postgres template pgxpool") }()
	setup(d.t, pool, d)
	return nil
}

// postgresDuplicateDatabaseSQLState reports that another builder published the name first.
const postgresDuplicateDatabaseSQLState = "42P04"

// renameTemplateStage publishes the staging database, accepting a verified competing publication.
func (d *testDB) renameTemplateStage(ctx context.Context, conn *sql.Conn, name string) error {
	if _, err := conn.ExecContext(ctx, postgresDisconnectQuery, d.databaseName); err != nil {
		return fmt.Errorf("disconnect postgres staging sessions: %w", err)
	}
	query := fmt.Sprintf("ALTER DATABASE %s RENAME TO %s", d.databaseName, name)
	rename := func() error {
		_, execErr := conn.ExecContext(ctx, query)
		return execErr
	}
	err := retryPostgresOperation(ctx, d.logger, d.retryTimeout, d.totalRetryDuration,
		"rename postgres template", rename, postgresObjectInUseSQLState)
	if !hasSQLState(err, postgresDuplicateDatabaseSQLState) {
		return err
	}
	if dropErr := d.dropTemplateStage(ctx, conn); dropErr != nil {
		return dropErr
	}
	exists, checkErr := postgresDatabaseExists(ctx, conn, name)
	if checkErr != nil {
		return checkErr
	}
	if !exists {
		return fmt.Errorf("postgres template %s missing after duplicate publication: %w", name, err)
	}
	return nil
}

// dropTemplateStage disconnects and removes staging state after a failed or superseded build.
func (d *testDB) dropTemplateStage(ctx context.Context, conn *sql.Conn) error {
	drop := func() error {
		if _, err := conn.ExecContext(ctx, postgresDisconnectQuery, d.databaseName); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s", d.databaseName))
		return err
	}
	return retryPostgresOperation(ctx, d.logger, d.retryTimeout, d.totalRetryDuration,
		"drop postgres staging database", drop, postgresObjectInUseSQLState)
}
