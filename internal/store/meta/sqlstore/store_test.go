package sqlstore

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/store/meta/metatest"
)

func TestContract(t *testing.T) {
	metatest.Run(t, func(t *testing.T) meta.Store {
		s, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "pubpkg.db"))
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}

// The same contract on PostgreSQL, when a database is given. Each store gets
// a schema of its own, which is dropped afterwards.
//
//	PUBPKG_TEST_POSTGRES_URL=postgres://localhost/pubpkg_test go test ./internal/store/meta/sqlstore
func TestContractPostgres(t *testing.T) {
	base := os.Getenv("PUBPKG_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("PUBPKG_TEST_POSTGRES_URL is not set")
	}
	metatest.Run(t, func(t *testing.T) meta.Store { return openPostgres(t, base) })
}

var schemaCounter atomic.Int64

func openPostgres(t *testing.T, base string) *Store {
	t.Helper()
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("pubpkg_test_%d_%d", os.Getpid(), schemaCounter.Add(1))
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		admin.Close()
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	s, err := OpenPostgres(t.Context(), u.String(), PostgresOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPostgresStartingTogether(t *testing.T) {
	base := os.Getenv("PUBPKG_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("PUBPKG_TEST_POSTGRES_URL is not set")
	}
	// Several processes that start at once against an empty database must
	// all come up, with each migration applied once.
	first := openPostgres(t, base)
	var schema string
	if err := first.db.raw.QueryRow(`SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	first.Close()
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE; CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(base)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()

	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			s, err := OpenPostgres(t.Context(), u.String(), PostgresOptions{})
			if err != nil {
				t.Error(err)
				return
			}
			s.Close()
		})
	}
	wg.Wait()
	s, err := OpenPostgres(t.Context(), u.String(), PostgresOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Each migration is recorded once, however many processes raced.
	files, err := fs.Glob(postgresFiles, "postgres/migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("listing the migrations: %v, %v", files, err)
	}
	var applied int
	if err := s.db.raw.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil || applied != len(files) {
		t.Errorf("%d migrations recorded, want %d: %v", applied, len(files), err)
	}
}

func TestRedactsPassword(t *testing.T) {
	err := errors.New(`cannot connect to postgres://pubpkg:s3cret%21@db/pubpkg with password s3cret!`)
	for _, dsn := range []string{"postgres://pubpkg:s3cret%21@db/pubpkg", "host=db user=pubpkg password=s3cret!"} {
		if got := redact(err, dsn); strings.Contains(got, "s3cret!") {
			t.Errorf("redact(%q) = %q", dsn, got)
		}
	}
}

func TestRebind(t *testing.T) {
	q := `SELECT a FROM t WHERE b = ? AND c IN (?, ?)`
	if got := sqliteDialect.rebind(q); got != q {
		t.Errorf("SQLite rebind changed the statement: %s", got)
	}
	if got, want := postgresDialect.rebind(q), `SELECT a FROM t WHERE b = $1 AND c IN ($2, $3)`; got != want {
		t.Errorf("PostgreSQL rebind = %s, want %s", got, want)
	}
}

func TestDataSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "dir", "pubpkg.db")
	s, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateVersion(t.Context(), metatest.NewVersion("foo", "1.0.0", time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening runs the migrator again; it must find nothing to do.
	s, err = OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.GetVersion(t.Context(), "foo", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	var applied int
	if err := s.db.raw.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	ms, err := loadMigrations(migrationFiles)
	if err != nil {
		t.Fatal(err)
	}
	if applied != len(ms) {
		t.Errorf("%d migrations recorded, want %d", applied, len(ms))
	}
}

func TestTwoStoresOnOneFile(t *testing.T) {
	// Two processes sharing a database file, as during a rolling restart.
	path := filepath.Join(t.TempDir(), "pubpkg.db")
	a, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	if err := a.CreateVersion(t.Context(), metatest.NewVersion("foo", "1.0.0", time.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := b.GetVersion(t.Context(), "foo", "1.0.0"); err != nil {
		t.Errorf("second store does not see the first store's write: %v", err)
	}
}

func TestSettings(t *testing.T) {
	s, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "pubpkg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	var mode string
	if err := s.db.raw.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want wal", mode)
	}
	var fk int
	if err := s.db.raw.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Error("foreign keys are not enforced")
	}
}

// The plan relies on FTS5 for package search; fail early if the driver ever
// stops including it.
func TestFTS5Available(t *testing.T) {
	s, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "pubpkg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, err := s.db.raw.Exec(`CREATE VIRTUAL TABLE probe USING fts5(body)`); err != nil {
		t.Fatalf("FTS5 is not available: %v", err)
	}
	if _, err := s.db.raw.Exec(`INSERT INTO probe (body) VALUES ('http client for dart'), ('json parser')`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.raw.QueryRow(`SELECT COUNT(*) FROM probe WHERE probe MATCH 'dart'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("FTS5 matched %d rows, want 1", n)
	}
}

func TestRejectsNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pubpkg.db")
	s, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.raw.Exec(`INSERT INTO schema_migrations (version, name, applied_at) VALUES (9999, 'from_the_future.sql', 0)`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	if _, err := OpenSQLite(t.Context(), path); err == nil || !strings.Contains(err.Error(), "newer pubpkg") {
		t.Errorf("Open on a newer schema: error = %v", err)
	}
}

func TestFailedMigrationRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pubpkg.db")
	s, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ms, err := loadMigrations(migrationFiles)
	if err != nil {
		t.Fatal(err)
	}
	broken := append(ms, migration{
		version: len(ms) + 1,
		name:    "broken.sql",
		sql:     `CREATE TABLE half_done (x INTEGER); INSERT INTO no_such_table VALUES (1);`,
	})
	if err := migrate(t.Context(), s.db, broken); err == nil {
		t.Fatal("a broken migration was reported as applied")
	}

	var n int
	if err := s.db.raw.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'half_done'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("the first statement of the failed migration was not rolled back")
	}
	if err := s.db.raw.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != len(ms) {
		t.Errorf("%d migrations recorded, want %d", n, len(ms))
	}
}

func TestLoadMigrationsValidatesNames(t *testing.T) {
	bad := map[string]fstest.MapFS{
		"gap":       {"migrations/0001_a.sql": {}, "migrations/0003_c.sql": {}},
		"no number": {"migrations/init.sql": {}},
		"duplicate": {"migrations/0001_a.sql": {}, "migrations/0001_b.sql": {}},
	}
	for name, fsys := range bad {
		if _, err := loadMigrations(fsys); err == nil {
			t.Errorf("%s: loadMigrations succeeded", name)
		}
	}
}

func TestRejectsPathWithQuery(t *testing.T) {
	if _, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "a?mode=memory")); err == nil {
		t.Error("Open accepted a path containing '?'")
	}
}

// A database from before users existed keeps working: token owners become
// users, tokens point at them, and first publishers administer their packages.
func TestIdentityMigrationKeepsOldData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	ms, err := loadMigrations(migrationFiles)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate(t.Context(), &conn{raw: db, d: &sqliteDialect}, ms[:2]); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO tokens (name, owner, hash, scope, created_at) VALUES
			('laptop', 'Ada@Example.com', 'h1', 'publish', 200),
			('ci', 'ada@example.com', 'h2', 'read', 100),
			('other', 'bob@example.com', 'h3', 'publish', 300)`,
		`INSERT INTO packages (name, created_at, updated_at) VALUES ('foo', 500, 600), ('bar', 700, 700)`,
		`INSERT INTO versions (package, version, canonical, pubspec, archive_sha256, archive_size, uploader, published_at, archive_key) VALUES
			('foo', '1.0.0', '1.0.0', '{}', 'aa', 1, 'ada@example.com', 500, 'k1'),
			('foo', '1.1.0', '1.1.0', '{}', 'aa', 1, 'bob@example.com', 600, 'k2'),
			('bar', '1.0.0', '1.0.0', '{}', 'aa', 1, 'someone-without-a-token@example.com', 700, 'k3')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	s, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	users, err := s.ListUsers(t.Context())
	if err != nil || len(users) != 2 || users[0].Email != "ada@example.com" || users[1].Email != "bob@example.com" {
		t.Fatalf("users = %+v, %v", users, err)
	}
	ada := users[0]
	if ada.Role != meta.RoleMember || ada.Source != meta.SourceLocal || ada.PasswordHash != "" || ada.CreatedAt.UnixMicro() != 100 {
		t.Errorf("migrated user = %+v", ada)
	}
	tokens, _ := s.ListUserTokens(t.Context(), ada.ID)
	if len(tokens) != 2 || tokens[0].Name != "laptop" || tokens[0].Packages != "" {
		t.Errorf("ada's tokens = %+v", tokens)
	}
	all, _ := s.ListTokens(t.Context())
	for _, tk := range all {
		if tk.UserID == 0 {
			t.Errorf("token %q has no user", tk.Name)
		}
	}

	// foo goes to its first publisher only; bar's publisher has no account,
	// so only an administrator can manage it.
	grants, _ := s.ListGrants(t.Context())
	if len(grants) != 1 || grants[0].Pattern != "foo" || grants[0].User != "ada@example.com" || grants[0].Level != meta.LevelAdmin {
		t.Errorf("grants = %+v", grants)
	}
}
