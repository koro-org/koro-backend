// Package migratekit runs the SQL migrations of db/migrations with
// golang-migrate (05 §7; R-002 §3d) and checks them:
//
//   - Migrator: `koro migrate up | down N | version | force V`, as the owner
//     role (MIGRATE_DATABASE_URL), directly against PostgreSQL (never through
//     PgBouncer: golang-migrate holds a session advisory lock so that two
//     migrate jobs never run at once). The application never migrates at
//     start.
//   - CheckVersion: the /readyz check "schema version >= newest embedded
//     migration". `migrate up` follows the same rule: a clean schema newer
//     than the binary (a rollback to the previous release) has nothing to
//     apply and is not an error.
//   - Lint / Freeze: the file rules run by `make test` (lint.go).
package migratekit

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"strings"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5" // registers the pgx5:// driver
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5"
)

// MigrationsTable is the golang-migrate version table (public schema).
const MigrationsTable = "schema_migrations"

// Migrator applies the migrations of one file system to one database.
type Migrator struct {
	m   *migrate.Migrate
	db  *upDriver
	log *slog.Logger
}

// New opens a migrator for the migrations in fsys (the root holds the
// *.sql files) and the database at dsn (postgres:// URL of app_owner).
// Errors never contain the password of dsn.
func New(fsys fs.FS, dsn string, log *slog.Logger) (*Migrator, error) {
	latest, err := Latest(fsys)
	if err != nil {
		return nil, err
	}
	src, err := iofs.New(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("migratekit: source: %w", err)
	}
	target, err := pgx5URL(dsn)
	if err != nil {
		return nil, err
	}
	drv, err := database.Open(target)
	if err != nil {
		return nil, fmt.Errorf("migratekit: open database: %s", redact(err.Error(), dsn))
	}
	return newMigrator(src, drv, latest, log)
}

// newMigrator returns a migrator from src, whose newest migration is latest,
// to drv.
func newMigrator(src source.Driver, drv database.Driver, latest uint, log *slog.Logger) (*Migrator, error) {
	db := &upDriver{Driver: drv, latest: latest}
	m, err := migrate.NewWithInstance("iofs", src, "pgx5", db)
	if err != nil {
		return nil, fmt.Errorf("migratekit: new migrator: %w", err)
	}
	m.Log = logAdapter{log: log}
	return &Migrator{m: m, db: db, log: log}, nil
}

// upDriver is the database driver with one rule added while Up runs: a clean
// schema newer than latest means "no change". golang-migrate itself fails
// there, because it looks for the file of the applied version. It asks for
// the version after it took the advisory lock, so the decision holds even if
// another migrate job moved the schema while this one waited.
type upDriver struct {
	database.Driver
	latest uint // newest embedded migration
	inUp   bool
	newer  uint // the version that made the last Up "no change"; 0: none
}

// Version implements database.Driver. A dirty schema and a version up to
// latest go to golang-migrate unchanged.
func (d *upDriver) Version() (version int, dirty bool, err error) {
	version, dirty, err = d.Driver.Version()
	if err == nil && d.inUp && !dirty && version > 0 && uint(version) > d.latest {
		d.newer = uint(version)
		return version, dirty, migrate.ErrNoChange
	}
	return version, dirty, err
}

// pgx5URL turns a postgres:// URL into the pgx5:// URL of golang-migrate,
// pinning the version table to public.schema_migrations.
func pgx5URL(dsn string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return "", errors.New("migratekit: database URL must be a postgres:// URL")
	}
	u.Scheme = "pgx5"
	q := u.Query()
	q.Set("x-migrations-table", `"public"."`+MigrationsTable+`"`)
	q.Set("x-migrations-table-quoted", "1")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// redact removes the password of dsn from s.
func redact(s, dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return "(unparsable database URL)"
	}
	if pw, ok := u.User.Password(); ok && pw != "" {
		s = strings.ReplaceAll(s, pw, "xxxxx")
		s = strings.ReplaceAll(s, url.QueryEscape(pw), "xxxxx")
	}
	return s
}

// Close releases the source and the database connection.
func (m *Migrator) Close() error {
	srcErr, dbErr := m.m.Close()
	return errors.Join(srcErr, dbErr)
}

// Up applies every pending migration. Nothing to do is not an error, and
// neither is a clean schema newer than the newest embedded migration: the
// previous release was started again after its successor migrated. It is left
// as it is and a warning names both versions. A dirty schema, or a version up
// to the newest one that has no file, is an error. ctx cancellation stops at
// the next migration boundary (GracefulStop).
func (m *Migrator) Up(ctx context.Context) error {
	m.db.inUp, m.db.newer = true, 0
	err := m.withStop(ctx, m.m.Up)
	m.db.inUp = false
	if errors.Is(err, migrate.ErrNoChange) {
		err = nil
	}
	if err != nil {
		return fmt.Errorf("migratekit: up: %w", err)
	}
	if m.db.newer > 0 {
		m.log.LogAttrs(ctx, slog.LevelWarn, "migrate: the schema is newer than this release, nothing applied",
			slog.Uint64("schema_version", uint64(m.db.newer)), slog.Uint64("latest_embedded", uint64(m.db.latest)))
	}
	return m.ensureClean()
}

// Down reverts exactly n applied migrations (n > 0). Reverting more than
// are applied is an error after the available ones were reverted.
func (m *Migrator) Down(ctx context.Context, n int) error {
	if n <= 0 {
		return errors.New("migratekit: down needs a positive step count")
	}
	err := m.withStop(ctx, func() error { return m.m.Steps(-n) })
	if err != nil {
		return fmt.Errorf("migratekit: down %d: %w", n, err)
	}
	return m.ensureClean()
}

// Version returns the applied version (0 when nothing is applied) and
// whether the last migration failed half-way (dirty).
func (m *Migrator) Version() (version uint, dirty bool, err error) {
	v, d, err := m.m.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("migratekit: version: %w", err)
	}
	return v, d, nil
}

// Force sets the version without running anything and clears the dirty
// flag: the manual fix after a failed migration (-1 means "nothing applied").
func (m *Migrator) Force(version int) error {
	if version < -1 {
		return errors.New("migratekit: force needs a version >= -1")
	}
	if err := m.m.Force(version); err != nil {
		return fmt.Errorf("migratekit: force %d: %w", version, err)
	}
	return nil
}

func (m *Migrator) ensureClean() error {
	v, dirty, err := m.Version()
	if err != nil {
		return err
	}
	if dirty {
		return fmt.Errorf("migratekit: database is dirty at version %d: fix it, then `koro migrate force %d` (or the previous version)", v, v)
	}
	return nil
}

// withStop runs f and asks golang-migrate to stop at a safe point when ctx
// is cancelled (Up/Steps take no context).
func (m *Migrator) withStop(ctx context.Context, f func() error) error {
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			select {
			case m.m.GracefulStop <- true:
			default:
			}
		case <-done:
		}
	}()
	return f()
}

// logAdapter routes golang-migrate's log lines to slog.
type logAdapter struct{ log *slog.Logger }

func (l logAdapter) Printf(format string, v ...any) {
	l.log.Info("migrate: " + strings.TrimSpace(fmt.Sprintf(format, v...)))
}

func (logAdapter) Verbose() bool { return false }

// Latest returns the highest migration number in fsys (0 if there is none).
func Latest(fsys fs.FS) (uint, error) {
	files, errs := scan(fsys)
	if len(errs) > 0 {
		return 0, errors.Join(errs...)
	}
	var latest uint
	for _, f := range files {
		latest = max(latest, f.version)
	}
	return latest, nil
}

// Querier is the part of pgxpool.Pool / pgx.Conn used by CheckVersion.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// CheckVersion is the /readyz migration check: the schema must be clean and
// at least at version want (the newest migration embedded in the binary).
// A newer schema is accepted: during a rolling deploy the migrate job runs
// first and the previous release keeps serving (expand → migrate →
// contract, 05 §7.3).
func CheckVersion(ctx context.Context, q Querier, want uint) error {
	var (
		version int64
		dirty   bool
	)
	err := q.QueryRow(ctx, `SELECT version, dirty FROM public.schema_migrations LIMIT 1`).Scan(&version, &dirty)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		version = 0
	case err != nil:
		return fmt.Errorf("migratekit: read schema version: %w", err)
	}
	if dirty {
		return fmt.Errorf("migratekit: schema is dirty at version %d", version)
	}
	if version < 0 || uint(version) < want {
		return fmt.Errorf("migratekit: schema version %d is older than %d", version, want)
	}
	return nil
}
