//go:build integration

package main

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"

	"koro/db/migrations"
	"koro/internal/platform/migratekit"
	"koro/internal/platform/obs"
	"koro/internal/platform/testutil"
)

// migrateUp runs `koro migrate up` as the deployment job does and returns its
// exit code and output, which must not show where the database is.
func migrateUp(t *testing.T, dsn string) (code int, stdout, stderr string) {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Errorf("database URL: %v", err) // not Fatal: also called from a goroutine
		return -1, "", ""
	}
	password, _ := u.User.Password()
	var out, errOut bytes.Buffer
	code = run([]string{"migrate", "up"}, map[string]string{"APP_ENV": "dev", "MIGRATE_DATABASE_URL": dsn}, &out, &errOut)
	for _, secret := range []string{password, u.Host, strings.TrimPrefix(u.Path, "/")} {
		if strings.Contains(out.String()+errOut.String(), secret) {
			t.Errorf("output shows part of the database URL")
		}
	}
	return code, out.String(), errOut.String()
}

// TestMigrateUp_NewerSchema (BE-317): the migrate job of the previous release
// exits 0 on the clean schema its successor left, so the api and the worker
// start; on a dirty schema or a gap it exits 1. Nothing is applied either way.
func TestMigrateUp_NewerSchema(t *testing.T) {
	t.Parallel()
	latest := testutil.LatestMigration(t)
	tests := []struct {
		name    string
		version uint
		dirty   bool
		code    int
		out     string // part of stdout (exit 0) or stderr
	}{
		{"newer and clean", latest + 7, false, 0, "the schema is newer than this release"},
		{"newer and dirty", latest + 7, true, 1, fmt.Sprintf("Dirty database version %d", latest+7)},
		{"newest and dirty", latest, true, 1, fmt.Sprintf("Dirty database version %d", latest)},
		{"newest and clean", latest, false, 0, "migrate: done"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := testutil.NewDB(t)
			conn := testutil.OwnerConn(t, d)
			if _, err := conn.Exec(t.Context(), `UPDATE public.schema_migrations SET version = $1, dirty = $2`, int64(tt.version), tt.dirty); err != nil {
				t.Fatal(err)
			}
			code, stdout, stderr := migrateUp(t, testutil.OwnerURL(t, d))
			got := stderr
			if tt.code == 0 {
				got = stdout
			}
			if code != tt.code || !strings.Contains(got, tt.out) {
				t.Errorf("koro migrate up: exit %d, stdout %q, stderr %q; want %d, %q", code, stdout, stderr, tt.code, tt.out)
			}
			if warned := strings.Contains(stdout, "newer than this release"); warned != (tt.version > latest && !tt.dirty) {
				t.Errorf("newer schema warning = %v, stdout %q", warned, stdout)
			}
			assertSchemaVersion(t, conn, tt.version, tt.dirty)
		})
	}
}

// TestMigrateUp_WaitsForANewerRelease (BE-317): the previous release's job
// starts while the next release's migration is half-way (dirty, lock held). It
// waits for the lock and judges the schema it finds then, not the dirty one.
func TestMigrateUp_WaitsForANewerRelease(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	conn := testutil.OwnerConn(t, d)
	next := testutil.LatestMigration(t) + 1

	// The next release: the embedded migrations and one that waits for gate.
	const gate = 317
	fsys := fstest.MapFS{
		fmt.Sprintf("%06d_gate.up.sql", next):   {Data: fmt.Appendf(nil, "SELECT pg_advisory_xact_lock(%d);\n", gate)},
		fmt.Sprintf("%06d_gate.down.sql", next): {Data: []byte("SELECT 1;\n")},
	}
	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		data, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatal(err)
		}
		fsys[name] = &fstest.MapFile{Data: data}
	}
	newer, err := migratekit.New(fsys, testutil.OwnerURL(t, d), obs.Discard())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = newer.Close() }()

	if _, err := conn.Exec(t.Context(), `SELECT pg_advisory_lock($1)`, int64(gate)); err != nil {
		t.Fatal(err)
	}
	newerDone := make(chan error, 1)
	go func() { newerDone <- newer.Up(t.Context()) }()
	waitForLockWaiters(t, conn, 1) // the new migration, on gate
	assertSchemaVersion(t, conn, next, true)

	type result struct {
		code           int
		stdout, stderr string
	}
	olderDone := make(chan result, 1)
	go func() {
		code, stdout, stderr := migrateUp(t, testutil.OwnerURL(t, d))
		olderDone <- result{code, stdout, stderr}
	}()
	waitForLockWaiters(t, conn, 2) // and the older job, on the migration lock

	if _, err := conn.Exec(t.Context(), `SELECT pg_advisory_unlock($1)`, int64(gate)); err != nil {
		t.Fatal(err)
	}
	if err := <-newerDone; err != nil {
		t.Errorf("next release: Up() error = %v", err)
	}
	if r := <-olderDone; r.code != 0 || !strings.Contains(r.stdout, "the schema is newer than this release") {
		t.Errorf("koro migrate up: exit %d, stdout %q, stderr %q; want 0 and the newer schema warning", r.code, r.stdout, r.stderr)
	}
	assertSchemaVersion(t, conn, next, false)
}

// waitForLockWaiters waits until n sessions of conn's database wait for an
// advisory lock.
func waitForLockWaiters(t *testing.T, conn *pgx.Conn, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second) // below golang-migrate's 15 s lock timeout
	defer cancel()
	for {
		var got int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_locks
			WHERE locktype = 'advisory' AND NOT granted
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&got); err != nil {
			t.Fatalf("waiting for %d advisory lock waiters: %v", n, err)
		}
		if got == n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func assertSchemaVersion(t *testing.T, conn *pgx.Conn, version uint, dirty bool) {
	t.Helper()
	var (
		gotVersion int64
		gotDirty   bool
	)
	if err := conn.QueryRow(t.Context(), `SELECT version, dirty FROM public.schema_migrations`).Scan(&gotVersion, &gotDirty); err != nil {
		t.Fatal(err)
	}
	if gotVersion != int64(version) || gotDirty != dirty {
		t.Errorf("schema_migrations = %d, dirty %v; want %d, %v", gotVersion, gotDirty, version, dirty)
	}
}
