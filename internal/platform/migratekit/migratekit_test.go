package migratekit_test

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/database/stub"
	"github.com/golang-migrate/migrate/v4/source/iofs"

	"koro/internal/platform/migratekit"
)

// lockHook runs onLock when the migrator gets the lock: what another migrate
// job did while this one waited.
type lockHook struct {
	*stub.Stub
	onLock func(*stub.Stub)
}

func (d lockHook) Lock() error {
	if err := d.Stub.Lock(); err != nil {
		return err
	}
	if d.onLock != nil {
		d.onLock(d.Stub)
	}
	return nil
}

// newStubMigrator returns a migrator for validFS (versions 1–3) without the
// files named in missing, on an in-memory database at version, and its log.
func newStubMigrator(t *testing.T, version int, dirty bool, onLock func(*stub.Stub), missing ...string) (*migratekit.Migrator, *stub.Stub, *bytes.Buffer) {
	t.Helper()
	fsys := validFS()
	for _, name := range missing {
		delete(fsys, name)
	}
	latest, err := migratekit.Latest(fsys)
	if err != nil {
		t.Fatal(err)
	}
	src, err := iofs.New(fsys, ".")
	if err != nil {
		t.Fatal(err)
	}
	db := &stub.Stub{CurrentVersion: version, IsDirty: dirty}
	var out bytes.Buffer
	m, err := migratekit.NewWithDriver(src, lockHook{Stub: db, onLock: onLock}, latest, slog.New(slog.NewTextHandler(&out, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m, db, &out
}

// TestUp_SchemaVersions (BE-317): only a clean schema newer than the newest
// embedded migration is passed over, with a warning; a dirty schema and a gap
// stay errors, and an older schema is migrated as before.
func TestUp_SchemaVersions(t *testing.T) {
	t.Parallel()
	gap := []string{"000002_create_fn.up.sql", "000002_create_fn.down.sql"}
	moveTo := func(version int, dirty bool) func(*stub.Stub) {
		return func(s *stub.Stub) { s.CurrentVersion, s.IsDirty = version, dirty }
	}
	tests := []struct {
		name    string
		version int
		dirty   bool
		onLock  func(*stub.Stub)
		missing []string

		wantVersion int
		wantApplied int
		wantDirty   int    // version of the ErrDirty; 0: none
		wantErr     string // part of the error; "": no error
		wantWarn    string // attributes of the warning; "": no warning
	}{
		{name: "empty", version: database.NilVersion, wantVersion: 3, wantApplied: 3},
		{name: "older", version: 1, wantVersion: 3, wantApplied: 2},
		{name: "same", version: 3, wantVersion: 3},
		{name: "one newer", version: 4, wantVersion: 4, wantWarn: "schema_version=4 latest_embedded=3"},
		{name: "much newer", version: 230, wantVersion: 230, wantWarn: "schema_version=230 latest_embedded=3"},
		{name: "dirty newer", version: 4, dirty: true, wantVersion: 4, wantDirty: 4, wantErr: "up: Dirty database version 4"},
		{name: "dirty same", version: 3, dirty: true, wantVersion: 3, wantDirty: 3, wantErr: "up: Dirty database version 3"},
		{name: "dirty older", version: 1, dirty: true, wantVersion: 1, wantDirty: 1, wantErr: "up: Dirty database version 1"},
		{name: "gap", version: 2, missing: gap, wantVersion: 2, wantErr: "no migration found for version 2"},
		{
			name: "newer once the lock is held", version: 1, onLock: moveTo(4, false),
			wantVersion: 4, wantWarn: "schema_version=4 latest_embedded=3",
		},
		{
			name: "dirty once the lock is held", version: 4, onLock: moveTo(5, true),
			wantVersion: 5, wantDirty: 5, wantErr: "up: Dirty database version 5",
		},
		{
			name: "older once the lock is held", version: 4, onLock: moveTo(2, false),
			wantVersion: 3, wantApplied: 1,
		},
		{
			name: "clean once the lock is held", version: 4, dirty: true, onLock: moveTo(4, false),
			wantVersion: 4, wantWarn: "schema_version=4 latest_embedded=3",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m, db, out := newStubMigrator(t, tt.version, tt.dirty, tt.onLock, tt.missing...)
			err := m.Up(t.Context())
			if (err != nil) != (tt.wantErr != "") || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("Up() error = %v, want %q", err, tt.wantErr)
			}
			var dirty migrate.ErrDirty
			if errors.As(err, &dirty) != (tt.wantDirty != 0) || dirty.Version != tt.wantDirty {
				t.Errorf("Up() error = %v, want ErrDirty version %d (0: none)", err, tt.wantDirty)
			}
			if db.CurrentVersion != tt.wantVersion || len(db.MigrationSequence) != tt.wantApplied {
				t.Errorf("version = %d after %d migrations, want %d after %d",
					db.CurrentVersion, len(db.MigrationSequence), tt.wantVersion, tt.wantApplied)
			}
			if got := strings.Contains(out.String(), "level=WARN"); got != (tt.wantWarn != "") || !strings.Contains(out.String(), tt.wantWarn) {
				t.Errorf("log = %q, want warning %q", out, tt.wantWarn)
			}
			if err := db.Lock(); err != nil {
				t.Errorf("Up() kept the lock: %v", err)
			}
		})
	}
}

// TestNewerSchema_OtherCommands (BE-317): the rule is Up's alone. On a newer
// schema Version reports what is applied and Down still fails, before and
// after an Up; Force still sets the version.
func TestNewerSchema_OtherCommands(t *testing.T) {
	t.Parallel()
	m, db, _ := newStubMigrator(t, 4, false, nil)
	check := func(when string) {
		t.Helper()
		if v, dirty, err := m.Version(); v != 4 || dirty || err != nil {
			t.Errorf("%s: Version() = %d, %v, %v; want 4, false, nil", when, v, dirty, err)
		}
		if err := m.Down(t.Context(), 1); err == nil || !strings.Contains(err.Error(), "no migration found for version 4") {
			t.Errorf("%s: Down(1) error = %v, want no migration found for version 4", when, err)
		}
	}
	check("before Up")
	if err := m.Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	check("after Up")
	if err := m.Force(2); err != nil || db.CurrentVersion != 2 {
		t.Fatalf("Force(2) error = %v, version %d", err, db.CurrentVersion)
	}
	if err := m.Up(t.Context()); err != nil || db.CurrentVersion != 3 {
		t.Fatalf("Up() after Force(2) error = %v, version %d; want 3", err, db.CurrentVersion)
	}
}
